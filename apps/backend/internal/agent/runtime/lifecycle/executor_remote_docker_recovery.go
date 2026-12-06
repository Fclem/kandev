package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/containerd/errdefs"
	"go.uber.org/zap"

	"github.com/kandev/kandev/internal/agent/docker"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentruntime"
	"github.com/kandev/kandev/internal/common/logger"
	"github.com/kandev/kandev/internal/task/models"
)

func (r *RemoteDockerExecutor) RecoverInstancesDetailed(
	ctx context.Context,
	records []*models.ExecutorRunning,
) ([]*ExecutorInstance, map[string]RecoveryCandidateOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var instances []*ExecutorInstance
	outcomes := make(map[string]RecoveryCandidateOutcome)
	for _, record := range records {
		if record == nil || record.Runtime != agentruntime.RuntimeRemoteDocker || record.SessionID == "" {
			continue
		}
		instance, outcome := r.recoverRemoteDockerRecord(ctx, record)
		if instance == nil {
			outcomes[record.SessionID] = outcome
			continue
		}
		delete(outcomes, record.SessionID)
		instances = append(instances, instance)
	}
	return instances, outcomes, nil
}

func (r *RemoteDockerExecutor) recoverRemoteDockerRecord(
	parent context.Context,
	record *models.ExecutorRunning,
) (*ExecutorInstance, RecoveryCandidateOutcome) {
	return r.recoverRemoteDockerConnection(parent, record, true)
}

func (r *RemoteDockerExecutor) recoverRemoteDockerConnection(parent context.Context, record *models.ExecutorRunning, track bool) (*ExecutorInstance, RecoveryCandidateOutcome) {
	req, containerID, ok := remoteDockerRecoveryRequest(record)
	if !ok || r.connect == nil {
		return nil, RecoveryOutcomeUnknown
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, remoteRecoveryAttemptTimeout)
	defer cancel()
	session, err := r.connect(ctx, req)
	if err != nil || session == nil || session.dockerClient == nil || session.endpoints == nil {
		if session != nil {
			_ = session.close()
		}
		return nil, RecoveryOutcomeUnknown
	}
	keepSession := false
	var client *agentctl.Client
	defer func() {
		if keepSession {
			return
		}
		if client != nil {
			client.Close()
		}
		_ = session.close()
	}()

	instance, client, outcome := r.attachRemoteDockerRecord(ctx, req, record, containerID, session)
	if outcome != "" {
		return nil, outcome
	}
	instance.recoveredDockerVersion, instance.recoveredDockerRowID = record.UpdatedAt, record.ID
	if instance.recoveredContainerAbsent || instance.recoveredControlOffline {
		keepSession = r.retainRemoteDockerAbsenceCleanup(record, instance, session)
		return instance, ""
	}
	keepSession = r.retainRemoteDockerRecovery(req, instance, session, client, track)
	if !keepSession {
		return nil, RecoveryOutcomeUnknown
	}
	return instance, ""
}

func (r *RemoteDockerExecutor) retainRemoteDockerAbsenceCleanup(record *models.ExecutorRunning, instance *ExecutorInstance, session *remoteDockerSession) bool {
	if !instance.recoveredContainerAbsent || session.sshClient == nil {
		return false
	}
	attempt, err := loadExecutionTeardown(record)
	if err != nil || attempt == nil || !shouldRunExecutorCleanup(attempt.Reason) {
		return false
	}
	instance.StopReason = attempt.Reason
	instance.cleanupRecoveredDockerAbsence = func(ctx context.Context, validate func(context.Context) error) error {
		exact := *instance
		exact.validateTeardownTarget = validate
		return r.removeLegacySessionDir(ctx, &exact, session, nil, true)
	}
	instance.DiscardRecovery = func() { _ = session.close() }
	return true
}

func (r *RemoteDockerExecutor) retainRemoteDockerRecovery(req *ExecutorCreateRequest, instance *ExecutorInstance, session *remoteDockerSession, client *agentctl.Client, track bool) bool {
	session.setAgentctlClient(client)
	if !track {
		instance.DiscardRecovery = func() { _ = session.close() }
		return true
	}
	if !r.trackRecoveredRemoteDocker(req, session, instance) {
		return false
	}
	instance.DiscardRecovery = discardRecoveredRemoteDocker(r, instance.InstanceID, session, client)
	if r.watchTransport != nil {
		r.watchTransport(instance.InstanceID, session)
	}
	return true
}

