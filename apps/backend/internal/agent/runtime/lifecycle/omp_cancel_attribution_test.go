package lifecycle

import (
	"testing"

	"github.com/stretchr/testify/require"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

func TestOMPPredecessorCardDoesNotReplaceCurrentDeliveryOwner(t *testing.T) {
	execution := &AgentExecution{AgentID: ompAgentID, promptGeneration: 2, promptTurnIDs: map[uint64]string{1: "prior-turn"}}
	execution.setDeliverySubmissionID("successor")
	card := agentctl.AgentEvent{Type: streams.EventTypeToolUpdate, PromptGeneration: 1,
		ToolStatus: "cancelled", ToolCallID: "predecessor-card", DeliverySubmissionID: "predecessor"}
	execution.setActiveTool(activeTopLevelTool{ToolCallID: card.ToolCallID, Status: "in_progress"})
	prepared := preparedLegacyAgentEvent(execution, card)
	require.True(t, prepared.event.StaleOMPPrompt)
	require.Equal(t, "successor", execution.deliverySubmissionIDSnapshot())
	reconciled := (&Manager{}).handleAgentEventState(execution, prepared.event)
	require.Equal(t, "prior-turn", reconciled.TurnID)
	require.NotNil(t, execution.activeToolSnapshot(), "stale cancellation cannot clear the successor's active tool")
}
