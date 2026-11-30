package lifecycle

import (
	"sync"

	"github.com/google/uuid"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// executionCounterEpoch is a random identity for one AgentExecution object,
// which owns the prompt-generation counter. A rebuilt object gets a new epoch
// even when it reuses the same AgentExecutionID.
type executionCounterEpoch struct {
	once  sync.Once
	value string
}

// CounterEpoch returns this execution object's counter epoch, created on
// first use.
func (e *AgentExecution) CounterEpoch() string {
	e.counterEpoch.once.Do(func() { e.counterEpoch.value = uuid.NewString() })
	return e.counterEpoch.value
}

// resolveBackgroundWorkOrigin fills an unset origin turn during live
// application. An ordinary observation uses the receiving prompt's
// generation. An inspection observation uses its launch generation only when
// the launch was stamped in this object's counter epoch, since a rebuilt
// object reuses generation numbers; the store still prefers a settled launch
// submission and keeps a stored origin. Replay never runs this path.
func resolveBackgroundWorkOrigin(execution *AgentExecution, event agentctl.AgentEvent) {
	work := event.BackgroundWork
	if work == nil || work.OriginTurnID != "" {
		return
	}
	if !work.InspectionOnly {
		work.OriginTurnID = execution.promptTurnIDForGeneration(event.PromptGeneration)
		return
	}
	work.OriginTurnID = inspectionLaunchOrigin(execution, work)
}

// inspectionLaunchOrigin resolves an inspection observation's launch turn
// from its launch generation, only when the launch was stamped in this
// execution object's counter epoch.
func inspectionLaunchOrigin(execution *AgentExecution, work *streams.WorkloadRunObservation) string {
	if work == nil || work.LaunchCounterEpoch == "" || work.LaunchCounterEpoch != execution.CounterEpoch() {
		return ""
	}
	return execution.promptTurnIDForGeneration(work.LaunchPromptGeneration)
}
