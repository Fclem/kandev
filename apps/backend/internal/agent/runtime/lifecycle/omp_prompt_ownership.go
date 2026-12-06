package lifecycle

import (
	"context"
	"errors"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/repository/repoerrors"
)

const ompCancelledToolStatus = "cancelled"

func ompPromptOwnedFrame(execution *AgentExecution, event agentctl.AgentEvent) bool {
	return execution != nil && execution.AgentID == ompAgentID &&
		(event.DeliverySubmissionID != "" || event.PromptCounterEpoch != "" ||
			event.PromptGeneration != 0 || event.OMPPromptUncertain || event.StaleOMPPrompt)
}

// A counter is local to one execution object. A retained prompt may survive
// an attachment to a new object; only its exact submission can cross epochs.
func (e *AgentExecution) staleOMPPromptLocked(event agentctl.AgentEvent) bool {
	if !ompPromptOwnedFrame(e, event) {
		return false
	}
	if event.StaleOMPPrompt || event.OMPPromptUncertain {
		return true
	}
	epochKnown := event.PromptCounterEpoch != ""
	foreignEpoch := epochKnown && event.PromptCounterEpoch != e.CounterEpoch()
	if current := currentDeliverySubmissionID(e); current != "" && event.DeliverySubmissionID != "" {
		if deliverySubmissionIdentityForPrompt(current, "") != deliverySubmissionIdentityForPrompt(event.DeliverySubmissionID, "") {
			return true
		}
		if foreignEpoch || !epochKnown {
			return false // Exact retained/legacy submission; the counters are not comparable.
		}
	}
	if foreignEpoch {
		return true
	}
	return event.PromptGeneration != 0 && !e.recoveredPromptGenerationPending.Load() &&
		(event.PromptGeneration < e.promptGeneration || (epochKnown && event.PromptGeneration != e.promptGeneration))
}

// OMPPromptMarkerIsStale rechecks the owner after an asynchronous stream
// publication. A successor can take the session before the bus consumes it.
func (m *Manager) OMPPromptMarkerIsStale(sessionID, executionID string, data *AgentStreamEventData) bool {
	execution, ok := m.executionStore.GetBySessionID(sessionID)
	if !ok || execution.ID != executionID {
		return true
	}
	execution.promptLifecycleMu.Lock()
	defer execution.promptLifecycleMu.Unlock()
	if current, _ := m.executionStore.GetBySessionID(sessionID); current != execution {
		return true
	}
	return execution.staleOMPPromptLocked(agentctl.AgentEvent{
		PromptGeneration:   data.PromptGeneration,
		PromptCounterEpoch: data.PromptCounterEpoch, DeliverySubmissionID: data.DeliverySubmissionID,
	})
}

func (e *AgentExecution) qualifyOMPPromptEvent(event agentctl.AgentEvent) agentctl.AgentEvent {
	if !ompPromptOwnedFrame(e, event) {
		return event
	}
	e.promptLifecycleMu.Lock()
	defer e.promptLifecycleMu.Unlock()
	event.StaleOMPPrompt = e.staleOMPPromptLocked(event)
	if event.StaleOMPPrompt && event.TurnID == e.promptTurnID {
		event.TurnID = ""
	}
	if event.TurnID != "" {
		return event
	}
	if !event.StaleOMPPrompt {
		if event.PromptCounterEpoch != "" && event.PromptCounterEpoch != e.CounterEpoch() {
			event.TurnID = e.promptTurnID
		} else {
			event.TurnID = e.promptTurnIDForEventLocked(event)
		}
	} else if event.PromptGeneration != 0 && event.PromptGeneration < e.promptGeneration &&
		(event.PromptCounterEpoch == e.CounterEpoch() || (event.PromptCounterEpoch == "" && event.DeliveryStreamID == "")) {
		event.TurnID = e.promptTurnIDs[event.PromptGeneration]
	}
	return event
}

func staleOMPCardReconciliation(event agentctl.AgentEvent) bool {
	return event.StaleOMPPrompt && event.ToolStatus == ompCancelledToolStatus &&
		(event.Type == streams.EventTypeToolUpdate || event.Type == streams.EventTypeShellOutputUpdate)
}

func needsStaleOMPPromptTurn(event *agentctl.AgentEvent) bool {
	return event.StaleOMPPrompt && event.TurnID == "" && event.DeliverySubmissionID != "" &&
		(event.Type == streams.EventTypeComplete || event.Type == streams.EventTypeError || staleOMPCardReconciliation(*event))
}

func resolveStaleOMPPromptTurn(ctx context.Context, event *agentctl.AgentEvent, execution *AgentExecution, repository AgentDeliveryRepository) error {
	if !needsStaleOMPPromptTurn(event) {
		return nil
	}
	reader, ok := repository.(agentDeliverySubmissionMetadataReader)
	if !ok {
		return nil
	}
	owner, err := reader.GetAgentDeliverySubmissionMetadata(ctx, event.DeliverySubmissionID)
	if errors.Is(err, repoerrors.ErrAgentDeliverySubmissionNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if owner != nil && owner.ID == event.DeliverySubmissionID && owner.SessionID == execution.SessionID &&
		owner.IncarnationID == event.DeliveryIncarnationID && owner.HarnessGeneration == int64(event.DeliveryHarnessGeneration) &&
		owner.TerminalStreamID == event.DeliveryStreamID {
		event.TurnID = owner.TerminalTurnID
	}
	return nil
}
