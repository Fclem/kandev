package acp

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.3, AC-AGENTS-BACKGROUND-WORK-012.7
func TestReviewRound24AbandonOwnsStampedSDKBacklog(t *testing.T) {
	t.Setenv("KANDEV_ACP_NOTIF_QUEUE", "1024")
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		first := startOMPPrompt(a, 1)
		firstID := wire.read(t, acpsdk.AgentMethodSessionPrompt)
		parkOMPPromptForwarding(t, a, wire)
		fillRound24SDKBacklog(t, a, wire)

		cancelled := startOMPWireCancel(a)
		wire.read(t, acpsdk.AgentMethodSessionCancel)
		require.ErrorIs(t, awaitOMPWireResult(t, cancelled), ErrTurnCancelNotAcknowledged)
		require.ErrorIs(t, awaitOMPWireResult(t, first), errPromptAbandonedAfterCancel)
		_, _, err := a.ClaimNativeRestore(t.Context(), "native-1")
		require.ErrorIs(t, err, errRestoreAfterUnobservedPrompt)

		second := startOMPPrompt(a, 2)
		synctest.Wait()
		drained := drainOMPWireEvents(a)
		secondID := wire.read(t, acpsdk.AgentMethodSessionPrompt)
		wire.launch(t, "unproven")
		wire.reply(t, firstID)
		wire.update(t, round24Read("successor-read"))
		wire.launch(t, "successor-bash")
		sendRound23Text(t, wire, "successor answer")
		wire.reply(t, secondID)
		require.NoError(t, awaitOMPWireResult(t, second))

		offers := make(map[string]streams.WorkloadRunObservation)
		for _, offer := range a.InspectionOffers() {
			offers[offer.SourceCallID] = offer
		}
		require.NoError(t, a.Close())
		events := <-drained
		assertRound24CardOwner(t, events, "predecessor-read", 1, "submission-1", toolStatusCancelled)
		assertRound24CardOwner(t, events, "successor-read", 2, "submission-successor", toolStatusCancelled)
		assertRound24CardOwner(t, events, "predecessor-bash", 1, "submission-1", toolStatusComplete)
		assertRound24CardOwner(t, events, "successor-bash", 2, "submission-successor", toolStatusComplete)
		assert.Zero(t, toolUpdatesFor(events, "unproven"), "late ambiguity must not become successor activity")
		require.Len(t, offers, 3)
		assert.Equal(t, "submission-1", offers["predecessor-bash"].LaunchSubmissionID)
		assert.EqualValues(t, 1, offers["predecessor-bash"].LaunchPromptGeneration)
		assert.Equal(t, "successor-epoch", offers["predecessor-bash"].LaunchCounterEpoch)
		assert.Empty(t, offers["unproven"].LaunchSubmissionID)
		assert.Empty(t, offers["successor-bash"].LaunchSubmissionID, "foreground proof does not reopen launch attribution")
	})
}

func fillRound24SDKBacklog(t *testing.T, a *Adapter, wire ompPromptWire) {
	t.Helper()
	// One SDK callback is blocked entering the full adapter FIFO. The tail
	// of the full SDK FIFO has the read card and both bash launch frames.
	capacity := cap(a.notifQueue)
	sdkCapacity := acpNotifQueueCapacity(a.cfg.NotificationQueueCapacity)
	for i := range capacity {
		if i%sdkCapacity == 0 {
			synctest.Wait()
		}
		wire.update(t, ompPromptMessage())
	}
	synctest.Wait()
	require.Len(t, a.notifQueue, capacity)
	// Park one callback before filling the SDK channel itself.
	wire.update(t, ompPromptMessage())
	synctest.Wait()
	for range sdkCapacity - 3 {
		wire.update(t, ompPromptMessage())
	}
	wire.update(t, round24Read("predecessor-read"))
	wire.launch(t, "predecessor-bash")
	synctest.Wait()
	require.Len(t, a.notifQueue, capacity)
}

func round24Read(id string) acpsdk.SessionNotification {
	return acpsdk.SessionNotification{SessionId: "native-1", Update: acpsdk.SessionUpdate{
		ToolCall: &acpsdk.SessionUpdateToolCall{ToolCallId: acpsdk.ToolCallId(id), Title: "read", Kind: acpsdk.ToolKindRead,
			Status: acpsdk.ToolCallStatusPending, RawInput: map[string]any{"path": "README.md"}},
	}}
}

