package lifecycle

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

const (
	crashSessionID   = "session"
	crashIncarnation = "incarnation"
	crashStreamID    = crashIncarnation + ":g1"
	crashNativeID    = "native-1"
	crashProducerID  = "producer-a"
	crashAttachEpoch = 4
)

// heldBoundaryRepository holds the attach boundary write until its context
// ends when hold is set; otherwise it commits through SQLite.
type heldBoundaryRepository struct {
	*tasksqlite.Repository
	hold      bool
	attempted chan struct{}
}

func (r *heldBoundaryRepository) CommitBackgroundWorkAttachBoundary(
	ctx context.Context, boundary models.BackgroundWorkAttachBoundary,
) (bool, error) {
	select {
	case r.attempted <- struct{}{}:
	default:
	}
	if r.hold {
		<-ctx.Done()
		return false, ctx.Err()
	}
	return r.Repository.CommitBackgroundWorkAttachBoundary(ctx, boundary)
}

type delayedFirstBoundaryRepository struct {
	*tasksqlite.Repository
	started          chan struct{}
	release          chan struct{}
	written          chan struct{}
	cancelled        chan struct{}
	commitBeforeWait bool
}

func (r *delayedFirstBoundaryRepository) CommitBackgroundWorkAttachBoundary(
	ctx context.Context, boundary models.BackgroundWorkAttachBoundary,
) (bool, error) {
	stop := context.AfterFunc(ctx, func() { close(r.cancelled) })
	defer stop()
	if r.commitBeforeWait {
		committed, err := r.Repository.CommitBackgroundWorkAttachBoundary(ctx, boundary)
		close(r.started)
		<-r.release
		close(r.written)
		return committed, err
	}
	close(r.started)
	defer close(r.written)
	<-r.release
	// Model an already submitted write whose completion cannot be cancelled.
	return r.Repository.CommitBackgroundWorkAttachBoundary(context.WithoutCancel(ctx), boundary)
}

// attachCrashPeer is an agentctl peer with one retained inspection event at
// sequence 1. While live, it sends the attach handshake and that event on the
// socket; the HTTP descriptor reports the journal high-water at the time.
type attachCrashPeer struct {
	t             *testing.T
	database      *sqlx.DB
	event         journal.Event
	highWater     atomic.Uint64
	firstRetained uint64
	disconnect    chan struct{}
	acks          chan uint64
	// ackBeforeProjection records an ACK that arrived ahead of SQL projection.
	ackBeforeProjection atomic.Bool
	closeOnce           sync.Once
	client              *agentctl.Client
	beforeDescriptor    func(context.Context)
	streamHandler       http.HandlerFunc
}

func newAttachCrashPeer(t *testing.T, database *sqlx.DB) *attachCrashPeer {
	t.Helper()
	event := inspectionAgentEvent()
	event.DeliveryStreamID, event.DeliverySequence = crashStreamID, 1
	event.DeliveryIncarnationID, event.DeliveryHarnessGeneration = crashIncarnation, 1
	event.SessionID = crashSessionID
	event.BackgroundWork.ProducerID, event.BackgroundWork.AttachEpoch = crashProducerID, crashAttachEpoch
	payload, err := json.Marshal(event)
	require.NoError(t, err)
	peer := &attachCrashPeer{
		t: t, database: database, disconnect: make(chan struct{}), acks: make(chan uint64, 4),
		event: journal.Event{
			SessionID: crashSessionID, IncarnationID: crashIncarnation, HarnessGeneration: 1, StreamID: crashStreamID,
			Sequence: 1, Type: streams.EventTypeBackgroundWorkUpdated, Payload: payload,
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/delivery", func(w http.ResponseWriter, r *http.Request) {
		if peer.beforeDescriptor != nil {
			peer.beforeDescriptor(r.Context())
		}
		_ = json.NewEncoder(w).Encode(peer.descriptor())
	})
	mux.HandleFunc("/api/v1/agent/delivery/stream", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"events": []journal.Event{peer.event}, "stream": peer.descriptor().Stream})
	})
	mux.HandleFunc("/api/v1/agent/delivery/stream/ack", peer.acknowledge)
	mux.HandleFunc("/api/v1/agent/stream", peer.serveStream)
	server := httptest.NewServer(mux)
	address, err := url.Parse(server.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(address.Port())
	require.NoError(t, err)
	peer.client = agentctl.NewClient(address.Hostname(), port, newTestLogger())
	t.Cleanup(func() {
		peer.drop()
		peer.client.Close()
		server.Close()
	})
	return peer
}

