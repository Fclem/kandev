package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/server/api"
	"github.com/kandev/kandev/internal/agentctl/server/config"
	"github.com/kandev/kandev/internal/agentctl/server/process"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
	"github.com/kandev/kandev/pkg/agent"
	v1 "github.com/kandev/kandev/pkg/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const review36ChildFlag = "round36-omp-child"

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview36FallbackRestartRetainsOutgoingInspectionReader(t *testing.T) {
	t.Run("fallback-start-fails", func(t *testing.T) { testReview36Restart(t, true, false) })
	t.Run("explicit-success", func(t *testing.T) { testReview36Restart(t, false, false) })
	t.Run("explicit-child-mismatch", func(t *testing.T) { testReview36Restart(t, false, true) })
}

func testReview36Restart(t *testing.T, failStart, mismatch bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	peer := newReview36RestartPeer(t, failStart, mismatch)
	client := createTestClient(t, peer.url)
	t.Cleanup(client.Close)

	repo, _ := newAttachCrashStore(t)
	mgr := newTestManager(t)
	mgr.runningWriter = repo
	mgr.SetBackgroundWorkProducerDisposed(repo.InstallBackgroundWorkOwnerFence)
	mgr.streamManager.setAgentDeliveryRepository(repo)
	execution := attachCrashExecution(client)
	execution.AgentID, execution.AgentProfileID = ompAgentID, "profile-1"
	execution.WorkspacePath, execution.Status = peer.dir, v1.AgentStatusReady
	execution.setSessionInitialized(true)
	execution.setMetadataValue(metadataAgentctlProducerID, peer.process.ProcessManagerID())
	execution.beginStartupAttempt()
	require.NoError(t, mgr.executionStore.Add(execution))
	require.NoError(t, mgr.streamManager.ConnectAllAndWait(ctx, execution))
	t.Cleanup(mgr.streamManager.Wait)
	_, err := client.Start(ctx)
	require.NoError(t, err)
	a := peer.process.GetAdapter()
	require.NoError(t, a.Initialize(ctx))
	native, err := a.NewSession(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, crashNativeID, native)
	require.NoError(t, a.Prompt(ctx, "launch background job", nil, 1))
	launch := waitReview36Observation(t, ctx, peer.journal, repo, false)
	generation := client.ProcessGeneration()
	startup := execution.startupAttemptSnapshot()

	var restartErr error
	if failStart {
		restartErr = mgr.ResetAgentContext(ctx, execution.ID)
	} else {
		restartErr = mgr.RestartAgentProcess(ctx, execution.ID)
	}
	if mismatch {
		require.Error(t, restartErr, "a replacement child must not be stopped")
		assert.True(t, client.HasAgentStream())
		assert.Equal(t, startup, execution.startupAttemptSnapshot())
		assert.Equal(t, native, execution.ACPSessionID)
		assert.Equal(t, process.StatusRunning, peer.process.Status())
		assert.Zero(t, peer.legacyStops.Load())
		assert.Empty(t, peer.process.TeardownInventory().TeardownAttempts)
		return
	}
	if failStart {
		require.ErrorContains(t, restartErr, "replacement start refused")
	} else {
		require.NoError(t, restartErr)
		assert.NotEqual(t, native, execution.ACPSessionID)
	}
	assert.Zero(t, peer.legacyStops.Load(), "supporting peer must not receive an unqualified stop")
	receipts := peer.process.TeardownInventory().TeardownAttempts
	require.Len(t, receipts, 1)
	receipt := receipts[0]
	assert.Equal(t, types.TeardownRetained, receipt.Intent)
	assert.Equal(t, generation, receipt.ChildGeneration)
	assert.Equal(t, peer.process.ProcessManagerID(), receipt.ProducerID)
	assert.True(t, receipt.Reaped)
	assert.Equal(t, types.TeardownRetainedState, receipt.State)
	retired := waitReview36Observation(t, ctx, peer.journal, repo, true)
	assert.Greater(t, retired, launch)
	assert.GreaterOrEqual(t, peer.ackAtStart.Load(), retired, "replacement start preceded predecessor retirement ACK")
	producer, err := repo.GetBackgroundWorkProducer(ctx, execution.SessionID, receipt.ProducerID)
	require.NoError(t, err)
	require.NotNil(t, producer)
	assert.Nil(t, producer.SettledAt, "a child-only reap is not producer death")
}

type review36RestartPeer struct {
	process     *process.Manager
	journal     *journal.Journal
	url, dir    string
	ackAtStart  atomic.Uint64
	legacyStops atomic.Int32
}