func assertRound24CardOwner(t *testing.T, events []AgentEvent, call string, generation uint64, submission, terminal string) {
	t.Helper()
	var statuses []string
	for _, event := range events {
		if event.ToolCallID == call {
			statuses = append(statuses, event.ToolStatus)
			assert.Equal(t, generation, event.PromptGeneration, "%s %s", call, event.ToolStatus)
			assert.Equal(t, submission, event.DeliverySubmissionID, "%s %s", call, event.ToolStatus)
		}
	}
	assert.Equal(t, []string{string(acpsdk.ToolCallStatusPending), terminal}, statuses, call)
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.3
func TestReviewRound24RestoreReplayUIRequiresUniqueLoad(t *testing.T) {
	for _, abandonedHandle := range []string{"native-1", "native-foreign"} {
		t.Run(abandonedHandle, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, wire := newOMPPromptWire(t)
				a.capabilities.LoadSession = true
				ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
				defer cancel()
				first := startRound24Restore(ctx, a, abandonedHandle)
				firstID := wire.read(t, acpsdk.AgentMethodSessionLoad)
				require.ErrorIs(t, awaitOMPWireResult(t, first), context.DeadlineExceeded)
				wire.read(t, "$/cancel_request")
				second := startRound24Restore(t.Context(), a, "native-1")
				secondID := wire.read(t, acpsdk.AgentMethodSessionLoad)
				sendRound24ReplayUI(t, wire, "native-1", "restoring")
				sendRound24ReplayUI(t, wire, abandonedHandle, "abandoned")
				wire.replyResult(t, secondID, acpsdk.LoadSessionResponse{})
				require.NoError(t, awaitOMPWireResult(t, second))

				if abandonedHandle == "native-1" {
					sendRound24ReplayUI(t, wire, abandonedHandle, "still-abandoned")
					require.ErrorIs(t, awaitOMPWireResult(t, startOMPPrompt(a, 1)), errOMPLoadReplayPending)
				}
				wire.replyResult(t, firstID, acpsdk.LoadSessionResponse{})
				synctest.Wait()
				assertRound24ReplayUI(t, drainEvents(a), abandonedHandle != "native-1")
			})
		})
	}
}

func TestReviewRound24ReplayUIKeepsIngressDecisionAcrossResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		a.capabilities.LoadSession = true
		parkOMPPromptForwarding(t, a, wire)

		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		first := startRound24Restore(ctx, a, "native-1")
		firstID := wire.read(t, acpsdk.AgentMethodSessionLoad)
		require.ErrorIs(t, awaitOMPWireResult(t, first), context.DeadlineExceeded)
		wire.read(t, "$/cancel_request")
		second := startRound24Restore(t.Context(), a, "native-1")
		secondID := wire.read(t, acpsdk.AgentMethodSessionLoad)
		sendRound24ReplayUI(t, wire, "native-1", "ambiguous-at-read")
		wire.replyResult(t, firstID, acpsdk.LoadSessionResponse{})
		sendRound24ReplayUI(t, wire, "native-1", "restoring")
		wire.replyResult(t, secondID, acpsdk.LoadSessionResponse{})

		synctest.Wait()
		drained := drainOMPWireEvents(a)
		require.NoError(t, awaitOMPWireResult(t, second))
		require.NoError(t, a.Close())
		assertRound24ReplayUI(t, <-drained, true)
	})
}

func startRound24Restore(ctx context.Context, a *Adapter, handle string) <-chan error {
	done := make(chan error, 1)
	go func() { done <- a.LoadSession(ctx, handle, nil) }()
	return done
}

func sendRound24ReplayUI(t *testing.T, wire ompPromptWire, handle, name string) {
	t.Helper()
	wire.update(t, acpsdk.SessionNotification{SessionId: acpsdk.SessionId(handle), Update: acpsdk.SessionUpdate{
		Plan: &acpsdk.SessionUpdatePlan{Entries: []acpsdk.PlanEntry{{Content: name,
			Priority: acpsdk.PlanEntryPriorityMedium, Status: acpsdk.PlanEntryStatusPending}}},
	}})
	wire.update(t, acpsdk.SessionNotification{SessionId: acpsdk.SessionId(handle), Update: acpsdk.SessionUpdate{
		AvailableCommandsUpdate: &acpsdk.SessionAvailableCommandsUpdate{
			AvailableCommands: []acpsdk.AvailableCommand{{Name: name, Description: name}},
		},
	}})
}

func assertRound24ReplayUI(t *testing.T, events []AgentEvent, unique bool) {
	t.Helper()
	var plans, commands []string
	for _, event := range events {
		for _, entry := range event.PlanEntries {
			plans = append(plans, entry.Description)
		}
		for _, command := range event.AvailableCommands {
			commands = append(commands, command.Name)
		}
	}
	if unique {
		assert.Equal(t, []string{"restoring"}, plans)
		assert.Equal(t, []string{"restoring"}, commands)
	} else {
		assert.Empty(t, plans, "same-handle overlap cannot identify a Plan's source")
		assert.Empty(t, commands, "same-handle overlap cannot identify the command catalog's source")
	}
}
