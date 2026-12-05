package lifecycle

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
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

func TestLocalDockerRetriesUnavailableNonceUntilExactControlReceipt(t *testing.T) {
	t.Run("503 then receipt", func(t *testing.T) { testLocalDockerNonceRetry(t, false) })
	t.Run("403 then 503 then receipt", func(t *testing.T) { testLocalDockerNonceRetry(t, true) })
}

func testLocalDockerNonceRetry(t *testing.T, refused bool) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	config.requiredToken = "rotated-token"
	attempt := round10ExpiredRetainedStop(config.producer)
	if !refused {
		attempt.HardDeadline = time.Now().Add(time.Minute)
	}
	attempt.StopReport = retainedStopUnobserved
	config.controlInventory = types.TeardownInventory{
		ChildGeneration: attempt.Request.ChildGeneration,
		TeardownAttempts: []types.TeardownResult{{
			TeardownRequest: attempt.Request, State: types.TeardownRetainedState, Reaped: true,
		}},
	}
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	endpoints := fixture.remoteSession.endpoints.(remoteDockerRecoveryEndpoints)
	delete(endpoints, 41001)
	var handshakeStatus atomic.Int32
	handshakeStatus.Store(http.StatusServiceUnavailable)
	if refused {
		handshakeStatus.Store(http.StatusForbidden)
	}
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status := handshakeStatus.Load(); r.URL.Path == "/auth/handshake" && status != 0 {
			http.Error(w, "unavailable", int(status))
			return
		}
		fixture.control.serve(w, r)
	}))
	t.Cleanup(control.Close)
	endpoints[AgentCtlPort] = uint16(control.Listener.Addr().(*net.TCPAddr).Port)

	row := round10RetainedRow(fixture, attempt)
	row.Runtime = executor.NameDocker
	attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, "incarnation")
	seedLaunchProducerSession(t, repo, row)
	runtime := &DockerExecutor{
		docker: fixture.remoteSession.dockerClient, endpoints: endpoints, initialized: true, logger: newTestLogger(),
	}
	manager, _ := newRuntimeSelectionManager(t, runtime)
	t.Cleanup(func() { require.NoError(t, manager.Stop()) })
	manager.SetExecutorRunningWriter(repo)
	store := newInMemorySecretStore()
	manager.SetSecretStore(store)
	nonce := &secrets.SecretWithValue{Value: "saved-nonce"}
	require.NoError(t, store.Create(ctx, nonce))
	delete(row.Metadata, MetadataKeyAuthTokenSecret)
	row.Metadata[MetadataKeyBootstrapNonceSecret] = nonce.ID
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))

	require.NoError(t, manager.Start(ctx))
	require.Zero(t, fixture.engine.mutationCalls())
	if refused {
		_, saved := readRound9DockerAttempt(t, repo, row.SessionID)
		require.Equal(t, retainedStopRejected, saved.StopReport)
		handshakeStatus.Store(http.StatusServiceUnavailable)
		require.ErrorIs(t, manager.StopAgentWithReason(ctx, row.AgentExecutionID, "", false), ErrExecutionTeardownClosing)
		require.Zero(t, fixture.engine.mutationCalls())
	}
	handshakeStatus.Store(0)
	require.Eventually(t, func() bool {
		current, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
		return err == nil && current != nil && current.Status == models.ExecutorRunningStatusStopped &&
			!HasPersistedExecutionTeardown(current)
	}, 5*time.Second, 25*time.Millisecond)
	require.Zero(t, fixture.engine.mutationCalls())
}

func TestRound12NonceOnlyControlHandshakeAvailability(t *testing.T) {
	t.Run("expired 503 permits stop-only", func(t *testing.T) { testRound12NonceOnlyControl(t, false) })
	t.Run("403 survives 503 and restart until exact receipt", func(t *testing.T) { testRound12NonceOnlyControl(t, true) })
}

