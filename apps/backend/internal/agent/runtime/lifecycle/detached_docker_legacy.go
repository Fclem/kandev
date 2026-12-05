package lifecycle

import (
	"context"
	"errors"
	"maps"

	"github.com/kandev/kandev/internal/agent/docker"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/common/logger"
	"github.com/kandev/kandev/internal/task/models"
	"github.com/kandev/kandev/internal/task/retention"
)

const (
	legacyDockerDisposedInstanceKey = "legacy_docker_control_disposed_instance"
	legacyDockerDisposedTargetKey   = "legacy_docker_control_disposed_container"
	legacyDockerDisposedOwnerKey    = "legacy_docker_control_disposed_incarnation"
)

func legacyDockerCleanupClaimed(row *models.ExecutorRunning) bool {
	return row != nil && row.Metadata[legacyDockerDisposedInstanceKey] != nil
}

// upgradedDockerPeerKind classifies the exact peer behind a retained Docker
// row stopped before guarded disposal existed.
type upgradedDockerPeerKind int

const (
	upgradedDockerGuarded upgradedDockerPeerKind = iota + 1
	upgradedDockerLegacy
	upgradedDockerExited
	upgradedDockerAbsent
)

type upgradedDockerPeer struct {
	kind       upgradedDockerPeerKind
	producerID string
	instanceID string
}

// upgradedDockerPeerAccess is an authenticated route to one saved container
// and its agentctl control endpoint.
type upgradedDockerPeerAccess struct {
	client      *docker.Client
	req         *ExecutorCreateRequest
	containerID string
	control     func() (*agentctl.ControlClient, error)
	// sessionRoot is the local per-instance session dir, empty for remote hosts.
	sessionRoot      string
	cleanupRemoteDir func(context.Context, func(context.Context) error) error
	logger           *logger.Logger
}

// upgradedDockerPeerOpener opens access to the exact saved container of a
// retained Docker row. The returned close releases the access.
type upgradedDockerPeerOpener interface {
	openUpgradedDockerPeer(ctx context.Context, req *ExecutorCreateRequest, containerID string) (*upgradedDockerPeerAccess, func(), error)
}

// resolveUpgradedDockerOwner resolves the owner of a detached Docker row stopped
// before guarded disposal existed. The probe is read-only. A guarded peer
// returns its authenticated producer. An old peer, an exited container, or a
// container already gone is cleaned up under the workspace retention fence,
// after the deletion target is revalidated, and returns no producer.
func (m *Manager) resolveUpgradedDockerOwner(
	ctx context.Context, identity sessionDeletionIdentity, backend ExecutorBackend, row, record *models.ExecutorRunning,
) (string, error) {
	opener, ok := backend.(upgradedDockerPeerOpener)
	if !ok {
		return "", ErrExecutionTeardownClosing
	}
	req, containerID, ok := remoteDockerRecoveryRequest(record)
	if !ok {
		return "", errors.Join(ErrExecutionTeardownClosing, errors.New("detached Docker row has no recovery identity"))
	}
	if legacyDockerCleanupClaimed(row) {
		instanceID := getMetadataString(row.Metadata, legacyDockerDisposedInstanceKey)
		if instanceID == "" || instanceID != remoteDockerAgentctlInstanceID(req) ||
			getMetadataString(row.Metadata, legacyDockerDisposedTargetKey) != containerID ||
			getMetadataString(row.Metadata, legacyDockerDisposedOwnerKey) != identity.incarnationID {
			return "", models.ErrExecutionRotated
		}
		return "", m.disposeUpgradedDockerPeer(ctx, identity, opener, row, record, req, containerID,
			upgradedDockerPeer{kind: upgradedDockerLegacy, instanceID: instanceID})
	}
	access, closeAccess, err := opener.openUpgradedDockerPeer(ctx, req, containerID)
	if err != nil {
		return "", errors.Join(ErrExecutionTeardownClosing, err)
	}
	peer, control, err := classifyUpgradedDockerPeer(ctx, access, record)
	if control != nil {
		control.Close()
	}
	closeAccess()
	if err != nil {
		return "", err
	}
	if peer.kind == upgradedDockerGuarded {
		return peer.producerID, nil
	}
	return "", m.disposeUpgradedDockerPeer(ctx, identity, opener, row, record, req, containerID, peer)
}

