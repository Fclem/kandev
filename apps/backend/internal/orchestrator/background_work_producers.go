package orchestrator

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"

	agentruntime "github.com/kandev/kandev/internal/agent/runtime"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	runtimekind "github.com/kandev/kandev/internal/agentruntime"
	"github.com/kandev/kandev/internal/task/models"
)

// BackgroundWorkProducerSettler persists producer death fences and settles
// a dead producer's rows. The task service implements it.
type BackgroundWorkProducerSettler interface {
	MarkBackgroundWorkProducersPendingOnStartup(ctx context.Context) ([]streams.WorkloadRunObservation, error)
	InstallBackgroundWorkOwnerFence(ctx context.Context, sessionID, producerID string) error
	InstallBackgroundWorkOwnerFenceForIncarnation(ctx context.Context, sessionID, producerID, incarnationID string) error
	SettleBackgroundWorkProducerEffects(ctx context.Context, sessionID, producerID string) ([]streams.WorkloadRunObservation, bool, error)
	SettleBackgroundWorkProducerPage(ctx context.Context, sessionID, producerID string) ([]streams.WorkloadRunObservation, bool, error)
	ListBackgroundWorkProducerCandidates(ctx context.Context) ([]models.BackgroundWorkProducerRef, error)
	GetBackgroundWorkProducer(ctx context.Context, sessionID, producerID string) (*models.BackgroundWorkProducer, error)
}

// backgroundWorkProducerProber probes one exact producer through the agentctl
// instance that reported it.
type backgroundWorkProducerProber interface {
	ProbeBackgroundWorkProducer(ctx context.Context, instanceID, producerID string) (alive, dead bool, err error)
}

type retainedBackgroundWorkProducerProber interface {
	ProbeRetainedBackgroundWorkProducer(context.Context, *models.BackgroundWorkProducer) (alive, dead bool, err error)
}

type producerVerdict int

const (
	producerInconclusive producerVerdict = iota
	producerAlive
	producerDead
)

// producerGates holds the in-memory gate of every producer whose death is
// decided but whose fence has not committed, and of every producer startup
// settlement has not yet fenced or revalidated as live. Applicators leave a
// gated producer's pending effects untouched. Each gate carries the decision
// generation it was issued under; a positive probe lifts only a startup gate
// of its own generation, so a held probe never revives a dead producer.
type producerGates struct {
	mu             sync.Mutex
	gates          map[models.BackgroundWorkProducerRef]producerGate
	generation     uint64
	startupPending bool
}

type producerGate struct {
	generation uint64
	dead       bool
}

func (g *producerGates) gate(ref models.BackgroundWorkProducerRef, dead bool) uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gates == nil {
		g.gates = make(map[models.BackgroundWorkProducerRef]producerGate)
	}
	if existing, ok := g.gates[ref]; ok {
		existing.dead = existing.dead || dead
		g.gates[ref] = existing
		return existing.generation
	}
	g.generation++
	g.gates[ref] = producerGate{generation: g.generation, dead: dead}
	return g.generation
}

func (g *producerGates) beginProbe(ref models.BackgroundWorkProducerRef) uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gates == nil {
		g.gates = make(map[models.BackgroundWorkProducerRef]producerGate)
	}
	if g.gates[ref].dead {
		return 0
	}
	g.generation++
	g.gates[ref] = producerGate{generation: g.generation}
	return g.generation
}

func (g *producerGates) currentProbe(ref models.BackgroundWorkProducerRef, generation uint64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	gate := g.gates[ref]
	return generation != 0 && gate.generation == generation && !gate.dead
}

func (g *producerGates) decideProbeDeath(ref models.BackgroundWorkProducerRef, generation uint64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	gate := g.gates[ref]
	if generation == 0 || gate.generation != generation || gate.dead {
		return false
	}
	gate.dead = true
	g.gates[ref] = gate
	return true
}

// liftAlive lifts an unresolved startup gate on a positive probe issued
// under the same decision generation. A death decision is never lifted here.
func (g *producerGates) liftAlive(ref models.BackgroundWorkProducerRef, generation uint64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	existing, ok := g.gates[ref]
	if !ok || existing.dead || existing.generation != generation {
		return false
	}
	delete(g.gates, ref)
	return true
}

// liftFenced lifts a gate once the producer's durable fence has committed:
// from then on every applicator reads the fence itself.
func (g *producerGates) liftFenced(ref models.BackgroundWorkProducerRef) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.gates, ref)
}

func (g *producerGates) gated(sessionID, producerID string) bool {
	if producerID == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.startupPending {
		return true
	}
	_, ok := g.gates[models.BackgroundWorkProducerRef{SessionID: sessionID, ProducerID: producerID}]
	return ok
}