func (p *attachCrashPeer) descriptor() *agentctl.DeliveryStatus {
	highWater := p.highWater.Load()
	firstRetained := p.firstRetained
	if firstRetained == 0 {
		firstRetained = 1
	}
	return &agentctl.DeliveryStatus{
		StorageCapability: journal.StorageCapability{Version: journal.CurrentProtocolVersion, Durable: true},
		SessionID:         crashSessionID, IncarnationID: crashIncarnation, HarnessGeneration: 1, StreamID: crashStreamID,
		ProcessManagerID: crashProducerID,
		Stream: &journal.Stream{
			SessionID: crashSessionID, IncarnationID: crashIncarnation, HarnessGeneration: 1, StreamID: crashStreamID,
			HighWater: highWater, FirstRetained: firstRetained, Acknowledged: firstRetained - 1,
		},
	}
}

func (p *attachCrashPeer) acknowledge(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Sequence uint64 `json:"sequence"`
	}
	_ = json.NewDecoder(r.Body).Decode(&request)
	var projected int64
	if err := p.database.Get(&projected, `SELECT COALESCE(MAX(projected_sequence), 0) FROM agent_delivery_cursors WHERE stream_id = ?`, crashStreamID); err != nil || projected < int64(request.Sequence) {
		p.ackBeforeProjection.Store(true)
	}
	p.acks <- request.Sequence
	w.WriteHeader(http.StatusNoContent)
}

func (p *attachCrashPeer) serveStream(w http.ResponseWriter, r *http.Request) {
	if p.streamHandler != nil {
		p.streamHandler(w, r)
		return
	}
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, http.Header{streams.InspectionAttachHeader: {"1"}})
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	if conn.WriteJSON(streams.InspectionAttach{Epoch: crashAttachEpoch, ProducerID: crashProducerID}) != nil {
		return
	}
	var live agentctl.AgentEvent
	if json.Unmarshal(p.event.Payload, &live) != nil || conn.WriteJSON(live) != nil {
		return
	}
	<-p.disconnect
}

func (p *attachCrashPeer) drop() { p.closeOnce.Do(func() { close(p.disconnect) }) }

func newAttachCrashStore(t *testing.T) (*tasksqlite.Repository, *sqlx.DB) {
	t.Helper()
	ctx := context.Background()
	repo, database := runOwnerTestRepository(t)
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "task", Title: "Attach crash"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: crashSessionID, TaskID: "task", QueueIncarnationID: crashIncarnation}))
	require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		SessionID: crashSessionID, TaskID: "task", AgentExecutionID: "execution", ResumeToken: crashNativeID,
		Status: models.ExecutorRunningStatusRunning,
	}))
	require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, &models.HarnessSessionGeneration{
		SessionID: crashSessionID, IncarnationID: crashIncarnation, Generation: 1, NativeSessionID: crashNativeID,
		CreationReason: "native_started",
	}))
	return repo, database
}

func attachCrashExecution(client *agentctl.Client) *AgentExecution {
	return &AgentExecution{
		ID: "execution", TaskID: "task", SessionID: crashSessionID, ACPSessionID: crashNativeID,
		DeliveryMode: DurableDeliveryV1, DeliveryStreamID: crashStreamID, DeliveryIncarnationID: crashIncarnation,
		DeliveryHarnessGeneration: 1, agentctl: client,
	}
}

func requireNoInboxReceipt(t *testing.T, database *sqlx.DB, msg string) {
	t.Helper()
	var inbox, cursors int
	require.NoError(t, database.Get(&inbox, `SELECT COUNT(*) FROM agent_delivery_inbox`))
	require.NoError(t, database.Get(&cursors, `SELECT COUNT(*) FROM agent_delivery_cursors WHERE received_sequence > 0 OR projected_sequence > 0`))
	require.Zero(t, inbox, msg)
	require.Zero(t, cursors, msg)
}

