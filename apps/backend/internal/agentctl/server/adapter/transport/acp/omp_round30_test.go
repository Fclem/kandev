package acp

import (
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound30LivePlanAfterReplyWinsOverReplay(t *testing.T) {
	for _, name := range []string{"current", "empty"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testRound30LivePlan(t, name == "empty") })
		})
	}
}

func testRound30LivePlan(t *testing.T, empty bool) {
	t.Helper()
	a, wire := newOMPPromptWire(t)
	a.capabilities.LoadSession = true
	parkOMPPromptForwarding(t, a, wire)
	restore := startRound24Restore(t.Context(), a, "native-1")
	id := wire.read(t, sdk.AgentMethodSessionLoad)
	sendRound24ReplayUI(t, wire, "native-1", "historic")
	wire.replyResult(t, id, sdk.LoadSessionResponse{})
	if empty {
		wire.update(t, sdk.SessionNotification{SessionId: "native-1", Update: sdk.SessionUpdate{
			Plan: &sdk.SessionUpdatePlan{Entries: []sdk.PlanEntry{}},
		}})
		wire.update(t, sdk.SessionNotification{SessionId: "native-1", Update: sdk.SessionUpdate{
			AvailableCommandsUpdate: &sdk.SessionAvailableCommandsUpdate{AvailableCommands: []sdk.AvailableCommand{{Name: "current"}}},
		}})
	} else {
		sendRound24ReplayUI(t, wire, "native-1", "current")
	}
	synctest.Wait()
	drained := drainOMPWireEvents(a)
	require.NoError(t, awaitOMPWireResult(t, restore))
	require.NoError(t, a.Close())
	var plans [][]string
	var commands []string
	for _, e := range <-drained {
		if e.Type == streams.EventTypePlan {
			entries := make([]string, 0, len(e.PlanEntries))
			for _, entry := range e.PlanEntries {
				entries = append(entries, entry.Description)
			}
			plans = append(plans, entries)
		}
		for _, command := range e.AvailableCommands {
			commands = append(commands, command.Name)
		}
	}
	want := [][]string{{"current"}}
	if empty {
		want = [][]string{{}}
	}
	assert.Equal(t, want, plans)
	assert.Equal(t, []string{"current"}, commands)
}
