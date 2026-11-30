package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
)

// ErrInspectionProjectionRetryable marks a refused write of an inspection
// event's inbox projection with its observation effect. The sequence stays
// unacknowledged, and the same owner retries from the SQL projected cursor
// with backoff, without requiring or failing a foreground submission.
var ErrInspectionProjectionRetryable = errors.New("inspection projection refused; retry from the projected cursor")

const (
	inspectionRetryBaseDelay = 250 * time.Millisecond
	inspectionRetryMaxDelay  = 30 * time.Second
)

// inspectionDeliveryProjector projects an inspection event with the route's
// admission facts and reports whether a pending observation effect resulted.
type inspectionDeliveryProjector interface {
	ProjectInspectionDeliveryEvent(
		ctx context.Context, event *models.AgentDeliveryEvent, effect *models.AgentDeliveryEffect,
		admission models.InspectionAdmission,
	) (bool, error)
}

// isInspectionDeliveryEvent reports an inspection-only background-work
// observation.
func isInspectionDeliveryEvent(event agentctl.AgentEvent) bool {
	return event.Type == streams.EventTypeBackgroundWorkUpdated &&
		event.BackgroundWork != nil && event.BackgroundWork.InspectionOnly
}

func inspectionEffectStreamID(event agentctl.AgentEvent) string {
	if !isInspectionDeliveryEvent(event) || event.DeliverySequence == 0 {
		return ""
	}
	return event.DeliveryStreamID
}

func inspectionEffectSequence(event agentctl.AgentEvent) uint64 {
	if inspectionEffectStreamID(event) == "" {
		return 0
	}
	return event.DeliverySequence
}

// processInspectionDeliveryEvent commits the inbox projection with its
// observation effect before the lifecycle callback runs, so the effect is
// durable before the ACK. Only a pending effect gets a callback.
func (sm *StreamManager) processInspectionDeliveryEvent(
	ctx context.Context,
	execution *AgentExecution,
	client *agentctl.Client,
	delivery AgentDeliveryRepository,
	prepared preparedAgentEvent,
	startupGeneration uint64,
) error {
	// The binding read and the projection commit run under the native binding
	// gate, so a reset commits either before this read or after this commit.
	execution.nativeBinding.RLock()
	admission := models.InspectionAdmission{
		LiveNativeSessionID: execution.ACPSessionID,
		StaleOwner:          prepared.staleOwnerOrApplied,
		LiveAttach:          prepared.liveInspectionAttach && execution.ACPSessionID != "",
		ProducerID:          prepared.inspectionPeerID,
		InstanceID:          execution.ID,
		LiveOriginTurnID:    inspectionLaunchOrigin(execution, prepared.event.BackgroundWork),
	}
	pending, err := projectInspectionDeliveryEvent(ctx, delivery, prepared, admission)
	execution.nativeBinding.RUnlock()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInspectionProjectionRetryable, err)
	}
	execution.inspectionRetries.Store(0)
	if pending && !prepared.skipCallback {
		sm.notifyAgentEvent(execution, prepared.event, startupGeneration)
	}
	if !prepared.skipAcknowledgement {
		sm.scheduleDurableDeliveryAck(execution, client, prepared.event)
	}
	return nil
}

func projectInspectionDeliveryEvent(
	ctx context.Context, delivery AgentDeliveryRepository, prepared preparedAgentEvent, admission models.InspectionAdmission,
) (bool, error) {
	if projector, ok := delivery.(inspectionDeliveryProjector); ok {
		return projector.ProjectInspectionDeliveryEvent(ctx, prepared.durableEvent, prepared.deliveryEffect, admission)
	}
	_, err := delivery.ProjectAgentDeliveryEvent(ctx, prepared.durableEvent, prepared.deliveryEffect)
	return false, err
}

// reconnectAfterInspectionRefusal retries the same owner from the SQL
// projected cursor with exponential backoff capped at 30 s.
func (sm *StreamManager) reconnectAfterInspectionRefusal(execution *AgentExecution) {
	if execution == nil || execution.DeliveryMode != DurableDeliveryV1 {
		return
	}
	delay := inspectionRetryDelay(execution.inspectionRetries.Add(1))
	sm.logger.Warn("inspection projection refused; retrying the delivery stream",
		zap.String("execution_id", execution.ID), zap.Duration("delay", delay))
	if !sm.start(func() {
		if sm.sleepOrStop(delay) {
			sm.connectUpdatesStream(execution, nil)
		}
	}) {
		sm.logger.Debug("skipping inspection projection retry during shutdown",
			zap.String("execution_id", execution.ID))
	}
}

// replayRecoveredDeliveryAtStartup replays a recovered execution's journal.
// A refused inspection projection never takes the unreconstructable-stop
// path: the execution stays tracked, and its stream connection retries the
// same owner from the SQL projected cursor.
func (m *Manager) replayRecoveredDeliveryAtStartup(ctx context.Context, execution *AgentExecution) error {
	err := m.streamManager.ReplayRecoveredDelivery(ctx, execution)
	if errors.Is(err, ErrInspectionProjectionRetryable) {
		m.logger.Warn("recovered delivery replay held at a refused inspection projection; the stream retries it",
			zap.String("execution_id", execution.ID), zap.Error(err))
		return nil
	}
	return err
}

// legacyInspectionAuthorizer runs the inspection projector's admission rules
// for an unsequenced observation.
type legacyInspectionAuthorizer interface {
	AuthorizeInspectionObservation(
		ctx context.Context, sessionID string, obs streams.WorkloadRunObservation, admission models.InspectionAdmission,
	) (bool, error)
}

// processLegacyInspectionEvent evaluates the inspection disposition at the
// legacy callback, where no journal, effect, sweeper, or stream fence exists:
// only an authorized observation reaches the callback, which applies it
// directly. A refused or rejected observation is not recovered.
func (sm *StreamManager) processLegacyInspectionEvent(
	ctx context.Context, execution *AgentExecution, delivery AgentDeliveryRepository,
	prepared preparedAgentEvent, startupGeneration uint64,
) error {
	authorizer, ok := delivery.(legacyInspectionAuthorizer)
	if !ok || prepared.skipCallback {
		return nil
	}
	obs := *prepared.event.BackgroundWork
	authorized, err := authorizer.AuthorizeInspectionObservation(ctx, execution.SessionID, obs,
		models.InspectionAdmission{LiveNativeSessionID: execution.ACPSessionID})
	if err != nil {
		sm.logger.Warn("legacy inspection observation dropped",
			zap.String("execution_id", execution.ID), zap.Error(err))
		return nil
	}
	if authorized {
		// Legacy rows use ordinary process-end settlement.
		obs.ProducerID = ""
		prepared.event.BackgroundWork = &obs
		sm.notifyAgentEvent(execution, prepared.event, startupGeneration)
	}
	return nil
}

func inspectionRetryDelay(attempt int32) time.Duration {
	delay := inspectionRetryBaseDelay
	for i := int32(1); i < attempt && delay < inspectionRetryMaxDelay; i++ {
		delay *= 2
	}
	return min(delay, inspectionRetryMaxDelay)
}