// connectAttachCrashStream runs the live stream against the peer and waits
// for the boundary write. It returns a wait for the stream to finish.
func connectAttachCrashStream(t *testing.T, store *heldBoundaryRepository, peer *attachCrashPeer) func() {
	t.Helper()
	sm := NewStreamManager(newTestLogger(), StreamCallbacks{}, nil, nil)
	sm.setAgentDeliveryRepository(store)
	finished := make(chan struct{})
	go func() {
		sm.connectUpdatesStream(attachCrashExecution(peer.client), nil)
		close(finished)
	}()
	select {
	case <-store.attempted:
	case <-time.After(20 * time.Second):
		t.Fatal("the live stream never reached the attach boundary")
	}
	return func() {
		peer.drop()
		sm.Wait()
		<-finished
	}
}

// The attach boundary write is held while one sequenced inspection event E is
// buffered behind the handshake. Before and after the peer disconnects,
// nothing is received, the SQL cursor does not move, and nothing is
// acknowledged. A restarted lifecycle then replays the retained journal over
// HTTP: E lands as a historical observation, the producer's attach epoch K is
// unchanged, and the ACK reaches the peer only after SQL projection.
func TestInspectionAttachCrashKeepsEventUnacknowledgedUntilHistoricalReplay(t *testing.T) {
	repo, database := newAttachCrashStore(t)
	peer := newAttachCrashPeer(t, database)
	store := &heldBoundaryRepository{Repository: repo, hold: true, attempted: make(chan struct{}, 1)}
	finish := connectAttachCrashStream(t, store, peer)
	// E is appended after the descriptor preflight and reaches the socket.
	peer.highWater.Store(1)
	time.Sleep(readerQueueSettle)
	requireNoInboxReceipt(t, database, "the held boundary let E reach SQL")
	require.Empty(t, peer.acks, "the held boundary acknowledged E")
	finish()
	requireNoInboxReceipt(t, database, "the crashed attachment left E in SQL")
	require.Empty(t, peer.acks, "the crashed attachment acknowledged E")

	ctx := t.Context()
	restarted := NewStreamManager(newTestLogger(), StreamCallbacks{}, nil, nil)
	restarted.setAgentDeliveryRepository(repo)
	t.Cleanup(restarted.Wait)
	execution := attachCrashExecution(peer.client)
	execution.DeliveryDescriptor = peer.descriptor()
	require.NoError(t, restarted.ReplayRecoveredDelivery(ctx, execution))

	effect, err := repo.GetAgentDeliveryEffect(ctx, models.BackgroundWorkObservationEffectKey(crashStreamID, 1))
	require.NoError(t, err)
	require.Equal(t, models.BackgroundWorkObservationArrivalHistorical, effect.Outcome)
	owner, err := repo.GetBackgroundWorkProducer(ctx, crashSessionID, crashProducerID)
	require.NoError(t, err)
	require.True(t, owner == nil || owner.LastEpoch == 0, "HTTP replay established K = %d", owner.LastEpoch)
	select {
	case sequence := <-peer.acks:
		require.EqualValues(t, 1, sequence)
	case <-time.After(10 * time.Second):
		t.Fatal("the replayed event was never acknowledged")
	}
	require.False(t, peer.ackBeforeProjection.Load(), "the ACK reached the peer before SQL projection")
}

// Positive control for the live barrier: with the same peer and frames, a
// committed boundary lets E be received and acknowledged on the live stream.
func TestInspectionAttachCommittedBoundaryReceivesAndAcknowledgesEvent(t *testing.T) {
	repo, database := newAttachCrashStore(t)
	peer := newAttachCrashPeer(t, database)
	peer.highWater.Store(0)
	store := &heldBoundaryRepository{Repository: repo, attempted: make(chan struct{}, 1)}
	finish := connectAttachCrashStream(t, store, peer)
	defer finish()
	peer.highWater.Store(1)
	select {
	case sequence := <-peer.acks:
		require.EqualValues(t, 1, sequence)
	case <-time.After(10 * time.Second):
		t.Fatal("a committed boundary never acknowledged the live event")
	}
	require.False(t, peer.ackBeforeProjection.Load(), "the ACK reached the peer before SQL projection")
	effect, err := repo.GetAgentDeliveryEffect(t.Context(), models.BackgroundWorkObservationEffectKey(crashStreamID, 1))
	require.NoError(t, err)
	require.Equal(t, models.BackgroundWorkObservationArrivalLive, effect.Outcome)
}

