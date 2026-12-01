package lifecycle

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

type heldInspectionPreflight struct {
	*tasksqlite.Repository
	calls                      atomic.Int32
	entered, release, canceled chan struct{}
}

func (r *heldInspectionPreflight) ProjectInspectionDeliveryEvent(
	ctx context.Context, event *models.AgentDeliveryEvent, effect *models.AgentDeliveryEffect, admission models.InspectionAdmission,
) (bool, error) {
	if r.calls.Add(1) == 1 {
		stop := context.AfterFunc(ctx, func() { close(r.canceled) })
		defer stop()
		close(r.entered)
		<-r.release
		return false, errors.New("inspection storage refused the projection")
	}
	return r.Repository.ProjectInspectionDeliveryEvent(ctx, event, effect, admission)
}

func TestInspectionPreflightRetriesOnlyWhileItsClaimIsCurrent(t *testing.T) {
	t.Run("current refusal retries", func(t *testing.T) { testInspectionPreflightClaim(t, false) })
	t.Run("late refusal cannot displace successor", func(t *testing.T) { testInspectionPreflightClaim(t, true) })
}

func testInspectionPreflightClaim(t *testing.T, replace bool) {
	t.Helper()
	repo, database := newAttachCrashStore(t)
	peer := newAttachCrashPeer(t, database)
	peer.highWater.Store(1)
	peer.firstRetained = 2
	event := &models.AgentDeliveryEvent{
		SessionID: crashSessionID, IncarnationID: crashIncarnation, HarnessGeneration: 1, StreamID: crashStreamID,
		Sequence: 1, EventType: peer.event.Type, Payload: peer.event.Payload,
	}
	_, err := repo.ReceiveAgentDeliveryEvent(t.Context(), event, 1)
	require.NoError(t, err)
	dialed := make(chan string, 4)
	peer.streamHandler = func(w http.ResponseWriter, r *http.Request) {
		writeInspectionTestSocket(w, r, crashAttachEpoch, func(*websocket.Conn) {
			dialed <- r.URL.Query().Get("after")
			<-peer.disconnect
		})
	}
	store := &heldInspectionPreflight{Repository: repo, entered: make(chan struct{}), release: make(chan struct{}), canceled: make(chan struct{})}
	sm := NewStreamManager(newTestLogger(), StreamCallbacks{}, nil, nil)
	sm.setAgentDeliveryRepository(store)
	execution := attachCrashExecution(peer.client)
	release := sync.OnceFunc(func() { close(store.release) })
	t.Cleanup(func() { release(); peer.drop(); sm.Wait() })
	firstReady := make(chan struct{})
	require.True(t, sm.start(func() { sm.connectUpdatesStream(execution, firstReady) }))
	waitInspectionAttachSignal(t, store.entered)
	first := execution.inspectionReconnect.Load()
	unpinned := make(chan bool, 1)
	go func() {
		execution.agentctlLifecycleMu.Lock()
		stillInstalled := execution.currentAgentCtlClient() == peer.client
		execution.agentctlLifecycleMu.Unlock()
		unpinned <- stillInstalled
	}()
	select {
	case installed := <-unpinned:
		require.True(t, installed)
	case <-time.After(5 * time.Second):
		t.Fatal("blocked preflight held the client lifecycle lease")
	}
	if replace {
		secondReady := make(chan struct{})
		require.True(t, sm.start(func() { sm.connectUpdatesStream(execution, secondReady) }))
		waitInspectionAttachSignal(t, store.canceled)
		waitInspectionAttachSignal(t, secondReady)
	}
	release()
	waitInspectionAttachSignal(t, firstReady)
	select {
	case after := <-dialed:
		require.Equal(t, "1", after)
	case <-time.After(5 * time.Second):
		t.Fatal("no socket opened from the projected prefix")
	}
	if replace {
		require.Zero(t, execution.inspectionRetries.Load(), "stale preflight published an inspection retry")
		current := execution.inspectionReconnect.Load()
		// Simulate a retry already published by the predecessor before B won.
		sm.connectUpdatesStreamFromClaim(execution, nil, first)
		require.Equal(t, current, execution.inspectionReconnect.Load(), "the retry displaced its successor at reservation")
	}
	cursor, err := repo.GetAgentDeliveryCursor(t.Context(), crashStreamID)
	require.NoError(t, err)
	require.EqualValues(t, 1, cursor.ProjectedSequence)
	require.EqualValues(t, 2, store.calls.Load())
	require.NoError(t, execution.deliveryStreamFailureSnapshot())
}
