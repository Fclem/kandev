package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/agentruntime"
	"github.com/kandev/kandev/internal/task/models"
	taskservice "github.com/kandev/kandev/internal/task/service"
)

// producerSettlerFake records fence installs and settlement pages.
type producerSettlerFake struct {
	effectApplier
	mu          sync.Mutex
	producer    *models.BackgroundWorkProducer
	fenceErrors int
	fences      int
	pages       []bool
}

func (f *producerSettlerFake) MarkBackgroundWorkProducersPendingOnStartup(context.Context) ([]streams.WorkloadRunObservation, error) {
	return nil, nil
}

func (f *producerSettlerFake) InstallBackgroundWorkOwnerFence(context.Context, string, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fenceErrors > 0 {
		f.fenceErrors--
		return errors.New("database is locked")
	}
	f.fences++
	return nil
}

func (f *producerSettlerFake) InstallBackgroundWorkOwnerFenceForIncarnation(ctx context.Context, sessionID, producerID, _ string) error {
	return f.InstallBackgroundWorkOwnerFence(ctx, sessionID, producerID)
}

func (f *producerSettlerFake) SettleBackgroundWorkProducerPage(context.Context, string, string) ([]streams.WorkloadRunObservation, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	more := len(f.pages) == 0
	f.pages = append(f.pages, more)
	return []streams.WorkloadRunObservation{{WorkID: "omp:a", State: streams.RunStateEnded}}, more, nil
}

func (f *producerSettlerFake) SettleBackgroundWorkProducerEffects(context.Context, string, string) ([]streams.WorkloadRunObservation, bool, error) {
	return nil, false, nil
}

func (f *producerSettlerFake) ListBackgroundWorkProducerCandidates(context.Context) ([]models.BackgroundWorkProducerRef, error) {
	return nil, nil
}

func (f *producerSettlerFake) GetBackgroundWorkProducer(context.Context, string, string) (*models.BackgroundWorkProducer, error) {
	return f.producer, nil
}

type producerProberFake struct {
	alive, dead bool
	err         error
}

func (p producerProberFake) ProbeBackgroundWorkProducer(context.Context, string, string) (bool, bool, error) {
	return p.alive, p.dead, p.err
}

// probingAgentManager is the session-level mock plus the exact-producer
// probe the lifecycle adapter provides.
type probingAgentManager struct {
	mockAgentManager
	prober backgroundWorkProducerProber
}

func (m *probingAgentManager) ProbeBackgroundWorkProducer(ctx context.Context, instanceID, producerID string) (bool, bool, error) {
	return m.prober.ProbeBackgroundWorkProducer(ctx, instanceID, producerID)
}

type heldProducerProbe struct {
	entered chan<- struct{}
	release <-chan struct{}
}

func (p heldProducerProbe) ProbeBackgroundWorkProducer(ctx context.Context, _, _ string) (bool, bool, error) {
	close(p.entered)
	select {
	case <-p.release:
		return true, false, nil
	case <-ctx.Done():
		return false, false, ctx.Err()
	}
}

func TestRecoveryAbsenceWinsHeldProducerProbe(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	svc := &Service{agentManager: &probingAgentManager{prober: heldProducerProbe{entered, release}}}
	ref := models.BackgroundWorkProducerRef{SessionID: "s", ProducerID: "a"}
	producer := &models.BackgroundWorkProducer{SessionID: "s", ProducerID: "a", InstanceID: "execution-a"}
	verdict := make(chan producerVerdict, 1)
	go func() { verdict <- svc.classifyBackgroundWorkProducer(t.Context(), ref, producer) }()
	<-entered
	svc.BackgroundWorkProducerInstanceResolved("s", "incarnation", "execution-a", "a", true)
	close(release)
	require.Equal(t, producerDead, <-verdict)
}

// A's verified Docker absence is evidence about producer A only. Producer B
// that later reuses the same instance ID answers its own probe and stays live.
func TestInstanceAbsenceDoesNotFenceSuccessorReusingInstanceID(t *testing.T) {
	svc := &Service{agentManager: &probingAgentManager{prober: producerProberFake{alive: true}}}
	svc.BackgroundWorkProducerInstanceResolved("s", "incarnation", "reused-execution", "a", true)
	a := models.BackgroundWorkProducerRef{SessionID: "s", ProducerID: "a"}
	b := models.BackgroundWorkProducerRef{SessionID: "s", ProducerID: "b"}
	require.Equal(t, producerDead, svc.classifyBackgroundWorkProducer(t.Context(), a,
		&models.BackgroundWorkProducer{SessionID: "s", ProducerID: "a", InstanceID: "reused-execution"}))
	require.Equal(t, producerAlive, svc.classifyBackgroundWorkProducer(t.Context(), b,
		&models.BackgroundWorkProducer{SessionID: "s", ProducerID: "b", InstanceID: "reused-execution"}))
}

