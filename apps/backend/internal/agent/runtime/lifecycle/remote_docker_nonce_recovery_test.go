package lifecycle

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/secrets"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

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
