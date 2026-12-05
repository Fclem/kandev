package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/containerd/errdefs"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentruntime"
	"github.com/kandev/kandev/internal/task/models"
)

func isRemoteDockerRetain(row *models.ExecutorRunning, attempt *executionTeardownAttempt) bool {
	return row.Runtime == agentruntime.RuntimeRemoteDocker && attempt != nil && attempt.dockerRetainPhase()
}

func qualifiedRemoteDockerRetain(row *models.ExecutorRunning, attempt *executionTeardownAttempt) bool {
	if attempt.Request.Intent == types.TeardownDrainOnly {
		return qualifiedDockerDrainOnly(row, attempt)
	}
	return dockerTeardownClaimMatchesRow(row, attempt) && attempt.retainsDockerContainer() &&
		!shouldTeardownDockerContainer(attempt.Reason) && (attempt.Request.ChildGeneration != 0 || attempt.CaptureChild)
}

func matchesDockerTeardownChild(generation uint64, attempt *executionTeardownAttempt) bool {
	expected := attempt.Request.ChildGeneration
	// A terminal stop can name the producer without pinning its child.
	return attempt.CaptureChild || (expected == 0 && attempt.Request.Intent == types.TeardownTerminal) ||
		(expected != 0 && generation == expected)
}

func matchesRemoteDockerRetainInventory(info *agentctl.InstanceInfo, attempt *executionTeardownAttempt) bool {
	return matchesDockerTeardownInventory(info, attempt) && info.QueueIncarnationID == dockerTeardownIncarnation(attempt)
}

func canReplaceSealedRemoteDockerRetain(attempt *executionTeardownAttempt) bool {
	return attempt.StopReport != retainedStopRejected &&
		(attempt.RetainedState == "" || attempt.RetainedState == types.TeardownSealed)
}

func recoverOfflineRemoteDockerRetain(row *models.ExecutorRunning, containerID string, attempt *executionTeardownAttempt) *ExecutorInstance {
	if !qualifiedRemoteDockerRetain(row, attempt) &&
		(attempt.Request.Intent != types.TeardownTerminal || !dockerTeardownClaimMatchesRow(row, attempt)) {
		return nil
	}
	instance := dockerTeardownOfflineCandidate(row, containerID)
	instance.recoveredDockerUnavailable = true
	return instance
}

func recoverMissingRemoteDockerRetain(inventory *agentctl.ControlInventory, req *ExecutorCreateRequest,
	row *models.ExecutorRunning, containerID string, attempt *executionTeardownAttempt,
) *ExecutorInstance {
	instanceID := remoteDockerAgentctlInstanceID(req)
	if inventory.GuardedDispose {
		result, err := findRemoteDockerRetainResult(inventory.TeardownReceipts, instanceID, attempt, true)
		if instance := recoveredDetachedDockerAttempt(row, containerID, attempt, result, err); instance != nil {
			return instance
		}
	}
	if len(inventory.Instances) == 0 {
		return recoverOfflineRemoteDockerRetain(row, containerID, attempt)
	}
	for _, info := range inventory.Instances {
		if info == nil || info.ID != instanceID {
			continue
		}
		if !sameRemoteDockerInstance(info, row, req) || !matchesRemoteDockerRetainInventory(info, attempt) {
			return rejectedRemoteDockerRetain(row, containerID)
		}
		result, err := retainedDockerResult(info.TeardownInventory, instanceID, attempt)
		if instance := recoveredDetachedDockerAttempt(row, containerID, attempt, result, err); instance != nil {
			return instance
		}
	}
	return nil
}

