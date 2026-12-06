package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/server/process"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
	"github.com/stretchr/testify/require"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview37BackendRestartSealsHeldSubprocessStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	held, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var dispatched, destructive atomic.Int32
	reply := make(chan int, 1)
	peer := newReview36RestartPeer(t, true, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/agent/teardown/stop" || dispatched.Add(1) != 1 {
				next.ServeHTTP(w, r)
				return
			}
			close(held)
			<-release
			response := httptest.NewRecorder()
			next.ServeHTTP(response, r.WithContext(context.WithoutCancel(r.Context())))
			reply <- response.Code
		})
	})
	defer unblock()
	first, execution, repo := startReview37RestartExecution(t, ctx, peer)
	generation := peer.process.ProcessGeneration()
	requestCtx, stopRequest := context.WithCancel(ctx)
	defer stopRequest()
	result := make(chan error, 1)
	go func() { result <- first.RestartAgentProcess(requestCtx, execution.ID) }()
	select {
	case <-held:
	case <-ctx.Done():
		t.Fatal("restart did not reach the held agentctl route")
	}
	row, err := repo.GetExecutorRunningBySessionID(ctx, execution.SessionID)
	require.NoError(t, err)
	saved, err := loadRetainedRestart(row.Metadata)
	require.NoError(t, err)
	require.NotNil(t, saved, "the request must not reach agentctl before its exact intent commits")
	require.Equal(t, generation, saved.Request.ChildGeneration)
	require.False(t, saved.Admitted)
	stopRequest()
	require.ErrorIs(t, <-result, ErrExecutionTeardownClosing)
	execution.currentAgentCtlClient().Close()
	first.streamManager.Wait()

	runtime := review37RestartRecoveryRuntime(t, peer, &destructive)
	second, _ := newRuntimeSelectionManager(t, runtime)
	second.SetExecutorRunningWriter(repo)
	second.streamManager.setAgentDeliveryRepository(repo)
	t.Cleanup(func() { second.closeStopCh(); second.wg.Wait() })
	require.NoError(t, second.PrepareStartupRecovery(ctx))
	require.Error(t, second.RecoveryGuard().CheckLaunchAllowed(execution.SessionID))
	require.NoError(t, second.Start(ctx))
	receipt := review37ExactReceipt(t, peer)
	require.Equal(t, types.TeardownSealed, receipt.State)
	require.Equal(t, generation, receipt.ChildGeneration)
	unblock()
	select {
	case code := <-reply:
		require.Equal(t, http.StatusConflict, code)
	case <-ctx.Done():
		t.Fatal("held request did not reach agentctl after the seal")
	}
	require.Equal(t, process.StatusRunning, peer.process.Status())
	require.Equal(t, generation, peer.process.ProcessGeneration())
	require.EqualValues(t, 1, dispatched.Load())
	require.Zero(t, destructive.Load())
	// A duplicate delivery of the sealed request is harmless after a real
	// successor takes the same helper and advances its child generation.
	require.NoError(t, peer.process.Stop(ctx))
	require.NoError(t, peer.process.Start(ctx))
	successor := peer.process.ProcessGeneration()
	require.Greater(t, successor, generation)
	retry := createTestClient(t, peer.url)
	t.Cleanup(retry.Close)
	refusal, err := retry.StopGuarded(ctx, receipt.TeardownRequest)
	require.NoError(t, err)
	require.Equal(t, types.TeardownSealed, refusal.State)
	require.Equal(t, successor, peer.process.ProcessGeneration())
	require.Equal(t, process.StatusRunning, peer.process.Status())
}