// disposeUpgradedDockerPeer runs the destructive cleanup of an old peer under
// the same retention fence and resource check as every provider stop, after
// confirming the deletion target and the authenticated peer are unchanged.
func (m *Manager) disposeUpgradedDockerPeer(
	ctx context.Context, identity sessionDeletionIdentity, opener upgradedDockerPeerOpener,
	row, record *models.ExecutorRunning, req *ExecutorCreateRequest, containerID string, expected upgradedDockerPeer,
) error {
	ctx, releaseRetention, err := retention.AcquireMutation(ctx)
	if err != nil {
		return err
	}
	defer releaseRetention()
	current, err := m.admitUpgradedDockerRemoval(ctx, identity, row, req, containerID)
	if err != nil {
		return err
	}
	access, closeAccess, err := opener.openUpgradedDockerPeer(ctx, req, containerID)
	if err != nil {
		return errors.Join(ErrExecutionTeardownClosing, err)
	}
	defer closeAccess()
	if legacyDockerCleanupClaimed(current) {
		return m.resumeUpgradedDockerRemoval(ctx, identity, access, current, expected.instanceID)
	}
	peer, control, err := classifyUpgradedDockerPeer(ctx, access, record)
	if control != nil {
		defer control.Close()
	}
	if err != nil {
		return err
	}
	if peer.kind != upgradedDockerAbsent && peer != expected {
		return ErrExecutionTeardownClosing
	}
	if peer.kind == upgradedDockerLegacy {
		if err := claimLegacyDockerCleanup(ctx, m.runningWriter, identity, current, containerID, peer.instanceID, control); err != nil {
			return err
		}
		if err := control.DeleteLegacyInstanceWithConfirmation(ctx, peer.instanceID); err != nil {
			return errors.Join(ErrExecutionTeardownClosing, err)
		}
		return m.resumeUpgradedDockerRemoval(ctx, identity, access, current, peer.instanceID)
	}
	return m.finishUpgradedDockerRemoval(ctx, identity, access, current, peer.kind == upgradedDockerAbsent)
}

func (m *Manager) admitUpgradedDockerRemoval(
	ctx context.Context, identity sessionDeletionIdentity, row *models.ExecutorRunning, req *ExecutorCreateRequest, containerID string,
) (*models.ExecutorRunning, error) {
	resources := []string{row.AgentExecutionID, containerID}
	if id := remoteDockerAgentctlInstanceID(req); id != "" && id != row.AgentExecutionID {
		resources = append(resources, id)
	}
	if err := m.checkRetainedWorkspaceResource(ctx, row.TaskID, resources...); err != nil {
		return nil, err
	}
	current, err := m.deletionStopInventory(ctx, identity, row.AgentExecutionID)
	if err != nil {
		return nil, err
	}
	if current == nil || current.ID != row.ID || !current.UpdatedAt.Equal(row.UpdatedAt) {
		return nil, models.ErrExecutionRotated
	}
	return current, nil
}

func (r *DockerExecutor) openUpgradedDockerPeer(
	ctx context.Context, req *ExecutorCreateRequest, containerID string,
) (*upgradedDockerPeerAccess, func(), error) {
	client, _, err := r.ensureClient()
	if err != nil {
		return nil, nil, err
	}
	access := &upgradedDockerPeerAccess{client: client, req: req, containerID: containerID, logger: r.logger}
	if r.kandevHomeDir != "" && req.InstanceID != "" {
		access.sessionRoot = InstanceSessionRoot(r.kandevHomeDir, req.InstanceID)
	}
	access.control = func() (*agentctl.ControlClient, error) {
		containerIP := ""
		if r.endpoints == nil {
			if containerIP, err = client.GetContainerIP(ctx, containerID); err != nil {
				return nil, err
			}
		}
		host, port, err := r.resolveEndpoint(ctx, client, containerID, AgentCtlPort, containerIP)
		if err != nil {
			return nil, err
		}
		control := agentctl.NewControlClient(host, port, r.logger, agentctl.WithControlAuthToken(req.AuthToken))
		if err := control.Health(ctx); err != nil {
			control.Close()
			return nil, err
		}
		return control, nil
	}
	return access, func() {}, nil
}