func TestExactRuntimeAbsenceFencesBeforeFirstObservationAcrossRestart(t *testing.T) {
	const taskID, sessionID, incarnation, producerID = "task", "session", "incarnation", "absent-producer"
	ctx := t.Context()
	repo := setupTestRepo(t)
	seedSession(t, repo, taskID, sessionID, "step1", incarnation)
	require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, &models.HarnessSessionGeneration{
		SessionID: sessionID, IncarnationID: incarnation, Generation: 1, NativeSessionID: "native",
		CreationReason: "native_started",
	}))
	require.NoError(t, repo.CreateTaskEnvironment(ctx, &models.TaskEnvironment{
		ID: "environment", TaskID: taskID, ExecutorType: string(models.ExecutorTypeRemoteDocker),
		ExecutorID: "test-executor", WorkspacePath: "/workspace", Status: models.TaskEnvironmentStatusReady,
	}))
	require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		TaskID: taskID, SessionID: sessionID, AgentExecutionID: "disposed-container", Runtime: agentruntime.RuntimeRemoteDocker,
		Status: models.ExecutorRunningStatusRunning,
	}))
	owner, err := repo.GetExecutorRunningBySessionID(ctx, sessionID)
	require.NoError(t, err)
	require.NoError(t, repo.RepairExecutorRunningDeadIfOwnerCurrent(ctx, sessionID, owner.AgentExecutionID, owner.UpdatedAt,
		models.RemoteRecoveryOwnerLockIDs{
			TaskID: taskID, SessionID: sessionID, WorkspaceID: "ws1", EnvironmentID: "environment",
			EnvironmentOwnerTaskID: taskID, IncarnationID: incarnation, AbsentProducerID: producerID,
		}, func(context.Context) error { return nil }))

	taskSvc := taskservice.NewService(taskservice.Repos{BackgroundWork: repo}, nil, testLogger(), taskservice.RepositoryDiscoveryConfig{})
	// A restarted orchestrator has no memory of the absence and receives the
	// producer's first observation. SQL must adjudicate it as ended.
	restarted := createTestService(repo, newMockStepGetter(), newMockTaskRepo())
	restarted.backgroundWorkObserver = taskSvc
	obs := streams.WorkloadRunObservation{
		WorkID: "omp:late", RunID: "omp:late", Kind: streams.WorkloadKindShell, State: streams.RunStateRunning,
		ProducerID: producerID, NativeSessionID: "native", InspectionOnly: true, Revision: 1,
		RequiresCurrentNativeSession: true, AttachEpoch: 1,
	}
	payload, err := json.Marshal(streams.AgentEvent{Type: streams.EventTypeBackgroundWorkUpdated, BackgroundWork: &obs})
	require.NoError(t, err)
	event := &models.AgentDeliveryEvent{
		SessionID: sessionID, IncarnationID: incarnation, HarnessGeneration: 1, StreamID: "stream", Sequence: 1,
		EventType: streams.EventTypeBackgroundWorkUpdated, Payload: payload,
	}
	received, err := repo.ReceiveAgentDeliveryEvent(ctx, event, 0)
	require.NoError(t, err)
	require.True(t, received)
	pending, err := repo.ProjectInspectionDeliveryEvent(ctx, event, nil, models.InspectionAdmission{LiveNativeSessionID: "native"})
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, restarted.sweepBackgroundWorkObservations(ctx))
	work, err := repo.GetBackgroundWorkload(ctx, sessionID, obs.WorkID)
	require.NoError(t, err)
	require.NotNil(t, work)
	require.Equal(t, string(streams.RunStateEnded), work.State)
}

