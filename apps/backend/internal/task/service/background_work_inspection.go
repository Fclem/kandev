package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
)

// isInspectionObservation reports a workload-only observation that carries
// an adapter revision. Every other observation keeps the generic reducer.
func isInspectionObservation(obs streams.WorkloadRunObservation) bool {
	return obs.InspectionOnly && obs.Revision > 0
}

// recordInspectionObservation applies an inspection observation in the
// session's background-work transaction and returns the committed row.
func (s *Service) recordInspectionObservation(
	ctx context.Context,
	obs streams.WorkloadRunObservation,
	taskID, sessionID string,
) (streams.WorkloadRunObservation, error) {
	committed, applied, err := s.applyInspectionObservation(ctx, obs, taskID, sessionID, nil)
	if err == nil && !applied {
		err = errors.New("inspection observation produced no workload")
	}
	return committed, err
}

// ApplyBackgroundWorkObservation applies one observation effect and
// completes it in the same transaction. applied is false when the effect was
// no longer runnable: already completed, or its session is gone or
// reincarnated. Then nothing is published.
func (s *Service) ApplyBackgroundWorkObservation(
	ctx context.Context,
	obs streams.WorkloadRunObservation,
	taskID, sessionID string,
	ref models.BackgroundWorkObservationRef,
) (streams.WorkloadRunObservation, bool, error) {
	return s.applyInspectionObservation(ctx, obs, taskID, sessionID, &ref)
}

func (s *Service) applyInspectionObservation(
	ctx context.Context,
	obs streams.WorkloadRunObservation,
	taskID, sessionID string,
	ref *models.BackgroundWorkObservationRef,
) (streams.WorkloadRunObservation, bool, error) {
	workID := strings.TrimSpace(obs.WorkID)
	facts := models.InspectionWriteFacts{
		ProducerID: obs.ProducerID, AttachEpoch: obs.AttachEpoch, Nonterminal: !obs.State.IsTerminal(),
		QueueIncarnationID: obs.QueueIncarnationID,
	}
	work, _, err := s.backgroundWork.ApplyInspectionObservation(ctx, sessionID, workID, ref, facts,
		func(existing *models.BackgroundWorkload, writeCtx models.InspectionWriteContext) (*models.BackgroundWorkload, *models.BackgroundRun, bool) {
			return reduceJudgedInspectionObservation(existing, obs, taskID, sessionID, writeCtx)
		})
	if err != nil || work == nil {
		return streams.WorkloadRunObservation{}, false, err
	}
	return committedWorkloadObservation(work), true, nil
}

func reduceJudgedInspectionObservation(
	existing *models.BackgroundWorkload, obs streams.WorkloadRunObservation, taskID, sessionID string, writeCtx models.InspectionWriteContext,
) (*models.BackgroundWorkload, *models.BackgroundRun, bool) {
	judged := judgeInspectionObservation(obs, writeCtx)
	if existing != nil && writeCtx.Stale && !obs.State.IsTerminal() {
		judged.Title = ""
	}
	next, changed := reduceInspectionObservation(existing, judged, taskID, sessionID, strings.TrimSpace(obs.WorkID))
	if !changed {
		return nil, nil, false
	}
	return next, inspectionRun(next, judged), true
}

// judgeInspectionObservation applies the producer's death fence and
// freshness boundary to a nonterminal observation. A fenced producer's
// nonterminal observation is stored as ended with an unknown outcome, as
// settlement would store it; a stale one may only leave the row unknown. A
// real outcome settles whatever its epoch.
func judgeInspectionObservation(obs streams.WorkloadRunObservation, writeCtx models.InspectionWriteContext) streams.WorkloadRunObservation {
	if obs.State.IsTerminal() {
		return obs
	}
	switch {
	case writeCtx.Fenced:
		obs.State = streams.RunStateEnded
		obs.ExitCode = nil
		obs.Output, obs.OutputTruncated, obs.OutputOffset = "", false, 0
		if obs.FinishedAt == nil {
			obs.FinishedAt = new(time.Now().UTC())
		}
	case writeCtx.Stale:
		obs.State = streams.RunStateUnknown
	}
	return obs
}

// MarkBackgroundWorkProducersPendingOnStartup makes every producer's
// freshness boundary pending after a backend restart and returns the rows it
// aged to unknown.
func (s *Service) MarkBackgroundWorkProducersPendingOnStartup(ctx context.Context) ([]streams.WorkloadRunObservation, error) {
	aged, err := s.backgroundWork.MarkBackgroundWorkProducersPendingOnStartup(ctx)
	return CommittedWorkloadObservations(aged), err
}

