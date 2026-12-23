package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
)

func TestVerifySessionDeletionAbsentRejectsUntrackedStandaloneOwner(t *testing.T) {
	ctx := t.Context()
	control := newStandaloneControlServer(t, true)
	control.listInstances = []*agentctl.InstanceInfo{{ID: "untracked", SessionID: "session", TaskID: "task"}}
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	manager, _ := newRuntimeSelectionManager(t, control.executor(t))
	manager.SetExecutorRunningWriter(repo)
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "task", Title: "Retained deletion owner"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: "session", TaskID: "task"}))
	session, err := repo.GetTaskSession(ctx, "session")
	require.NoError(t, err)
	ctx = WithSessionDeletionIdentity(ctx, session)
	require.ErrorIs(t, manager.VerifySessionDeletionAbsent(ctx), ErrExecutionTeardownClosing)
	control.mu.Lock()
	control.listInstances = []*agentctl.InstanceInfo{}
	control.mu.Unlock()
	require.NoError(t, manager.VerifySessionDeletionAbsent(ctx))
}

func TestSessionDeletionDisposesOnlyInventoryOwnerWithExactIncarnation(t *testing.T) {
	ctx := t.Context()
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "task", Title: "Delete untracked owner"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: "session", TaskID: "task", QueueIncarnationID: "current"}))
	session, err := repo.GetTaskSession(ctx, "session")
	require.NoError(t, err)
	var ownsIncarnation atomic.Bool
	requests := make(chan types.TeardownRequest, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/instances":
			incarnation := "retired"
			if ownsIncarnation.Load() {
				incarnation = session.QueueIncarnationID
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"guarded_dispose": true,
				"instances": []map[string]any{{
					"id": "detached", "session_id": session.ID, "task_id": session.TaskID,
					"guarded_dispose": true, "producer_id": "original-producer", "queue_incarnation_id": incarnation,
				}},
			})
		case "/api/v1/instances/detached/dispose":
			var req types.TeardownRequest
			if json.NewDecoder(r.Body).Decode(&req) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			requests <- req
			_ = json.NewEncoder(w).Encode(types.TeardownResult{
				TeardownRequest: req, InstanceID: "detached", State: types.TeardownDisposed, Reaped: true,
			})
		case "/api/v1/instances/detached/dispose/ack":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	host, rawPort, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(rawPort)
	require.NoError(t, err)
	log := newTestLogger()
	manager, _ := newRuntimeSelectionManager(t, NewStandaloneExecutor(agentctl.NewControlClient(host, port, log), host, port, log))
	manager.SetExecutorRunningWriter(repo)
	var fenced string
	manager.SetBackgroundWorkProducerDisposed(func(_ context.Context, _, producer string) error {
		fenced = producer
		return nil
	})
	deletionCtx := WithSessionDeletionIdentity(ctx, session)
	require.ErrorIs(t, manager.VerifySessionDeletionAbsent(deletionCtx), ErrExecutionTeardownClosing)
	require.Empty(t, requests)
	ownsIncarnation.Store(true)
	require.NoError(t, manager.VerifySessionDeletionAbsent(deletionCtx))
	select {
	case got := <-requests:
		require.Equal(t, "original-producer", got.ProducerID)
		require.Equal(t, types.TeardownDrain, got.Intent)
	default:
		t.Fatal("deletion did not dispose the captured standalone owner")
	}
	require.Equal(t, "original-producer", fenced)
}

