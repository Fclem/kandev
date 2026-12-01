package lifecycle

import (
	"context"
	"errors"
	"time"

	"go.uber.org/zap"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/task/models"
)

// inspectionProducerStore persists each producer's owner evidence and
// freshness boundary.
type inspectionProducerStore interface {
	CommitBackgroundWorkAttachBoundary(ctx context.Context, boundary models.BackgroundWorkAttachBoundary) (bool, error)
	BeginBackgroundWorkProducerTransportLoss(
		ctx context.Context, sessionID, producerID string, generation uint64,
	) ([]*models.BackgroundWorkload, error)
}

var errInspectionAttachSuperseded = errors.New("inspection attach superseded")

// errInspectionReconnectSuperseded ends a reconnect claim that a newer claim
// replaced, or whose execution is no longer current, without a failure.
var errInspectionReconnectSuperseded = errors.New("inspection reconnect claim superseded")

// beginInspectionReconnect runs the transport-loss transition for the
// execution's last producer before a reconnect's preflight can project
// anything: its boundary becomes pending at the last-known epoch and its
// running rows age to unknown.
func (sm *StreamManager) beginInspectionReconnect(
	ctx context.Context, execution *AgentExecution, delivery AgentDeliveryRepository, source uint64,
) (uint64, error) {
	execution.inspectionClaimMu.Lock()
	if source != 0 && !sm.inspectionReconnectCurrent(execution, source) {
		execution.inspectionClaimMu.Unlock()
		return 0, errInspectionReconnectSuperseded
	}
	generation := sm.inspectionReconnectGeneration.Add(1)
	execution.inspectionReconnect.Store(generation)
	if execution.inspectionClaimCancel != nil {
		execution.inspectionClaimCancel()
	}
	execution.inspectionClaimDone, execution.inspectionClaimCancel = context.WithCancel(context.Background())
	candidate := execution.inspectionAttachCandidate
	previous := execution.inspectionProducerSnapshot()
	execution.inspectionClaimMu.Unlock()

	if candidate != previous {
		if err := sm.transitionInspectionTransportLoss(ctx, execution, delivery, candidate, generation); err != nil {
			return generation, err
		}
	}
	return generation, sm.transitionInspectionTransportLoss(ctx, execution, delivery, previous, generation)
}

