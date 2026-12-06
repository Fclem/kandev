package acp

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound31NewSessionMetadataAtBinding(t *testing.T) {
	for _, name := range []string{"new", "reset", "canceled", "refused", "malformed"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testRound31NewMetadata(t, name) })
		})
	}
}

func testRound31NewMetadata(t *testing.T, name string) {
	t.Helper()
	a, wire := newOMPPromptWire(t)
	parkOMPPromptForwarding(t, a, wire)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	create := a.NewSession
	if name == "reset" {
		create = a.ResetSession
	}
	done := startRound31Create(ctx, create)
	id := wire.read(t, sdk.AgentMethodSessionNew)
	wire.replyResult(t, json.RawMessage(`999`), sdk.NewSessionResponse{SessionId: "unmatched"})
	sendRound24ReplayUI(t, wire, "unmatched", "wrong-request")
	switch name {
	case "refused":
		require.NoError(t, wire.out.Encode(map[string]any{"jsonrpc": "2.0", "id": id,
			"error": map[string]any{"code": -32603, "message": "session refused"}}))
	case "malformed":
		wire.replyResult(t, id, map[string]string{"sessionId": ""})
	default:
		wire.replyResult(t, id, sdk.NewSessionResponse{SessionId: "native-2"})
	}
	// OMP emits this catalog shape immediately after replying to session/new.
	const catalog = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"native-2","update":{"sessionUpdate":"available_commands_update","availableCommands":[{"name":"model","description":"Switch model","input":{"hint":"<model>"}}]}}}`
	require.NoError(t, wire.out.Encode(json.RawMessage(catalog)))
	wire.update(t, sdk.SessionNotification{SessionId: "native-2", Update: sdk.SessionUpdate{
		Plan: &sdk.SessionUpdatePlan{Entries: []sdk.PlanEntry{{Content: "initial plan",
			Priority: sdk.PlanEntryPriorityMedium, Status: sdk.PlanEntryStatusPending}}},
	}})
	sendRound24ReplayUI(t, wire, "never-bound", "unrelated")
	synctest.Wait()
	require.Equal(t, "native-1", a.GetSessionID(), "the worker is still parked before binding")
	var err error
	if name == "canceled" {
		cancel()
		err = awaitOMPWireResult(t, done)
		assert.ErrorIs(t, err, context.Canceled)
	}
	drained := drainOMPWireEvents(a)
	if name != "canceled" {
		err = awaitOMPWireResult(t, done)
	}
	committed := name == "new" || name == "reset"
	if committed {
		assert.NoError(t, err)
		assert.Equal(t, "native-2", a.GetSessionID())
		sendRound24ReplayUI(t, wire, "native-1", "retired")
	} else {
		assert.Error(t, err)
		assert.Equal(t, "native-1", a.GetSessionID())
		sendRound24ReplayUI(t, wire, "native-2", "abandoned")
		sendRound24ReplayUI(t, wire, "native-1", "still-current")
	}
	synctest.Wait()
	require.NoError(t, a.Close())
	assertRound31Metadata(t, <-drained, committed)
}

func startRound31Create(ctx context.Context, create func(context.Context, []types.McpServer) (string, error)) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := create(ctx, nil)
		done <- err
	}()
	return done
}

func assertRound31Metadata(t *testing.T, events []AgentEvent, committed bool) {
	t.Helper()
	var plans, commands []string
	for _, event := range events {
		for _, entry := range event.PlanEntries {
			plans = append(plans, event.SessionID+":"+entry.Description)
		}
		for _, command := range event.AvailableCommands {
			commands = append(commands, event.SessionID+":"+command.Name)
		}
	}
	if committed {
		assert.Equal(t, []string{"native-2:initial plan"}, plans)
		assert.Equal(t, []string{"native-2:model"}, commands)
	} else {
		assert.Equal(t, []string{"native-1:still-current"}, plans)
		assert.Equal(t, []string{"native-1:still-current"}, commands)
	}
}