func TestInspectionAttachSupersededWhileSuccessorInPreflight(t *testing.T) {
	t.Run("SQL write follows reservation", func(t *testing.T) { testSupersededFirstInspectionAttach(t, false) })
	t.Run("SQL success returns after reservation", func(t *testing.T) { testSupersededFirstInspectionAttach(t, true) })
}

func testSupersededFirstInspectionAttach(t *testing.T, commitBeforeWait bool) {
	t.Helper()
	repo, database := newAttachCrashStore(t)
	peer := newAttachCrashPeer(t, database)
	preflight := make(chan struct{})
	var descriptors atomic.Int32
	peer.beforeDescriptor = func(ctx context.Context) {
		if descriptors.Add(1) == 2 {
			close(preflight)
			<-ctx.Done()
		}
	}
	store := &delayedFirstBoundaryRepository{
		Repository: repo, started: make(chan struct{}), release: make(chan struct{}), written: make(chan struct{}),
		cancelled: make(chan struct{}), commitBeforeWait: commitBeforeWait,
	}
	sm := NewStreamManager(newTestLogger(), StreamCallbacks{}, nil, nil)
	sm.setAgentDeliveryRepository(store)
	execution := attachCrashExecution(peer.client)
	release := sync.OnceFunc(func() { close(store.release) })
	t.Cleanup(func() {
		release()
		peer.drop()
		sm.Wait()
	})
	require.True(t, sm.start(func() { sm.connectUpdatesStream(execution, nil) }))
	waitInspectionAttachSignal(t, store.started)
	peer.highWater.Store(1)
	require.Eventually(t, func() bool {
		stage, ok := peer.client.UpdateStreamStage()
		return ok && stage.ReadCount >= 1
	}, 5*time.Second, 5*time.Millisecond, "first socket did not read the inspection event")

	require.True(t, sm.start(func() { sm.connectUpdatesStream(execution, nil) }))
	waitInspectionAttachSignal(t, preflight)
	waitInspectionAttachSignal(t, store.cancelled)
	release()
	waitInspectionAttachSignal(t, store.written)
	require.Eventually(t, func() bool {
		stage, ok := peer.client.UpdateStreamStage()
		return !ok || !stage.Connected || len(peer.acks) != 0
	}, 5*time.Second, 5*time.Millisecond, "first socket neither closed nor dispatched")
	requireNoInboxReceipt(t, database, "superseded first socket wrote a receipt or advanced delivery cursors")
	require.Empty(t, peer.acks, "superseded first socket acknowledged the event")
	owner, err := repo.GetBackgroundWorkProducer(t.Context(), crashSessionID, crashProducerID)
	require.NoError(t, err)
	require.NotNil(t, owner)
	require.EqualValues(t, 1, owner.BoundaryPending)
	var expectedEpoch uint64
	if commitBeforeWait {
		expectedEpoch = crashAttachEpoch
	}
	require.Equal(t, expectedEpoch, owner.LastEpoch, "transport loss must preserve only an already committed epoch")
}