func TestHistoricalReceiptReleasesStartupProducerGateWithoutWebSocket(t *testing.T) {
	const taskID, sessionID, incarnation, producerID = "task", "session", "incarnation", "historical-producer"
	ctx := t.Context()
	repo := setupTestRepo(t)
	seedSession(t, repo, taskID, sessionID, "step1", incarnation)
	require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, &models.HarnessSessionGeneration{
		SessionID: sessionID, IncarnationID: incarnation, Generation: 1, NativeSessionID: "native", CreationReason: "native_started",
	}))
	_, err := repo.BeginBackgroundWorkProducerTransportLoss(ctx, sessionID, producerID, 2)
	require.NoError(t, err)
	obs := streams.WorkloadRunObservation{
		WorkID: "omp:historical", RunID: "omp:historical", Kind: streams.WorkloadKindShell, State: streams.RunStateRunning,
		ProducerID: producerID, NativeSessionID: "native", InspectionOnly: true, Revision: 1,
		RequiresCurrentNativeSession: true, AttachEpoch: 5,
	}
	payload, err := json.Marshal(streams.AgentEvent{Type: streams.EventTypeBackgroundWorkUpdated, BackgroundWork: &obs})
	require.NoError(t, err)
	event := &models.AgentDeliveryEvent{
		SessionID: sessionID, IncarnationID: incarnation, HarnessGeneration: 1, StreamID: "stream", Sequence: 1,
		EventType: streams.EventTypeBackgroundWorkUpdated, Payload: payload,
	}
	received, err := repo.ReceiveAgentDeliveryEvent(ctx, event, 0)
	require.NoError(t, err)
	require.True(t, received)
	pending, err := repo.ProjectInspectionDeliveryEvent(ctx, event, nil, models.InspectionAdmission{
		ProducerID: producerID, InstanceID: "retained-instance",
	})
	require.NoError(t, err)
	require.True(t, pending)

	probed := make(chan [2]string, 1)
	restarted := createTestServiceWithAgent(repo, newMockStepGetter(), newMockTaskRepo(), &probingAgentManager{
		prober: identityProducerProbe{observed: probed},
	})
	restarted.recoveryLifecycleCtx = ctx
	restarted.backgroundWorkObserver = taskservice.NewService(taskservice.Repos{BackgroundWork: repo}, nil, testLogger(), taskservice.RepositoryDiscoveryConfig{})
	t.Cleanup(restarted.stopBackgroundWorkSettleWorkers)
	require.NoError(t, restarted.prepareBackgroundWorkProducerSettlement(ctx))
	require.NoError(t, restarted.startBackgroundWorkProducerSettlement(ctx))
	select {
	case got := <-probed:
		require.Equal(t, [2]string{"retained-instance", producerID}, got)
	case <-time.After(5 * time.Second):
		t.Fatal("startup never probed the owner of the persisted historical receipt")
	}
	require.Eventually(t, func() bool { return !restarted.producerGates.gated(sessionID, producerID) }, 5*time.Second, 5*time.Millisecond)
	require.NoError(t, restarted.sweepBackgroundWorkObservations(ctx))
	work, err := repo.GetBackgroundWorkload(ctx, sessionID, obs.WorkID)
	require.NoError(t, err)
	require.NotNil(t, work)
	require.Equal(t, string(streams.RunStateUnknown), work.State, "historical evidence cannot restore live freshness")
	effect, err := repo.GetAgentDeliveryEffect(ctx, models.BackgroundWorkObservationEffectKey(event.StreamID, event.Sequence))
	require.NoError(t, err)
	require.Equal(t, models.DeliveryEffectCompleted, effect.State, "the historical observation must not pin the prefix")
}

type identityProducerProbe struct{ observed chan<- [2]string }

func (p identityProducerProbe) ProbeBackgroundWorkProducer(ctx context.Context, instanceID, producerID string) (bool, bool, error) {
	select {
	case p.observed <- [2]string{instanceID, producerID}:
		return true, false, nil
	case <-ctx.Done():
		return false, false, ctx.Err()
	}
}

type refusingAbsenceFence struct {
	*producerSettlerFake
	refused, release chan struct{}
	once             sync.Once
}

