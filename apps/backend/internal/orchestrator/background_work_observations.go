package orchestrator

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
	taskservice "github.com/kandev/kandev/internal/task/service"
)

const (
	backgroundWorkSweepPageSize     = 100
	backgroundWorkSweepBaseDelay    = time.Second
	backgroundWorkSweepMaxDelay     = 30 * time.Second
	backgroundWorkOriginSessionPage = 100
)

// BackgroundWorkEffectApplier applies durable background-work observation
// effects and fills settled origins. The task service implements it.
type BackgroundWorkEffectApplier interface {
	ApplyBackgroundWorkObservation(
		ctx context.Context, obs streams.WorkloadRunObservation, taskID, sessionID string,
		ref models.BackgroundWorkObservationRef,
	) (streams.WorkloadRunObservation, bool, error)
	ListPendingBackgroundWorkObservations(
		ctx context.Context, after models.BackgroundWorkObservationRef, limit int,
	) ([]models.PendingBackgroundWorkObservation, error)
	CompleteBackgroundWorkObservation(ctx context.Context, ref models.BackgroundWorkObservationRef) error
	FillBackgroundWorkOrigins(ctx context.Context, sessionID string) ([]streams.WorkloadRunObservation, error)
	ListSessionsWithUnresolvedBackgroundWorkOrigins(ctx context.Context, limit int) ([]string, error)
}

// backgroundWorkSweeper runs sweep passes one at a time. A trigger during a
// pass causes another pass; a failed pass or refused write schedules a retry
// with exponential backoff capped at 30 s.
type backgroundWorkSweeper struct {
	mu       sync.Mutex
	ctx      context.Context
	run      func(context.Context) error
	running  bool
	dirty    bool
	failures int
	timer    *time.Timer
}

func (w *backgroundWorkSweeper) start(ctx context.Context, run func(context.Context) error) {
	if ctx == nil {
		return
	}
	w.mu.Lock()
	w.ctx, w.run = ctx, run
	w.mu.Unlock()
	w.trigger()
}

func (w *backgroundWorkSweeper) trigger() {
	w.mu.Lock()
	if w.ctx == nil || w.ctx.Err() != nil {
		w.mu.Unlock()
		return
	}
	if w.running {
		w.dirty = true
		w.mu.Unlock()
		return
	}
	w.running = true
	ctx, run := w.ctx, w.run
	w.mu.Unlock()
	go w.loop(ctx, run)
}

func (w *backgroundWorkSweeper) loop(ctx context.Context, run func(context.Context) error) {
	for {
		err := run(ctx)
		w.mu.Lock()
		if err != nil {
			w.retryLocked()
		} else {
			w.failures = 0
		}
		if !w.dirty || ctx.Err() != nil {
			w.running = false
			w.mu.Unlock()
			return
		}
		w.dirty = false
		w.mu.Unlock()
	}
}

func (w *backgroundWorkSweeper) fail() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.retryLocked()
}

func (w *backgroundWorkSweeper) retryLocked() {
	w.failures++
	delay := backgroundWorkSweepBaseDelay
	for i := 1; i < w.failures && delay < backgroundWorkSweepMaxDelay; i++ {
		delay *= 2
	}
	delay = min(delay, backgroundWorkSweepMaxDelay)
	if w.timer != nil {
		w.timer.Stop()
	}
	w.timer = time.AfterFunc(delay, w.trigger)
}

// startBackgroundWorkSweeper runs the startup pass, after startup
// settlement, and accepts triggers for the service's lifetime.
func (s *Service) startBackgroundWorkSweeper(ctx context.Context) {
	s.backgroundWorkSweeper.start(ctx, s.sweepBackgroundWorkObservations)
}

// ArmBackgroundWorkObservations triggers a sweep pass. The store calls it
// after any commit that leaves a pending observation effect.
func (s *Service) ArmBackgroundWorkObservations() {
	s.armBackgroundWorkSweeper()
}

func (s *Service) armBackgroundWorkSweeper() {
	s.backgroundWorkSweeper.trigger()
}

// PublishBackgroundWorkRows publishes rows a producer transition changed
// outside any applicator. The store calls it after commit.
func (s *Service) PublishBackgroundWorkRows(sessionID string, rows []*models.BackgroundWorkload) {
	ctx := context.Background()
	for _, committed := range taskservice.CommittedWorkloadObservations(rows) {
		s.publishBackgroundWorkObservation(ctx, sessionID, withCommittedCapabilities(streams.WorkloadRunObservation{}, committed))
	}
}

func (s *Service) failBackgroundWorkSweep() {
	s.backgroundWorkSweeper.fail()
}