func (r *RemoteDockerExecutor) attachRemoteDockerRecord(
	ctx context.Context,
	req *ExecutorCreateRequest,
	record *models.ExecutorRunning,
	containerID string,
	session *remoteDockerSession,
) (*ExecutorInstance, *agentctl.Client, RecoveryCandidateOutcome) {
	attempt, err := loadExecutionTeardown(record)
	if err != nil || (attempt != nil && attempt.Disposed) {
		return nil, nil, RecoveryOutcomeUnknown
	}
	if attempt != nil && (!pendingDockerTeardownMatchesRow(attempt, record) ||
		(attempt.Request.Intent == types.TeardownDrainOnly && !qualifiedDockerDrainOnly(record, attempt))) {
		return nil, nil, RecoveryOutcomeUnknown
	}
	if outcome := verifyLiveRemoteDockerContainer(ctx, session.dockerClient, containerID); outcome != "" {
		instance, outcome := classifyRemoteDockerEngineRecovery(record, containerID, attempt, outcome)
		return instance, nil, outcome
	}
	control, err := r.remoteDockerControl(ctx, req, record.SessionID, containerID, session.endpoints)
	if err != nil {
		if isRemoteDockerRetain(record, attempt) {
			return recoverRemoteDockerRetainWithoutForward(record, containerID, attempt, nil, err)
		}
		if ctx.Err() == nil && attempt != nil && dockerTeardownClaimMatchesRow(record, attempt) {
			return qualifyDockerControlRecovery(record, containerID, nil, err), nil, ""
		}
		if offline := dockerTeardownControlOffline(record, containerID, attempt, err); offline != nil {
			return offline, nil, ""
		}
		return nil, nil, RecoveryOutcomeUnknown
	}
	defer control.Close()
	return r.attachRemoteDockerControl(ctx, req, record, session, control, attempt)
}

func (r *RemoteDockerExecutor) attachRemoteDockerControl(ctx context.Context, req *ExecutorCreateRequest, record *models.ExecutorRunning,
	session *remoteDockerSession, control *agentctl.ControlClient, attempt *executionTeardownAttempt,
) (*ExecutorInstance, *agentctl.Client, RecoveryCandidateOutcome) {
	containerID := getMetadataString(req.Metadata, MetadataKeyContainerID)
	info, token, err := recoverRemoteDockerControlInstance(ctx, control, req, record)
	if err != nil {
		instance, outcome := classifyRemoteDockerControlRecovery(ctx, control, req, record, containerID, attempt, err)
		return instance, nil, outcome
	}
	if isRemoteDockerRetain(record, attempt) {
		return r.attachRemoteDockerRetain(ctx, req, record, session, control, info, token, attempt)
	}
	if attempt != nil {
		return r.attachRemoteDockerTeardown(ctx, req, record, session, control, info, token, attempt)
	}
	if !validRemoteDockerInstance(info, req, record) {
		return nil, nil, RecoveryOutcomeUnknown
	}
	if info.GuardedDispose != (info.ProducerID != "") {
		return nil, nil, RecoveryOutcomeUnknown
	}
	if hasRetainedRestart(record) {
		if !matchesRestartRecoveryInventory(record, info) {
			return nil, nil, RecoveryOutcomeUnknown
		}
		host, port, err := session.endpoints.Resolve(ctx, containerID, info.Port, "")
		if err != nil {
			return nil, nil, RecoveryOutcomeUnknown
		}
		peer := newRemoteDockerRecoveryClient(r, req, host, port, token, info.ScopedMCPRoutes)
		return buildRemoteDockerRecoveredInstance(r, req, containerID, info, token, peer), peer, ""
	}
	client, info, token, outcome := r.authenticateRemoteDockerInstance(ctx, session.endpoints, control, req, record, info, token)
	if outcome != "" {
		return nil, nil, outcome
	}
	if err := ctx.Err(); err != nil {
		client.Close()
		return nil, nil, RecoveryOutcomeUnknown
	}
	return buildRemoteDockerRecoveredInstance(r, req, containerID, info, token, client), client, ""
}

