package lifecycle

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
	v1 "github.com/kandev/kandev/pkg/api/v1"
)

const standaloneDisposalToken = "test-control-token"

func TestStandaloneStartupDisposalReceiptSurvivesFirstSQLRefusal(t *testing.T) {
	peer := &standaloneStartupDisposalPeer{receipt: true}
	manager, store := seedStandaloneStartupDisposal(t, peer, syscall.EBUSY)
	require.NoError(t, manager.Start(t.Context()))
	require.True(t, store.refused.Load(), "startup never tried the exact inventory receipt")
	require.Eventually(t, func() bool { return peer.acks.Load() == 1 }, 5*time.Second, 5*time.Millisecond)
	requireStandaloneStartupDisposal(t, manager, store, peer, true)
	require.EqualValues(t, 1, peer.disposals.Load(), "only the receipt retry may redispatch")
}

func TestStandaloneStartupDisposalAfterHelperRestartRequiresJournalRelease(t *testing.T) {
	peer := &standaloneStartupDisposalPeer{proofRefused: make(chan struct{}, 1)}
	manager, store := seedStandaloneStartupDisposal(t, peer, nil)
	storage := journal.CheckStorage(manager.dataDir, "session")
	require.True(t, storage.Durable)
	held, err := journal.Open(journal.Config{Path: storage.Path})
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Close() })
	require.NoError(t, manager.Start(t.Context()))
	waitInspectionAttachSignal(t, peer.proofRefused)
	requireStandaloneStartupDisposal(t, manager, store, peer, false)
	require.NoError(t, held.Close())
	require.Eventually(t, func() bool { return manager.recoveryGuard.CheckLaunchAllowed("session") == nil }, 5*time.Second, 5*time.Millisecond)
	requireStandaloneStartupDisposal(t, manager, store, peer, true)
	require.Zero(t, peer.acks.Load(), "absence has no receipt to acknowledge")
}

func TestStandaloneStartupDisposalLeavesReplacementFenced(t *testing.T) {
	peer := &standaloneStartupDisposalPeer{replacement: true, disposalAttempted: make(chan struct{}, 1)}
	manager, store := seedStandaloneStartupDisposal(t, peer, nil)
	storage := journal.CheckStorage(manager.dataDir, "session")
	require.True(t, storage.Durable)
	released, err := journal.Open(journal.Config{Path: storage.Path})
	require.NoError(t, err)
	require.NoError(t, released.Close())
	require.NoError(t, manager.Start(t.Context()))
	waitInspectionAttachSignal(t, peer.disposalAttempted)
	requireStandaloneStartupDisposal(t, manager, store, peer, false)
	require.Zero(t, peer.acks.Load())
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestTrackedStandaloneDisposalSurvivesHelperAndBackendRestart(t *testing.T) {
	for _, mode := range []string{"released", "locked", "replacement"} {
		t.Run(mode, func(t *testing.T) { testTrackedStandaloneDisposalRestart(t, mode) })
	}
}

func testTrackedStandaloneDisposalRestart(t *testing.T, mode string) {
	t.Helper()
	ctx := t.Context()
	peer := &standaloneStartupDisposalPeer{proofRefused: make(chan struct{}, 1), disposalAttempted: make(chan struct{}, 1), replacement: mode == "replacement"}
	restarted, store := seedStandaloneStartupDisposal(t, peer, nil)
	backend, err := restarted.executorRegistry.GetBackend(executor.NameStandalone)
	require.NoError(t, err)
	before, _ := newRuntimeSelectionManager(t, backend)
	before.SetExecutorRunningWriter(store)
	row, err := store.GetExecutorRunningBySessionID(ctx, "session")
	require.NoError(t, err)
	attempt, err := loadExecutionTeardown(row)
	require.NoError(t, err)
	attempt.ControlDisposal, attempt.Confirmed = false, true
	attempt.Request.AttemptID = "random-tracked-attempt"
	peer.request = attempt.disposalRequest()
	row.Status, row.Metadata[executionTeardownMetadataKey] = models.ExecutorRunningStatusRunning, attempt
	require.NoError(t, store.UpsertExecutorRunning(ctx, row))
	execution := &AgentExecution{ID: "execution", TaskID: "task", SessionID: "session", RuntimeName: executor.NameStandalone,
		standaloneInstanceID: "execution", DeliveryIncarnationID: "incarnation", Status: v1.AgentStatusRunning, metadata: row.Metadata}
	execution.teardownAttempt.Store(attempt)
	require.NoError(t, before.executionStore.Add(execution))
	require.Error(t, before.stopAgentViaBackend(ctx, execution.ID, execution, StopReasonSessionDeleted, true, false))
	waitInspectionAttachSignal(t, peer.disposalAttempted)
	before.closeStopCh()
	before.wg.Wait()
	held, err := journal.Open(journal.Config{Path: journal.CheckStorage(restarted.dataDir, "session").Path})
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Close() })
	if mode != "locked" {
		require.NoError(t, held.Close())
	}
	require.NoError(t, restarted.Start(ctx))
	switch mode {
	case "locked":
		waitInspectionAttachSignal(t, peer.proofRefused)
	case "replacement":
		waitInspectionAttachSignal(t, peer.disposalAttempted)
	default:
		require.Eventually(t, func() bool {
			return restarted.recoveryGuard.CheckLaunchAllowed("session") == nil && peer.disposals.Load() >= 2
		}, 5*time.Second, 5*time.Millisecond)
	}
	requireStandaloneStartupDisposal(t, restarted, store, peer, mode == "released")
	current, err := store.GetExecutorRunningBySessionID(ctx, "session")
	require.NoError(t, err)
	phase, err := loadExecutionTeardown(current)
	require.NoError(t, err)
	require.True(t, phase.ControlDisposal, "the tracked stop's control phase must survive both restarts")
	require.Equal(t, "incarnation", phase.ControlIncarnationID)
	require.Zero(t, peer.acks.Load(), "helper restart removed the receipt")
}

