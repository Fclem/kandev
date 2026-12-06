package lifecycle

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agent/executor"
	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/types"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
	v1 "github.com/kandev/kandev/pkg/api/v1"
	"github.com/stretchr/testify/require"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview37DeadlineReportsEmptyFlushDespiteParkedExactChildRetirement(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var withholdACK atomic.Bool
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	peer := newReview36RestartPeer(t, true, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/agent/delivery/stream/ack" && withholdACK.Load() {
				select {
				case <-r.Context().Done():
					return
				case <-release:
				}
			}
			next.ServeHTTP(w, r)
		})
	})
	defer unblock()
	mgr, execution, repo := startReview37RestartExecution(t, ctx, peer)
	client := execution.currentAgentCtlClient()
	a := peer.process.GetAdapter()
	require.NoError(t, a.Prompt(ctx, "launch background job", nil, 1))
	launch := waitReview36Observation(t, ctx, peer.journal, repo, false)
	withholdACK.Store(true)
	capped := fillReview37InspectionPrefix(t, ctx, peer, repo)
	startup := execution.startupAttemptSnapshot()

	require.ErrorIs(t, mgr.RestartAgentProcess(ctx, execution.ID), ErrExecutionTeardownClosing)
	first := review37ExactReceipt(t, peer)
	require.True(t, first.Reaped)
	require.ErrorIs(t, mgr.RestartAgentProcess(ctx, execution.ID), ErrExecutionTeardownClosing,
		"an expired cap refusal is not an empty flush")
	require.Equal(t, startup, execution.startupAttemptSnapshot())
	require.True(t, client.HasAgentStream())
	require.Zero(t, peer.ackAtStart.Load())

	require.NoError(t, peer.journal.Acknowledge(ctx, crashStreamID, capped))
	peer.process.DeliveryAcknowledged(crashStreamID, capped)
	require.Eventually(t, func() bool {
		stream, err := peer.journal.GetStream(ctx, crashStreamID)
		return err == nil && stream.HighWater > capped && stream.Acknowledged == capped
	}, 5*time.Second, 10*time.Millisecond, "exact retirement must append while its ACK is withheld")
	require.ErrorIs(t, mgr.RestartAgentProcess(ctx, execution.ID), ErrExecutionTeardownClosing)
	require.True(t, client.HasAgentStream())
	unblock()
	retired := waitReview36Observation(t, ctx, peer.journal, repo, true)
	require.Greater(t, retired, launch)
	require.Eventually(t, func() bool {
		result := review37ExactReceipt(t, peer)
		return result.State == types.TeardownRetainedState && result.FlushComplete
	}, time.Second, time.Millisecond)
	require.ErrorContains(t, mgr.RestartAgentProcess(ctx, execution.ID), "replacement start refused")
	last := review37ExactReceipt(t, peer)
	require.Equal(t, first.TeardownRequest, last.TeardownRequest)
	require.True(t, first.Deadline.Equal(last.Deadline), "retries must keep the original deadline")
	require.GreaterOrEqual(t, peer.ackAtStart.Load(), retired)
}