func TestStopAgentWithReasonKeepsACKAdmissionDuringGuardedStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	entered := make(chan string, 1)
	acked := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agent/teardown":
			_ = json.NewEncoder(w).Encode(types.TeardownInventory{ProducerID: "producer-a", GuardedDispose: true, ChildGeneration: 4})
		case "/api/v1/agent/teardown/stop", "/api/v1/stop":
			entered <- r.URL.Path
			select {
			case <-acked:
			case <-r.Context().Done():
				return
			}
			var request types.TeardownRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.ProducerID != "producer-a" || request.AttemptID == "" || request.Intent != types.TeardownTerminal {
				w.WriteHeader(http.StatusConflict)
				return
			}
			_ = json.NewEncoder(w).Encode(types.TeardownResult{TeardownRequest: request, Reaped: true, State: types.TeardownRetainedState})
		case "/api/v1/agent/delivery/stream/ack":
			close(acked)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	host, rawPort, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(rawPort)
	require.NoError(t, err)
	log := newTestRegistryLogger()
	registry := NewExecutorRegistry(log)
	registry.Register(&MockExecutor{name: executor.NameStandalone})
	manager := NewManager(newTestRegistry(), &MockEventBus{}, registry, nil, nil, nil, ExecutorFallbackWarn, "", log)
	cleanupManagerStopCh(t, manager)
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "task", Title: "Drain before Stop"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: "session", TaskID: "task", QueueIncarnationID: "incarnation", State: models.TaskSessionStateWaitingForInput}))
	manager.SetExecutorRunningWriter(repo)
	exec := &AgentExecution{ID: "execution", TaskID: "task", SessionID: "session", RuntimeName: executor.NameStandalone, agentctl: agentctl.NewClient(host, port, log)}
	exec.setInspectionProducer("producer-a", 1)
	require.NoError(t, manager.executionStore.Add(exec))
	reserved := errors.New("session deletion owns this execution")
	session, err := repo.GetTaskSession(ctx, exec.SessionID)
	require.NoError(t, err)
	identity := WithSessionDeletionIdentity(ctx, session)
	manager.SetSessionDeletionAdmission(func(ctx context.Context, _, _ string, stop bool) error {
		_, ownsDeletion := ctx.Value(sessionDeletionContextKey{}).(sessionDeletionIdentity)
		if stop && ownsDeletion {
			return nil
		}
		return reserved
	})
	require.ErrorIs(t, manager.StopAgentWithReason(ctx, exec.ID, "", false), reserved)
	require.ErrorIs(t, manager.ResetAgentContext(ctx, exec.ID), reserved)
	_, err = manager.SteerAgentWithDispatchCallback(ctx, exec.ID, "do not dispatch", nil, true, nil)
	require.ErrorIs(t, err, reserved)
	require.NoError(t, manager.persistExecutorRunningResult(ctx, exec))
	done := make(chan error, 1)
	go func() { done <- manager.StopAgentWithReason(identity, exec.ID, StopReasonSessionDeleted, true) }()
	var path string
	select {
	case path = <-entered:
	case err := <-done:
		t.Fatalf("stop did not reach the peer: %v", err)
	case <-ctx.Done():
		t.Fatal("stop never reached request admission")
	}
	readDone := make(chan error, 1)
	go func() {
		client, release := exec.AcquireAgentCtlClient()
		defer release()
		if client == nil {
			readDone <- errors.New("agentctl detached before the ACK")
			return
		}
		readDone <- client.AcknowledgeDelivery(ctx, "stream", 7)
	}()
	select {
	case err := <-readDone:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("the stop RPC did not release its lease so the ACK could reach agentctl")
	}
	require.Equal(t, "/api/v1/agent/teardown/stop", path)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("stop did not finish after the ACK")
	}
}

func TestDisposedUnknownOwnerDoesNotFallBackToLegacyDelete(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNotFound} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			legacyDeletes := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					legacyDeletes <- struct{}{}
					w.WriteHeader(http.StatusNoContent)
					return
				}
				w.WriteHeader(status)
				if status == http.StatusOK {
					_ = json.NewEncoder(w).Encode(agentctl.InstanceInfo{
						ID: "reused", SessionID: "session",
						TeardownInventory: types.TeardownInventory{ProducerID: "successor", GuardedDispose: true},
					})
				}
			}))
			defer server.Close()
			host, rawPort, err := net.SplitHostPort(server.Listener.Addr().String())
			require.NoError(t, err)
			port, err := strconv.Atoi(rawPort)
			require.NoError(t, err)
			instance := &ExecutorInstance{SessionID: "session"}
			err = instance.disposeAgentctl(t.Context(), agentctl.NewControlClient(host, port, newTestRegistryLogger()), "reused")
			require.Error(t, err)
			select {
			case <-legacyDeletes:
				t.Fatal("unqualified runtime deletion reached instance")
			default:
			}
		})
	}
}