func (s *Service) backgroundWorkProducerSettler() (BackgroundWorkProducerSettler, bool) {
	settler, ok := s.backgroundWorkObserver.(BackgroundWorkProducerSettler)
	return settler, ok
}

// prepareBackgroundWorkProducerSettlement ages retained rows before
// recovery replay. Callbacks stay gated until startup discovers their owners.
func (s *Service) prepareBackgroundWorkProducerSettlement(ctx context.Context) error {
	settler, ok := s.backgroundWorkProducerSettler()
	if !ok {
		return nil
	}
	s.producerGates.mu.Lock()
	s.producerGates.startupPending = true
	s.producerGates.mu.Unlock()
	_, err := settler.MarkBackgroundWorkProducersPendingOnStartup(ctx)
	return err
}

func (s *Service) startBackgroundWorkProducerSettlement(ctx context.Context) error {
	settler, ok := s.backgroundWorkProducerSettler()
	if !ok {
		return nil
	}
	candidates, err := settler.ListBackgroundWorkProducerCandidates(ctx)
	if err != nil {
		return err
	}
	for _, ref := range candidates {
		generation := s.producerGates.beginProbe(ref)
		s.launchBackgroundWorkSettleWorker(func(context.Context) {
			s.decideBackgroundWorkProducer(ctx, ref, generation)
		})
	}
	s.producerGates.mu.Lock()
	s.producerGates.startupPending = false
	s.producerGates.mu.Unlock()
	return nil
}

// startBackgroundWorkProducerDecisions classifies a session's producers in
// the background for the service's lifetime.
func (s *Service) startBackgroundWorkProducerDecisions(sessionID string) {
	ctx := s.recoveryLifecycleContext()
	if ctx == nil {
		return
	}
	s.launchBackgroundWorkSettleWorker(func(context.Context) {
		s.decideBackgroundWorkProducersForSession(ctx, sessionID)
	})
}

// BackgroundWorkProducerInstanceResolved wakes producer classification on
// remote recovery. Only verified instance absence is irreversible evidence,
// and only for the producer captured on the removed owner: an instance ID
// can be reused by a successor. An owner without producer evidence wakes
// classification without recording absence.
func (s *Service) BackgroundWorkProducerInstanceResolved(sessionID, incarnationID, instanceID, producerID string, absent bool) {
	if instanceID == "" {
		return
	}
	if absent && sessionID != "" && incarnationID != "" && producerID != "" {
		ref := models.BackgroundWorkProducerRef{SessionID: sessionID, ProducerID: producerID}
		s.producerGates.gate(ref, true)
		if _, ok := s.backgroundWorkProducerSettler(); ok {
			s.launchBackgroundWorkSettleWorker(func(ctx context.Context) {
				s.fenceAndSettleBackgroundWorkProducer(ctx, ref, incarnationID)
			})
		}
		return
	}
	s.startBackgroundWorkProducerDecisions(sessionID)
}

// BackgroundWorkProducerDisposed fences the exact producer named by an
// authenticated disposal result, not other processes that reused its ID.
func (s *Service) BackgroundWorkProducerDisposed(ctx context.Context, sessionID, producerID string) error {
	settler, ok := s.backgroundWorkProducerSettler()
	if !ok || sessionID == "" || producerID == "" {
		return nil
	}
	ref := models.BackgroundWorkProducerRef{SessionID: sessionID, ProducerID: producerID}
	s.producerGates.gate(ref, true)
	var err error
	if incarnation := agentruntime.BackgroundWorkDisposalIncarnation(ctx, sessionID); incarnation != "" {
		err = settler.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, sessionID, producerID, incarnation)
	} else {
		err = settler.InstallBackgroundWorkOwnerFence(ctx, sessionID, producerID)
	}
	if err != nil {
		return err
	}
	s.settleFencedBackgroundWorkProducer(ref, settler)
	s.armBackgroundWorkSweeper()
	return nil
}

// BackgroundWorkProducerFenced schedules settlement after an owner replacement
// transaction has already committed the producer's durable fence.
func (s *Service) BackgroundWorkProducerFenced(sessionID, producerID string) {
	if settler, ok := s.backgroundWorkProducerSettler(); ok {
		s.settleFencedBackgroundWorkProducer(models.BackgroundWorkProducerRef{SessionID: sessionID, ProducerID: producerID}, settler)
	}
}

func (s *Service) settleFencedBackgroundWorkProducer(ref models.BackgroundWorkProducerRef, settler BackgroundWorkProducerSettler) {
	s.producerGates.liftFenced(ref)
	s.launchBackgroundWorkSettleWorker(func(ctx context.Context) {
		if s.settleBackgroundWorkProducerPages(ctx, ref, settler.SettleBackgroundWorkProducerEffects) {
			s.settleBackgroundWorkProducerPages(ctx, ref, settler.SettleBackgroundWorkProducerPage)
		}
	})
}