func TestCurrentInspectionStreamRecoversAfterLateOldServerAttach(t *testing.T) {
	repo, database := newAttachCrashStore(t)
	peer := newAttachCrashPeer(t, database)
	sm := NewStreamManager(newTestLogger(), StreamCallbacks{}, nil, nil)
	sm.setAgentDeliveryRepository(repo)
	execution := attachCrashExecution(peer.client)
	first, lateAttach, emit, replay := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	oldAttached := make(chan struct{})
	deliverReplay := make(chan struct{})
	var epoch atomic.Uint64
	epoch.Store(crashAttachEpoch)
	unblockOld := sync.OnceFunc(func() { close(lateAttach) })
	unblockCurrent := sync.OnceFunc(func() { close(emit) })
	unblockReplay := sync.OnceFunc(func() { close(deliverReplay) })
	t.Cleanup(func() {
		unblockOld()
		unblockCurrent()
		unblockReplay()
		peer.drop()
		sm.Wait()
	})
	var sockets atomic.Uint64
	peer.streamHandler = func(w http.ResponseWriter, r *http.Request) {
		switch sockets.Add(1) {
		case 1:
			conn, err := (&websocket.Upgrader{}).Upgrade(w, r, http.Header{streams.InspectionAttachHeader: {"1"}})
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = conn.Close() }()
			close(first)
			<-lateAttach
			next := epoch.Add(1)
			close(oldAttached)
			_ = conn.WriteJSON(streams.InspectionAttach{Epoch: next, ProducerID: crashProducerID})
		case 2:
			writeInspectionTestSocket(w, r, crashAttachEpoch, func(conn *websocket.Conn) {
				<-emit
				var live agentctl.AgentEvent
				_ = json.Unmarshal(peer.event.Payload, &live)
				live.BackgroundWork.AttachEpoch = epoch.Load()
				_ = conn.WriteJSON(live)
				<-peer.disconnect
			})
		case 3:
			if after := r.URL.Query().Get("after"); after != "" {
				t.Errorf("retry started after an unprojected frame: %q", after)
			}
			close(replay)
			<-deliverReplay
			writeInspectionTestSocket(w, r, crashAttachEpoch+2, func(conn *websocket.Conn) {
				var historical agentctl.AgentEvent
				_ = json.Unmarshal(peer.event.Payload, &historical)
				_ = conn.WriteJSON(historical)
				<-peer.disconnect
			})
		}
	}
	last := make(chan struct{})
	require.True(t, sm.start(func() { sm.connectUpdatesStream(execution, last) }))
	waitInspectionAttachSignal(t, first)
	require.True(t, sm.start(func() { sm.connectUpdatesStream(execution, nil) }))
	require.Eventually(t, func() bool {
		row, err := repo.GetBackgroundWorkProducer(t.Context(), crashSessionID, crashProducerID)
		return err == nil && row != nil && row.FreshEpoch == crashAttachEpoch
	}, 5*time.Second, 5*time.Millisecond)
	unblockOld()
	waitInspectionAttachSignal(t, oldAttached)
	waitInspectionAttachSignal(t, last)
	requireNoInboxReceipt(t, database, "the old socket wrote an inbox receipt")
	unblockCurrent()
	waitInspectionAttachSignal(t, replay)
	requireNoInboxReceipt(t, database, "the current socket received a frame under the wrong epoch")
	require.Empty(t, peer.acks)
	peer.highWater.Store(1)
	unblockReplay()
	select {
	case sequence := <-peer.acks:
		require.EqualValues(t, 1, sequence)
	case <-time.After(5 * time.Second):
		t.Fatal("the current owner did not ACK the replay")
	}
	effect, err := repo.GetAgentDeliveryEffect(t.Context(), models.BackgroundWorkObservationEffectKey(crashStreamID, 1))
	require.NoError(t, err)
	require.Equal(t, models.BackgroundWorkObservationArrivalHistorical, effect.Outcome)
	require.False(t, peer.ackBeforeProjection.Load())
}

func writeInspectionTestSocket(w http.ResponseWriter, r *http.Request, epoch uint64, send func(*websocket.Conn)) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, http.Header{streams.InspectionAttachHeader: {"1"}})
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	if conn.WriteJSON(streams.InspectionAttach{Epoch: epoch, ProducerID: crashProducerID}) == nil && send != nil {
		send(conn)
	}
}

func waitInspectionAttachSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatal("inspection attach did not reach its expected boundary")
	}
}

// readerQueueSettle gives the client reader time to queue the frame the peer
// already wrote; it models the reader schedule, not a race.
const readerQueueSettle = 100 * time.Millisecond