func (r *RemoteDockerExecutor) openUpgradedDockerPeer(
	ctx context.Context, req *ExecutorCreateRequest, containerID string,
) (*upgradedDockerPeerAccess, func(), error) {
	if r.connect == nil {
		return nil, nil, errors.New("detached remote Docker row has no recovery identity")
	}
	session, err := r.connect(ctx, req)
	if err != nil || session == nil || session.dockerClient == nil || session.endpoints == nil {
		if session != nil {
			_ = session.close()
		}
		return nil, nil, errors.Join(errors.New("remote Docker host unavailable"), err)
	}
	access := &upgradedDockerPeerAccess{
		client: session.dockerClient, req: req, containerID: containerID, logger: r.logger,
		control: func() (*agentctl.ControlClient, error) {
			return r.remoteDockerControl(ctx, req, req.SessionID, containerID, session.endpoints)
		},
	}
	access.cleanupRemoteDir = func(ctx context.Context, validate func(context.Context) error) error {
		return r.removeLegacySessionDir(ctx, &ExecutorInstance{
			InstanceID: req.InstanceID, Metadata: req.Metadata, StopReason: StopReasonSessionDeleted,
			validateTeardownTarget: validate,
		}, session, nil, false)
	}
	return access, func() { _ = session.close() }, nil
}

// classifyUpgradedDockerPeer authenticates the exact saved container and its
// agentctl instance without changing either. It returns the open control
// client only for an old peer, whose exact instance a disposal must stop.
func classifyUpgradedDockerPeer(
	ctx context.Context, access *upgradedDockerPeerAccess, record *models.ExecutorRunning,
) (upgradedDockerPeer, *agentctl.ControlClient, error) {
	switch verifyLiveRemoteDockerContainer(ctx, access.client, access.containerID) {
	case "":
	case RecoveryOutcomeRecordedResourceAbsent:
		return upgradedDockerPeer{kind: upgradedDockerAbsent}, nil, nil
	case RecoveryOutcomeRecordedResourceStopped:
		return upgradedDockerPeer{kind: upgradedDockerExited}, nil, nil
	default:
		return upgradedDockerPeer{}, nil, ErrExecutionTeardownClosing
	}
	control, err := access.control()
	if err != nil {
		return upgradedDockerPeer{}, nil, errors.Join(ErrExecutionTeardownClosing, err)
	}
	info, _, err := recoverRemoteDockerControlInstance(ctx, control, access.req, record)
	switch {
	case err != nil || !validRemoteDockerInstance(info, access.req, record):
	case info.GuardedDispose && info.ProducerID != "":
		control.Close()
		return upgradedDockerPeer{kind: upgradedDockerGuarded, producerID: info.ProducerID}, nil, nil
	case !info.GuardedDispose && info.ProducerID == "":
		return upgradedDockerPeer{kind: upgradedDockerLegacy, instanceID: info.ID}, control, nil
	}
	control.Close()
	return upgradedDockerPeer{}, nil, ErrExecutionTeardownClosing
}

// Only an exact durable claim can authorize Engine removal after control
// inventory loses the instance. Any remaining agentctl owner blocks removal.
func (m *Manager) resumeUpgradedDockerRemoval(
	ctx context.Context, identity sessionDeletionIdentity, access *upgradedDockerPeerAccess,
	row *models.ExecutorRunning, instanceID string,
) error {
	record, err := m.deletionStopInventory(ctx, identity, row.AgentExecutionID)
	if err != nil {
		return err
	}
	if record == nil || !sameRemoteRecoveryRecordOwner(row, record) || record.ID != row.ID ||
		getMetadataString(record.Metadata, legacyDockerDisposedInstanceKey) != instanceID ||
		getMetadataString(record.Metadata, legacyDockerDisposedTargetKey) != access.containerID ||
		getMetadataString(record.Metadata, legacyDockerDisposedOwnerKey) != identity.incarnationID ||
		!sameDockerRecoveryTarget(row, record) {
		return models.ErrExecutionRotated
	}
	absent, err := verifyLegacyDockerContainerVacant(ctx, access, record)
	if err != nil {
		return err
	}
	return m.finishUpgradedDockerRemoval(ctx, identity, access, record, absent)
}

