package lifecycle

import (
	"context"
	"os"

	"github.com/kandev/kandev/internal/agent/docker"
	"github.com/kandev/kandev/internal/agent/executor"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	agentctltypes "github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
)

func (r *DockerExecutor) RecoverInstances(ctx context.Context, records []*models.ExecutorRunning) ([]*ExecutorInstance, error) {
	var instances []*ExecutorInstance
	for _, record := range records {
		if hasRetainedRestart(record) && record.Runtime == executor.NameDocker {
			if instance := r.recoverDockerRestart(ctx, record); instance != nil {
				instances = append(instances, instance)
			}
			continue
		}
		if !HasPersistedExecutionTeardown(record) || record.Runtime != executor.NameDocker {
			continue
		}
		if instance := r.recoverDockerTeardown(ctx, record); instance != nil {
			instances = append(instances, instance)
		}
	}
	return instances, nil
}

func (r *DockerExecutor) recoverDockerRestart(ctx context.Context, row *models.ExecutorRunning) *ExecutorInstance {
	req, containerID, ok := remoteDockerRecoveryRequest(row)
	if !ok {
		return nil
	}
	engine, _, err := r.ensureClient()
	if err != nil || verifyLiveRemoteDockerContainer(ctx, engine, containerID) != "" {
		return nil
	}
	var ip string
	if r.endpoints == nil {
		ip, err = engine.GetContainerIP(ctx, containerID)
		if err != nil {
			return nil
		}
	}
	host, controlPort, err := r.resolveEndpoint(ctx, engine, containerID, AgentCtlPort, ip)
	if err != nil {
		return nil
	}
	control := agentctl.NewControlClient(host, controlPort, r.logger, agentctl.WithControlAuthToken(req.AuthToken))
	defer control.Close()
	info, token, err := recoverRemoteDockerControlInstance(ctx, control, req, row)
	if err != nil || !matchesRestartRecoveryInventory(row, info) {
		return nil
	}
	host, port, err := r.resolveEndpoint(ctx, engine, containerID, info.Port, ip)
	if err != nil {
		return nil
	}
	peer := agentctl.NewClient(host, port, r.logger, agentctl.WithExecutionID(info.ID),
		agentctl.WithSessionID(row.SessionID), agentctl.WithAuthToken(token))
	return &ExecutorInstance{InstanceID: row.AgentExecutionID, TaskID: row.TaskID, SessionID: row.SessionID,
		RuntimeName: r.Name(), ContainerID: row.ContainerID, Metadata: row.Metadata, Client: peer}
}

func (r *DockerExecutor) recoverDockerTeardown(ctx context.Context, record *models.ExecutorRunning) *ExecutorInstance {
	attempt, err := loadExecutionTeardown(record)
	if err != nil || attempt == nil || attempt.Disposed {
		return nil
	}
	if attempt.Request.Intent == agentctltypes.TeardownDrainOnly && !qualifiedDockerDrainOnly(record, attempt) {
		return nil
	}
	req, containerID, ok := remoteDockerRecoveryRequest(record)
	if !ok {
		return nil
	}
	client, _, err := r.ensureClient()
	if err != nil {
		return nil
	}
	switch verifyLiveRemoteDockerContainer(ctx, client, containerID) {
	case "":
	case RecoveryOutcomeRecordedResourceAbsent:
		return r.recoverLocalDockerAbsence(record, containerID, attempt.Reason)
	case RecoveryOutcomeRecordedResourceStopped:
		return recoveredLocalDockerExit(record, containerID, attempt)
	default:
		return nil
	}
	return r.recoverLiveDockerTeardown(ctx, client, req, record, containerID, attempt)
}

func (r *DockerExecutor) recoverLiveDockerTeardown(ctx context.Context, client *docker.Client, req *ExecutorCreateRequest,
	record *models.ExecutorRunning, containerID string, attempt *executionTeardownAttempt,
) *ExecutorInstance {
	var containerIP string
	var err error
	if r.endpoints == nil {
		containerIP, err = client.GetContainerIP(ctx, containerID)
		if err != nil {
			return nil
		}
	}
	recovered, probeErr := r.recoverDockerTeardownPeer(ctx, client, req, record, containerID, containerIP, attempt)
	if ctx.Err() == nil && dockerTeardownClaimMatchesRow(record, attempt) {
		return qualifyDockerControlRecovery(record, containerID, recovered, probeErr)
	}
	if recovered != nil {
		return recovered
	}
	return dockerTeardownControlOffline(record, containerID, attempt, probeErr)
}

