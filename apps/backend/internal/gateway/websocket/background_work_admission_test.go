package websocket

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/auth/authn"
	"github.com/kandev/kandev/internal/events"
	"github.com/kandev/kandev/internal/events/bus"
	"github.com/kandev/kandev/internal/task/models"
	sqliterepo "github.com/kandev/kandev/internal/task/repository/sqlite"
	"github.com/kandev/kandev/internal/task/service"
	"github.com/kandev/kandev/internal/testutil"
	ws "github.com/kandev/kandev/pkg/websocket"
)

const observationSession = "observation-session"

func TestBackgroundWorkAdmissionBindsQueuedFramesToExactRegistration(t *testing.T) {
	hub := newTestHub(t)
	a := models.BackgroundWorkSessionAccess{WorkspaceID: "workspace-a", TaskID: "task-a", QueueIncarnationID: "incarnation-a"}
	b := models.BackgroundWorkSessionAccess{WorkspaceID: "workspace-b", TaskID: "task-b", QueueIncarnationID: "incarnation-b"}
	current := a
	denialStarted, releaseDenial := make(chan struct{}), make(chan struct{})
	defer close(releaseDenial)
	var denyOldFanout atomic.Bool
	hub.setAuthPolicy(AuthPolicy{Subscriptions: SubscriptionAccessPolicy{
		Session: func(context.Context, string) error {
			if denyOldFanout.CompareAndSwap(true, false) {
				close(denialStarted)
				<-releaseDenial
				return errors.New("old session access revoked")
			}
			return nil
		},
		Observation: func(_ context.Context, _, expected string) (models.BackgroundWorkSessionAccess, error) {
			if expected != current.QueueIncarnationID {
				return models.BackgroundWorkSessionAccess{}, errors.New("no access to this session incarnation")
			}
			return current, nil
		},
	}})
	client := newTestClient("observation-client")
	client.hub = hub
	hub.subscribeToSession(client, observationSession, a)
	hub.focusSession(client, observationSession, a)
	publishTestObservation(t, hub, a.QueueIncarnationID)
	queuedA, ok := client.popNextReplaceable()
	require.True(t, ok, "authorized observation did not enter the typed queue")

	ordinary, err := ws.NewNotification(ws.ActionSessionMessageAdded, map[string]string{"session_id": observationSession})
	require.NoError(t, err)
	denyOldFanout.Store(true)
	fanoutDone := make(chan struct{})
	go func() {
		hub.BroadcastToSession(observationSession, ordinary)
		close(fanoutDone)
	}()
	select {
	case <-denialStarted:
	case <-time.After(wsTestTimeout):
		t.Fatal("old registration did not enter the fan-out authorization path")
	}

	current = b
	publishTestObservation(t, hub, a.QueueIncarnationID)
	_, ok = client.popNextReplaceable()
	require.False(t, ok, "lingering A registration queued a revoked observation")
	hub.subscribeToSession(client, observationSession, b)
	hub.focusSession(client, observationSession, b)
	releaseDenial <- struct{}{}
	select {
	case <-fanoutDone:
	case <-time.After(wsTestTimeout):
		t.Fatal("fan-out did not finish evicting the old registration")
	}
	hub.unfocusSession(client, observationSession, a.QueueIncarnationID)
	hub.unsubscribeFromSession(client, observationSession, b.QueueIncarnationID)
	publishTestObservation(t, hub, a.QueueIncarnationID)
	_, ok = client.popNextReplaceable()
	require.False(t, ok, "delayed A frame was queued for a B-only recipient")
	require.False(t, client.admitObservation(queuedA), "already-dequeued A frame was admitted after rotation")

	publishTestObservation(t, hub, b.QueueIncarnationID)
	queuedB, ok := client.popNextReplaceable()
	require.True(t, ok, "qualified eviction or A's unfocus removed B's focus-only registration")
	require.True(t, client.admitObservation(queuedB))
	hub.unfocusSession(client, observationSession, b.QueueIncarnationID)
	hub.focusSession(client, observationSession, b)
	require.False(t, client.admitObservation(queuedB), "new focus generation admitted an old frame of the same incarnation")
}

