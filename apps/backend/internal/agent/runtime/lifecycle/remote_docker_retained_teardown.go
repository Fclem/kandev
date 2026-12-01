package lifecycle

import (
	"context"
	"errors"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentruntime"
	"github.com/kandev/kandev/internal/task/models"
)

func isRemoteDockerRetain(row *models.ExecutorRunning, attempt *executionTeardownAttempt) bool {
	return row.Runtime == agentruntime.RuntimeRemoteDocker && attempt != nil && attempt.Request.Intent == types.TeardownRetained
}

func qualifiedRemoteDockerRetain(row *models.ExecutorRunning, attempt *executionTeardownAttempt) bool {
	return dockerTeardownIncarnation(attempt) != "" && pendingDockerTeardownMatchesRow(attempt, row) &&
		(attempt.ControlIncarnationID == "" || attempt.ControlIncarnationID == dockerTeardownIncarnation(attempt)) &&
		getMetadataString(row.Metadata, metadataAgentctlProducerID) == attempt.Request.ProducerID &&
		(attempt.Request.ChildGeneration != 0 || attempt.CaptureChild) && !attempt.Force && !shouldTeardownDockerContainer(attempt.Reason)
}

func matchesRetainedDockerChild(generation uint64, attempt *executionTeardownAttempt) bool {
	return attempt.CaptureChild || (attempt.Request.ChildGeneration != 0 && generation == attempt.Request.ChildGeneration)
}

func matchesRemoteDockerRetainInventory(info *agentctl.InstanceInfo, attempt *executionTeardownAttempt) bool {
	return matchesDockerTeardownInventory(info, attempt) && info.QueueIncarnationID == dockerTeardownIncarnation(attempt)
}

func canReplaceSealedRemoteDockerRetain(attempt *executionTeardownAttempt) bool {
	return attempt.StopReport != retainedStopRejected &&
		(attempt.RetainedState == "" || attempt.RetainedState == types.TeardownSealed)
}

func recoverOfflineRemoteDockerRetain(row *models.ExecutorRunning, containerID string, attempt *executionTeardownAttempt) *ExecutorInstance {
	if !qualifiedRemoteDockerRetain(row, attempt) {
		return nil
	}
	return dockerTeardownOfflineCandidate(row, containerID)
}

func recoverMissingRemoteDockerRetain(inventory *agentctl.ControlInventory, req *ExecutorCreateRequest,
	row *models.ExecutorRunning, containerID string, attempt *executionTeardownAttempt,
) *ExecutorInstance {
	if len(inventory.Instances) == 0 {
		return recoverOfflineRemoteDockerRetain(row, containerID, attempt)
	}
	instanceID := remoteDockerAgentctlInstanceID(req)
	for _, info := range inventory.Instances {
		if info == nil || info.ID != instanceID {
			continue
		}
		if !sameRemoteDockerInstance(info, row, req) || !matchesRemoteDockerRetainInventory(info, attempt) {
			return rejectedRemoteDockerRetain(row, containerID)
		}
		if result := retainedDockerResult(info.TeardownInventory, instanceID, attempt); result != nil {
			return recoveredRemoteDockerRetain(row, containerID, result, nil)
		}
	}
	return nil
}

func rejectedRemoteDockerRetain(row *models.ExecutorRunning, containerID string) *ExecutorInstance {
	instance := dockerTeardownOfflineCandidate(row, containerID)
	instance.recoveredDockerRejected = true
	return instance
}

