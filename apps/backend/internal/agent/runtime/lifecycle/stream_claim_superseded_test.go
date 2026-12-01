package lifecycle

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/task/models"
	v1 "github.com/kandev/kandev/pkg/api/v1"
)

// stalledCursorRepository holds the reconnect preflight inside its replay
// cursor read until the test releases it.
type stalledCursorRepository struct {
	AgentDeliveryRepository
	entered chan struct{}
	release chan struct{}
	err     error
}

func (r *stalledCursorRepository) GetAgentDeliveryCursor(context.Context, string) (*models.AgentDeliveryCursor, error) {
	close(r.entered)
	<-r.release
	return nil, r.err
}

// A reconnect whose preflight stalls while a newer claim installs the current
// stream must end quietly: it neither dials nor closes the current socket,
// and records no stream failure.
func TestSupersededReconnectClaimLeavesCurrentStreamOpen(t *testing.T) {
	mgr := newTestManager(t)
	mock := newRestartMockAgentctlServer(t, false, false)
	client := createTestClient(t, mock.server.URL)
	t.Cleanup(client.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	exec := &AgentExecution{
		ID: "exec-stale-claim", TaskID: "task-1", SessionID: "session-1", AgentProfileID: "profile-1",
		ACPSessionID: "native-1", Status: v1.AgentStatusRunning, WorkspacePath: "/workspace",
		sessionInitialized: true, agentctl: client, promptDoneCh: make(chan PromptCompletionSignal, 1),
	}
	require.NoError(t, mgr.executionStore.Add(exec))
	repo := &stalledCursorRepository{
		entered: make(chan struct{}), release: make(chan struct{}), err: errors.New("delayed cursor refusal"),
	}
	mgr.streamManager.setAgentDeliveryRepository(repo)

	ready := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		mgr.streamManager.connectUpdatesStream(exec, ready)
	}()
	select {
	case <-repo.entered:
	case <-ctx.Done():
		t.Fatal("stale reconnect never reached its preflight")
	}

	// The newer claim reserves its generation and installs the current stream.
	_, err := mgr.streamManager.beginInspectionReconnect(ctx, exec, nil, 0)
	require.NoError(t, err)
	currentLost := make(chan error, 1)
	require.NoError(t, client.StreamUpdates(ctx, func(agentctl.AgentEvent) {}, nil, func(err error) { currentLost <- err }))

	close(repo.release)
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("superseded reconnect did not return")
	}
	select {
	case <-ready:
	default:
		t.Fatal("superseded reconnect left its ready gate open")
	}
	select {
	case err := <-currentLost:
		t.Fatalf("superseded reconnect closed the current stream: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	mock.mu.Lock()
	streams := mock.updateStreamCount
	mock.mu.Unlock()
	require.Equal(t, 1, streams, "the superseded claim must not dial")
	if failure := exec.deliveryStreamConnectError.Load(); failure != nil && failure.err != nil {
		t.Fatalf("a superseded claim recorded a stream failure: %v", failure.err)
	}
}

// refusingTransitionRepository refuses every transport-loss transition, as a
// locked or failing database would.
type refusingTransitionRepository struct {
	AgentDeliveryRepository
	attempts atomic.Int32
}

func (r *refusingTransitionRepository) CommitBackgroundWorkAttachBoundary(
	context.Context, models.BackgroundWorkAttachBoundary,
) (bool, error) {
	return false, errors.New("database is locked")
}

func (r *refusingTransitionRepository) BeginBackgroundWorkProducerTransportLoss(
	context.Context, string, string, uint64,
) ([]*models.BackgroundWorkload, error) {
	r.attempts.Add(1)
	return nil, errors.New("database is locked")
}

// A reconnect whose transport-loss transition is refused indefinitely must
// not hold the agentctl client lease meanwhile: Stop, Delete, and a client
// replacement take its write side. Once a newer claim exists, the refused
// claim ends without dialing.
func TestRefusedTransportLossDoesNotHoldClientAgainstStop(t *testing.T) {
	mgr := newTestManager(t)
	mock := newRestartMockAgentctlServer(t, false, false)
	client := createTestClient(t, mock.server.URL)
	t.Cleanup(client.Close)
	exec := &AgentExecution{
		ID: "exec-refused-transition", TaskID: "task-1", SessionID: "session-1", AgentProfileID: "profile-1",
		ACPSessionID: "native-1", Status: v1.AgentStatusRunning, WorkspacePath: "/workspace",
		sessionInitialized: true, agentctl: client, promptDoneCh: make(chan PromptCompletionSignal, 1),
	}
	exec.inspectionProducer.Store(&inspectionAttachmentOwner{producerID: "producer-1", generation: 1})
	require.NoError(t, mgr.executionStore.Add(exec))
	repo := &refusingTransitionRepository{}
	mgr.streamManager.setAgentDeliveryRepository(repo)

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		mgr.streamManager.connectUpdatesStream(exec, nil)
	}()
	require.Eventually(t, func() bool { return repo.attempts.Load() > 0 }, 5*time.Second, 5*time.Millisecond)

	locked := make(chan struct{})
	go func() {
		exec.agentctlLifecycleMu.Lock()
		close(locked)
		exec.agentctlLifecycleMu.Unlock()
	}()
	select {
	case <-locked:
	case <-time.After(2 * time.Second):
		t.Fatal("a refused transport-loss transition holds the client lease against Stop")
	}

	exec.inspectionReconnect.Add(1)
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("the superseded reconnect kept retrying its refused transition")
	}
	mock.mu.Lock()
	streams := mock.updateStreamCount
	mock.mu.Unlock()
	require.Zero(t, streams, "the superseded reconnect must not dial")
}
