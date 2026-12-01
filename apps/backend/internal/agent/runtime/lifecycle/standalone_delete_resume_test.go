package lifecycle

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

// A backend restarts while a detached standalone DELETE is still closing at
// agentctl. Startup must resume that exact control disposal: every dispatch
// carries the persisted attempt, the receipt completes it without another
// restart, and the process stop/seal path never mints a replacement attempt.
func TestRestartedDetachedStandaloneDeletionResumesExactControlDisposal(t *testing.T) {
	ctx := t.Context()
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "task", Title: "Delete detached owner"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: "session", TaskID: "task"}))
	require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		SessionID: "session", TaskID: "task", AgentExecutionID: "execution", Runtime: executor.NameStandalone,
		Status: models.ExecutorRunningStatusRunning, Metadata: map[string]interface{}{metadataAgentctlProducerID: "producer"},
	}))
	var mu sync.Mutex
	var dispatched []types.TeardownRequest
	backend := &dispatchProbeExecutor{MockExecutor: &MockExecutor{name: executor.NameStandalone}}
	backend.onStop = func(instance *ExecutorInstance) {
		mu.Lock()
		dispatched = append(dispatched, instance.teardownRequest)
		second := len(dispatched) == 2
		mu.Unlock()
		if second && instance.producerDisposed != nil {
			require.NoError(t, instance.producerDisposed(context.Background(), "session", types.TeardownResult{
				InstanceID: "execution", TeardownRequest: instance.teardownRequest, State: types.TeardownDisposed, Reaped: true,
			}))
		}
	}
	manager, _ := newRuntimeSelectionManager(t, backend)
	manager.SetExecutorRunningWriter(repo)
	manager.backgroundWorkProducerDisposed = func(context.Context, string, string) error { return nil }
	session, err := repo.GetTaskSession(ctx, "session")
	require.NoError(t, err)
	row, err := repo.GetExecutorRunningBySessionID(ctx, "session")
	require.NoError(t, err)
	staged, attempt, err := manager.stageDetachedStandaloneTeardown(ctx, sessionDeletionIdentity{
		sessionID: session.ID, taskID: session.TaskID, incarnationID: session.QueueIncarnationID,
	}, row, StopReasonSessionDeleted, true)
	require.NoError(t, err)

	var processCalls sync.Map
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		processCalls.Store(r.URL.Path, true)
		http.NotFound(w, r)
	}))
	t.Cleanup(peer.Close)
	address, err := url.Parse(peer.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(address.Port())
	require.NoError(t, err)
	restored := &ExecutorInstance{
		InstanceID: "execution", TaskID: "task", SessionID: "session", RuntimeName: executor.NameStandalone,
		StandaloneInstanceID: "execution", Metadata: staged.Metadata, Client: agentctl.NewClient(address.Hostname(), port, newTestLogger()),
	}
	require.NoError(t, manager.restoreStandaloneExecutionTeardown(restored))

	require.Eventually(t, func() bool {
		current, err := repo.GetExecutorRunningBySessionID(ctx, "session")
		if err != nil {
			return false
		}
		stored, err := loadExecutionTeardown(current)
		return err == nil && stored != nil && stored.Disposed
	}, 10*time.Second, 50*time.Millisecond, "the resumed control disposal never completed")
	current, err := repo.GetExecutorRunningBySessionID(ctx, "session")
	require.NoError(t, err)
	stored, err := loadExecutionTeardown(current)
	require.NoError(t, err)
	require.Equal(t, attempt.Request, stored.Request, "startup replaced the dispatched attempt")
	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, dispatched)
	for _, request := range dispatched {
		require.Equal(t, attempt.disposalRequest(), request)
	}
	processCalls.Range(func(path, _ any) bool {
		t.Errorf("startup used the process stop path: %v", path)
		return true
	})
}

// detachedDisposalPeer returns its matching receipt only after the scripted
// initial responses have been exhausted.
type detachedDisposalPeer struct {
	*MockExecutor
	mu       sync.Mutex
	requests []types.TeardownRequest
	failures []error
}