// InstallBackgroundWorkOwnerFence writes a verified-dead producer's fence.
func (s *Service) InstallBackgroundWorkOwnerFence(ctx context.Context, sessionID, producerID string) error {
	return s.backgroundWork.InstallBackgroundWorkOwnerFence(ctx, sessionID, producerID)
}

// InstallBackgroundWorkOwnerFenceForIncarnation rejects evidence from a replaced session.
func (s *Service) InstallBackgroundWorkOwnerFenceForIncarnation(ctx context.Context, sessionID, producerID, incarnationID string) error {
	return s.backgroundWork.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, sessionID, producerID, incarnationID)
}

// SettleBackgroundWorkProducerPage settles one page of a fenced producer's
// open rows and returns the committed projections.
func (s *Service) SettleBackgroundWorkProducerPage(
	ctx context.Context, sessionID, producerID string,
) ([]streams.WorkloadRunObservation, bool, error) {
	settled, more, err := s.backgroundWork.SettleBackgroundWorkProducerPage(ctx, sessionID, producerID, time.Now().UTC())
	return CommittedWorkloadObservations(settled), more, err
}

// SettleBackgroundWorkProducerEffects applies one page for a fenced producer.
func (s *Service) SettleBackgroundWorkProducerEffects(ctx context.Context, sessionID, producerID string) ([]streams.WorkloadRunObservation, bool, error) {
	settled, more, err := s.backgroundWork.SettleBackgroundWorkProducerEffects(ctx, sessionID, producerID, reduceJudgedInspectionObservation)
	return CommittedWorkloadObservations(settled), more, err
}

// ListBackgroundWorkProducerCandidates lists producers to classify.
func (s *Service) ListBackgroundWorkProducerCandidates(ctx context.Context) ([]models.BackgroundWorkProducerRef, error) {
	return s.backgroundWork.ListBackgroundWorkProducerCandidates(ctx)
}

// GetBackgroundWorkProducer returns a producer's owner evidence, or nil.
func (s *Service) GetBackgroundWorkProducer(ctx context.Context, sessionID, producerID string) (*models.BackgroundWorkProducer, error) {
	return s.backgroundWork.GetBackgroundWorkProducer(ctx, sessionID, producerID)
}

// CommittedWorkloadObservations converts committed rows to the projections
// the orchestrator publishes.
func CommittedWorkloadObservations(works []*models.BackgroundWorkload) []streams.WorkloadRunObservation {
	committed := make([]streams.WorkloadRunObservation, 0, len(works))
	for _, work := range works {
		committed = append(committed, committedWorkloadObservation(work))
	}
	return committed
}

// ListPendingBackgroundWorkObservations returns runnable observation effects.
func (s *Service) ListPendingBackgroundWorkObservations(
	ctx context.Context, after models.BackgroundWorkObservationRef, limit int,
) ([]models.PendingBackgroundWorkObservation, error) {
	return s.backgroundWork.ListPendingBackgroundWorkObservations(ctx, after, limit)
}

// CompleteBackgroundWorkObservation completes an effect that cannot apply.
func (s *Service) CompleteBackgroundWorkObservation(ctx context.Context, ref models.BackgroundWorkObservationRef) error {
	return s.backgroundWork.CompleteBackgroundWorkObservation(ctx, ref)
}