func newReview36RestartPeer(t *testing.T, failStart, mismatch bool, wrap ...func(http.Handler) http.Handler) *review36RestartPeer {
	t.Helper()
	bin, err := os.Executable()
	require.NoError(t, err)
	f := &review36RestartPeer{dir: t.TempDir()}
	args := []string{bin, "-test.run=^TestReview36OMPChild$", "--", review36ChildFlag}
	cfg := &config.InstanceConfig{
		WorkDir: f.dir, HomeDir: f.dir, Protocol: agent.ProtocolACP, AgentCommand: bin,
		AgentArgs: args, AgentCommandConfigured: true, AgentType: ompAgentID, AgentBackgroundWorkEnabled: true,
		SessionID: crashSessionID, DeliveryIncarnationID: crashIncarnation, DeliveryHarnessGeneration: 1,
		DeliveryStreamID: crashStreamID, DurableJournalPath: filepath.Join(f.dir, "delivery.bbolt"),
	}
	f.process = process.NewManager(cfg, newTestLogger())
	t.Cleanup(func() { require.NoError(t, f.process.StopForTeardown(context.Background())) })
	f.journal, err = f.process.DeliveryJournal()
	require.NoError(t, err)
	router := api.NewServer(cfg, f.process, nil, nil, newTestLogger()).Router()
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/stop":
			f.legacyStops.Add(1)
		case "/api/v1/agent/teardown":
			if mismatch {
				inventory := f.process.TeardownInventory()
				inventory.ChildGeneration++
				_ = json.NewEncoder(w).Encode(inventory)
				return
			}
		case "/api/v1/agent/configure":
			// Use the scripted external provider for the successor too.
			body, _ := json.Marshal(map[string]any{"command": bin, "agent_args": append(args, "successor")})
			r.Body = io.NopCloser(bytes.NewReader(body))
		case "/api/v1/start":
			if f.process.ProcessGeneration() > 0 {
				if stream, err := f.journal.GetStream(r.Context(), crashStreamID); err == nil {
					f.ackAtStart.Store(stream.Acknowledged)
				}
				if failStart {
					http.Error(w, "replacement start refused", http.StatusServiceUnavailable)
					return
				}
			}
		}
		router.ServeHTTP(w, r)
	})
	for _, middleware := range wrap {
		handler = middleware(handler)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	f.url = server.URL
	return f
}

func waitReview36Observation(t *testing.T, ctx context.Context, store *journal.Journal, repo *tasksqlite.Repository, retired bool) uint64 {
	t.Helper()
	var sequence uint64
	require.Eventually(t, func() bool {
		stream, err := store.GetStream(ctx, crashStreamID)
		if err != nil {
			return false
		}
		pending, err := repo.ListPendingBackgroundWorkObservations(ctx, models.BackgroundWorkObservationRef{}, 10)
		if err != nil {
			return false
		}
		for _, item := range pending {
			var event streams.AgentEvent
			if uint64(item.Ref.Sequence) <= stream.Acknowledged && json.Unmarshal(item.Payload, &event) == nil &&
				event.BackgroundWork != nil && event.BackgroundWork.ScopeRetirement == retired && event.BackgroundWork.SourceCallID == "round36-bash" {
				sequence = uint64(item.Ref.Sequence)
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "inspection evidence did not reach SQL projection and journal ACK (retirement=%t)", retired)
	return sequence
}

func TestReview36OMPChild(t *testing.T) {
	if len(os.Args) < 4 || os.Args[3] != review36ChildFlag {
		return
	}
	native := crashNativeID
	if len(os.Args) > 4 {
		native = "native-successor"
	}
	serveReview36Child(t, native)
	os.Exit(0)
}

func serveReview36Child(t *testing.T, native string) {
	t.Helper()
	decoder, encoder := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	newSeen := false
	for {
		var request struct {
			ID     json.RawMessage
			Method string
		}
		if decoder.Decode(&request) != nil {
			return
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": request.ID}
		switch request.Method {
		case sdk.AgentMethodInitialize:
			reply["result"] = sdk.InitializeResponse{ProtocolVersion: sdk.ProtocolVersionNumber}
		case sdk.AgentMethodSessionNew:
			if newSeen {
				reply["error"] = map[string]any{"code": -32601, "message": "reset refused by scripted provider"}
			} else {
				reply["result"] = sdk.NewSessionResponse{SessionId: sdk.SessionId(native)}
				newSeen = true
			}
		case sdk.AgentMethodSessionPrompt:
			writeReview36Launch(t, encoder, native)
			reply["result"] = sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}
		default:
			continue
		}
		require.NoError(t, encoder.Encode(reply))
	}
}

func writeReview36Launch(t *testing.T, encoder *json.Encoder, native string) {
	t.Helper()
	const id = "round36-bash"
	for _, update := range []sdk.SessionUpdate{
		sdk.StartToolCall(id, "bash", sdk.WithStartKind(sdk.ToolKindExecute),
			sdk.WithStartRawInput(map[string]any{"command": "sleep 3", "async": true})),
		sdk.UpdateToolCall(id, sdk.WithUpdateStatus(sdk.ToolCallStatusCompleted),
			sdk.WithUpdateRawOutput(map[string]any{"details": map[string]any{"async": map[string]any{
				"state": "running", "jobId": "bg_1", "type": "bash",
			}}})),
	} {
		require.NoError(t, encoder.Encode(map[string]any{"jsonrpc": "2.0", "method": sdk.ClientMethodSessionUpdate,
			"params": sdk.SessionNotification{SessionId: sdk.SessionId(native), Update: update}}))
	}
}