func classifyRemoteDockerControlRecovery(ctx context.Context, control *agentctl.ControlClient, req *ExecutorCreateRequest,
	record *models.ExecutorRunning, containerID string, attempt *executionTeardownAttempt, err error,
) (*ExecutorInstance, RecoveryCandidateOutcome) {
	retained := isRemoteDockerRetain(record, attempt)
	exact := attempt != nil && dockerTeardownClaimMatchesRow(record, attempt)
	switch {
	case retained && remoteDockerRetainRefused(err):
		return rejectedRemoteDockerRetain(record, containerID), ""
	case errors.Is(err, agentctl.ErrInstanceNotFound) && attempt != nil:
		if instance := recoverMissingRemoteDockerTeardown(ctx, control, req, record, containerID, attempt); instance != nil {
			return instance, ""
		}
	case errors.Is(err, agentctl.ErrInstanceNotFound):
		if getMetadataString(record.Metadata, metadataAgentctlProducerID) == "" {
			return nil, RecoveryOutcomeNoMatchingInstance
		}
	case retained:
		instance, _, outcome := recoverRemoteDockerRetainWithoutForward(record, containerID, attempt, nil, err)
		return instance, outcome
	case exact:
		return qualifyDockerControlRecovery(record, containerID, nil, err), ""
	}
	return nil, RecoveryOutcomeUnknown
}

func recoverMissingRemoteDockerTeardown(ctx context.Context, control *agentctl.ControlClient, req *ExecutorCreateRequest,
	record *models.ExecutorRunning, containerID string, attempt *executionTeardownAttempt,
) *ExecutorInstance {
	retained := isRemoteDockerRetain(record, attempt)
	if !retained && attempt.Request.Intent != types.TeardownTerminal {
		return nil
	}
	inventory, err := control.ListTeardownInventory(ctx)
	if err != nil {
		if retained {
			instance, _, _ := recoverRemoteDockerRetainWithoutForward(record, containerID, attempt, nil, err)
			return instance
		}
		if dockerTeardownClaimMatchesRow(record, attempt) {
			return qualifyDockerControlRecovery(record, containerID, nil, err)
		}
		return dockerTeardownControlOffline(record, containerID, attempt, err)
	}
	if retained {
		return recoverMissingRemoteDockerRetain(inventory, req, record, containerID, attempt)
	}
	if dockerTeardownClaimMatchesRow(record, attempt) {
		if len(inventory.Instances) == 0 {
			if receipt := remoteDockerDetachedDisposal(inventory, remoteDockerAgentctlInstanceID(req), attempt); receipt != nil {
				instance := dockerTeardownOfflineCandidate(record, containerID)
				instance.recoveredDisposal = receipt
				return instance
			}
		}
		return recoverMissingRemoteDockerRetain(inventory, req, record, containerID, attempt)
	}
	if len(inventory.Instances) != 0 {
		return nil
	}
	instance := dockerTeardownOfflineCandidate(record, containerID)
	instance.recoveredDisposal = remoteDockerDetachedDisposal(inventory, remoteDockerAgentctlInstanceID(req), attempt)
	return instance
}

func remoteDockerDetachedDisposal(inventory *agentctl.ControlInventory, instanceID string, attempt *executionTeardownAttempt) *types.TeardownResult {
	if !inventory.GuardedDispose {
		return nil
	}
	for _, receipt := range inventory.TeardownReceipts {
		if receipt.InstanceID == instanceID &&
			((receipt.TeardownRequest == attempt.Request && receipt.State == types.TeardownRetainedState && receipt.Reaped) ||
				(receipt.TeardownRequest == attempt.disposalRequest() && receipt.State == types.TeardownDisposed)) {
			return &receipt
		}
	}
	return nil
}

func classifyRemoteDockerEngineRecovery(record *models.ExecutorRunning, containerID string, attempt *executionTeardownAttempt,
	outcome RecoveryCandidateOutcome,
) (*ExecutorInstance, RecoveryCandidateOutcome) {
	if attempt == nil {
		return nil, outcome
	}
	if outcome == RecoveryOutcomeRecordedResourceAbsent {
		return dockerTeardownAbsence(record, containerID), ""
	}
	if outcome == RecoveryOutcomeRecordedResourceStopped && isRemoteDockerRetain(record, attempt) {
		if !qualifiedRemoteDockerRetain(record, attempt) ||
			(attempt.Request.Intent == types.TeardownDrainOnly && (!attempt.Confirmed || !attempt.AgentStopFailed)) {
			return nil, RecoveryOutcomeUnknown
		}
		instance := dockerTeardownOfflineCandidate(record, containerID)
		instance.recoveredDockerExited = true
		return instance, ""
	}
	if outcome == RecoveryOutcomeRecordedResourceStopped && (attempt.PendingDockerOwner != nil ||
		(attempt.Confirmed && unreportedDockerFallback(attempt) && dockerTeardownClaimMatchesRow(record, attempt))) {
		if offline := dockerTeardownControlOffline(record, containerID, attempt, errDockerTeardownControlOffline); offline != nil {
			offline.recoveredDockerUnavailable = true
			return offline, ""
		}
	}
	return nil, RecoveryOutcomeUnknown
}