type standaloneStartupDisposalPeer struct {
	request           types.TeardownRequest
	receipt           bool
	proofRefused      chan struct{}
	replacement       bool
	disposalAttempted chan struct{}
	disposals         atomic.Int32
	acks              atomic.Int32
}

func (p *standaloneStartupDisposalPeer) serve(t *testing.T, w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+standaloneDisposalToken {
		t.Errorf("unexpected unauthenticated control request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	result := types.TeardownResult{InstanceID: "execution", TeardownRequest: p.request, State: types.TeardownDisposed, Reaped: true}
	switch r.Method + " " + r.URL.Path {
	case "GET /health":
		w.WriteHeader(http.StatusOK)
	case "GET /api/v1/instances":
		inventory := agentctl.ControlInventory{GuardedDispose: true, Instances: []*agentctl.InstanceInfo{}}
		if p.receipt {
			inventory.TeardownReceipts = []types.TeardownResult{result}
		}
		if p.replacement {
			inventory.Instances = []*agentctl.InstanceInfo{{
				ID: "execution", TaskID: "another-task", SessionID: "another-session", Port: 5001,
				TeardownInventory: types.TeardownInventory{ProducerID: "replacement-producer", GuardedDispose: true},
			}}
		}
		_ = json.NewEncoder(w).Encode(inventory)
	case "POST /api/v1/instances/execution/dispose", "POST /api/v1/instances/execution/dispose/ack":
		var request types.TeardownRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request != p.request {
			t.Errorf("not the captured standalone disposal: %+v, %v", request, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.Path == "/api/v1/instances/execution/dispose/ack" {
			p.acks.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		p.disposals.Add(1)
		select {
		case p.disposalAttempted <- struct{}{}:
		default:
		}
		if p.receipt {
			_ = json.NewEncoder(w).Encode(result)
		} else {
			http.NotFound(w, r)
		}
	case "POST /api/v1/delivery/retained/evidence":
		if p.replacement {
			t.Error("startup probed the journal despite replacement inventory")
			w.WriteHeader(http.StatusConflict)
			return
		}
		var request journal.RetainedReconstructionEvidenceRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		proof, err := journal.ReadRetainedReconstructionEvidence(r.Context(), request)
		if err != nil {
			select {
			case p.proofRefused <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusConflict)
			return
		}
		_ = json.NewEncoder(w).Encode(proof)
	default:
		t.Errorf("startup attempted an ordinary recovery or stop: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

func seedStandaloneStartupDisposal(t *testing.T, peer *standaloneStartupDisposalPeer, refusal error) (*Manager, *detachedDisposalReceiptStore) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(root, "delivery.db"))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "task", Title: "Detached disposal"}))
	session := &models.TaskSession{ID: "session", TaskID: "task", QueueIncarnationID: "incarnation"}
	require.NoError(t, repo.CreateTaskSession(ctx, session))
	require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, &models.HarnessSessionGeneration{
		SessionID: session.ID, IncarnationID: session.QueueIncarnationID, Generation: 1,
		NativeSessionID: "native", CreationReason: "native_started",
	}))
	require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		SessionID: session.ID, TaskID: session.TaskID, AgentExecutionID: "execution", Runtime: executor.NameStandalone,
		Status: models.ExecutorRunningStatusRunning, Metadata: map[string]interface{}{metadataAgentctlProducerID: "producer"},
	}))
	before, _ := newRuntimeSelectionManager(t)
	before.SetExecutorRunningWriter(repo)
	row, err := repo.GetExecutorRunningBySessionID(ctx, session.ID)
	require.NoError(t, err)
	_, attempt, err := before.stageDetachedStandaloneTeardown(ctx, sessionDeletionIdentity{
		sessionID: session.ID, taskID: session.TaskID, incarnationID: session.QueueIncarnationID,
	}, row, StopReasonSessionDeleted, true)
	require.NoError(t, err)
	peer.request = attempt.disposalRequest()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { peer.serve(t, w, r) }))
	t.Cleanup(server.Close)
	address, err := url.Parse(server.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(address.Port())
	require.NoError(t, err)
	control := agentctl.NewControlClient(address.Hostname(), port, newTestLogger(), agentctl.WithControlAuthToken(standaloneDisposalToken))
	t.Cleanup(control.Close)
	manager, _ := newRuntimeSelectionManager(t, NewStandaloneExecutor(control, address.Hostname(), port, newTestLogger()))
	manager.dataDir = root
	store := &detachedDisposalReceiptStore{Repository: repo, refusal: refusal}
	manager.SetExecutorRunningWriter(store)
	manager.backgroundWorkProducerDisposed = repo.InstallBackgroundWorkOwnerFence
	return manager, store
}

func requireStandaloneStartupDisposal(t *testing.T, manager *Manager, store *detachedDisposalReceiptStore, peer *standaloneStartupDisposalPeer, disposed bool) {
	t.Helper()
	row, err := store.GetExecutorRunningBySessionID(t.Context(), "session")
	require.NoError(t, err)
	attempt, err := loadExecutionTeardown(row)
	require.NoError(t, err)
	if disposed || attempt.ControlIncarnationID == "" {
		require.Equal(t, models.ExecutorRunningStatusStopped, row.Status)
	}
	require.Equal(t, peer.request, attempt.disposalRequest())
	require.Equal(t, disposed, attempt.Disposed)
	_, tracked := manager.executionStore.Get("execution")
	require.False(t, tracked)
	owner, err := store.GetBackgroundWorkProducer(t.Context(), "session", "producer")
	require.NoError(t, err)
	if disposed {
		require.NotNil(t, owner)
		require.NotNil(t, owner.SettledAt)
	} else {
		require.Nil(t, owner)
		require.ErrorIs(t, manager.recoveryGuard.CheckLaunchAllowed("session"), ErrSessionRecoveryGuarded)
	}
}
