package lifecycle

import (
	"testing"

	"github.com/stretchr/testify/require"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// Live application of an inspection observation whose launch submission has
// not settled resolves its origin from the launch generation, but only within
// the same counter epoch. A later prompt never supplies the origin, and an
// origin already on the observation is kept.
func TestInspectionOriginFallsBackToSameEpochLaunchGeneration(t *testing.T) {
	manager, _ := createTestManagerWithTracking()
	execution := createTestExecution("execution", "task", "session")
	execution.promptLifecycleMu.Lock()
	execution.promptGeneration = 8
	execution.promptTurnID = "turn-later-prompt"
	execution.promptTurnIDs = map[uint64]string{7: "turn-launch", 8: "turn-later-prompt"}
	execution.promptLifecycleMu.Unlock()
	epoch := execution.CounterEpoch()

	for _, test := range []struct {
		name   string
		epoch  string
		origin string
		want   string
	}{
		{name: "same epoch", epoch: epoch, want: "turn-launch"},
		{name: "earlier epoch reuses the generation", epoch: "epoch-of-a-rebuilt-object"},
		{name: "no epoch", epoch: ""},
		{name: "existing origin kept", epoch: epoch, origin: "turn-existing", want: "turn-existing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation := &streams.WorkloadRunObservation{
				WorkID: "omp:work", Kind: streams.WorkloadKindShell, State: streams.RunStateRunning,
				Revision: 1, InspectionOnly: true, OriginTurnID: test.origin,
				LaunchSubmissionID: "submission-unsettled", LaunchPromptGeneration: 7, LaunchCounterEpoch: test.epoch,
			}
			result := manager.handleAgentEventState(execution, agentctl.AgentEvent{
				Type:             streams.EventTypeBackgroundWorkUpdated,
				PromptGeneration: 8,
				BackgroundWork:   observation,
			})
			require.Equal(t, test.want, result.BackgroundWork.OriginTurnID)
		})
	}
}
