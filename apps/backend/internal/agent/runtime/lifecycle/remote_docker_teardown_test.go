package lifecycle

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/kandev/kandev/internal/task/models"
)

// newTeardownSSHServer returns a fake remote host that reports remoteHome as
// $HOME and records every command it is asked to run.
func newTeardownSSHServer(t *testing.T, remoteHome string, rmResult sshExecResult, beforeHome ...func()) (*fakeSSHServer, *ssh.Client) {
	t.Helper()
	server := newFakeSSHServer(t, func(command, _ string) sshExecResult {
		switch {
		case strings.Contains(command, remoteHomeCommand):
			for _, fn := range beforeHome {
				fn()
			}
			return sshOut(remoteHome)
		case strings.HasPrefix(command, "rm -rf"):
			return rmResult
		default:
			return sshOK
		}
	})
	t.Cleanup(server.Close)
	client := server.dial(t)
	t.Cleanup(func() { _ = client.Close() })
	return server, client
}

func TestRemoteDockerLegacyDirWaitsForExactEngineAbsence(t *testing.T) {
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{})
	var rotateOnHome, rotated atomic.Bool
	server, client := newTeardownSSHServer(t, "/home/dev", sshOK, func() {
		if rotateOnHome.Load() {
			rotated.Store(true)
		}
	})
	fixture.remoteSession.sshClient = client
	fixture.executor.sessions["execution-1"] = fixture.remoteSession
	fixture.executor.connect = func(context.Context, *ExecutorCreateRequest) (*remoteDockerSession, error) {
		return &remoteDockerSession{
			sshClient: server.dial(t), dockerClient: fixture.remoteSession.dockerClient,
		}, nil
	}
	fixture.engine.allowRemoval, fixture.engine.removalReply = true, http.StatusConflict
	instance := &ExecutorInstance{
		InstanceID: "execution-1", TaskID: "task-1", SessionID: "session-1",
		ContainerID: "container-preserved", StopReason: StopReasonTaskDeleted,
		Metadata: fixture.record("", "").Metadata,
	}
	fixture.engine.mu.Lock()
	fixture.engine.legacyMount = "/home/dev/.kandev/agent-sessions/execution-1"
	fixture.engine.mu.Unlock()
	instance.validateTeardownTarget = func(context.Context) error {
		if rotated.Load() {
			return models.ErrExecutionRotated
		}
		return nil
	}
	stop := func() error { return fixture.executor.StopInstance(t.Context(), instance, true) }
	// Use a fresh teardown connection for each readback.
	err := stop()
	_, removed := server.lastCommandContaining("rm -rf")
	require.False(t, removed, "in-progress Engine removal must not touch the bind source")
	require.ErrorIs(t, err, ErrExecutionTeardownClosing)

	fixture.engine.mu.Lock()
	fixture.engine.removed = true
	fixture.engine.mu.Unlock()
	rotateOnHome.Store(true)
	require.ErrorIs(t, stop(), models.ErrExecutionRotated)
	_, removed = server.lastCommandContaining("rm -rf")
	require.False(t, removed, "an absent old target must not authorize SSH cleanup after rotation")

	rotateOnHome.Store(false)
	rotated.Store(false)
	require.NoError(t, stop())
	call, removed := server.lastCommandContaining("rm -rf")
	require.True(t, removed, "exact NotFound authorizes cleaning the legacy bind source")
	require.Equal(t, "rm -rf '/home/dev/.kandev/agent-sessions/execution-1'", call.Command)
}

func newAbsentLegacyDockerSession(t *testing.T, client *ssh.Client) *RemoteDockerExecutor {
	t.Helper()
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{})
	fixture.engine.removed = true
	fixture.remoteSession.sshClient = client
	fixture.executor.sessions["instance-1"] = fixture.remoteSession
	return fixture.executor
}

// TestRemoteDockerRemovalNamesOnlyThePerInstanceDir keeps a recursive delete on
// a machine Kandev does not own pointed at exactly one directory.
func TestRemoteDockerRemovalNamesOnlyThePerInstanceDir(t *testing.T) {
	server, client := newTeardownSSHServer(t, "/home/dev", sshOK)

	exec := newAbsentLegacyDockerSession(t, client)

	require.NoError(t, exec.StopInstance(context.Background(), &ExecutorInstance{
		InstanceID:  "instance-1",
		TaskID:      "task-1",
		ContainerID: "container-preserved",
		StopReason:  StopReasonTaskArchived,
		// Metadata a caller could have influenced must not steer the path.
		Metadata: map[string]interface{}{"session_dir": "/etc"},
	}, false))

	call, ok := server.lastCommandContaining("rm -rf")
	require.True(t, ok)
	require.NotContains(t, call.Command, "/etc")
	require.Equal(t, `rm -rf '/home/dev/.kandev/agent-sessions/instance-1'`, strings.TrimSpace(call.Command),
		"the path is composed and quoted, never taken from metadata")
}

// TestRemoteDockerResumableStopKeepsTheSessionDir preserves the directory for a
// container that is coming back. Removing it on an ordinary stop would log the
// agent out on the next resume.
func TestRemoteDockerResumableStopKeepsTheSessionDir(t *testing.T) {
	server, client := newTeardownSSHServer(t, "/home/dev", sshOK)

	exec := NewRemoteDockerExecutor(dialerTestLogger(t))
	exec.sessions["instance-1"] = &remoteDockerSession{sshClient: client}

	require.NoError(t, exec.StopInstance(context.Background(), &ExecutorInstance{
		InstanceID: "instance-1",
		TaskID:     "task-1",
		StopReason: "", // an ordinary stop
	}, false))

	_, ok := server.lastCommandContaining("rm -rf")
	require.False(t, ok, "an ordinary stop removed the session dir; commands = %v", server.commands())
}

// TestRemoteDockerStopSurvivesAFailedRemoval keeps archive and delete working.
// Stop runs inside both, so a remote that refuses the removal must not fail
// them.
func TestRemoteDockerStopSurvivesAFailedRemoval(t *testing.T) {
	server, client := newTeardownSSHServer(t, "/home/dev", sshFail("rm: permission denied"))

	exec := newAbsentLegacyDockerSession(t, client)

	require.NoError(t, exec.StopInstance(context.Background(), &ExecutorInstance{
		InstanceID:  "instance-1",
		TaskID:      "task-1",
		ContainerID: "container-preserved",
		StopReason:  StopReasonTaskDeleted,
	}, false), "a failed removal must not fail the stop")

	_, ok := server.lastCommandContaining("rm -rf")
	require.True(t, ok, "the removal was never attempted")
}

// TestRemoteDockerStopWithoutAConnectionSkipsRemoval keeps the existing
// no-connection outcome intact: there is nothing to reach, and the stop must
// not add a new way to fail.
func TestRemoteDockerStopWithoutAConnectionSkipsRemoval(t *testing.T) {
	exec := NewRemoteDockerExecutor(dialerTestLogger(t))
	exec.sessions["instance-1"] = &remoteDockerSession{} // no SSH client

	require.NoError(t, exec.StopInstance(context.Background(), &ExecutorInstance{
		InstanceID: "instance-1",
		TaskID:     "task-1",
		StopReason: StopReasonTaskDeleted,
	}, false))
}
