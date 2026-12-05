package lifecycle

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/secrets"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestLocalDockerRetainedControlEvidenceSurvivesUnavailablePeer(t *testing.T) {
	for _, state := range []types.TeardownState{types.TeardownRunning, types.TeardownClosing, "mismatch"} {
		t.Run(string(state), func(t *testing.T) { testLocalDockerRetainedEvidence(t, state) })
	}
}

func testLocalDockerRetainedEvidence(t *testing.T, state types.TeardownState) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	attempt := round10ExpiredRetainedStop(config.producer)
	request := attempt.Request
	reportedState := state
	if state == "mismatch" {
		request.ChildGeneration++
		reportedState = types.TeardownClosing
	}
	config.controlInventory = types.TeardownInventory{
		ChildGeneration:  attempt.Request.ChildGeneration,
		TeardownAttempts: []types.TeardownResult{{TeardownRequest: request, State: reportedState}},
	}
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	row := seedLocalDockerRetain(t, repo, fixture, attempt)
	manager := localDockerEvidenceManager(t, repo, fixture, row, MetadataKeyAuthTokenSecret, "saved-token")
	forward := observeLocalDockerForward(t, manager, repo, row.SessionID, state)
	require.NoError(t, manager.Start(ctx))
	require.ErrorIs(t, manager.StopAgentWithReason(ctx, row.AgentExecutionID, "", false), ErrExecutionTeardownClosing)
	if state != "mismatch" {
		require.NotZero(t, forward.Load(), "the public Stop must exercise the missing forward")
	}
	assertRound10Unresolved(t, repo, fixture, row, attempt)
	_, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	if state == "mismatch" {
		require.Equal(t, retainedStopRejected, saved.StopReport)
	} else {
		require.Equal(t, state, saved.RetainedState)
	}
	require.NoError(t, manager.Stop())
	outage := round12NonceControl(t, http.StatusServiceUnavailable)
	restarted := localDockerEvidenceManager(t, repo, outage, row, MetadataKeyBootstrapNonceSecret, "saved-nonce")
	require.NoError(t, restarted.Start(ctx))
	require.ErrorIs(t, restarted.StopAgentWithReason(ctx, row.AgentExecutionID, "", false), ErrExecutionTeardownClosing)
	assertRound10Unresolved(t, repo, outage, row, attempt)
	_, after := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, saved.RetainedState, after.RetainedState)
	require.Equal(t, saved.StopReport, after.StopReport)
	require.False(t, after.Confirmed || after.Disposed)
	require.NoError(t, restarted.Stop())

	config.controlInventory.TeardownAttempts[0] = types.TeardownResult{
		TeardownRequest: attempt.Request, State: types.TeardownRetainedState, Reaped: true,
	}
	fixture = newRemoteDockerRecoveryFixture(t, "running", config)
	restarted = localDockerEvidenceManager(t, repo, fixture, row, MetadataKeyAuthTokenSecret, "saved-token")
	require.NoError(t, restarted.Start(ctx))
	require.NoError(t, restarted.StopAgentWithReason(ctx, row.AgentExecutionID, "", false))
	checkRound10TrackedStop(t, repo, fixture, restarted, row, "retained")
}

type localDockerCheckedForward struct {
	containerEndpointResolver
	beforeForward func()
}

func (r localDockerCheckedForward) Resolve(ctx context.Context, id string, port int, fallback string) (string, int, error) {
	if port != AgentCtlPort {
		r.beforeForward()
	}
	return r.containerEndpointResolver.Resolve(ctx, id, port, fallback)
}