func recoverDockerTeardownClient(
	ctx context.Context, log *logger.Logger, host string, port int, control *agentctl.ControlClient,
	req *ExecutorCreateRequest, record *models.ExecutorRunning, info *agentctl.InstanceInfo,
	token string, attempt *executionTeardownAttempt,
) (*agentctl.Client, *agentctl.InstanceInfo, string, types.TeardownInventory, error) {
	exact := requiresQualifiedDockerForward(record, attempt)
	forwardedPort := info.Port
	for pass := range 2 {
		if !matchesDockerTeardownControlOwner(info, attempt, exact) {
			return nil, nil, "", types.TeardownInventory{}, errTeardownPeerChanged
		}
		if info.Port != forwardedPort {
			return nil, info, token, types.TeardownInventory{}, nil
		}
		client := agentctl.NewClient(host, port, log,
			agentctl.WithExecutionID(info.ID), agentctl.WithSessionID(record.SessionID), agentctl.WithAuthToken(token),
			agentctl.WithBuiltinMCPScopedRoutes(info.ScopedMCPRoutes))
		inventory, err := readDockerTeardownForward(ctx, client, attempt, exact)
		if err == nil {
			return client, info, token, inventory, nil
		}
		// The authenticated control inventory already pins the producer.
		// With no completed stop to reuse, let its waiter retry the
		// producer-qualified route instead of abandoning the attempt.
		if !exact && ctx.Err() == nil && !attempt.Confirmed && teardownAttemptUnreported(err) {
			return client, info, token, types.TeardownInventory{}, nil
		}
		client.Close()
		if pass != 0 || req.BootstrapNonce == "" || !isAgentctlAuthError(err) {
			return nil, info, token, types.TeardownInventory{}, err
		}
		newToken, refreshed, refreshErr := refreshRemoteDockerRecoveryToken(ctx, control, req, record)
		if refreshErr != nil {
			return nil, info, token, types.TeardownInventory{}, errors.Join(err, refreshErr)
		}
		info, token = refreshed, newToken
	}
	return nil, nil, "", types.TeardownInventory{}, nil
}

func requiresQualifiedDockerForward(row *models.ExecutorRunning, attempt *executionTeardownAttempt) bool {
	if row.Runtime == agentruntime.RuntimeRemoteDocker && attempt.dockerRetainPhase() {
		return true
	}
	return dockerTeardownClaimMatchesRow(row, attempt)
}

func readDockerTeardownForward(ctx context.Context, client *agentctl.Client, attempt *executionTeardownAttempt,
	exact bool,
) (types.TeardownInventory, error) {
	inventory, err := client.GetTeardownInventory(ctx)
	if err != nil {
		return inventory, err
	}
	if !inventory.GuardedDispose || inventory.ProducerID != attempt.Request.ProducerID ||
		(exact && !matchesDockerTeardownChild(inventory.ChildGeneration, attempt)) {
		return types.TeardownInventory{}, errTeardownPeerChanged
	}
	return inventory, nil
}

func matchesDockerTeardownControlOwner(info *agentctl.InstanceInfo, attempt *executionTeardownAttempt, qualified bool) bool {
	if qualified && attempt.dockerRetainPhase() {
		return matchesRemoteDockerRetainInventory(info, attempt)
	}
	return matchesDockerTeardownInventory(info, attempt)
}

func matchesDockerTeardownInventory(info *agentctl.InstanceInfo, attempt *executionTeardownAttempt) bool {
	incarnation := dockerTeardownIncarnation(attempt)
	return info.GuardedDispose && info.ProducerID == attempt.Request.ProducerID &&
		(incarnation == "" || info.QueueIncarnationID == incarnation ||
			(attempt.PendingDockerOwner == nil && info.QueueIncarnationID == "")) &&
		(attempt.Request.ChildGeneration == 0 || info.ChildGeneration == 0 || info.ChildGeneration == attempt.Request.ChildGeneration)
}

func completedDockerStopFromControl(info *agentctl.InstanceInfo, attempt *executionTeardownAttempt) *types.TeardownResult {
	if info.QueueIncarnationID == "" || attempt.CaptureChild ||
		(attempt.Request.ChildGeneration != 0 && info.ChildGeneration != attempt.Request.ChildGeneration) {
		return nil
	}
	for i := range info.TeardownAttempts {
		result := &info.TeardownAttempts[i]
		if result.TeardownRequest == attempt.Request && (result.InstanceID == "" || result.InstanceID == info.ID) &&
			retainedDockerReap(result) {
			return result
		}
	}
	return nil
}