func qualifyDockerControlRecovery(row *models.ExecutorRunning, containerID string, instance *ExecutorInstance, err error) *ExecutorInstance {
	if instance == nil {
		instance = dockerTeardownOfflineCandidate(row, containerID)
	}
	instance.recoveredDockerUnavailable = teardownAttemptUnreported(err)
	instance.recoveredDockerRejected = remoteDockerRetainRefused(err)
	instance.recoveredDockerVersion, instance.recoveredDockerRowID = row.UpdatedAt, row.ID
	return instance
}

func recoveredLocalDockerExit(record *models.ExecutorRunning, containerID string, attempt *executionTeardownAttempt) *ExecutorInstance {
	if !dockerTeardownClaimMatchesRow(record, attempt) {
		return nil
	}
	authorizedRemoval := attempt.Confirmed && !attempt.retainsDockerContainer() &&
		(attempt.Force || shouldRunExecutorCleanup(attempt.Reason))
	if !authorizedRemoval && !authorizedDockerStopOnly(attempt) {
		return nil
	}
	instance := dockerTeardownOfflineCandidate(record, containerID)
	instance.recoveredDockerExited = true
	instance.recoveredDockerVersion, instance.recoveredDockerRowID = record.UpdatedAt, record.ID
	return instance
}

func (r *DockerExecutor) recoverDockerTeardownPeer(
	ctx context.Context, client *docker.Client, req *ExecutorCreateRequest, record *models.ExecutorRunning,
	containerID, containerIP string, attempt *executionTeardownAttempt,
) (*ExecutorInstance, error) {
	controlHost, controlPort, err := r.resolveEndpoint(ctx, client, containerID, AgentCtlPort, containerIP)
	if err != nil {
		return nil, err
	}
	control := agentctl.NewControlClient(controlHost, controlPort, r.logger, agentctl.WithControlAuthToken(req.AuthToken))
	defer control.Close()
	if err := control.Health(ctx); err != nil {
		return nil, err
	}
	info, token, err := recoverRemoteDockerControlInstance(ctx, control, req, record)
	exact := dockerTeardownClaimMatchesRow(record, attempt)
	if err != nil {
		if exact {
			return nil, err
		}
		return nil, nil
	}
	if !matchesDockerTeardownInventory(info, attempt) {
		return nil, errTeardownPeerChanged
	}
	result := completedDockerStopFromControl(info, attempt)
	if exact && result != nil && !localDockerReapNeedsDrain(attempt, result) {
		return recoveredDockerReap(record, containerID, result, info.QueueIncarnationID), nil
	}
	result, err = dockerControlObservation(info, attempt, exact)
	if err != nil {
		return nil, err
	}
	// Checkpoint new active evidence before attempting the optional instance forward.
	if advancesDockerActiveEvidence(attempt.RetainedState, result) || !validRemoteDockerInstance(info, req, record) {
		return recoverLocalDockerWithoutForward(record, containerID, attempt, result, nil), nil
	}
	return r.attachDockerTeardownPeer(ctx, client, control, req, record, info, token, containerID, containerIP, attempt, result)
}

func advancesDockerActiveEvidence(prior agentctltypes.TeardownState, result *agentctltypes.TeardownResult) bool {
	return result != nil && retainedDockerActiveState(result.State) &&
		(!retainedDockerActiveState(prior) || (prior == agentctltypes.TeardownRunning && result.State == agentctltypes.TeardownClosing))
}

func dockerControlObservation(info *agentctl.InstanceInfo, attempt *executionTeardownAttempt, exact bool) (*agentctltypes.TeardownResult, error) {
	if !exact {
		return nil, nil
	}
	if !matchesDockerTeardownControlOwner(info, attempt, true) || !matchesDockerTeardownChild(info.ChildGeneration, attempt) {
		return nil, errTeardownPeerChanged
	}
	return retainedDockerResult(info.TeardownInventory, info.ID, attempt)
}

func recoverLocalDockerWithoutForward(record *models.ExecutorRunning, containerID string,
	attempt *executionTeardownAttempt, result *agentctltypes.TeardownResult, probeErr error,
) *ExecutorInstance {
	if result == nil {
		return nil
	}
	if retainedDockerReap(result) && !remoteDockerRetainRefused(probeErr) {
		return recoveredDockerReap(record, containerID, result, dockerTeardownIncarnation(attempt))
	}
	return recoveredRemoteDockerRetain(record, containerID, result, nil)
}