func (m *Manager) finishUpgradedDockerRemoval(ctx context.Context, identity sessionDeletionIdentity, access *upgradedDockerPeerAccess, row *models.ExecutorRunning, absent bool) error {
	validate := func(ctx context.Context) error {
		_, err := m.admitUpgradedDockerRemoval(ctx, identity, row, access.req, access.containerID)
		return err
	}
	if err := validate(ctx); err != nil {
		return err
	}
	if err := removeUpgradedDockerContainer(ctx, access, absent); err != nil {
		return err
	}
	if access.cleanupRemoteDir != nil {
		return access.cleanupRemoteDir(ctx, validate)
	}
	return nil
}

func verifyLegacyDockerContainerVacant(ctx context.Context, access *upgradedDockerPeerAccess, record *models.ExecutorRunning) (bool, error) {
	switch verifyLiveRemoteDockerContainer(ctx, access.client, access.containerID) {
	case RecoveryOutcomeRecordedResourceAbsent:
		return true, nil
	case RecoveryOutcomeRecordedResourceStopped:
		return false, nil
	case "":
		control, err := access.control()
		if err != nil {
			return false, errors.Join(ErrExecutionTeardownClosing, err)
		}
		defer control.Close()
		if _, _, err := recoverRemoteDockerControlInstance(ctx, control, access.req, record); !errors.Is(err, agentctl.ErrInstanceNotFound) {
			return false, ErrExecutionTeardownClosing
		}
		instances, err := control.ListInstances(ctx)
		if err != nil || instances == nil || len(instances) != 0 {
			return false, errors.Join(ErrExecutionTeardownClosing, err)
		}
		return false, nil
	default:
		return false, ErrExecutionTeardownClosing
	}
}

func claimLegacyDockerCleanup(
	ctx context.Context, writer ExecutorRunningWriter, identity sessionDeletionIdentity, row *models.ExecutorRunning,
	containerID, instanceID string, control *agentctl.ControlClient,
) error {
	store, ok := writer.(executorRunningMetadataCASWriter)
	if !ok {
		return ErrExecutionTeardownClosing
	}
	instances, err := control.ListInstances(ctx)
	if err != nil || len(instances) != 1 || instances[0] == nil {
		return errors.Join(ErrExecutionTeardownClosing, err)
	}
	owner := instances[0]
	if owner.ID != instanceID || owner.SessionID != row.SessionID || owner.TaskID != row.TaskID ||
		owner.GuardedDispose || owner.ProducerID != "" ||
		(owner.QueueIncarnationID != "" && owner.QueueIncarnationID != identity.incarnationID) {
		return ErrExecutionTeardownClosing
	}
	claimed := *row
	claimed.Metadata = maps.Clone(row.Metadata)
	claimed.Metadata[legacyDockerDisposedInstanceKey] = instanceID
	claimed.Metadata[legacyDockerDisposedTargetKey] = containerID
	claimed.Metadata[legacyDockerDisposedOwnerKey] = identity.incarnationID
	if err := store.CheckpointExecutorRunningMetadataIfCurrent(ctx, &claimed, identity.incarnationID); err != nil {
		return errors.Join(ErrExecutionTeardownClosing, err)
	}
	return nil
}

func removeUpgradedDockerContainer(ctx context.Context, access *upgradedDockerPeerAccess, absent bool) error {
	if !absent {
		if err := access.client.RemoveContainer(ctx, access.containerID, true); err != nil {
			return errors.Join(ErrExecutionTeardownClosing, err)
		}
		if verifyLiveRemoteDockerContainer(ctx, access.client, access.containerID) != RecoveryOutcomeRecordedResourceAbsent {
			return ErrExecutionTeardownClosing
		}
	}
	if access.sessionRoot != "" {
		CleanupAgentSessionDir(access.sessionRoot, access.logger)
	}
	return nil
}