// FillBackgroundWorkOrigins fills settled origins on the session's rows and
// returns the committed projections to publish.
func (s *Service) FillBackgroundWorkOrigins(ctx context.Context, sessionID string) ([]streams.WorkloadRunObservation, error) {
	filled, err := s.backgroundWork.FillBackgroundWorkOrigins(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	committed := make([]streams.WorkloadRunObservation, 0, len(filled))
	for _, work := range filled {
		committed = append(committed, committedWorkloadObservation(work))
	}
	return committed, nil
}

// ListSessionsWithUnresolvedBackgroundWorkOrigins lists sessions whose rows
// await an origin fill.
func (s *Service) ListSessionsWithUnresolvedBackgroundWorkOrigins(ctx context.Context, limit int) ([]string, error) {
	return s.backgroundWork.ListSessionsWithUnresolvedBackgroundWorkOrigins(ctx, limit)
}

// reduceInspectionObservation decides the row an inspection observation
// produces. A higher adapter revision applies, an equal one may only fill an
// unset origin, and a lower one is dropped. A nonterminal observation never
// replaces a terminal row; a real outcome may replace `ended`; nothing
// replaces a real outcome. The public revision advances on every change.
func reduceInspectionObservation(
	existing *models.BackgroundWorkload,
	obs streams.WorkloadRunObservation,
	taskID, sessionID, workID string,
) (*models.BackgroundWorkload, bool) {
	if existing == nil {
		work := newInspectionWorkload(obs, taskID, sessionID, workID)
		return work, true
	}
	next := *existing
	switch {
	case obs.Revision < existing.AdapterRevision:
		return nil, false
	case obs.Revision == existing.AdapterRevision:
		if !fillInspectionOrigin(&next, obs) {
			return nil, false
		}
	default:
		next.AdapterRevision = obs.Revision
		fillInspectionOrigin(&next, obs)
		if inspectionOutcomeApplies(streams.RunState(existing.State), obs.State) {
			applyInspectionState(&next, obs)
		}
	}
	next.Revision = existing.Revision + 1
	return &next, true
}

func inspectionOutcomeApplies(stored, observed streams.RunState) bool {
	if !stored.IsTerminal() {
		return true
	}
	return stored == streams.RunStateEnded && observed.IsTerminal() && observed != streams.RunStateEnded
}

func newInspectionWorkload(obs streams.WorkloadRunObservation, taskID, sessionID, workID string) *models.BackgroundWorkload {
	work := &models.BackgroundWorkload{
		ID:                 workID,
		TaskID:             taskID,
		SessionID:          sessionID,
		Kind:               string(obs.Kind),
		SourceCallID:       obs.SourceCallID,
		SourceMessageID:    obs.SourceMessageID,
		OriginTurnID:       obs.OriginTurnID,
		OriginSubmissionID: obs.LaunchSubmissionID,
		Capabilities:       streams.EncodeWorkloadCapabilities(obs.Capabilities),
		StartedAt:          obs.StartedAt,
		Revision:           1,
		AdapterRevision:    obs.Revision,
		InspectionOnly:     true,
		OwnerProducerID:    obs.ProducerID,
	}
	applyInspectionState(work, obs)
	return work
}

// applyInspectionState copies the observed state and its outcome fields.
// Truncation is kept even when the size fallback omitted the output.
func applyInspectionState(work *models.BackgroundWorkload, obs streams.WorkloadRunObservation) {
	work.State = string(obs.State)
	if obs.Title != "" {
		work.Title = obs.Title
	}
	// The size fallback flag is kept on every projection, with or without
	// output, so a cut command stays visibly truncated while running.
	if obs.OutputTruncated {
		work.OutputTruncated = true
	}
	if !obs.State.IsTerminal() {
		return
	}
	work.FinishedAt = obs.FinishedAt
	work.ExitCode = obs.ExitCode
	applyWorkloadOutputBounds(work, obs.Output, obs.OutputTruncated, obs.OutputOffset, nil)
	if obs.OutputTruncated {
		work.OutputTruncated = true
	}
}

// fillInspectionOrigin sets origin fields only while they are unset.
func fillInspectionOrigin(work *models.BackgroundWorkload, obs streams.WorkloadRunObservation) bool {
	filled := false
	if work.OriginTurnID == "" && obs.OriginTurnID != "" {
		work.OriginTurnID = obs.OriginTurnID
		filled = true
	}
	if work.OriginSubmissionID == "" && obs.LaunchSubmissionID != "" {
		work.OriginSubmissionID = obs.LaunchSubmissionID
		filled = true
	}
	return filled
}

func inspectionRun(work *models.BackgroundWorkload, obs streams.WorkloadRunObservation) *models.BackgroundRun {
	if obs.RunID == "" {
		return nil
	}
	return &models.BackgroundRun{
		ID:             obs.RunID,
		WorkloadID:     work.ID,
		SessionID:      work.SessionID,
		ProviderRunKey: work.SourceCallID,
		State:          work.State,
		ExitCode:       work.ExitCode,
		StartedAt:      work.StartedAt,
		FinishedAt:     work.FinishedAt,
	}
}

// SessionHasOpenCancellableBackgroundWork reports open background work that
// an explicit cancel must reach. Inspection-only rows never count.
func (s *Service) SessionHasOpenCancellableBackgroundWork(ctx context.Context, sessionID string) (bool, error) {
	if s.backgroundWork == nil {
		return false, nil
	}
	return s.backgroundWork.SessionHasOpenCancellableBackgroundWork(ctx, sessionID)
}