func (r *RemoteDockerExecutor) attachRemoteDockerTeardown(
	ctx context.Context, req *ExecutorCreateRequest, record *models.ExecutorRunning, session *remoteDockerSession,
	control *agentctl.ControlClient, info *agentctl.InstanceInfo, token string, attempt *executionTeardownAttempt,
) (*ExecutorInstance, *agentctl.Client, RecoveryCandidateOutcome) {
	containerID := getMetadataString(req.Metadata, MetadataKeyContainerID)
	if dockerTeardownClaimMatchesRow(record, attempt) {
		return r.attachQualifiedRemoteDockerTerminal(ctx, req, record, session, control, info, token, attempt)
	}
	if !validRemoteDockerInstance(info, req, record) || !matchesDockerTeardownInventory(info, attempt) {
		return nil, nil, RecoveryOutcomeUnknown
	}
	if result := completedDockerStopFromControl(info, attempt); result != nil {
		instance := dockerTeardownOfflineCandidate(record, containerID)
		instance.recoveredDockerStop = result
		instance.recoveredDockerIncarnation = info.QueueIncarnationID
		return instance, nil, ""
	}
	host, port, err := session.endpoints.Resolve(ctx, containerID, info.Port, "")
	if err != nil {
		return nil, nil, RecoveryOutcomeUnknown
	}
	client, info, token, _, _ := recoverDockerTeardownClient(ctx, r.logger, host, port, control, req, record, info, token, attempt)
	if client == nil {
		return nil, nil, RecoveryOutcomeUnknown
	}
	return buildRemoteDockerRecoveredInstance(r, req, containerID, info, token, client), client, ""
}

func (r *RemoteDockerExecutor) attachQualifiedRemoteDockerTerminal(
	ctx context.Context, req *ExecutorCreateRequest, row *models.ExecutorRunning, session *remoteDockerSession,
	control *agentctl.ControlClient, info *agentctl.InstanceInfo, token string, attempt *executionTeardownAttempt,
) (*ExecutorInstance, *agentctl.Client, RecoveryCandidateOutcome) {
	containerID := getMetadataString(req.Metadata, MetadataKeyContainerID)
	result, err := dockerControlObservation(info, attempt, true)
	if err != nil || (result != nil && info.QueueIncarnationID != dockerTeardownIncarnation(attempt)) {
		return rejectedRemoteDockerRetain(row, containerID), nil, ""
	}
	if retainedDockerReap(result) {
		return recoveredDockerReap(row, containerID, result, info.QueueIncarnationID), nil, ""
	}
	if advancesDockerActiveEvidence(attempt.RetainedState, result) || !validRemoteDockerInstance(info, req, row) {
		return recoveredRemoteDockerRetain(row, containerID, result, nil), nil, ""
	}
	host, port, err := session.endpoints.Resolve(ctx, containerID, info.Port, "")
	if err != nil {
		err = fmt.Errorf("%w: %w", errContainerEndpointResolution, err)
		return qualifyDockerControlRecovery(row, containerID, recoveredRemoteDockerRetain(row, containerID, result, err), err), nil, ""
	}
	client, observed, token, inventory, err := recoverDockerTeardownClient(ctx, r.logger, host, port, control, req, row, info, token, attempt)
	result, err = mergeDockerTeardownEvidence(info, observed, inventory, attempt, result, err)
	if retainedDockerReap(result) && err == nil {
		if client != nil {
			client.Close()
		}
		return recoveredDockerReap(row, containerID, result, dockerTeardownIncarnation(attempt)), nil, ""
	}
	if client == nil || err != nil {
		if client != nil {
			client.Close()
		}
		return qualifyDockerControlRecovery(row, containerID, recoveredRemoteDockerRetain(row, containerID, result, err), err), nil, ""
	}
	instance := buildRemoteDockerRecoveredInstance(r, req, containerID, observed, token, client)
	instance.recoveredDockerStop = result
	return instance, client, ""
}

func verifyLiveRemoteDockerContainer(
	ctx context.Context,
	client *docker.Client,
	containerID string,
) RecoveryCandidateOutcome {
	containerInfo, err := client.GetContainerInfo(ctx, containerID)
	if err != nil {
		if ctx.Err() != nil {
			return RecoveryOutcomeUnknown
		}
		if errdefs.IsNotFound(err) {
			return RecoveryOutcomeRecordedResourceAbsent
		}
		return RecoveryOutcomeUnknown
	}
	if containerInfo == nil || containerInfo.ID != containerID {
		return RecoveryOutcomeUnknown
	}
	if ctx.Err() != nil {
		return RecoveryOutcomeUnknown
	}
	switch containerInfo.State {
	case containerStateRunning:
		return ""
	case containerStateExited:
		return RecoveryOutcomeRecordedResourceStopped
	default:
		return RecoveryOutcomeUnknown
	}
}