// decideBackgroundWorkProducersForSession classifies every producer of a
// session after a stop or teardown event.
func (s *Service) decideBackgroundWorkProducersForSession(ctx context.Context, sessionID string) {
	settler, ok := s.backgroundWorkProducerSettler()
	if !ok || sessionID == "" {
		return
	}
	candidates, err := settler.ListBackgroundWorkProducerCandidates(ctx)
	if err != nil {
		s.logger.Warn("failed to list background work producers", zap.String("session_id", sessionID), zap.Error(err))
		return
	}
	for _, ref := range candidates {
		if ref.SessionID == sessionID {
			generation := s.producerGates.beginProbe(ref)
			s.launchBackgroundWorkSettleWorker(func(context.Context) {
				s.decideBackgroundWorkProducer(ctx, ref, generation)
			})
		}
	}
}

// decideBackgroundWorkProducer probes one producer. Verified death gates it
// and starts its fence and settlement. A positive probe lifts only the
// startup gate it was issued under. An inconclusive startup probe is retried
// with backoff while the gate stands.
func (s *Service) decideBackgroundWorkProducer(
	ctx context.Context, ref models.BackgroundWorkProducerRef, startupGeneration uint64,
) {
	settler, ok := s.backgroundWorkProducerSettler()
	if !ok {
		return
	}
	for attempt := 1; s.producerGates.currentProbe(ref, startupGeneration); attempt++ {
		producer, err := settler.GetBackgroundWorkProducer(ctx, ref.SessionID, ref.ProducerID)
		if err == nil && producer != nil && producer.SettledAt != nil {
			// Death is final: resume the settlement of a fenced producer.
			if s.producerGates.decideProbeDeath(ref, startupGeneration) {
				s.fenceAndSettleBackgroundWorkProducer(ctx, ref, "")
			}
			return
		}
		verdict := producerInconclusive
		if err == nil {
			verdict = s.classifyBackgroundWorkProducer(ctx, ref, producer)
		}
		switch verdict {
		case producerDead:
			if s.producerGates.decideProbeDeath(ref, startupGeneration) {
				s.fenceAndSettleBackgroundWorkProducer(ctx, ref, "")
			}
			return
		case producerAlive:
			if startupGeneration != 0 && s.producerGates.liftAlive(ref, startupGeneration) {
				s.armBackgroundWorkSweeper()
			}
			return
		}
		if !sleepContext(ctx, backgroundWorkRetryDelay(attempt)) {
			return
		}
	}
}

// A tracked instance answers for its producer. A missing inventory row or
// a generic child-stop signal is not evidence that a helper died.
func (s *Service) classifyBackgroundWorkProducer(
	ctx context.Context, ref models.BackgroundWorkProducerRef, producer *models.BackgroundWorkProducer,
) producerVerdict {
	instanceID := ""
	if producer != nil {
		instanceID = producer.InstanceID
	}
	if s.producerGates.deathDecided(ref) {
		return producerDead
	}
	if verdict, answered := s.probeBackgroundWorkProducerInstance(ctx, ref, instanceID); answered {
		if s.producerGates.deathDecided(ref) {
			return producerDead
		}
		return verdict
	}
	if instanceID == "" || s.repo == nil || s.hasPendingRemoteRecovery(ref.SessionID, instanceID) {
		return producerInconclusive
	}
	if verdict := s.probeRetainedBackgroundWorkProducer(ctx, producer); verdict != producerInconclusive {
		return verdict
	}
	row, err := s.repo.GetExecutorRunningBySessionID(ctx, ref.SessionID)
	if err != nil || row == nil || row.AgentExecutionID != instanceID {
		return producerInconclusive
	}
	if row.Runtime == runtimekind.RuntimeDocker || row.Runtime == runtimekind.RuntimeRemoteDocker {
		// Row/process liveness cannot prove absence of a retained Docker helper.
		return producerInconclusive
	}
	if s.rowLiveness(row) == models.ProcessLivenessDead {
		return producerDead
	}
	return producerInconclusive
}

func (s *Service) probeRetainedBackgroundWorkProducer(ctx context.Context, producer *models.BackgroundWorkProducer) producerVerdict {
	prober, ok := s.agentManager.(retainedBackgroundWorkProducerProber)
	if !ok {
		return producerInconclusive
	}
	alive, dead, err := prober.ProbeRetainedBackgroundWorkProducer(ctx, producer)
	switch {
	case err != nil:
		return producerInconclusive
	case alive:
		return producerAlive
	case dead:
		return producerDead
	default:
		return producerInconclusive
	}
}