func TestReview37BackendRestartResumesAdmittedClosingSubprocessStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var holdACK atomic.Bool
	var dispatched, destructive atomic.Int32
	acks := make(chan review38ReplayACK, 4)
	peer := newReview36RestartPeer(t, true, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/agent/teardown/stop":
				dispatched.Add(1)
			case "/api/v1/agent/delivery/stream/ack":
				if holdACK.Load() && r.Header.Get("X-Instance-ID") == "" {
					http.Error(w, "outgoing reader ACK unavailable", http.StatusServiceUnavailable)
					return
				}
				if r.Header.Get("X-Instance-ID") != "" {
					recordReview38ReplayACK(w, r, acks)
				}
			}
			next.ServeHTTP(w, r)
		})
	})
	first, execution, repo := startReview37RestartExecution(t, ctx, peer)
	require.NoError(t, peer.process.GetAdapter().Prompt(ctx, "run before restart", nil, 1))
	launch := waitReview36Observation(t, ctx, peer.journal, repo, false)
	holdACK.Store(true)
	require.ErrorIs(t, first.RestartAgentProcess(ctx, execution.ID), ErrExecutionTeardownClosing)
	var before types.TeardownResult
	require.Eventually(t, func() bool {
		before = review37ExactReceipt(t, peer)
		return before.State == types.TeardownClosing
	}, time.Second, time.Millisecond)
	require.True(t, before.Reaped)
	require.False(t, before.FlushComplete)
	execution.currentAgentCtlClient().Close()
	first.streamManager.Wait()

	runtime := review37RestartRecoveryRuntime(t, peer, &destructive)
	second, _ := newRuntimeSelectionManager(t, runtime)
	second.SetExecutorRunningWriter(repo)
	barrier := &review38RestartBarrier{Repository: repo}
	barrier.block.Store(true)
	second.streamManager.setAgentDeliveryRepository(barrier)
	t.Cleanup(func() { second.closeStopCh(); second.wg.Wait() })
	require.NoError(t, second.PrepareStartupRecovery(ctx))
	require.NoError(t, second.Start(ctx))
	require.Positive(t, barrier.calls.Load())
	require.Empty(t, acks, "failed durability barrier must send no replay ACK")
	row, err := repo.GetExecutorRunningBySessionID(ctx, execution.SessionID)
	require.NoError(t, err)
	require.True(t, hasRetainedRestart(row))
	require.Error(t, second.RecoveryGuard().CheckLaunchAllowed(execution.SessionID))
	stream, err := peer.journal.GetStream(ctx, crashStreamID)
	require.NoError(t, err)
	barrier.block.Store(false)
	require.Eventually(t, func() bool {
		row, err := repo.GetExecutorRunningBySessionID(ctx, execution.SessionID)
		return err == nil && row.Status == models.ExecutorRunningStatusStopped && !hasRetainedRestart(row)
	}, 8*time.Second, 25*time.Millisecond, "recovery must finish the exact acknowledged reap")
	after := review37ExactReceipt(t, peer)
	require.Equal(t, before.TeardownRequest, after.TeardownRequest)
	require.True(t, before.Deadline.Equal(after.Deadline))
	require.True(t, after.FlushComplete)
	require.Len(t, acks, 1)
	require.Equal(t, review38ReplayACK{StreamID: crashStreamID, Sequence: stream.HighWater}, <-acks)
	require.Greater(t, waitReview36Observation(t, ctx, peer.journal, repo, true), launch)
	require.Equal(t, process.StatusStopped, peer.process.Status())
	require.EqualValues(t, 1, dispatched.Load())
	require.Zero(t, destructive.Load())
	require.Zero(t, peer.legacyStops.Load())
}

type review38ReplayACK struct {
	StreamID string `json:"stream_id"`
	Sequence uint64 `json:"sequence"`
}

func recordReview38ReplayACK(w http.ResponseWriter, r *http.Request, seen chan<- review38ReplayACK) {
	var payload bytes.Buffer
	if _, err := payload.ReadFrom(r.Body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var body review38ReplayACK
	_ = json.Unmarshal(payload.Bytes(), &body)
	select {
	case seen <- body:
	default:
	}
	r.Body = io.NopCloser(&payload)
}

type review38RestartBarrier struct {
	*tasksqlite.Repository
	block atomic.Bool
	calls atomic.Int32
}

func (b *review38RestartBarrier) AwaitAgentDeliveryDurability(ctx context.Context) error {
	b.calls.Add(1)
	if b.block.Load() {
		return errors.New("injected restart delivery fsync failure")
	}
	return b.Repository.AwaitAgentDeliveryDurability(ctx)
}

func TestReview37MismatchedSuccessReceiptKeepsRestartFenced(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	peer := newReview36RestartPeer(t, true, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/agent/teardown/stop" {
				next.ServeHTTP(w, r)
				return
			}
			var request types.TeardownRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			request.ChildGeneration++
			_ = json.NewEncoder(w).Encode(types.TeardownResult{
				TeardownRequest: request, State: types.TeardownRetainedState, Reaped: true, FlushComplete: true,
			})
		})
	})
	mgr, execution, repo := startReview37RestartExecution(t, ctx, peer)
	require.ErrorIs(t, mgr.RestartAgentProcess(ctx, execution.ID), agentctl.ErrTeardownTargetMismatch)
	require.ErrorIs(t, execution.contextResetAdmissionError(), ErrExecutionTeardownClosing)
	row, err := repo.GetExecutorRunningBySessionID(ctx, execution.SessionID)
	require.NoError(t, err)
	require.True(t, hasRetainedRestart(row), "an unrelated success response cannot release the exact intent")
	require.Zero(t, peer.legacyStops.Load())
}

func review37RestartRecoveryRuntime(t *testing.T, peer *review36RestartPeer, destructive *atomic.Int32) *StandaloneExecutor {
	t.Helper()
	_, rawPort, err := net.SplitHostPort(peer.url[len("http://"):])
	require.NoError(t, err)
	port, err := strconv.Atoi(rawPort)
	require.NoError(t, err)
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/api/v1/instances":
			_ = json.NewEncoder(w).Encode(agentctl.ControlInventory{GuardedDispose: true, Instances: []*agentctl.InstanceInfo{{
				ID: "execution", Port: port, TaskID: "task", SessionID: crashSessionID,
				QueueIncarnationID: crashIncarnation, ProviderSessionID: crashNativeID,
				Status: string(peer.process.Status()), TeardownInventory: peer.process.TeardownInventory(),
			}}})
		default:
			destructive.Add(1)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(control.Close)
	host, rawControlPort, err := net.SplitHostPort(control.Listener.Addr().String())
	require.NoError(t, err)
	controlPort, err := strconv.Atoi(rawControlPort)
	require.NoError(t, err)
	log := newTestLogger()
	return NewStandaloneExecutor(agentctl.NewControlClient(host, controlPort, log), host, controlPort, log)
}