func (r *RemoteDockerExecutor) remoteDockerControl(
	ctx context.Context,
	req *ExecutorCreateRequest,
	sessionID string,
	containerID string,
	endpoints containerEndpointResolver,
) (*agentctl.ControlClient, error) {
	controlHost, controlPort, err := endpoints.Resolve(ctx, containerID, AgentCtlPort, "")
	if err != nil {
		r.logger.Debug("remote Docker recovery cannot reach saved agentctl control endpoint",
			zap.String("session_id", sessionID), zap.Error(err))
		return nil, fmt.Errorf("%w: %w", errContainerEndpointResolution, err)
	}
	control := agentctl.NewControlClient(controlHost, controlPort, r.logger,
		agentctl.WithControlAuthToken(req.AuthToken))
	if err := control.Health(ctx); err != nil {
		control.Close()
		r.logger.Debug("remote Docker recovery control server is unavailable",
			zap.String("session_id", sessionID), zap.Error(err))
		return nil, err
	}
	return control, nil
}

func (r *RemoteDockerExecutor) authenticateRemoteDockerInstance(
	ctx context.Context,
	endpoints containerEndpointResolver,
	control *agentctl.ControlClient,
	req *ExecutorCreateRequest,
	record *models.ExecutorRunning,
	info *agentctl.InstanceInfo,
	token string,
) (*agentctl.Client, *agentctl.InstanceInfo, string, RecoveryCandidateOutcome) {
	if err := checkRetainedTeardownCandidate(info); err != nil {
		r.logger.Debug("remote Docker agentctl retained candidate cannot resume", zap.Error(err))
		return nil, nil, "", RecoveryOutcomeUnknown
	}
	host, port, err := endpoints.Resolve(ctx, getMetadataString(req.Metadata, MetadataKeyContainerID), info.Port, "")
	if err != nil {
		return nil, nil, "", RecoveryOutcomeUnknown
	}
	client := newRemoteDockerRecoveryClient(r, req, host, port, token, info.ScopedMCPRoutes)
	if err := client.Health(ctx); err != nil {
		if !isAgentctlAuthError(err) || req.BootstrapNonce == "" {
			client.Close()
			return nil, nil, "", RecoveryOutcomeUnknown
		}
		newToken, newInfo, outcome := refreshRemoteDockerRecoveryIdentity(ctx, control, req, record, info)
		if outcome != "" {
			client.Close()
			return nil, nil, "", outcome
		}
		client.Close()
		info, token = newInfo, newToken
		client = newRemoteDockerRecoveryClient(r, req, host, port, token, info.ScopedMCPRoutes)
	}
	status, err := client.GetStatus(ctx)
	if err != nil && isAgentctlAuthError(err) && req.BootstrapNonce != "" && token == req.AuthToken {
		newToken, newInfo, outcome := refreshRemoteDockerRecoveryIdentity(ctx, control, req, record, info)
		if outcome != "" {
			client.Close()
			return nil, nil, "", outcome
		}
		client.Close()
		info, token = newInfo, newToken
		client = newRemoteDockerRecoveryClient(r, req, host, port, token, info.ScopedMCPRoutes)
		status, err = client.GetStatus(ctx)
	}
	if err != nil || status == nil {
		client.Close()
		return nil, nil, "", RecoveryOutcomeUnknown
	}
	if !status.IsAgentRunning() && status.AgentStatus != agentProcessStatusStopped {
		client.Close()
		return nil, nil, "", RecoveryOutcomeInstanceUnsettled
	}
	return client, info, token, ""
}

func refreshRemoteDockerRecoveryIdentity(
	ctx context.Context,
	control *agentctl.ControlClient,
	req *ExecutorCreateRequest,
	record *models.ExecutorRunning,
	current *agentctl.InstanceInfo,
) (string, *agentctl.InstanceInfo, RecoveryCandidateOutcome) {
	token, refreshed, err := refreshRemoteDockerRecoveryToken(ctx, control, req, record)
	if err != nil || !validRemoteDockerInstance(refreshed, req, record) || refreshed.Port != current.Port {
		return "", nil, RecoveryOutcomeUnknown
	}
	if checkRetainedTeardownCandidate(refreshed) != nil || (current.ProducerID != "" && current.ProducerID != refreshed.ProducerID) {
		return "", nil, RecoveryOutcomeUnknown
	}
	if current.QueueIncarnationID != refreshed.QueueIncarnationID || current.GuardedDispose != refreshed.GuardedDispose {
		return "", nil, RecoveryOutcomeUnknown
	}
	return token, refreshed, ""
}