func TestReview37RetainedRestartPositiveEmptyFlush(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	peer := newReview36RestartPeer(t, true, false)
	client := createTestClient(t, peer.url)
	t.Cleanup(client.Close)
	owner, err := client.GetTeardownInventory(ctx)
	require.NoError(t, err)
	result, err := client.StopGuarded(ctx, types.TeardownRequest{
		AttemptID: "empty-restart", Intent: types.TeardownRetained, RestartSubprocess: true,
		ProducerID: owner.ProducerID, ChildGeneration: owner.ChildGeneration,
	})
	require.NoError(t, err)
	require.True(t, result.Reaped)
	require.True(t, result.FlushComplete)
	require.Zero(t, result.FlushTarget)
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview38PublicResetContinuesSavedFallback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	var holdACK atomic.Bool
	var stops, successorStarts atomic.Int32
	peer := newReview36RestartPeer(t, false, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/agent/teardown/stop":
				stops.Add(1)
			case "/api/v1/agent/delivery/stream/ack":
				if holdACK.Load() {
					http.Error(w, "hold the original reader's ACK", http.StatusServiceUnavailable)
					return
				}
			case "/api/v1/start":
				successorStarts.Add(1)
			}
			next.ServeHTTP(w, r)
		})
	})
	mgr, execution, repo := startReview37RestartExecution(t, ctx, peer)
	require.NoError(t, peer.process.GetAdapter().Prompt(ctx, "run before reset", nil, 1))
	launch := waitReview36Observation(t, ctx, peer.journal, repo, false)
	holdACK.Store(true)
	require.ErrorIs(t, mgr.ResetAgentContext(ctx, execution.ID), ErrExecutionTeardownClosing)
	before := review37ExactReceipt(t, peer)
	require.False(t, before.FlushComplete)
	require.ErrorIs(t, execution.contextResetAdmissionError(), ErrExecutionTeardownClosing)
	require.ErrorIs(t, mgr.StopAgent(ctx, execution.ID, true), ErrExecutionTeardownClosing)

	holdACK.Store(false)
	retired := waitReview36Observation(t, ctx, peer.journal, repo, true)
	require.Greater(t, retired, launch)
	require.Eventually(t, func() bool {
		return review37ExactReceipt(t, peer).FlushComplete
	}, time.Second, time.Millisecond)
	require.NoError(t, mgr.ResetAgentContext(ctx, execution.ID))
	after := review37ExactReceipt(t, peer)
	require.Equal(t, before.TeardownRequest, after.TeardownRequest)
	require.True(t, before.Deadline.Equal(after.Deadline))
	require.Equal(t, "native-successor", execution.ACPSessionID)
	require.NoError(t, execution.contextResetAdmissionError())
	require.EqualValues(t, 1, stops.Load())
	require.EqualValues(t, 2, successorStarts.Load(), "initial child and one successor")
	require.Zero(t, peer.legacyStops.Load())
}

func startReview37RestartExecution(t *testing.T, ctx context.Context, peer *review36RestartPeer) (*Manager, *AgentExecution, *tasksqlite.Repository) {
	t.Helper()
	client := createTestClient(t, peer.url)
	t.Cleanup(client.Close)
	repo, _ := newAttachCrashStore(t)
	mgr := newTestManager(t)
	mgr.runningWriter = repo
	mgr.streamManager.setAgentDeliveryRepository(repo)
	execution := attachCrashExecution(client)
	execution.AgentID, execution.AgentProfileID = ompAgentID, "profile-1"
	execution.WorkspacePath, execution.Status = peer.dir, v1.AgentStatusReady
	execution.RuntimeName = executor.NameStandalone
	execution.setSessionInitialized(true)
	execution.setMetadataValue(metadataAgentctlProducerID, peer.process.ProcessManagerID())
	execution.beginStartupAttempt()
	require.NoError(t, mgr.executionStore.Add(execution))
	require.NoError(t, mgr.persistExecutorRunningResult(ctx, execution))
	_, err := client.Start(ctx)
	require.NoError(t, err)
	a := peer.process.GetAdapter()
	require.NoError(t, a.Initialize(ctx))
	_, err = a.NewSession(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, mgr.streamManager.ConnectAllAndWait(ctx, execution))
	t.Cleanup(func() { client.Close(); mgr.streamManager.Wait() })
	return mgr, execution, repo
}

func fillReview37InspectionPrefix(t *testing.T, ctx context.Context, peer *review36RestartPeer, repo *tasksqlite.Repository) uint64 {
	t.Helper()
	const heartbeat = "heartbeat"
	payload, err := json.Marshal(map[string]string{"type": heartbeat, "fixture_padding": strings.Repeat("x", 1<<20)})
	require.NoError(t, err)
	record := journal.Event{SessionID: crashSessionID, IncarnationID: crashIncarnation, HarnessGeneration: 1,
		StreamID: crashStreamID, Type: heartbeat, Payload: payload}
	rows, err := peer.journal.AppendInspectionBatch(ctx, []journal.Event{record, record, record}, journal.InspectionBudgetUnlimited)
	require.NoError(t, err)
	for _, row := range rows {
		projectE2ECapacityEvent(t, repo, row)
	}
	return rows[len(rows)-1].Sequence
}

func review37ExactReceipt(t *testing.T, peer *review36RestartPeer) types.TeardownResult {
	t.Helper()
	receipts := peer.process.TeardownInventory().TeardownAttempts
	require.Len(t, receipts, 1)
	return receipts[0]
}