func recoveredDockerReap(row *models.ExecutorRunning, containerID string, result *agentctltypes.TeardownResult, incarnation string) *ExecutorInstance {
	instance := dockerTeardownOfflineCandidate(row, containerID)
	instance.recoveredDockerStop, instance.recoveredDockerIncarnation = result, incarnation
	return instance
}

func localDockerReapNeedsDrain(attempt *executionTeardownAttempt, result *agentctltypes.TeardownResult) bool {
	return attempt.hasRetainedCleanupError(result) && !attempt.retainsDockerContainer()
}

func (r *DockerExecutor) attachDockerTeardownPeer(ctx context.Context, client *docker.Client, control *agentctl.ControlClient,
	req *ExecutorCreateRequest, record *models.ExecutorRunning, info *agentctl.InstanceInfo, token, containerID, containerIP string,
	attempt *executionTeardownAttempt, result *agentctltypes.TeardownResult,
) (*ExecutorInstance, error) {
	host, port, err := r.resolveEndpoint(ctx, client, containerID, info.Port, containerIP)
	if err != nil {
		return recoverLocalDockerWithoutForward(record, containerID, attempt, result, err), err
	}
	peer, observed, _, inventory, err := recoverDockerTeardownClient(ctx, r.logger, host, port, control, req, record, info, token, attempt)
	exact := dockerTeardownClaimMatchesRow(record, attempt)
	if exact {
		result, err = mergeDockerTeardownEvidence(info, observed, inventory, attempt, result, err)
		if remoteDockerRetainRefused(err) && peer != nil {
			peer.Close()
			peer = nil
		}
	}
	if err == nil && retainedDockerReap(result) && !localDockerReapNeedsDrain(attempt, result) {
		if peer != nil {
			peer.Close()
		}
		return recoveredDockerReap(record, containerID, result, dockerTeardownIncarnation(attempt)), nil
	}
	if peer == nil {
		if !exact {
			err = nil
		}
		return recoverLocalDockerWithoutForward(record, containerID, attempt, result, err), err
	}
	instance := &ExecutorInstance{
		InstanceID: record.AgentExecutionID, TaskID: record.TaskID, SessionID: record.SessionID,
		AgentProfileID: record.ExecutionProfileID, RuntimeName: r.Name(), Client: peer, ContainerID: containerID,
		ContainerIP: containerIP, WorkspacePath: record.WorktreePath, Metadata: req.Metadata,
		recoveredDockerStop: result,
	}
	if retainedDockerReap(result) {
		instance.recoveredDockerIncarnation = dockerTeardownIncarnation(attempt)
	}
	return instance, nil
}

func mergeDockerTeardownEvidence(initial, observed *agentctl.InstanceInfo, inventory agentctltypes.TeardownInventory,
	attempt *executionTeardownAttempt, result *agentctltypes.TeardownResult, probeErr error,
) (*agentctltypes.TeardownResult, error) {
	if observed != nil && observed != initial {
		refreshed, err := dockerControlObservation(observed, attempt, true)
		if err != nil {
			return result, err
		}
		result = latestRetainedDockerResult(result, refreshed)
	}
	if inventory.GuardedDispose {
		forwarded, err := retainedDockerResult(inventory, initial.ID, attempt)
		if err != nil {
			return result, err
		}
		result = latestRetainedDockerResult(result, forwarded)
	}
	return result, probeErr
}

func (r *DockerExecutor) recoverLocalDockerAbsence(row *models.ExecutorRunning, containerID, reason string) *ExecutorInstance {
	instance := dockerTeardownAbsence(row, containerID)
	instance.recoveredDockerVersion, instance.recoveredDockerRowID = row.UpdatedAt, row.ID
	if root := r.dockerSessionCleanupRoot(instance.InstanceID, reason); root != "" {
		instance.cleanupRecoveredDockerAbsence = func(ctx context.Context, validate func(context.Context) error) error {
			if err := validate(ctx); err != nil {
				return err
			}
			return removeDockerSessionDir(root)
		}
	}
	return instance
}

func (r *DockerExecutor) dockerSessionCleanupRoot(instanceID, reason string) string {
	if !shouldRunExecutorCleanup(reason) {
		return ""
	}
	return InstanceSessionRoot(r.kandevHomeDir, instanceID)
}

func removeDockerSessionDir(root string) error {
	if root == "" {
		return nil
	}
	return os.RemoveAll(root)
}