func validRemoteDockerInstance(
	info *agentctl.InstanceInfo,
	req *ExecutorCreateRequest,
	record *models.ExecutorRunning,
) bool {
	return info != nil && info.Port > 0 && info.Port <= 65535 && sameRemoteDockerInstance(info, record, req)
}

func newRemoteDockerRecoveryClient(
	r *RemoteDockerExecutor,
	req *ExecutorCreateRequest,
	host string,
	port int,
	token string,
	scopedMCPRoutes bool,
) *agentctl.Client {
	return agentctl.NewClient(host, port, r.logger,
		agentctl.WithExecutionID(remoteDockerAgentctlInstanceID(req)),
		agentctl.WithSessionID(req.SessionID), agentctl.WithAuthToken(token),
		agentctl.WithBuiltinMCPScopedRoutes(scopedMCPRoutes))
}

// remoteDockerAgentctlInstanceID is the actual agentctl instance inside the
// retained container. It is persisted separately from the backend execution
// ID because live adoption can retain an older remote identity.
func remoteDockerAgentctlInstanceID(req *ExecutorCreateRequest) string {
	if req == nil {
		return ""
	}
	if id := strings.TrimSpace(getMetadataString(req.Metadata, MetadataKeyRemoteDockerAgentctlInstanceID)); id != "" {
		return id
	}
	return req.InstanceID
}

func buildRemoteDockerRecoveredInstance(
	r *RemoteDockerExecutor,
	req *ExecutorCreateRequest,
	containerID string,
	info *agentctl.InstanceInfo,
	token string,
	client *agentctl.Client,
) *ExecutorInstance {
	workspacePath := info.WorkspacePath
	if workspacePath == "" {
		workspacePath = getMetadataString(req.Metadata, MetadataKeyOriginalWorkspacePath)
	}
	metadata := cloneKubernetesMetadata(req.Metadata)
	metadata[MetadataKeyRemoteDockerAgentctlInstanceID] = info.ID
	metadata = capturedAgentctlProducer(metadata, info.GuardedDispose, info.ProducerID)
	return &ExecutorInstance{
		InstanceID: req.InstanceID, TaskID: req.TaskID, SessionID: req.SessionID,
		RuntimeName: r.Name(), Client: client, ContainerID: containerID, WorkspacePath: workspacePath,
		ReusedWorkspace: true,
		Metadata:        metadata, Env: cloneStringMap(info.Env),
		WorkspaceSourceRoots: append([]string(nil), info.WorkspaceSourceRoots...),
		ProviderSessionID:    info.ProviderSessionID, AuthToken: token, BootstrapNonce: req.BootstrapNonce,
		CopilotNativeSessionEvents: info.CopilotNativeSessionEvents,
		recoveredDockerIncarnation: info.QueueIncarnationID,
	}
}

func remoteDockerRecoveryRequest(record *models.ExecutorRunning) (*ExecutorCreateRequest, string, bool) {
	if record == nil || strings.TrimSpace(record.AgentExecutionID) == "" ||
		strings.TrimSpace(record.SessionID) == "" || strings.TrimSpace(record.TaskID) == "" {
		return nil, "", false
	}
	containerID, ok := dockerRecoveryContainerRef(record)
	if !ok || containerID == "" {
		return nil, "", false
	}
	metadata := cloneKubernetesMetadata(record.Metadata)
	metadata[MetadataKeyContainerID] = containerID
	return &ExecutorCreateRequest{
		InstanceID: record.AgentExecutionID, TaskID: record.TaskID, SessionID: record.SessionID,
		AuthToken: record.TransientAuthToken, BootstrapNonce: record.TransientBootstrapNonce,
		Metadata: metadata, Env: make(map[string]string),
	}, containerID, true
}

func dockerRecoveryContainerRef(record *models.ExecutorRunning) (string, bool) {
	containerID := strings.TrimSpace(record.ContainerID)
	savedID := strings.TrimSpace(getMetadataString(record.Metadata, MetadataKeyContainerID))
	if containerID == "" {
		return savedID, true
	}
	return containerID, savedID == "" || savedID == containerID
}