func observeLocalDockerForward(t *testing.T, manager *Manager, repo *tasksqlite.Repository, sessionID string,
	want types.TeardownState,
) *atomic.Int32 {
	t.Helper()
	backend, err := manager.executorRegistry.GetBackend(executor.NameDocker)
	require.NoError(t, err)
	runtime := backend.(*DockerExecutor)
	count := &atomic.Int32{}
	runtime.endpoints = localDockerCheckedForward{runtime.endpoints, func() {
		count.Add(1)
		row, err := repo.GetExecutorRunningBySessionID(t.Context(), sessionID)
		if err != nil {
			t.Error(err)
			return
		}
		attempt, err := loadExecutionTeardown(row)
		if err != nil || attempt == nil || attempt.RetainedState != want {
			t.Errorf("instance forward ran without the durable %s observation: saved=%+v error=%v", want, attempt, err)
		}
	}}
	return count
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestLocalDockerFirstQualifiedOutageAfterRestart(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "before deadline"
		if expired {
			name = "expired"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			repo, _ := runOwnerTestRepository(t)
			fixture := round12NonceControl(t, http.StatusServiceUnavailable)
			attempt := round10ExpiredRetainedStop(remoteDockerProducerProof().producer)
			attempt.StopReport = retainedStopUnobserved
			if !expired {
				attempt.HardDeadline = time.Now().Add(time.Minute).UTC()
			}
			row := seedLocalDockerRetain(t, repo, fixture, attempt)
			if expired {
				attempt.PendingDockerOwner = nil
				require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
			}
			manager := localDockerEvidenceManager(t, repo, fixture, row, MetadataKeyBootstrapNonceSecret, "saved-nonce")
			require.NoError(t, manager.Start(ctx))
			_, observed := readRound9DockerAttempt(t, repo, row.SessionID)
			require.Equal(t, retainedStopUnavailable, observed.StopReport)
			require.True(t, attempt.HardDeadline.Equal(observed.HardDeadline))
			err := manager.StopAgentWithReason(ctx, row.AgentExecutionID, "", false)
			if expired {
				require.NoError(t, err)
				checkRound10TrackedStop(t, repo, fixture, manager, row, "running")
				require.Contains(t, fixture.engine.requests(), remoteDockerEngineRequest{
					method: http.MethodPost, path: "/v1.51/containers/" + row.ContainerID + "/stop",
				})
			} else {
				require.ErrorIs(t, err, ErrExecutionTeardownClosing)
				assertRound10Unresolved(t, repo, fixture, row, attempt)
			}
		})
	}
}

func seedLocalDockerRetain(t *testing.T, repo *tasksqlite.Repository, fixture *remoteDockerRecoveryFixture,
	attempt *executionTeardownAttempt,
) *models.ExecutorRunning {
	t.Helper()
	row := round10RetainedRow(fixture, attempt)
	row.Runtime = executor.NameDocker
	attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, "incarnation")
	seedLaunchProducerSession(t, repo, row)
	require.NoError(t, repo.UpsertExecutorRunning(t.Context(), row))
	return row
}

func localDockerEvidenceManager(t *testing.T, repo *tasksqlite.Repository, fixture *remoteDockerRecoveryFixture,
	row *models.ExecutorRunning, key, credential string,
) *Manager {
	t.Helper()
	fixture.engine.allowRemoval = true
	endpoints := fixture.remoteSession.endpoints.(remoteDockerRecoveryEndpoints)
	delete(endpoints, 41001)
	runtime := &DockerExecutor{docker: fixture.remoteSession.dockerClient, endpoints: endpoints, initialized: true, logger: newTestLogger()}
	manager, _ := newRuntimeSelectionManager(t, runtime)
	t.Cleanup(func() { require.NoError(t, manager.Stop()) })
	manager.SetExecutorRunningWriter(repo)
	manager.SetBackgroundWorkProducerDisposed(func(ctx context.Context, sessionID, producerID string) error {
		return repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, sessionID, producerID, "incarnation")
	})
	store := newInMemorySecretStore()
	secret := &secrets.SecretWithValue{Value: credential}
	require.NoError(t, store.Create(t.Context(), secret))
	manager.SetSecretStore(store)
	current, err := repo.GetExecutorRunningBySessionID(t.Context(), row.SessionID)
	require.NoError(t, err)
	row = current
	delete(row.Metadata, MetadataKeyAuthTokenSecret)
	delete(row.Metadata, MetadataKeyBootstrapNonceSecret)
	row.Metadata[key] = secret.ID
	require.NoError(t, repo.UpsertExecutorRunning(t.Context(), row))
	return manager
}