func (g *producerGates) deathDecided(ref models.BackgroundWorkProducerRef) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.gates[ref].dead
}

// probeBackgroundWorkProducerInstance asks the producer's own tracked
// instance; answered is false when the instance is untracked.
func (s *Service) probeBackgroundWorkProducerInstance(
	ctx context.Context, ref models.BackgroundWorkProducerRef, instanceID string,
) (verdict producerVerdict, answered bool) {
	prober, ok := s.agentManager.(backgroundWorkProducerProber)
	if !ok || instanceID == "" {
		return producerInconclusive, false
	}
	alive, dead, err := prober.ProbeBackgroundWorkProducer(ctx, instanceID, ref.ProducerID)
	switch {
	case err != nil:
		return producerInconclusive, true
	case alive:
		return producerAlive, true
	case dead:
		return producerDead, true
	default:
		return producerInconclusive, false
	}
}

// fenceAndSettleBackgroundWorkProducer installs a dead producer's durable
// fence, retrying with backoff while the gate holds its pending effects, then
// lifts the gate, arms the sweeper to apply those effects under the fence,
// and settles the producer's open rows page by page. Nothing cancels it.
func (s *Service) fenceAndSettleBackgroundWorkProducer(ctx context.Context, ref models.BackgroundWorkProducerRef, incarnationID string) {
	settler, ok := s.backgroundWorkProducerSettler()
	if !ok {
		return
	}
	install := settler.InstallBackgroundWorkOwnerFence
	if incarnationID != "" {
		install = func(ctx context.Context, sessionID, producerID string) error {
			return settler.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, sessionID, producerID, incarnationID)
		}
	}
	for attempt := 1; ; attempt++ {
		err := install(ctx, ref.SessionID, ref.ProducerID)
		if errors.Is(err, models.ErrExecutionRotated) {
			s.producerGates.liftFenced(ref)
			return
		}
		if err == nil {
			break
		}
		s.logger.Warn("background work owner fence refused; retrying",
			zap.String("session_id", ref.SessionID), zap.String("producer_id", ref.ProducerID), zap.Error(err))
		if !sleepContext(ctx, backgroundWorkRetryDelay(attempt)) {
			return
		}
		s.recheckBackgroundWorkProducerOnRetry(ctx, settler, ref)
	}
	s.producerGates.liftFenced(ref)
	s.armBackgroundWorkSweeper()
	if !s.settleBackgroundWorkProducerPages(ctx, ref, settler.SettleBackgroundWorkProducerEffects) {
		return
	}
	s.settleBackgroundWorkProducerPages(ctx, ref, settler.SettleBackgroundWorkProducerPage)
}

func (s *Service) settleBackgroundWorkProducerPages(
	ctx context.Context, ref models.BackgroundWorkProducerRef,
	settle func(context.Context, string, string) ([]streams.WorkloadRunObservation, bool, error),
) bool {
	for attempt := 1; ; {
		settled, more, err := settle(ctx, ref.SessionID, ref.ProducerID)
		if err != nil {
			s.logger.Warn("background work producer settlement refused; retrying",
				zap.String("session_id", ref.SessionID), zap.String("producer_id", ref.ProducerID), zap.Error(err))
			if !sleepContext(ctx, backgroundWorkRetryDelay(attempt)) {
				return false
			}
			settler, _ := s.backgroundWorkProducerSettler()
			s.recheckBackgroundWorkProducerOnRetry(ctx, settler, ref)
			attempt++
			continue
		}
		for _, committed := range settled {
			s.publishBackgroundWorkObservation(ctx, ref.SessionID, withCommittedCapabilities(streams.WorkloadRunObservation{}, committed))
		}
		if !more {
			return true
		}
		attempt = 1
	}
}

func (s *Service) recheckBackgroundWorkProducerOnRetry(
	ctx context.Context, settler BackgroundWorkProducerSettler, ref models.BackgroundWorkProducerRef,
) {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	producer, err := settler.GetBackgroundWorkProducer(probeCtx, ref.SessionID, ref.ProducerID)
	if err != nil || producer == nil {
		return
	}
	if verdict, _ := s.probeBackgroundWorkProducerInstance(probeCtx, ref, producer.InstanceID); verdict == producerAlive {
		// A late positive result does not overturn verified death.
		s.logger.Warn("producer liveness reported after verified death",
			zap.String("session_id", ref.SessionID), zap.String("producer_id", ref.ProducerID))
	}
}

func backgroundWorkRetryDelay(attempt int) time.Duration {
	delay := backgroundWorkSweepBaseDelay
	for i := 1; i < attempt && delay < backgroundWorkSweepMaxDelay; i++ {
		delay *= 2
	}
	return min(delay, backgroundWorkSweepMaxDelay)
}

func sleepContext(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