func (f *refusingAbsenceFence) InstallBackgroundWorkOwnerFenceForIncarnation(ctx context.Context, sessionID, producerID, _ string) error {
	refused := false
	f.once.Do(func() {
		close(f.refused)
		refused = true
	})
	if refused {
		return errors.New("database refused the absence fence")
	}
	select {
	case <-f.release:
		return f.InstallBackgroundWorkOwnerFence(ctx, sessionID, producerID)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestExactRuntimeAbsenceGatesFirstEffectWhileFenceWriteRefused(t *testing.T) {
	settler := &refusingAbsenceFence{
		producerSettlerFake: &producerSettlerFake{effectApplier: effectApplier{completed: make(map[models.BackgroundWorkObservationRef]bool)}},
		refused:             make(chan struct{}), release: make(chan struct{}),
	}
	svc, _ := newEffectService(t, &settler.effectApplier, "s")
	svc.backgroundWorkObserver = settler
	t.Cleanup(svc.stopBackgroundWorkSettleWorkers)
	svc.BackgroundWorkProducerInstanceResolved("s", "incarnation", "absent-execution", "a", true)
	select {
	case <-settler.refused:
	case <-time.After(5 * time.Second):
		t.Fatal("absence never attempted its fence write")
	}
	obs := streams.WorkloadRunObservation{WorkID: "omp:a", State: streams.RunStateRunning, InspectionOnly: true, ProducerID: "a"}
	require.NoError(t, svc.applyBackgroundWorkObservationEffect(t.Context(), obs, "task", "s",
		models.BackgroundWorkObservationRef{StreamID: "stream", Sequence: 1}))
	require.Empty(t, settler.applied, "first effect applied without the durable fence")
	close(settler.release)
	require.Eventually(t, func() bool {
		settler.mu.Lock()
		defer settler.mu.Unlock()
		return len(settler.pages) == 2
	}, 5*time.Second, 5*time.Millisecond)
}

// A positive probe lifts only the startup gate it was issued under; a death
// decision is never lifted by a probe, only by its committed fence.
func TestProducerGatesLiftOnlySameGenerationStartupGate(t *testing.T) {
	var gates producerGates
	ref := models.BackgroundWorkProducerRef{SessionID: "s", ProducerID: "a"}
	generation := gates.gate(ref, false)
	require.False(t, gates.liftAlive(ref, generation+1), "a probe from another decision generation lifted the gate")
	require.True(t, gates.gated("s", "a"))
	require.True(t, gates.liftAlive(ref, generation))
	require.False(t, gates.gated("s", "a"))

	deadGeneration := gates.gate(ref, true)
	require.False(t, gates.liftAlive(ref, deadGeneration), "a positive probe revived a dead producer")
	gates.liftFenced(ref)
	require.False(t, gates.gated("s", "a"))
}

// Verified death gates the producer, retries a refused fence write, then
// lifts the gate and settles every page; a gated producer's effects stay
// pending until then.
func TestProducerDeathFencesThenSettlesPages(t *testing.T) {
	settler := &producerSettlerFake{
		effectApplier: effectApplier{completed: map[models.BackgroundWorkObservationRef]bool{}},
		producer:      &models.BackgroundWorkProducer{SessionID: "s", ProducerID: "a", InstanceID: "execution-a"},
		fenceErrors:   1,
	}
	svc, published := newEffectService(t, &settler.effectApplier, "s")
	svc.backgroundWorkObserver = settler
	svc.agentManager = nil
	ref := models.BackgroundWorkProducerRef{SessionID: "s", ProducerID: "a"}

	svc.producerGates.gate(ref, true)
	obs := streams.WorkloadRunObservation{WorkID: "omp:a", State: streams.RunStateRunning, InspectionOnly: true, ProducerID: "a"}
	require.NoError(t, svc.applyBackgroundWorkObservationEffect(context.Background(), obs, "task", "s",
		models.BackgroundWorkObservationRef{StreamID: "stream", Sequence: 1}))
	require.Empty(t, settler.applied, "a gated producer's effect was applied")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	svc.fenceAndSettleBackgroundWorkProducer(ctx, ref, "")
	require.Equal(t, 1, settler.fences)
	require.Equal(t, []bool{true, false}, settler.pages, "settlement must continue until a short page")
	require.False(t, svc.producerGates.gated("s", "a"))
	require.Len(t, *published, 2)
}

// The exact producer's own probe decides: a live successor in the session
// says nothing about a producer its instance reports as different.
func TestClassifyProducerUsesItsOwnInstance(t *testing.T) {
	svc := &Service{logger: testLogger()}
	ref := models.BackgroundWorkProducerRef{SessionID: "s", ProducerID: "a"}
	producer := &models.BackgroundWorkProducer{SessionID: "s", ProducerID: "a", InstanceID: "execution-a"}

	svc.agentManager = nil
	require.Equal(t, producerInconclusive, svc.classifyBackgroundWorkProducer(context.Background(), ref, producer),
		"an untracked helper is not verified dead")

	withProbe := &Service{logger: testLogger()}
	withProbe.agentManager = &probingAgentManager{prober: producerProberFake{dead: true}}
	require.Equal(t, producerDead, withProbe.classifyBackgroundWorkProducer(context.Background(), ref, producer))
	withProbe.agentManager = &probingAgentManager{prober: producerProberFake{alive: true}}
	require.Equal(t, producerAlive, withProbe.classifyBackgroundWorkProducer(context.Background(), ref, producer))
	withProbe.agentManager = &probingAgentManager{prober: producerProberFake{err: errors.New("timeout")}}
	require.Equal(t, producerInconclusive, withProbe.classifyBackgroundWorkProducer(context.Background(), ref, producer))
}
