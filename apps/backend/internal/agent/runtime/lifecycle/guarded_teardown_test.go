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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
)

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
	require.NoError(t, manager.persistExecutorRunningResult(ctx, exec))
	done := make(chan error, 1)
	go func() { done <- manager.StopAgentWithReason(ctx, exec.ID, "", false) }()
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