func (r *RemoteDockerExecutor) attachRemoteDockerRetain(ctx context.Context, req *ExecutorCreateRequest, row *models.ExecutorRunning,
	session *remoteDockerSession, control *agentctl.ControlClient, info *agentctl.InstanceInfo, token string, attempt *executionTeardownAttempt,
) (*ExecutorInstance, *agentctl.Client, RecoveryCandidateOutcome) {
	containerID := getMetadataString(req.Metadata, MetadataKeyContainerID)
	if !matchesRemoteDockerRetainInventory(info, attempt) {
		return rejectedRemoteDockerRetain(row, containerID), nil, ""
	}
	result := retainedDockerResult(info.TeardownInventory, info.ID, attempt)
	if result == nil && (info.Port <= 0 || info.Port > 65535) {
		return nil, nil, RecoveryOutcomeUnknown
	}
	if retainedDockerReap(result) {
		return recoveredRemoteDockerRetain(row, containerID, result, nil), nil, ""
	}
	host, port, err := session.endpoints.Resolve(ctx, containerID, info.Port, "")
	if err != nil {
		return recoverRemoteDockerRetainWithoutForward(row, containerID, result, err)
	}
	client, info, token, inventory, err := recoverDockerTeardownClient(ctx, r.logger, host, port, control, req, row, info, token, attempt)
	if info != nil {
		result = latestRetainedDockerResult(result, retainedDockerResult(info.TeardownInventory, info.ID, attempt))
	}
	if client == nil {
		return recoverRemoteDockerRetainWithoutForward(row, containerID, result, err)
	}
	result = latestRetainedDockerResult(result, retainedDockerResult(inventory, info.ID, attempt))
	instance := buildRemoteDockerRecoveredInstance(r, req, containerID, info, token, client)
	instance.recoveredDockerStop = result
	return instance, client, ""
}

func recoveredRemoteDockerRetain(row *models.ExecutorRunning, containerID string, result *types.TeardownResult, err error) *ExecutorInstance {
	instance := dockerTeardownOfflineCandidate(row, containerID)
	instance.recoveredDockerStop = result
	instance.recoveredDockerRejected = teardownIdentityRejected(err)
	return instance
}

func recoverRemoteDockerRetainWithoutForward(row *models.ExecutorRunning, containerID string,
	result *types.TeardownResult, err error,
) (*ExecutorInstance, *agentctl.Client, RecoveryCandidateOutcome) {
	if result == nil && !teardownIdentityRejected(err) {
		return nil, nil, RecoveryOutcomeUnknown
	}
	return recoveredRemoteDockerRetain(row, containerID, result, err), nil, ""
}

func retainedDockerResult(inventory types.TeardownInventory, instanceID string, attempt *executionTeardownAttempt) *types.TeardownResult {
	if attempt.CaptureChild || inventory.ChildGeneration != attempt.Request.ChildGeneration {
		return nil
	}
	for _, result := range inventory.TeardownAttempts {
		if result.TeardownRequest == attempt.Request && (result.InstanceID == "" || result.InstanceID == instanceID) && result.State != "" {
			return &result
		}
	}
	return nil
}

func retainedDockerReap(result *types.TeardownResult) bool {
	return result != nil && result.State == types.TeardownRetainedState && result.Reaped && result.CleanupError == ""
}

func latestRetainedDockerResult(previous, next *types.TeardownResult) *types.TeardownResult {
	if next == nil || retainedDockerReap(previous) ||
		(previous != nil && previous.State == types.TeardownClosing && !retainedDockerReap(next)) {
		return previous
	}
	return next
}

func teardownIdentityRejected(err error) bool {
	return errors.Is(err, errTeardownPeerChanged) || errors.Is(err, agentctl.ErrTeardownTargetMismatch)
}

// Checkpoint the exact observation before the restored owner or any later
// unavailable probe can make a fallback decision.
func (m *Manager) checkpointRecoveredRemoteDockerRetain(ctx context.Context, row *models.ExecutorRunning,
	instance *ExecutorInstance, attempt *executionTeardownAttempt, stage bool,
) (*executionTeardownAttempt, error) {
	if !qualifiedRemoteDockerRetain(row, attempt) {
		return nil, models.ErrExecutionRotated
	}
	next := *attempt
	if next.PendingDockerOwner == nil {
		next.PendingDockerOwner = capturePendingDockerTeardownOwner(row, next.ControlIncarnationID)
		if next.PendingDockerOwner == nil {
			return nil, models.ErrExecutionRotated
		}
	}
	applyRecoveredRemoteDockerRetain(&next, instance)
	if !stage && next == *attempt {
		return attempt, nil
	}
	row.Metadata[executionTeardownMetadataKey] = &next
	if err := m.checkpointPendingDockerTeardown(ctx, row, next.PendingDockerOwner.IncarnationID); err != nil {
		return nil, err
	}
	return &next, nil
}

