package lifecycle

import (
	"context"
	"testing"
	"time"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/task/models"
	v1 "github.com/kandev/kandev/pkg/api/v1"
	"github.com/stretchr/testify/require"
)

// pausedInspectionProjector holds a projection open and records whether the
// native binding it admitted was still the execution's when it committed.
type pausedInspectionProjector struct {
	AgentDeliveryRepository
	execution *AgentExecution
	entered   chan models.InspectionAdmission
	release   chan struct{}
	committed chan string
}

func (p *pausedInspectionProjector) ProjectInspectionDeliveryEvent(
	_ context.Context, _ *models.AgentDeliveryEvent, _ *models.AgentDeliveryEffect, admission models.InspectionAdmission,
) (bool, error) {
	p.entered <- admission
	<-p.release
	p.committed <- p.execution.ACPSessionID
	return false, nil
}

// A context reset that retires native session A must not commit while an
// inspection projection that admitted A is still committing; otherwise the
// A-bound observation is authorized after A was replaced.
func TestInspectionProjectionSerializesWithContextResetCommit(t *testing.T) {
	mgr := newTestManager(t)
	mock := newRestartMockAgentctlServer(t, false, false)
	mock.modelState = restartDefaultModelState()
	client := createTestClient(t, mock.server.URL)
	t.Cleanup(client.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(t, client.StreamUpdates(ctx, func(agentctl.AgentEvent) {}, nil, nil))
	exec := &AgentExecution{
		ID: "exec-binding-reset", TaskID: "task-1", SessionID: "session-1", AgentProfileID: "profile-1",
		ACPSessionID: "native-a", AgentCommand: "auggie --model test", Status: v1.AgentStatusRunning,
		WorkspacePath: "/workspace", sessionInitialized: true, agentctl: client,
		promptDoneCh: make(chan PromptCompletionSignal, 1),
	}
	require.NoError(t, mgr.executionStore.Add(exec))

	projector := &pausedInspectionProjector{
		execution: exec, entered: make(chan models.InspectionAdmission, 1),
		release: make(chan struct{}), committed: make(chan string, 1),
	}
	prepared := preparedAgentEvent{skipCallback: true, skipAcknowledgement: true}
	projected := make(chan error, 1)
	go func() {
		projected <- mgr.streamManager.processInspectionDeliveryEvent(ctx, exec, client, projector, prepared, 0)
	}()
	admission := <-projector.entered
	require.Equal(t, "native-a", admission.LiveNativeSessionID)

	reset := make(chan error, 1)
	go func() { reset <- mgr.ResetAgentContext(ctx, exec.ID) }()
	select {
	case err := <-reset:
		require.NoError(t, err)
	case <-time.After(time.Second):
	}
	close(projector.release)
	require.Equal(t, "native-a", <-projector.committed,
		"the reset replaced the admitted native session while its projection was committing")
	require.NoError(t, <-projected)
	select {
	case err := <-reset:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("reset did not commit after the projection finished")
	}
	require.Equal(t, "reset-session-456", exec.ACPSessionID)
}