func sameDockerRecoveryTarget(expected, current *models.ExecutorRunning) bool {
	expectedContainer, expectedOK := dockerRecoveryContainerRef(expected)
	currentContainer, currentOK := dockerRecoveryContainerRef(current)
	expectedInstance, expectedErr := recordedAgentctlInstanceID(expected.Runtime, expected.AgentExecutionID, expected.Metadata)
	currentInstance, currentErr := recordedAgentctlInstanceID(current.Runtime, current.AgentExecutionID, current.Metadata)
	if !expectedOK || !currentOK || expectedContainer != currentContainer ||
		expectedErr != nil || currentErr != nil || expectedInstance != currentInstance {
		return false
	}
	if expected.Runtime == agentruntime.RuntimeRemoteDocker {
		for _, key := range remoteDockerTargetKeys {
			if getMetadataString(expected.Metadata, key) != getMetadataString(current.Metadata, key) {
				return false
			}
		}
	}
	return true
}

func recoverRemoteDockerControlInstance(
	ctx context.Context,
	control *agentctl.ControlClient,
	req *ExecutorCreateRequest,
	record *models.ExecutorRunning,
) (*agentctl.InstanceInfo, string, error) {
	token := req.AuthToken
	if token == "" {
		if req.BootstrapNonce == "" {
			return nil, "", errors.New("saved Docker control credentials are unavailable")
		}
		var err error
		token, err = control.Handshake(ctx, req.BootstrapNonce)
		if err != nil {
			return nil, "", err
		}
	}
	control.SetAuthToken(token)
	agentctlID := remoteDockerAgentctlInstanceID(req)
	info, err := control.GetInstance(ctx, agentctlID)
	if err != nil && isAgentctlAuthError(err) && req.BootstrapNonce != "" && token == req.AuthToken {
		refreshed, refreshErr := control.Handshake(ctx, req.BootstrapNonce)
		if refreshErr != nil {
			return nil, "", errors.Join(err, refreshErr)
		}
		control.SetAuthToken(refreshed)
		if info, refreshErr = control.GetInstance(ctx, agentctlID); refreshErr != nil {
			return nil, "", err
		}
		token, err = refreshed, nil
	}
	if err != nil {
		return nil, "", err
	}
	if !sameRemoteDockerInstance(info, record, req) {
		return nil, "", errTeardownPeerChanged
	}
	return info, token, nil
}

func refreshRemoteDockerRecoveryToken(
	ctx context.Context,
	control *agentctl.ControlClient,
	req *ExecutorCreateRequest,
	record *models.ExecutorRunning,
) (string, *agentctl.InstanceInfo, error) {
	token, err := control.Handshake(ctx, req.BootstrapNonce)
	if err != nil {
		return "", nil, err
	}
	control.SetAuthToken(token)
	info, err := control.GetInstance(ctx, remoteDockerAgentctlInstanceID(req))
	if err != nil {
		return "", nil, err
	}
	if !sameRemoteDockerInstance(info, record, req) {
		return "", nil, errTeardownPeerChanged
	}
	return token, info, nil
}

func sameRemoteDockerInstance(
	info *agentctl.InstanceInfo,
	record *models.ExecutorRunning,
	req *ExecutorCreateRequest,
) bool {
	return info != nil && info.ID == remoteDockerAgentctlInstanceID(req) &&
		info.SessionID == record.SessionID && info.TaskID == record.TaskID
}

func (r *RemoteDockerExecutor) trackRecoveredRemoteDocker(
	req *ExecutorCreateRequest,
	session *remoteDockerSession,
	instance *ExecutorInstance,
) bool {
	target := make(map[string]interface{}, len(remoteDockerTargetKeys))
	for _, key := range remoteDockerTargetKeys {
		if value, ok := req.Metadata[key]; ok {
			target[key] = value
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions[instance.InstanceID] != nil {
		return false
	}
	r.sessions[instance.InstanceID] = session
	r.targets[instance.InstanceID] = target
	return true
}

func discardRecoveredRemoteDocker(
	r *RemoteDockerExecutor,
	instanceID string,
	session *remoteDockerSession,
	client *agentctl.Client,
) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			if r.sessions[instanceID] == session {
				delete(r.sessions, instanceID)
				delete(r.targets, instanceID)
			}
			r.mu.Unlock()
			if trackedClient := session.takeAgentctlClient(); trackedClient != nil {
				trackedClient.Close()
			} else if client != nil {
				client.Close()
			}
			_ = session.close()
		})
	}
}

var _ DetailedRecoveryBackend = (*RemoteDockerExecutor)(nil)