func applyRecoveredRemoteDockerRetain(next *executionTeardownAttempt, instance *ExecutorInstance) {
	if instance.Client != nil && next.AgentStopFailed {
		next.Confirmed, next.AgentStopFailed = false, false
	}
	if result := instance.recoveredDockerStop; result != nil {
		observeRemoteDockerRetain(next, *result, nil, false)
		if retainedDockerReap(result) {
			next.Confirmed, next.AgentStopFailed = true, false
		}
	}
	if instance.recoveredDockerRejected {
		observeRemoteDockerRetain(next, types.TeardownResult{}, errTeardownPeerChanged, false)
		next.Confirmed, next.AgentStopFailed = false, false
	}
	if instance.recoveredDockerExited && next.StopReport != retainedStopRejected {
		next.Confirmed, next.AgentStopFailed = true, false
	}
}

func observeRemoteDockerRetain(next *executionTeardownAttempt, result types.TeardownResult, err error, first bool) {
	switch {
	case teardownIdentityRejected(err):
		next.StopReport = retainedStopRejected
	case result.State != "" && result.TeardownRequest == next.Request:
		if next.RetainedState != types.TeardownClosing || retainedDockerReap(&result) {
			next.RetainedState = result.State
		}
		if next.StopReport != retainedStopRejected {
			next.StopReport = retainedStopAnswered
		}
	case first && next.StopReport == retainedStopUnobserved && teardownAttemptUnreported(err):
		next.StopReport = retainedStopUnavailable
	}
	if next.AgentStopFailed && (next.StopReport == retainedStopRejected || next.RetainedState != "") {
		next.Confirmed, next.AgentStopFailed = false, false
	}
}

func (m *Manager) persistNewTrackedRemoteDockerRetain(ctx context.Context, execution *AgentExecution, next *executionTeardownAttempt) error {
	row, err := m.disconnectedDockerTeardownRow(ctx, execution)
	if err != nil {
		return err
	}
	if HasPersistedExecutionTeardown(row) || !qualifiedRemoteDockerRetain(row, next) {
		return models.ErrExecutionRotated
	}
	next.PendingDockerOwner = capturePendingDockerTeardownOwner(row, next.ControlIncarnationID)
	if next.PendingDockerOwner == nil {
		return models.ErrExecutionRotated
	}
	row.Metadata[executionTeardownMetadataKey] = next
	return m.checkpointPendingDockerTeardown(ctx, row, next.ControlIncarnationID)
}

func (m *Manager) retryRecoveredRemoteDockerRetain(ctx context.Context, execution *AgentExecution, row *models.ExecutorRunning,
	recovered *ExecutorInstance, attempt *executionTeardownAttempt,
) (bool, error) {
	if recovered.recoveredContainerAbsent {
		if attempt.PendingDockerOwner == nil {
			return false, ErrExecutionTeardownClosing
		}
		if err := m.completeRecoveredPendingDockerAbsence(ctx, attempt, recovered); err != nil {
			return false, err
		}
		next := *attempt
		next.Confirmed, next.Disposed = true, true
		execution.teardownAttempt.Store(&next)
		return false, nil
	}
	next, err := m.checkpointRecoveredRemoteDockerRetain(ctx, row, recovered, attempt, false)
	if err != nil {
		return false, err
	}
	if next != attempt {
		execution.teardownAttempt.Store(next)
	}
	switch {
	case next.Confirmed:
		return next.AgentStopFailed, nil
	case recovered.recoveredDockerRejected:
		return false, errors.Join(ErrExecutionTeardownClosing, errTeardownPeerChanged)
	case recovered.Client != nil:
		return m.retryTeardownWithRecoveredClient(ctx, execution, next, recovered.Client)
	default:
		return m.finishResolvedExecutionTeardown(ctx, execution, nil, next, types.TeardownResult{},
			errDockerTeardownControlOffline, next.CaptureChild)
	}
}