func recoveredDetachedDockerAttempt(row *models.ExecutorRunning, containerID string,
	attempt *executionTeardownAttempt, result *types.TeardownResult, err error,
) *ExecutorInstance {
	if err == nil && result == nil {
		return nil
	}
	if attempt.Request.Intent == types.TeardownTerminal && retainedDockerReap(result) {
		return recoveredDockerReap(row, containerID, result, dockerTeardownIncarnation(attempt))
	}
	return recoveredRemoteDockerRetain(row, containerID, result, err)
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
	result, resultErr := retainedDockerResult(info.TeardownInventory, info.ID, attempt)
	if resultErr != nil {
		return rejectedRemoteDockerRetain(row, containerID), nil, ""
	}
	if result == nil && (info.Port <= 0 || info.Port > 65535) {
		return nil, nil, RecoveryOutcomeUnknown
	}
	if retainedDockerReap(result) {
		return recoveredRemoteDockerRetain(row, containerID, result, nil), nil, ""
	}
	host, port, err := session.endpoints.Resolve(ctx, containerID, info.Port, "")
	if err != nil {
		return recoverRemoteDockerRetainWithoutForward(row, containerID, attempt, result, fmt.Errorf("%w: %w", errContainerEndpointResolution, err))
	}
	client, info, token, inventory, err := recoverDockerTeardownClient(ctx, r.logger, host, port, control, req, row, info, token, attempt)
	if info != nil {
		refreshedResult, resultErr := retainedDockerResult(info.TeardownInventory, info.ID, attempt)
		if resultErr != nil {
			if client != nil {
				client.Close()
			}
			return rejectedRemoteDockerRetain(row, containerID), nil, ""
		}
		result = latestRetainedDockerResult(result, refreshedResult)
	}
	if client == nil {
		return recoverRemoteDockerRetainWithoutForward(row, containerID, attempt, result, err)
	}
	forwardResult, resultErr := retainedDockerResult(inventory, info.ID, attempt)
	if resultErr != nil {
		client.Close()
		return rejectedRemoteDockerRetain(row, containerID), nil, ""
	}
	result = latestRetainedDockerResult(result, forwardResult)
	instance := buildRemoteDockerRecoveredInstance(r, req, containerID, info, token, client)
	instance.recoveredDockerStop = result
	return instance, client, ""
}

func recoveredRemoteDockerRetain(row *models.ExecutorRunning, containerID string, result *types.TeardownResult, err error) *ExecutorInstance {
	instance := dockerTeardownOfflineCandidate(row, containerID)
	instance.recoveredDockerStop = result
	instance.recoveredDockerRejected = remoteDockerRetainRefused(err)
	return instance
}

func recoverRemoteDockerRetainWithoutForward(row *models.ExecutorRunning, containerID string, attempt *executionTeardownAttempt,
	result *types.TeardownResult, err error,
) (*ExecutorInstance, *agentctl.Client, RecoveryCandidateOutcome) {
	if result != nil || remoteDockerRetainRefused(err) {
		return recoveredRemoteDockerRetain(row, containerID, result, err), nil, ""
	}
	if teardownAttemptUnreported(err) {
		if instance := recoverOfflineRemoteDockerRetain(row, containerID, attempt); instance != nil {
			return instance, nil, ""
		}
	}
	return nil, nil, RecoveryOutcomeUnknown
}

func retainedDockerResult(inventory types.TeardownInventory, instanceID string, attempt *executionTeardownAttempt) (*types.TeardownResult, error) {
	if !matchesDockerTeardownChild(inventory.ChildGeneration, attempt) {
		return nil, nil
	}
	return findRemoteDockerRetainResult(inventory.TeardownAttempts, instanceID, attempt, false)
}

func findRemoteDockerRetainResult(results []types.TeardownResult, instanceID string, attempt *executionTeardownAttempt, requireInstanceID bool) (*types.TeardownResult, error) {
	var exact *types.TeardownResult
	conflict := false
	for i := range results {
		result := &results[i]
		matchesInstance := result.InstanceID == instanceID || (!requireInstanceID && result.InstanceID == "")
		if !attempt.CaptureChild && result.TeardownRequest == attempt.Request && matchesInstance && result.State != "" {
			exact = latestRetainedDockerResult(exact, result)
		} else if result.AttemptID == attempt.Request.AttemptID || (matchesInstance && conflictingRemoteDockerRetain(attempt, result)) {
			conflict = true
		}
	}
	if conflict && !retainedDockerReap(exact) {
		return nil, errTeardownPeerChanged
	}
	return exact, nil
}

func readOrSealRemoteDockerAttempt(ctx context.Context, client *agentctl.Client, pending *executionTeardownAttempt,
	results []types.TeardownResult,
) (types.TeardownResult, error) {
	result, err := findRemoteDockerRetainResult(results, pending.PendingDockerOwner.InstanceID, pending, false)
	switch {
	case err != nil:
		return types.TeardownResult{}, err
	case result == nil:
		return client.SealGuardedStop(ctx, pending.Request)
	case result.State == types.TeardownRetainedState && !result.Reaped:
		return client.StopGuarded(ctx, pending.Request)
	default:
		return *result, nil
	}
}