func (b *detachedDisposalPeer) StopInstance(ctx context.Context, instance *ExecutorInstance, _ bool) error {
	b.mu.Lock()
	b.requests = append(b.requests, instance.teardownRequest)
	call := len(b.requests) - 1
	b.mu.Unlock()
	if call < len(b.failures) {
		return b.failures[call]
	}
	return instance.producerDisposed(ctx, instance.SessionID, types.TeardownResult{
		InstanceID: instance.InstanceID, TeardownRequest: instance.teardownRequest, State: types.TeardownDisposed, Reaped: true,
	})
}

type detachedDisposalReceiptStore struct {
	*tasksqlite.Repository
	refusal error
	refused atomic.Bool
}

func (s *detachedDisposalReceiptStore) CompleteExecutorRunningTeardownIfCurrent(ctx context.Context, row *models.ExecutorRunning) error {
	attempt, err := loadExecutionTeardown(row)
	if err != nil {
		return err
	}
	if attempt.Disposed && s.refusal != nil && s.refused.CompareAndSwap(false, true) {
		return s.refusal
	}
	return s.Repository.CompleteExecutorRunningTeardownIfCurrent(ctx, row)
}

// A detached standalone deletion whose control disposal is still closing when
// the request returns keeps moving: a manager-owned waiter re-dispatches the
// same persisted attempt until its receipt commits, with no restart and no
// further user request.
func TestDetachedStandaloneClosingDisposalContinuesWithoutRestart(t *testing.T) {
	testDetachedStandaloneDisposalWaiter(t, []error{ErrExecutionTeardownClosing}, nil)
}

func TestDetachedStandaloneDisposalSurvivesConsecutiveConnectionResets(t *testing.T) {
	reset := &url.Error{Op: http.MethodPost, URL: "http://loopback", Err: syscall.ECONNRESET}
	testDetachedStandaloneDisposalWaiter(t, []error{reset, reset}, nil)
}

func TestDetachedStandaloneDisposalRetriesRefusedReceipt(t *testing.T) {
	testDetachedStandaloneDisposalWaiter(t, []error{ErrExecutionTeardownClosing}, syscall.EBUSY)
}

func testDetachedStandaloneDisposalWaiter(t *testing.T, failures []error, receiptError error) {
	t.Helper()
	ctx := t.Context()
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "task", Title: "Delete detached owner"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: "session", TaskID: "task"}))
	require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		SessionID: "session", TaskID: "task", AgentExecutionID: "execution", Runtime: executor.NameStandalone,
		Status: models.ExecutorRunningStatusRunning, Metadata: map[string]interface{}{metadataAgentctlProducerID: "producer"},
	}))
	backend := &detachedDisposalPeer{MockExecutor: &MockExecutor{name: executor.NameStandalone}, failures: failures}
	manager, _ := newRuntimeSelectionManager(t, backend)
	manager.SetExecutorRunningWriter(&detachedDisposalReceiptStore{Repository: repo, refusal: receiptError})
	manager.backgroundWorkProducerDisposed = func(context.Context, string, string) error { return nil }
	session, err := repo.GetTaskSession(ctx, "session")
	require.NoError(t, err)
	require.ErrorIs(t, manager.StopAgentWithReason(WithSessionDeletionIdentity(ctx, session), "execution",
		StopReasonSessionDeleted, true), failures[0])

	require.Eventually(t, func() bool {
		row, err := repo.GetExecutorRunningBySessionID(ctx, "session")
		if err != nil {
			return false
		}
		attempt, err := loadExecutionTeardown(row)
		return err == nil && attempt != nil && attempt.Disposed
	}, 5*time.Second, 20*time.Millisecond, "the closing disposal was not continued after its request returned")
	backend.mu.Lock()
	defer backend.mu.Unlock()
	wantCalls := len(failures) + 1
	if receiptError != nil {
		wantCalls++
	}
	require.Len(t, backend.requests, wantCalls)
	for _, request := range backend.requests[1:] {
		require.Equal(t, backend.requests[0], request, "the continuation must re-dispatch the persisted attempt")
	}
}