func (s *Service) backgroundWorkEffectApplier() (BackgroundWorkEffectApplier, bool) {
	applier, ok := s.backgroundWorkObserver.(BackgroundWorkEffectApplier)
	return applier, ok
}

// applyBackgroundWorkObservationEffect applies one observation effect and
// publishes the committed projection. A no longer runnable effect publishes
// nothing.
func (s *Service) applyBackgroundWorkObservationEffect(
	ctx context.Context, obs streams.WorkloadRunObservation, taskID, sessionID string,
	ref models.BackgroundWorkObservationRef,
) error {
	applier, ok := s.backgroundWorkEffectApplier()
	if !ok || s.producerGates.gated(sessionID, obs.ProducerID) {
		// A gated producer's effect stays pending until its gate lifts.
		return nil
	}
	committed, applied, err := applier.ApplyBackgroundWorkObservation(ctx, obs, taskID, sessionID, ref)
	if err != nil || !applied {
		return err
	}
	s.publishBackgroundWorkObservation(ctx, sessionID, withCommittedCapabilities(obs, committed))
	return nil
}

// sweepBackgroundWorkObservations applies pending observation effects from
// their retained payloads in stream-sequence order, then fills unresolved
// origins whose submission has settled. It needs no live execution.
func (s *Service) sweepBackgroundWorkObservations(ctx context.Context) error {
	applier, ok := s.backgroundWorkEffectApplier()
	if !ok {
		return nil
	}
	var after models.BackgroundWorkObservationRef
	for {
		pending, err := applier.ListPendingBackgroundWorkObservations(ctx, after, backgroundWorkSweepPageSize)
		if err != nil {
			return err
		}
		for _, item := range pending {
			if err := s.sweepBackgroundWorkObservation(ctx, applier, item); err != nil {
				return err
			}
			after = item.Ref
		}
		if len(pending) < backgroundWorkSweepPageSize {
			break
		}
	}
	return s.fillAllBackgroundWorkOrigins(ctx, applier)
}

// fillAllBackgroundWorkOrigins drains every page of sessions with a
// resolvable origin. A page that makes no progress ends the pass; the
// sweeper's next pass retries it.
func (s *Service) fillAllBackgroundWorkOrigins(ctx context.Context, applier BackgroundWorkEffectApplier) error {
	seen := map[string]bool{}
	for {
		sessions, err := applier.ListSessionsWithUnresolvedBackgroundWorkOrigins(ctx, backgroundWorkOriginSessionPage)
		if err != nil {
			return err
		}
		progressed := false
		for _, sessionID := range sessions {
			if seen[sessionID] {
				continue
			}
			seen[sessionID], progressed = true, true
			if err := s.fillAndPublishBackgroundWorkOrigins(ctx, applier, sessionID); err != nil {
				return err
			}
		}
		if len(sessions) < backgroundWorkOriginSessionPage || !progressed {
			return nil
		}
	}
}

func (s *Service) sweepBackgroundWorkObservation(
	ctx context.Context, applier BackgroundWorkEffectApplier, item models.PendingBackgroundWorkObservation,
) error {
	var event streams.AgentEvent
	if json.Unmarshal(item.Payload, &event) != nil || event.BackgroundWork == nil {
		return applier.CompleteBackgroundWorkObservation(ctx, item.Ref)
	}
	obs := *event.BackgroundWork
	obs.SessionID = item.SessionID
	return s.applyBackgroundWorkObservationEffect(ctx, obs, item.TaskID, item.SessionID, item.Ref)
}

// fillBackgroundWorkOrigins runs after a submission settles. A refused fill
// re-arms the sweeper, whose every pass also fills unresolved origins.
func (s *Service) fillBackgroundWorkOrigins(ctx context.Context, sessionID string) {
	applier, ok := s.backgroundWorkEffectApplier()
	if !ok || sessionID == "" {
		return
	}
	if err := s.fillAndPublishBackgroundWorkOrigins(ctx, applier, sessionID); err != nil {
		s.logger.Warn("background work origin fill refused; the sweeper retries it",
			zap.String("session_id", sessionID), zap.Error(err))
		s.failBackgroundWorkSweep()
	}
}

func (s *Service) fillAndPublishBackgroundWorkOrigins(
	ctx context.Context, applier BackgroundWorkEffectApplier, sessionID string,
) error {
	filled, err := applier.FillBackgroundWorkOrigins(ctx, sessionID)
	if err != nil {
		return err
	}
	for _, committed := range filled {
		s.publishBackgroundWorkObservation(ctx, sessionID, withCommittedCapabilities(streams.WorkloadRunObservation{}, committed))
	}
	return nil
}