func TestStandaloneStartupFinishesPersistedGuardedTeardown(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	request := types.TeardownRequest{AttemptID: "admitted", ProducerID: "producer", Intent: types.TeardownTerminal}
	result := types.TeardownResult{TeardownRequest: request, State: types.TeardownRetainedState, Reaped: true}
	finish := make(chan struct{})
	instances := make(chan []agentctl.InstanceInfo, 1)
	probes := make(chan string, 1)
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	receiptCommitted := make(chan bool, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/api/v1/instances":
			snapshot := <-instances
			instances <- snapshot
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"instances": snapshot})
		case "/api/v1/agent/teardown":
			state := result
			select {
			case <-finish:
			default:
				state.State, state.Reaped = types.TeardownClosing, false
			}
			_ = json.NewEncoder(w).Encode(types.TeardownInventory{
				ProducerID: request.ProducerID, GuardedDispose: true, TeardownAttempts: []types.TeardownResult{state},
			})
		case "/api/v1/instances/execution/dispose":
			var got types.TeardownRequest
			want := types.TeardownRequest{AttemptID: request.AttemptID, ProducerID: request.ProducerID, Intent: types.TeardownDrain}
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil || got != want {
				http.Error(w, "disposal did not name the persisted attempt", http.StatusConflict)
				return
			}
			_ = json.NewEncoder(w).Encode(types.TeardownResult{
				TeardownRequest: got, InstanceID: "execution", State: types.TeardownDisposed, Reaped: true,
			})
		case "/api/v1/instances/execution/dispose/ack":
			// The stopped row can be deleted as soon as the ACK returns.
			row, err := repo.GetExecutorRunningBySessionID(r.Context(), "session")
			stored, loadErr := loadExecutionTeardown(row)
			receiptCommitted <- err == nil && loadErr == nil && row.Status == models.ExecutorRunningStatusStopped &&
				stored != nil && stored.Request == request && stored.Disposed
			w.WriteHeader(http.StatusNoContent)
		default:
			select {
			case probes <- r.URL.Path:
			default:
			}
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	host, rawPort, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(rawPort)
	require.NoError(t, err)
	instances <- []agentctl.InstanceInfo{{ID: "execution", Port: port, TaskID: "task", SessionID: "session",
		TeardownInventory: types.TeardownInventory{GuardedDispose: true, ProducerID: request.ProducerID},
	}}
	log := newTestLogger()
	runtime := NewStandaloneExecutor(agentctl.NewControlClient(host, port, log), host, port, log)
	runtime.peerCapabilitiesSet = true
	runtime.peerCapabilities = []string{durableDeliveryCapabilityName}
	manager, eventBus := newRuntimeSelectionManager(t, runtime)
	manager.SetExecutorRunningWriter(repo)
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "task", Title: "Restore closing owner"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: "session", TaskID: "task", State: models.TaskSessionStateWaitingForInput}))
	require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		SessionID: "session", TaskID: "task", AgentExecutionID: "execution", Runtime: executor.NameStandalone,
		Status: models.ExecutorRunningStatusRunning, AgentctlPort: port,
		Metadata: map[string]interface{}{executionTeardownMetadataKey: executionTeardownAttempt{
			Request: request, Reason: StopReasonSessionDeleted, Force: true, HardDeadline: time.Now().Add(time.Minute),
		}},
	}))
	disposed := make(chan string, 1)
	manager.backgroundWorkProducerDisposed = func(_ context.Context, _, producer string) error {
		disposed <- producer
		return nil
	}
	require.NoError(t, manager.Start(ctx))
	_, err = manager.GetOrEnsureExecution(ctx, "session")
	require.ErrorIs(t, err, ErrExecutionTeardownClosing)
	close(finish)
	select {
	case committed := <-receiptCommitted:
		require.True(t, committed, "receipt ACK preceded exact durable termination")
	case <-ctx.Done():
		t.Fatal("startup did not acknowledge the disposal receipt")
	}
	manager.closeStopCh()
	manager.wg.Wait()
	select {
	case producer := <-disposed:
		require.Equal(t, request.ProducerID, producer)
	default:
		t.Fatal("runtime retirement did not persist producer death")
	}
	require.Empty(t, probes, "teardown startup used an unrelated RPC")
	require.Len(t, eventBus.PublishedEvents, 1, "startup should publish stop, not availability")
}

func TestStandaloneStartupCommitsExactDisposalReceiptBeforeAck(t *testing.T) {
	t.Run("current", func(t *testing.T) { testStandaloneStartupDisposalReceipt(t, false) })
	t.Run("rotated before commit", func(t *testing.T) { testStandaloneStartupDisposalReceipt(t, true) })
}

