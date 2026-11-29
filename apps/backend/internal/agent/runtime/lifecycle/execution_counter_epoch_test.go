package lifecycle

import (
	"context"
	"testing"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
)

// A rebuilt execution object reuses generation numbers under the same
// AgentExecutionID, so each object needs its own stable epoch.
func TestExecutionCounterEpochIsStablePerObjectAndDistinctAcrossObjects(t *testing.T) {
	first := &AgentExecution{ID: "execution-1"}
	rebuilt := &AgentExecution{ID: "execution-1"}
	epoch := first.CounterEpoch()
	if epoch == "" || first.CounterEpoch() != epoch {
		t.Fatal("an execution's counter epoch is empty or unstable")
	}
	if first.CounterEpoch() == rebuilt.CounterEpoch() {
		t.Fatal("a rebuilt execution object shares the previous object's epoch")
	}
	ctx := agentctl.WithPromptCounterEpoch(context.Background(), first.CounterEpoch())
	if got := agentctl.PromptCounterEpochFromContext(ctx); got != first.CounterEpoch() {
		t.Fatalf("prompt epoch = %q, want the execution's", got)
	}
}