func conflictingRemoteDockerRetain(attempt *executionTeardownAttempt, result *types.TeardownResult) bool {
	if attempt.Request.Intent == types.TeardownDrainOnly && result.Intent == types.TeardownRetained && retainedDockerReap(result) {
		// The preceding, reaped phase can coexist with its drain-only successor.
		return false
	}
	return retainedDockerActiveState(result.State) ||
		(!attempt.CaptureChild && result.ProducerID == attempt.Request.ProducerID &&
			result.ChildGeneration == attempt.Request.ChildGeneration && result.State != "" && result.State != types.TeardownSealed)
}

func remoteDockerRetainRefused(err error) bool {
	if teardownIdentityRejected(err) || errdefs.IsUnauthorized(err) || errdefs.IsPermissionDenied(err) {
		return true
	}
	var control *agentctl.ControlHTTPError
	if errors.As(err, &control) {
		return control.Status == http.StatusUnauthorized || control.Status == http.StatusForbidden || control.Status == http.StatusConflict
	}
	var instance *agentctl.TeardownHTTPError
	return errors.As(err, &instance) &&
		(instance.Status == http.StatusUnauthorized || instance.Status == http.StatusForbidden || instance.Status == http.StatusConflict)
}

func retainedDockerReap(result *types.TeardownResult) bool {
	return result != nil && result.State == types.TeardownRetainedState && result.Reaped
}

func latestRetainedDockerResult(previous, next *types.TeardownResult) *types.TeardownResult {
	if next == nil || retainedDockerReap(previous) ||
		(previous != nil && retainedDockerActiveState(previous.State) && next.State != types.TeardownClosing && !retainedDockerReap(next)) {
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
	if instance.Client != nil && unreportedDockerFallback(next) {
		next.Confirmed, next.AgentStopFailed = false, false
	}
	if result := instance.recoveredDockerStop; result != nil {
		observeRemoteDockerRetain(next, *result, nil)
		if retainedDockerReap(result) {
			next.Confirmed = true
			next.AgentStopFailed = result.CleanupError != "" || next.Request.Intent == types.TeardownDrainOnly
		}
	}
	if instance.recoveredDockerRejected {
		observeRemoteDockerRetain(next, types.TeardownResult{}, errTeardownPeerChanged)
	} else if instance.recoveredDockerUnavailable {
		observeRemoteDockerRetain(next, types.TeardownResult{}, errDockerTeardownControlOffline)
	}
	if instance.recoveredDockerExited && next.StopReport != retainedStopRejected && !retainedDockerActiveState(next.RetainedState) {
		next.Confirmed = true
	}
}

func observeRemoteDockerRetain(next *executionTeardownAttempt, result types.TeardownResult, err error) {
	wasFallback := unreportedDockerFallback(next)
	switch {
	case remoteDockerRetainRefused(err):
		next.StopReport = retainedStopRejected
		next.Confirmed, next.AgentStopFailed = false, false
	case result.State != "" && result.TeardownRequest == next.Request:
		if !retainedDockerActiveState(next.RetainedState) || result.State == types.TeardownClosing || retainedDockerReap(&result) {
			next.RetainedState = result.State
		}
		if next.StopReport != retainedStopRejected {
			next.StopReport = retainedStopAnswered
		}
	case next.StopReport == retainedStopUnobserved && next.RetainedState == "" && teardownAttemptUnreported(err):
		next.StopReport = retainedStopUnavailable
	}
	if wasFallback && next.RetainedState != "" {
		next.Confirmed, next.AgentStopFailed = false, false
	}
}

func unreportedDockerFallback(attempt *executionTeardownAttempt) bool {
	return attempt.AgentStopFailed && attempt.StopReport == retainedStopUnavailable && attempt.RetainedState == ""
}

func retainedDockerActiveState(state types.TeardownState) bool {
	return state == types.TeardownRunning || state == types.TeardownClosing
}

func (m *Manager) persistNewTrackedDockerRetain(ctx context.Context, execution *AgentExecution, next *executionTeardownAttempt) error {
	row, err := m.disconnectedDockerTeardownRow(ctx, execution)
	if err != nil {
		return err
	}
	if HasPersistedExecutionTeardown(row) || !dockerTeardownClaimMatchesRow(row, next) || !next.retainsDockerContainer() {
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
	case recovered.recoveredDockerUnavailable:
		return m.finishResolvedExecutionTeardown(ctx, execution, nil, next, types.TeardownResult{}, errDockerTeardownControlOffline, false)
	default:
		return false, ErrExecutionTeardownClosing
	}
}
