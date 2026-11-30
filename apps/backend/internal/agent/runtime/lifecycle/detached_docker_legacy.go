package lifecycle

import (
	"context"
	"errors"

	"github.com/kandev/kandev/internal/agent/docker"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/task/models"
)

// upgradedDockerOwnerProber probes a retained Docker row that carries neither
// a teardown attempt nor producer evidence. It returns the authenticated
// producer of a guarded peer, errDetachedDockerAbsent once the exact saved
// container is gone (after disposing an old peer or an exited container),
// or ErrExecutionTeardownClosing when nothing is proven.
type upgradedDockerOwnerProber interface {
	probeUpgradedDockerOwner(ctx context.Context, record *models.ExecutorRunning) (string, error)
}

var errDetachedDockerAbsent = errors.New("detached Docker container is gone")

// resolveUpgradedDockerOwner resolves the owner of a detached Docker row stopped
// before guarded disposal existed. A container proven gone completes deletion
// once the observed row is still current; it returns no producer and no error.
func (m *Manager) resolveUpgradedDockerOwner(
	ctx context.Context, identity sessionDeletionIdentity, backend ExecutorBackend, row, record *models.ExecutorRunning,
) (string, error) {
	prober, ok := backend.(upgradedDockerOwnerProber)
	if !ok {
		return "", ErrExecutionTeardownClosing
	}
	producer, err := prober.probeUpgradedDockerOwner(ctx, record)
	if !errors.Is(err, errDetachedDockerAbsent) {
		return producer, err
	}
	current, err := m.deletionStopInventory(ctx, identity, row.AgentExecutionID)
	if err != nil {
		return "", err
	}
	if current == nil || current.ID != row.ID || !current.UpdatedAt.Equal(row.UpdatedAt) {
		return "", models.ErrExecutionRotated
	}
	return "", nil
}

func (r *DockerExecutor) probeUpgradedDockerOwner(ctx context.Context, record *models.ExecutorRunning) (string, error) {
	req, containerID, ok := remoteDockerRecoveryRequest(record)
	if !ok {
		return "", ErrExecutionTeardownClosing
	}
	client, _, err := r.ensureClient()
	if err != nil {
		return "", ErrExecutionTeardownClosing
	}
	producer, err := probeUpgradedDockerPeer(ctx, client, req, record, containerID, func() (*agentctl.ControlClient, error) {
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
	})
	if errors.Is(err, errDetachedDockerAbsent) && r.kandevHomeDir != "" && req.InstanceID != "" {
		// The exact container is gone, so deletion owns its session state.
		CleanupAgentSessionDir(InstanceSessionRoot(r.kandevHomeDir, req.InstanceID), r.logger)
	}
	return producer, err
}

func (r *RemoteDockerExecutor) probeUpgradedDockerOwner(ctx context.Context, record *models.ExecutorRunning) (string, error) {
	req, containerID, ok := remoteDockerRecoveryRequest(record)
	if !ok || r.connect == nil {
		return "", ErrExecutionTeardownClosing
	}
	session, err := r.connect(ctx, req)
	if err != nil || session == nil || session.dockerClient == nil || session.endpoints == nil {
		if session != nil {
			_ = session.close()
		}
		return "", ErrExecutionTeardownClosing
	}
	defer func() { _ = session.close() }()
	return probeUpgradedDockerPeer(ctx, session.dockerClient, req, record, containerID, func() (*agentctl.ControlClient, error) {
		return r.remoteDockerControl(ctx, req, record.SessionID, containerID, session.endpoints)
	})
}

// probeUpgradedDockerPeer authenticates the exact saved container and its
// agentctl instance, and classifies the peer from that authenticated record.
// An old peer is disposed through its exact legacy instance and container,
// and an exited exact container is removed; both then count as gone.
func probeUpgradedDockerPeer(
	ctx context.Context, client *docker.Client, req *ExecutorCreateRequest, record *models.ExecutorRunning,
	containerID string, control func() (*agentctl.ControlClient, error),
) (string, error) {
	switch verifyLiveRemoteDockerContainer(ctx, client, containerID) {
	case "":
	case RecoveryOutcomeRecordedResourceAbsent:
		return "", errDetachedDockerAbsent
	case RecoveryOutcomeNoMatchingInstance:
		return "", removeExactDockerContainer(ctx, client, containerID)
	default:
		return "", ErrExecutionTeardownClosing
	}
	peer, err := control()
	if err != nil {
		return "", errors.Join(ErrExecutionTeardownClosing, err)
	}
	defer peer.Close()
	info, _, outcome := recoverRemoteDockerControlInstance(ctx, peer, req, record)
	if outcome != "" || !validRemoteDockerInstance(info, req, record) {
		return "", ErrExecutionTeardownClosing
	}
	switch {
	case info.GuardedDispose && info.ProducerID != "":
		return info.ProducerID, nil
	case !info.GuardedDispose && info.ProducerID == "":
		if err := peer.DeleteInstance(ctx, info.ID); err != nil {
			return "", errors.Join(ErrExecutionTeardownClosing, err)
		}
		return "", removeExactDockerContainer(ctx, client, containerID)
	default:
		return "", ErrExecutionTeardownClosing
	}
}

// removeExactDockerContainer removes the saved container by its exact ID and
// reports errDetachedDockerAbsent once it is gone.
func removeExactDockerContainer(ctx context.Context, client *docker.Client, containerID string) error {
	if err := client.RemoveContainer(ctx, containerID, true); err != nil {
		return errors.Join(ErrExecutionTeardownClosing, err)
	}
	return errDetachedDockerAbsent
}