func TestBackgroundWorkAdmissionDoesNotHoldRevocationAcrossSocketWrite(t *testing.T) {
	ctx := context.Background()
	template := testutil.NewSQLiteTemplate(func(database *sqlx.DB) error {
		_, err := sqliterepo.NewWithDB(database, database, nil)
		return err
	})
	database, _ := template.Open(t)
	repo := sqliterepo.NewWithInitializedDB(database, database, nil)
	workspace := &models.Workspace{ID: "observation-workspace", Name: "Private", OwnerID: "owner"}
	task := &models.Task{ID: "observation-task", WorkspaceID: workspace.ID, Title: "Private work"}
	member := &models.WorkspaceMember{WorkspaceID: workspace.ID, UserID: "viewer", Role: "viewer"}
	require.NoError(t, repo.CreateWorkspace(ctx, workspace))
	require.NoError(t, repo.CreateTask(ctx, task))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: observationSession, TaskID: task.ID}))
	require.NoError(t, repo.UpsertWorkspaceMember(ctx, member))

	gate := &observationWriteGate{entered: make(chan struct{}), release: make(chan struct{})}
	conn := newConnectedClientWithListener(t, authn.Identity{UserID: member.UserID, Role: authn.RoleGuest}, func(listener net.Listener) net.Listener {
		return observationListener{Listener: listener, gate: gate}
	})
	defer close(gate.release)
	hub, client := conn.hub, conn.client
	tasks := service.NewService(service.Repos{Workspaces: repo, Tasks: repo, Sessions: repo}, nil, hub.logger, service.RepositoryDiscoveryConfig{})
	hub.setAuthPolicy(AuthPolicy{Subscriptions: SubscriptionAccessPolicy{
		Observation: tasks.AuthorizeBackgroundWorkSession,
	}})
	// The exact membership is already authorized before either publication.
	access, err := tasks.AuthorizeBackgroundWorkSession(client.dispatchContext(), observationSession, "")
	require.NoError(t, err)
	hub.subscribeToSession(client, observationSession, access)
	gate.armed.Store(true)
	publishTestObservation(t, hub, access.QueueIncarnationID)
	select {
	case <-gate.entered:
	case <-time.After(wsTestTimeout):
		t.Fatal("authorized observation did not reach the socket write")
	}
	publishTestObservation(t, hub, access.QueueIncarnationID)

	owner := authn.WithIdentity(ctx, authn.Identity{UserID: workspace.OwnerID, Role: authn.RoleMember})
	removed := make(chan error, 1)
	go func() { removed <- tasks.RemoveWorkspaceMember(owner, workspace.ID, member.UserID) }()
	select {
	case err := <-removed:
		require.NoError(t, err)
	case <-time.After(wsTestTimeout):
		t.Fatal("workspace member removal was blocked by socket I/O")
	}

	const markerAction = "test.observation.flush"
	marker, err := ws.NewNotification(markerAction, nil)
	require.NoError(t, err)
	markerData, err := json.Marshal(marker)
	require.NoError(t, err)
	require.True(t, client.sendNotificationFrame(outboundNotification{data: markerData, action: markerAction, sessionID: observationSession}))
	gate.release <- struct{}{}

	require.NoError(t, conn.browser.SetReadDeadline(time.Now().Add(wsTestTimeout)))
	for _, expected := range []string{ws.ActionSessionBackgroundWorkUpdated, markerAction} {
		_, data, err := conn.browser.ReadMessage()
		require.NoError(t, err)
		var frame ws.Message
		require.NoError(t, json.Unmarshal(data, &frame))
		require.Equal(t, expected, frame.Action)
	}
}

type observationWriteGate struct {
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

type observationListener struct {
	net.Listener
	gate *observationWriteGate
}

func (l observationListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return observationConnection{Conn: conn, gate: l.gate}, nil
}

type observationConnection struct {
	net.Conn
	gate *observationWriteGate
}

func (c observationConnection) Write(data []byte) (int, error) {
	if c.gate.armed.Swap(false) {
		close(c.gate.entered)
		<-c.gate.release
	}
	return c.Conn.Write(data)
}

func publishTestObservation(t *testing.T, hub *Hub, incarnation string) {
	t.Helper()
	eventsBus := bus.NewMemoryEventBus(hub.logger)
	broadcaster := &SessionStreamBroadcaster{hub: hub, logger: hub.logger}
	broadcaster.subscribe(eventsBus, events.BuildBackgroundWorkUpdatedWildcardSubject(), ws.ActionSessionBackgroundWorkUpdated)
	defer broadcaster.Close()
	obs := &streams.WorkloadRunObservation{SessionID: observationSession, WorkID: "private-job", QueueIncarnationID: incarnation}
	require.NoError(t, eventsBus.Publish(context.Background(), events.BuildBackgroundWorkUpdatedSubject(observationSession), bus.NewEvent(events.BackgroundWorkUpdated, "test", obs)))
}
