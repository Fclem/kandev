package lifecycle

import (
	"context"
	"errors"

	"github.com/kandev/kandev/internal/agent/docker"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/common/logger"
	"github.com/kandev/kandev/internal/task/models"
	"github.com/kandev/kandev/internal/task/retention"
)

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
	sessionRoot string
	logger      *logger.Logger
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
	resources := []string{row.AgentExecutionID, containerID}
	if instanceID := getMetadataString(row.Metadata, MetadataKeyRemoteDockerAgentctlInstanceID); instanceID != "" {
		resources = append(resources, instanceID)
	}
	if err := m.checkRetainedWorkspaceResource(ctx, row.TaskID, resources...); err != nil {
		return err
	}
	current, err := m.deletionStopInventory(ctx, identity, row.AgentExecutionID)
	if err != nil {
		return err
	}
	if current == nil || current.ID != row.ID || !current.UpdatedAt.Equal(row.UpdatedAt) {
		return models.ErrExecutionRotated
	}
	access, closeAccess, err := opener.openUpgradedDockerPeer(ctx, req, containerID)
	if err != nil {
		return errors.Join(ErrExecutionTeardownClosing, err)
	}
	defer closeAccess()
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
	return destroyUpgradedDockerPeer(ctx, access, peer, control)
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
	case RecoveryOutcomeNoMatchingInstance:
		return upgradedDockerPeer{kind: upgradedDockerExited}, nil, nil
	default:
		return upgradedDockerPeer{}, nil, ErrExecutionTeardownClosing
	}
	control, err := access.control()
	if err != nil {
		return upgradedDockerPeer{}, nil, errors.Join(ErrExecutionTeardownClosing, err)
	}
	info, _, outcome := recoverRemoteDockerControlInstance(ctx, control, access.req, record)
	switch {
	case outcome != "" || !validRemoteDockerInstance(info, access.req, record):
	case info.GuardedDispose && info.ProducerID != "":
		control.Close()
		return upgradedDockerPeer{kind: upgradedDockerGuarded, producerID: info.ProducerID}, nil, nil
	case !info.GuardedDispose && info.ProducerID == "":
		return upgradedDockerPeer{kind: upgradedDockerLegacy, instanceID: info.ID}, control, nil
	}
	control.Close()
	return upgradedDockerPeer{}, nil, ErrExecutionTeardownClosing
}

// destroyUpgradedDockerPeer stops an old peer's exact agentctl instance,
// removes the exact container, and removes the local session dir.
func destroyUpgradedDockerPeer(
	ctx context.Context, access *upgradedDockerPeerAccess, peer upgradedDockerPeer, control *agentctl.ControlClient,
) error {
	if peer.kind == upgradedDockerLegacy {
		if err := control.DeleteInstance(ctx, peer.instanceID); err != nil {
			return errors.Join(ErrExecutionTeardownClosing, err)
		}
	}
	if peer.kind != upgradedDockerAbsent {
		if err := access.client.RemoveContainer(ctx, access.containerID, true); err != nil {
			return errors.Join(ErrExecutionTeardownClosing, err)
		}
	}
	if access.sessionRoot != "" {
		CleanupAgentSessionDir(access.sessionRoot, access.logger)
	}
	return nil
}