// transitionInspectionTransportLoss retries a refused transition against the
// immutable producer and generation, without holding the agentctl client.
// It stops once a newer reconnect claim exists or the execution is no
// longer current, so a permanent refusal never outlives its claim.
func (sm *StreamManager) transitionInspectionTransportLoss(
	ctx context.Context, execution *AgentExecution, delivery AgentDeliveryRepository, producerID string, generation uint64,
) error {
	store, ok := delivery.(inspectionProducerStore)
	if !ok || producerID == "" || execution.SessionID == "" {
		return nil
	}
	ctx, cancel, current := execution.inspectionClaimContext(ctx, generation, "")
	defer cancel()
	if !current {
		return errInspectionReconnectSuperseded
	}
	for attempt := int32(1); ; attempt++ {
		if !sm.inspectionReconnectCurrent(execution, generation) {
			return errInspectionReconnectSuperseded
		}
		_, err := store.BeginBackgroundWorkProducerTransportLoss(ctx, execution.SessionID, producerID, generation)
		if !sm.inspectionReconnectCurrent(execution, generation) {
			return errInspectionReconnectSuperseded
		}
		if err == nil {
			return nil
		}
		delay := inspectionRetryDelay(attempt)
		sm.logger.Warn("background work transport-loss transition refused; retrying",
			zap.String("execution_id", execution.ID), zap.Duration("delay", delay), zap.Error(err))
		select {
		case <-ctx.Done():
			if !sm.inspectionReconnectCurrent(execution, generation) {
				return errInspectionReconnectSuperseded
			}
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// inspectionReconnectCurrent reports whether generation is still the
// execution's newest reconnect claim on a current execution.
func (sm *StreamManager) inspectionReconnectCurrent(execution *AgentExecution, generation uint64) bool {
	return execution.inspectionReconnect.Load() == generation &&
		(sm.isExecutionCurrent == nil || sm.isExecutionCurrent(execution))
}

// inspectionClaimContext links an in-flight write or retry to the reservation.
// Registering a handshake candidate and taking the loss snapshot share a
// lock, so a reconnect knows which first attach might still commit.
func (e *AgentExecution) inspectionClaimContext(
	parent context.Context, generation uint64, candidate string,
) (context.Context, func(), bool) {
	e.inspectionClaimMu.Lock()
	defer e.inspectionClaimMu.Unlock()
	if e.inspectionReconnect.Load() != generation {
		return parent, func() {}, false
	}
	if candidate != "" {
		e.inspectionAttachCandidate = candidate
	}
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(e.inspectionClaimDone, cancel)
	return ctx, func() {
		stop()
		cancel()
	}, true
}

// commitInspectionAttachBoundary is the ordered dispatch barrier. The
// bounded reader queue may accept events, but none reach SQL until the
// boundary commits. A refused write is retried on this same attachment.
func (sm *StreamManager) commitInspectionAttachBoundary(
	ctx context.Context, execution *AgentExecution, delivery AgentDeliveryRepository,
	stage agentctl.UpdateStreamStageSnapshot, generation uint64,
) (bool, error) {
	store, ok := delivery.(inspectionProducerStore)
	if !ok || !hasInspectionAttachIdentity(execution, stage) {
		return false, nil
	}
	ctx, cancel, current := execution.inspectionClaimContext(ctx, generation, stage.ProducerID)
	defer cancel()
	if !current {
		return false, errInspectionAttachSuperseded
	}
	boundary := models.BackgroundWorkAttachBoundary{
		SessionID: execution.SessionID, ProducerID: stage.ProducerID, InstanceID: execution.ID,
		StreamID: execution.DeliveryStreamID, Epoch: stage.AttachEpoch, Generation: generation,
	}
	for attempt := int32(1); ; attempt++ {
		if !sm.inspectionReconnectCurrent(execution, generation) {
			return false, errInspectionAttachSuperseded
		}
		committed, err := sm.commitInspectionRuntimeBoundary(ctx, store, execution, boundary)
		if errors.Is(err, models.ErrExecutionRotated) {
			return false, errInspectionAttachSuperseded
		}
		if !sm.inspectionReconnectCurrent(execution, generation) {
			return false, errInspectionAttachSuperseded
		}
		if err == nil {
			if !committed || !execution.commitInspectionProducer(stage.ProducerID, generation) {
				return false, errInspectionAttachSuperseded
			}
			return true, nil
		}
		delay := inspectionRetryDelay(attempt)
		sm.logger.Warn("background work attach boundary refused; retrying under the same attachment",
			zap.String("execution_id", execution.ID), zap.Duration("delay", delay), zap.Error(err))
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(delay):
		}
	}
}

func hasInspectionAttachIdentity(execution *AgentExecution, stage agentctl.UpdateStreamStageSnapshot) bool {
	return stage.ProducerID != "" && stage.AttachEpoch != 0 && execution.SessionID != "" && execution.DeliveryStreamID != ""
}

func (sm *StreamManager) commitInspectionRuntimeBoundary(
	ctx context.Context, store inspectionProducerStore, execution *AgentExecution,
	boundary models.BackgroundWorkAttachBoundary,
) (bool, error) {
	if sm.checkpointInspectionProducer != nil {
		if err := sm.checkpointInspectionProducer(ctx, execution, boundary.ProducerID); err != nil {
			return false, err
		}
	}
	return store.CommitBackgroundWorkAttachBoundary(ctx, boundary)
}

type inspectionAttachmentOwner struct {
	producerID string
	generation uint64
}

func (e *AgentExecution) commitInspectionProducer(producerID string, generation uint64) bool {
	e.inspectionClaimMu.Lock()
	defer e.inspectionClaimMu.Unlock()
	if e.inspectionReconnect.Load() != generation || !e.setInspectionProducer(producerID, generation) {
		return false
	}
	e.inspectionAttachCandidate = ""
	return true
}

func (e *AgentExecution) setInspectionProducer(producerID string, generation uint64) bool {
	next := &inspectionAttachmentOwner{producerID: producerID, generation: generation}
	for {
		current := e.inspectionProducer.Load()
		if current != nil && current.generation >= generation {
			return current.generation == generation && current.producerID == producerID
		}
		if e.inspectionProducer.CompareAndSwap(current, next) {
			return true
		}
	}
}

func (e *AgentExecution) inspectionProducerSnapshot() string {
	if owner := e.inspectionProducer.Load(); owner != nil {
		return owner.producerID
	}
	return ""
}