func testStandaloneStartupDisposalReceipt(t *testing.T, rotate bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "task", Title: "Restore a lost disposal reply"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: "session", TaskID: "task"}))
	request := types.TeardownRequest{AttemptID: "admitted", ProducerID: "producer", Intent: types.TeardownTerminal}
	require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		SessionID: "session", TaskID: "task", AgentExecutionID: "execution", Runtime: executor.NameStandalone,
		Status: models.ExecutorRunningStatusRunning, Resumable: true, ResumeToken: "keep-this",
		Metadata: map[string]interface{}{executionTeardownMetadataKey: executionTeardownAttempt{
			Request: request, Reason: StopReasonSessionDeleted, Force: true, HardDeadline: time.Now().Add(time.Minute),
			Confirmed: true,
		}},
	}))
	dispose := request
	dispose.Intent = types.TeardownDrain
	receipt := types.TeardownResult{TeardownRequest: dispose, InstanceID: "execution", State: types.TeardownDisposed, Reaped: true}
	other := receipt
	other.ProducerID = "other-producer"
	death := make(chan string, 1)
	acked := make(chan bool, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/api/v1/instances":
			_ = json.NewEncoder(w).Encode(agentctl.ControlInventory{
				GuardedDispose: true, TeardownReceipts: []types.TeardownResult{other, receipt},
			})
		case "/api/v1/instances/execution/dispose/ack":
			var got types.TeardownRequest
			decodeErr := json.NewDecoder(r.Body).Decode(&got)
			row, err := repo.GetExecutorRunningBySessionID(r.Context(), "session")
			stored, loadErr := loadExecutionTeardown(row)
			select {
			case producer := <-death:
				acked <- decodeErr == nil && got == dispose && err == nil && loadErr == nil &&
					stored != nil && stored.Disposed && stored.Request == request && producer == request.ProducerID &&
					row.Status == models.ExecutorRunningStatusStopped && row.ResumeToken == "keep-this"
			default:
				acked <- false
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("receipt reconciliation issued %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	host, rawPort, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(rawPort)
	require.NoError(t, err)
	log := newTestLogger()
	runtime := NewStandaloneExecutor(agentctl.NewControlClient(host, port, log), host, port, log)
	manager, _ := newRuntimeSelectionManager(t, runtime)
	manager.SetExecutorRunningWriter(repo)
	manager.backgroundWorkProducerDisposed = func(ctx context.Context, sessionID, producer string) error {
		death <- producer
		if !rotate {
			return nil
		}
		replacement, err := repo.GetExecutorRunningBySessionID(ctx, sessionID)
		if err != nil {
			return err
		}
		replacement.AgentExecutionID = "replacement"
		replacement.Metadata = nil
		return repo.UpsertExecutorRunning(ctx, replacement)
	}
	require.NoError(t, manager.Start(ctx))
	if rotate {
		require.Empty(t, acked, "startup acknowledged a receipt without committing its disposition")
		row, err := repo.GetExecutorRunningBySessionID(ctx, "session")
		require.NoError(t, err)
		require.Equal(t, "replacement", row.AgentExecutionID)
		require.Equal(t, models.ExecutorRunningStatusRunning, row.Status)
		require.False(t, HasPersistedExecutionTeardown(row), "old proof was applied to the replacement")
		return
	}
	select {
	case exactAndCommitted := <-acked:
		require.True(t, exactAndCommitted, "receipt ACK preceded exact durable termination")
	default:
		t.Fatal("startup did not resolve the retained disposal receipt")
	}
}

func TestDetachedStandaloneDeletionRetriesExactDisposal(t *testing.T) {
	ctx := t.Context()
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "task", Title: "Delete detached owner"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: "session", TaskID: "task"}))
	require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		SessionID: "session", TaskID: "task", AgentExecutionID: "execution", Runtime: executor.NameStandalone,
		Status: models.ExecutorRunningStatusRunning, Metadata: map[string]interface{}{metadataAgentctlProducerID: "producer"},
	}))
	backend := &MockExecutor{name: executor.NameStandalone}
	manager, _ := newRuntimeSelectionManager(t, backend)
	manager.SetExecutorRunningWriter(repo)
	var dead string
	manager.backgroundWorkProducerDisposed = func(_ context.Context, _, producer string) error {
		dead = producer
		return nil
	}
	session, err := repo.GetTaskSession(ctx, "session")
	require.NoError(t, err)
	ctx = WithSessionDeletionIdentity(ctx, session)
	for range 2 {
		require.ErrorIs(t, manager.StopAgentWithReason(ctx, "execution", StopReasonSessionDeleted, true), ErrExecutionTeardownClosing)
	}
	require.Len(t, backend.stopInstanceCalls, 2)
	first, retry := backend.stopInstanceCalls[0], backend.stopInstanceCalls[1]
	require.Equal(t, first.teardownRequest, retry.teardownRequest)
	require.Equal(t, "producer", retry.teardownRequest.ProducerID)
	require.NotEmpty(t, retry.teardownRequest.AttemptID)
	require.Empty(t, dead, "runtime return without a receipt cannot fence the producer")
	require.NoError(t, retry.producerDisposed(ctx, "session", types.TeardownResult{
		InstanceID: "execution", TeardownRequest: retry.teardownRequest, State: types.TeardownDisposed, Reaped: true,
	}))
	require.Equal(t, "producer", dead)
	require.NoError(t, manager.StopAgentWithReason(ctx, "execution", StopReasonSessionDeleted, true))
	require.Len(t, backend.stopInstanceCalls, 2, "a committed receipt completes deletion without another stop")
}