func testRound12NonceOnlyControl(t *testing.T, refused bool) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	attempt := round10ExpiredRetainedStop(remoteDockerProducerProof().producer)
	attempt.StopReport = retainedStopUnobserved
	status := http.StatusServiceUnavailable
	if refused {
		status = http.StatusForbidden
	}
	fixture := round12NonceControl(t, status)
	row := round10RetainedRow(fixture, attempt)
	attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, "incarnation")
	seedLaunchProducerSession(t, repo, row)
	manager := round12NonceManager(t, repo, fixture, row)
	require.NoError(t, manager.Start(ctx))
	err := manager.StopAgentWithReason(ctx, row.AgentExecutionID, "", false)
	if !refused {
		require.NoError(t, err)
		checkRound10TrackedStop(t, repo, fixture, manager, row, "running")
		return
	}
	require.ErrorIs(t, err, ErrExecutionTeardownClosing)
	assertRound10Unresolved(t, repo, fixture, row, attempt)
	require.NoError(t, manager.Stop())
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, retainedStopRejected, saved.StopReport)
	fixture = round12NonceControl(t, http.StatusServiceUnavailable)
	restarted := round12NonceManager(t, repo, fixture, current)
	require.NoError(t, restarted.Start(ctx))
	require.ErrorIs(t, restarted.StopAgentWithReason(ctx, row.AgentExecutionID, "", false), ErrExecutionTeardownClosing)
	assertRound10Unresolved(t, repo, fixture, row, attempt)
	require.NoError(t, restarted.Stop())
	current, _ = readRound9DockerAttempt(t, repo, row.SessionID)
	config := remoteDockerProducerProof()
	config.requiredToken = "rotated-token"
	config.controlInventory = types.TeardownInventory{
		ChildGeneration: attempt.Request.ChildGeneration,
		TeardownAttempts: []types.TeardownResult{{
			TeardownRequest: attempt.Request, State: types.TeardownRetainedState, Reaped: true,
		}},
	}
	fixture = newRemoteDockerRecoveryFixture(t, "running", config)
	delete(fixture.remoteSession.endpoints.(remoteDockerRecoveryEndpoints), 41001)
	restarted = round12NonceManager(t, repo, fixture, current)
	require.NoError(t, restarted.Start(ctx))
	require.NoError(t, restarted.StopAgentWithReason(ctx, row.AgentExecutionID, "", false))
	checkRound10TrackedStop(t, repo, fixture, restarted, row, "retained")
}

func round12NonceControl(t *testing.T, status int) *remoteDockerRecoveryFixture {
	t.Helper()
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerProducerProof())
	fixture.engine.allowRemoval = true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
		case "/auth/handshake":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["nonce"] != "saved-nonce" ||
				r.Method != http.MethodPost || r.Header.Get("Authorization") != "" {
				t.Error("startup did not send the saved nonce without a token")
			}
			http.Error(w, `{"error":"handshake unavailable"}`, status)
		default:
			t.Errorf("unexpected control request after failed handshake: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	fixture.remoteSession.endpoints.(remoteDockerRecoveryEndpoints)[AgentCtlPort] = uint16(server.Listener.Addr().(*net.TCPAddr).Port)
	return fixture
}

func round12NonceManager(t *testing.T, repo *tasksqlite.Repository, fixture *remoteDockerRecoveryFixture, row *models.ExecutorRunning) *Manager {
	t.Helper()
	manager := round10DockerManager(t, repo, fixture, row)
	secret := &secrets.SecretWithValue{Value: "saved-nonce"}
	require.NoError(t, manager.secretStore.Create(t.Context(), secret))
	delete(row.Metadata, MetadataKeyAuthTokenSecret)
	row.Metadata[MetadataKeyBootstrapNonceSecret] = secret.ID
	require.NoError(t, repo.UpsertExecutorRunning(t.Context(), row))
	return manager
}
