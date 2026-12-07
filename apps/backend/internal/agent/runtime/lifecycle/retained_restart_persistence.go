package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/kandev/kandev/internal/agent/executor"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
)

const retainedRestartMetadataKey = "retained_subprocess_restart"

// A restart receipt must never be decoded as runtime teardown authority.
type retainedRestartStop struct {
	Request           types.TeardownRequest `json:"request"`
	Deadline          time.Time             `json:"deadline"`
	IncarnationID     string                `json:"incarnation_id"`
	StreamID          string                `json:"stream_id,omitempty"`
	HarnessGeneration uint64                `json:"harness_generation,omitempty"`
	NativeSessionID   string                `json:"native_session_id,omitempty"`
	Admitted          bool                  `json:"admitted,omitempty"`
}

func hasRetainedRestart(row *models.ExecutorRunning) bool {
	return row != nil && row.Metadata[retainedRestartMetadataKey] != nil
}

// CheckIdleContextReset requires proof that an untracked runtime is stopped
// and no saved operation can still act on it.
func CheckIdleContextReset(row *models.ExecutorRunning, incarnationID string) error {
	if row == nil {
		return models.ErrExecutionRotated
	}
	if hasRetainedRestart(row) || row.Status != models.ExecutorRunningStatusStopped {
		return ErrExecutionTeardownClosing
	}
	attempt, err := loadExecutionTeardown(row)
	if err != nil {
		return errors.Join(ErrExecutionTeardownClosing, err)
	}
	if attempt == nil {
		return nil
	}
	if !attempt.Confirmed || !attempt.Disposed || row.IdleSuspensionState != models.ExecutorIdleSuspensionSuspended {
		return ErrExecutionTeardownClosing
	}
	if !matchesIdleTeardown(row, attempt) || !matchesIdleDisposalOwner(row, attempt, incarnationID) {
		return models.ErrExecutionRotated
	}
	return nil
}

func matchesIdleDisposalOwner(row *models.ExecutorRunning, attempt *executionTeardownAttempt, incarnationID string) bool {
	switch row.Runtime {
	case executor.NameDocker, executor.NameRemoteDocker:
		return dockerTeardownClaimMatchesRow(row, attempt) && dockerTeardownIncarnation(attempt) == incarnationID
	case executor.NameStandalone:
		return attempt.ControlDisposal && attempt.PendingDockerOwner == nil && attempt.Request.Intent == types.TeardownTerminal &&
			incarnationID != "" && attempt.ControlIncarnationID == incarnationID &&
			getMetadataString(row.Metadata, metadataAgentctlProducerID) == attempt.Request.ProducerID
	default:
		return false
	}
}

func loadRetainedRestart(metadata map[string]any) (*retainedRestartStop, error) {
	entry := metadata[retainedRestartMetadataKey]
	if entry == nil {
		return nil, nil
	}
	body, err := json.Marshal(entry)
	if err != nil {
		return nil, err
	}
	var attempt retainedRestartStop
	if err := json.Unmarshal(body, &attempt); err != nil {
		return nil, err
	}
	r := attempt.Request
	if r.AttemptID == "" || r.ProducerID == "" || r.Intent != types.TeardownRetained || !r.RestartSubprocess ||
		attempt.Deadline.IsZero() || attempt.IncarnationID == "" || (attempt.StreamID == "") != (attempt.HarnessGeneration == 0) {
		return nil, errors.New("invalid retained subprocess restart intent")
	}
	return &attempt, nil
}

func sameRetainedRestart(a, b *retainedRestartStop) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Request == b.Request && a.Deadline.Equal(b.Deadline) && a.IncarnationID == b.IncarnationID &&
		a.StreamID == b.StreamID && a.HarnessGeneration == b.HarnessGeneration && a.NativeSessionID == b.NativeSessionID
}

func (m *Manager) restartQueueIncarnation(ctx context.Context, execution *AgentExecution) (string, error) {
	if execution.DeliveryIncarnationID != "" {
		return execution.DeliveryIncarnationID, nil
	}
	reader, ok := m.runningWriter.(interface {
		GetTaskSession(context.Context, string) (*models.TaskSession, error)
	})
	if !ok {
		return "", errors.New("retained restart requires durable session inventory")
	}
	session, err := reader.GetTaskSession(ctx, execution.SessionID)
	if err != nil {
		return "", err
	}
	if session == nil || session.TaskID != execution.TaskID || session.QueueIncarnationID == "" {
		return "", models.ErrExecutionRotated
	}
	return session.QueueIncarnationID, nil
}

func restartExecutionInventory(execution *AgentExecution) *models.ExecutorRunning {
	return &models.ExecutorRunning{
		SessionID: execution.SessionID, AgentExecutionID: execution.ID, TaskID: execution.TaskID,
		Runtime: execution.RuntimeName, ContainerID: execution.ContainerID,
	}
}

func (m *Manager) persistRetainedRestart(ctx context.Context, execution *AgentExecution, next *retainedRestartStop) error {
	execution.inventoryWriteMu.Lock()
	defer execution.inventoryWriteMu.Unlock()
	prior := execution.restartStop.Load()
	row, _, err := m.readRetainedInventory(ctx, execution.SessionID)
	if err != nil {
		return err
	}
	if row == nil || row.AgentExecutionID != execution.ID || row.TaskID != execution.TaskID ||
		row.Runtime != execution.RuntimeName || row.ContainerID != execution.ContainerID {
		return models.ErrExecutionRotated
	}
	if err := m.checkpointRetainedRestart(ctx, row, prior, next, false); err != nil {
		return err
	}
	execution.restartStop.Store(next)
	return nil
}

func (m *Manager) checkpointRetainedRestart(ctx context.Context, row *models.ExecutorRunning, prior, next *retainedRestartStop, stopped bool) error {
	writer, ok := m.runningWriter.(executorRunningMetadataCASWriter)
	if !ok {
		return errors.New("retained restart requires exact runtime metadata persistence")
	}
	stored, err := loadRetainedRestart(row.Metadata)
	if err != nil {
		return err
	}
	if !sameRetainedRestart(stored, prior) ||
		(stored != nil && (stored.Admitted != prior.Admitted || (stored.Admitted && next != nil && !next.Admitted))) {
		return models.ErrExecutionRotated
	}
	if HasPersistedExecutionTeardown(row) {
		return ErrExecutionTeardownClosing
	}
	updated := *row
	updated.Metadata = maps.Clone(row.Metadata)
	incarnation := ""
	if next == nil {
		incarnation = prior.IncarnationID
		delete(updated.Metadata, retainedRestartMetadataKey)
	} else {
		incarnation = next.IncarnationID
		if updated.Metadata == nil {
			updated.Metadata = make(map[string]any)
		}
		updated.Metadata[retainedRestartMetadataKey] = next
	}
	if stopped {
		// This CAS updates metadata and stopped status only. It installs no
		// disposal receipt and no producer death fence.
		if updater, ok := m.runningWriter.(interface {
			CompleteDockerTeardownForIncarnationIfCurrent(context.Context, *models.ExecutorRunning, string) error
		}); ok {
			return updater.CompleteDockerTeardownForIncarnationIfCurrent(ctx, &updated, incarnation)
		}
		return errors.New("retained restart requires exact stopped-row persistence")
	}
	if err := writer.CheckpointExecutorRunningMetadataIfCurrent(ctx, &updated, incarnation); err != nil {
		return fmt.Errorf("persist retained subprocess restart: %w", err)
	}
	return nil
}
