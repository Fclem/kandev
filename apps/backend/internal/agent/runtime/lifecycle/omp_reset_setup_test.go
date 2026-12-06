package lifecycle

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/events"
	"github.com/kandev/kandev/internal/events/bus"
	v1 "github.com/kandev/kandev/pkg/api/v1"
	ws "github.com/kandev/kandev/pkg/websocket"
)

const (
	resetNativeA  = "native-A"
	resetNativeB  = "native-B"
	resetAttemptA = "attempt-A"
	resetAttemptB = "attempt-B"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound32ResetBindingMetadataAtLifecycle(t *testing.T) {
	f := newResetSetupFixture(t)
	early := []map[string]any{
		resetPlan(resetNativeA, resetAttemptA, "prior A"),
		resetPlan(resetNativeB, "wrong-attempt", "wrong owner"),
		resetPlan("wrong-native", resetAttemptB, "wrong handle"),
		resetPlan(resetNativeB, "", "unqualified plan"),
		resetPlan(resetNativeB, resetAttemptB, "early B"),
	}
	final := []map[string]any{resetPlan(resetNativeB, resetAttemptB, "final B")}
	_, _, epoch := f.execution.promptActivitySnapshot()
	f.reset(t, early, final)
	assert.Equal(t, [][]streams.PlanEntry{{{Description: "early B"}}, {{Description: "final B"}}}, f.plans)
	f.send(t, resetPlan(resetNativeA, resetAttemptA, "late A"), resetPlan(resetNativeB, "wrong-attempt", "late wrong"),
		resetPlan(resetNativeB, resetAttemptB, "late B"), resetPlan(resetNativeB, resetAttemptB, ""))
	assert.Equal(t, [][]streams.PlanEntry{{{Description: "early B"}}, {{Description: "final B"}}, {{Description: "late B"}}, nil}, f.plans)
	assert.Equal(t, v1.AgentStatusReady, f.execution.Status)
	assert.Zero(t, f.running)
	_, active, currentEpoch := f.execution.promptActivitySnapshot()
	assert.False(t, active)
	assert.Equal(t, epoch, currentEpoch)

	f.send(t, resetPlan(resetNativeB, "", "live prompt plan"))
	require.NotEmpty(t, f.plans)
	assert.Equal(t, []streams.PlanEntry{{Description: "live prompt plan"}}, f.plans[len(f.plans)-1])
	assert.Equal(t, v1.AgentStatusRunning, f.execution.Status)
	assert.Equal(t, 1, f.running)
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound32ResetBindingMCPAtLifecycle(t *testing.T) {
	for _, preambleEarly := range []bool{true, false} {
		name := "final-drain"
		if preambleEarly {
			name = "before-reply"
		}
		t.Run(name, func(t *testing.T) { testResetBindingMCP(t, preambleEarly) })
	}
}

func testResetBindingMCP(t *testing.T, preambleEarly bool) {
	t.Helper()
	f := newResetSetupFixture(t)
	f.send(t, resetMCPStart(resetNativeA, resetAttemptA), resetMCPEvidence(resetNativeA, resetAttemptA, "outgoing", streams.MCPAttachmentEvidenceToolCallObserved))
	early := []map[string]any{
		resetMCPStart(resetNativeB, "refused"), resetMCPStart("wrong-native", resetAttemptB),
		resetMCPEvidence(resetNativeA, resetAttemptA, "old-late", streams.MCPAttachmentEvidenceToolCallObserved),
	}
	accepted := []map[string]any{
		resetMCPStart(resetNativeB, resetAttemptB),
		resetMCPEvidence(resetNativeB, resetAttemptB, "kandev", streams.MCPAttachmentEvidenceInitializeObserved),
	}
	var final []map[string]any
	if preambleEarly {
		early = append(early, accepted...)
	} else {
		final = accepted[:1]
		// The stream posts evidence while final preamble publication is held.
		// The reset must not open the live gate until that preamble is visible.
		f.atPreamble = func() { f.send(t, accepted[1:]...) }
	}
	f.reset(t, early, final)
	assert.Equal(t, resetAttemptB, f.history.Current.AttemptID)
	assert.Equal(t, resetNativeB, f.history.Current.ACPSessionID)
	assert.Equal(t, []string{resetAttemptA, resetAttemptB}, f.preambles)
	server, _ := f.history.CurrentServer("kandev")
	assert.Equal(t, streams.MCPAttachmentStatusConnected, server.Status)
	misattributed := resetMCPEvidence(resetNativeB, "refused", "wrong-payload", streams.MCPAttachmentEvidenceToolCallObserved)
	misattributed["omp_setup_attempt_id"] = resetAttemptB
	f.send(t, resetMCPStart(resetNativeB, resetAttemptB), resetMCPStart(resetNativeB, "refused"),
		resetMCPEvidence(resetNativeB, "refused", "refused", streams.MCPAttachmentEvidenceToolCallObserved),
		resetMCPEvidence("wrong-native", resetAttemptB, "wrong-native", streams.MCPAttachmentEvidenceToolCallObserved),
		misattributed,
		resetMCPEvidence(resetNativeA, resetAttemptA, "old-late", streams.MCPAttachmentEvidenceToolCallObserved),
		resetMCPEvidence(resetNativeB, resetAttemptB, "kandev", streams.MCPAttachmentEvidenceToolsListObserved))
	server, _ = f.history.CurrentServer("kandev")
	assert.Equal(t, streams.MCPAttachmentStatusActive, server.Status)
	assert.Len(t, f.history.Current.Servers, 1)
	assert.Equal(t, []string{resetAttemptA, resetAttemptB}, f.preambles)
	assert.Equal(t, []streams.MCPAttachmentEvidenceKind{streams.MCPAttachmentEvidenceInitializeObserved, streams.MCPAttachmentEvidenceToolsListObserved}, f.evidence)
	if assert.Len(t, f.history.Previous, 1) {
		assert.Equal(t, resetAttemptA, f.history.Previous[0].AttemptID)
	}
	assert.Equal(t, v1.AgentStatusReady, f.execution.Status)
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound33PredecessorPrefixCannotDropAcceptedMCPPreamble(t *testing.T) {
	f := newResetSetupFixture(t)
	f.send(t, resetMCPStart(resetNativeA, resetAttemptA))
	early := make([]map[string]any, 0, maxContextResetDiagnosticEvents+3)
	for range maxContextResetDiagnosticEvents {
		early = append(early, resetMCPEvidence(resetNativeA, resetAttemptA, "outgoing", streams.MCPAttachmentEvidenceToolCallObserved))
	}
	early = append(early, resetMCPStart(resetNativeB, resetAttemptB),
		resetMCPEvidence(resetNativeB, "refused", "refused", streams.MCPAttachmentEvidenceInitializeObserved),
		resetMCPEvidence(resetNativeB, resetAttemptB, "kandev", streams.MCPAttachmentEvidenceInitializeObserved))
	f.reset(t, early, nil)
	f.send(t, resetMCPStart(resetNativeA, resetAttemptA), resetMCPStart(resetNativeB, "refused"),
		resetMCPEvidence(resetNativeA, resetAttemptA, "old-late", streams.MCPAttachmentEvidenceToolCallObserved),
		resetMCPEvidence(resetNativeB, resetAttemptB, "kandev", streams.MCPAttachmentEvidenceToolsListObserved))
	assert.Equal(t, []string{resetAttemptA, resetAttemptB}, f.preambles)
	assert.Equal(t, resetAttemptB, f.history.Current.AttemptID)
	server, _ := f.history.CurrentServer("kandev")
	assert.Equal(t, streams.MCPAttachmentStatusActive, server.Status)
	assert.Len(t, f.history.Current.Servers, 1)
	assert.Equal(t, []streams.MCPAttachmentEvidenceKind{streams.MCPAttachmentEvidenceInitializeObserved, streams.MCPAttachmentEvidenceToolsListObserved}, f.evidence)
	require.Len(t, f.history.Previous, 1)
	assert.Empty(t, f.history.Previous[0].Evidence)
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound33ResetPreambleHasSeparateBudget(t *testing.T) {
	f := newResetSetupFixture(t)
	early := make([]map[string]any, 0, maxContextResetDiagnosticEvents+1)
	for range maxContextResetDiagnosticEvents {
		early = append(early, resetMCPEvidence(resetNativeB, "refused", "refused", streams.MCPAttachmentEvidenceInitializeObserved))
	}
	f.reset(t, append(early, resetMCPStart(resetNativeB, resetAttemptB)), nil)
	f.send(t, resetMCPEvidence(resetNativeB, resetAttemptB, "kandev", streams.MCPAttachmentEvidenceInitializeObserved))
	assert.Equal(t, []string{resetAttemptB}, f.preambles)
	assert.Equal(t, resetAttemptB, f.history.Current.AttemptID)
	server, _ := f.history.CurrentServer("kandev")
	assert.Equal(t, streams.MCPAttachmentStatusConnected, server.Status)
	assert.Len(t, f.history.Current.Servers, 1)
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound33MCPReconfigurationAfterLifecycleReset(t *testing.T) {
	f := newResetSetupFixture(t)
	f.reset(t, []map[string]any{resetMCPStart(resetNativeB, resetAttemptB)}, nil)
	const revision = "attempt-B-reconfigured"
	reconfigure := resetMCPStart(resetNativeB, revision)
	reconfigure["omp_previous_mcp_attachment_attempt_id"] = resetAttemptB
	wrong := resetMCPStart(resetNativeB, "wrong-revision")
	wrong["omp_previous_mcp_attachment_attempt_id"] = "wrong-current"
	f.send(t, wrong, reconfigure,
		resetMCPEvidence(resetNativeB, revision, "kandev", streams.MCPAttachmentEvidenceInitializeObserved),
		resetPlan(resetNativeB, resetAttemptB, "same conversation"),
		reconfigure, resetMCPStart(resetNativeB, resetAttemptB),
		resetMCPEvidence(resetNativeB, resetAttemptB, "stale", streams.MCPAttachmentEvidenceToolCallObserved),
		resetMCPEvidence(resetNativeB, revision, "kandev", streams.MCPAttachmentEvidenceToolsListObserved))
	assert.Equal(t, []string{resetAttemptB, revision}, f.preambles)
	assert.Equal(t, revision, f.history.Current.AttemptID)
	assert.Equal(t, [][]streams.PlanEntry{{{Description: "same conversation"}}}, f.plans)
	server, _ := f.history.CurrentServer("kandev")
	assert.Equal(t, streams.MCPAttachmentStatusActive, server.Status)
	assert.Equal(t, []streams.MCPAttachmentEvidenceKind{streams.MCPAttachmentEvidenceInitializeObserved, streams.MCPAttachmentEvidenceToolsListObserved}, f.evidence)
}

func resetPlan(native, owner, text string) map[string]any {
	var entries []streams.PlanEntry
	if text != "" {
		entries = []streams.PlanEntry{{Description: text}}
	}
	return map[string]any{"type": streams.EventTypePlan, "session_id": native, "omp_setup_attempt_id": owner, "plan_entries": entries}
}

func resetMCPStart(native, owner string) map[string]any {
	return map[string]any{"type": streams.EventTypeMCPAttachment, "session_id": native, "omp_setup_attempt_id": owner,
		"mcp_attachment_attempt": streams.MCPAttachmentAttempt{AttemptID: owner, ACPSessionID: native}}
}

func resetMCPEvidence(native, owner, server string, kind streams.MCPAttachmentEvidenceKind) map[string]any {
	return map[string]any{"type": streams.EventTypeMCPAttachment, "session_id": native, "omp_setup_attempt_id": owner,
		"mcp_attachment": streams.MCPAttachmentEvidence{AttemptID: owner, ServerName: server, Kind: kind}}
}

type resetSetupFixture struct {
	ctx         context.Context
	manager     *Manager
	execution   *AgentExecution
	write       func(any) error
	request     <-chan ws.Message
	processed   chan struct{}
	atBootReady func()
	client      *agentctl.Client
	atPreamble  func()
	plans       [][]streams.PlanEntry
	commands    [][]streams.AvailableCommand
	setupOrder  []string
	running     int
	history     streams.MCPAttachmentHistory
	preambles   []string
	evidence    []streams.MCPAttachmentEvidenceKind
}

func newResetSetupFixture(t *testing.T) *resetSetupFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	mgr := newTestManager(t)
	connected, request := make(chan *websocket.Conn, 1), make(chan ws.Message, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		connected <- conn
		var msg ws.Message
		for conn.ReadJSON(&msg) == nil {
			request <- msg
		}
	}))
	t.Cleanup(server.Close)
	client := createTestClient(t, server.URL)
	t.Cleanup(client.Close)
	execution := runtimeConfigResetExecution(client, true)
	execution.AgentID, execution.ACPSessionID, execution.Status = ompAgentID, resetNativeA, v1.AgentStatusReady
	const model = "original-model"
	execution.SetModelState(&CachedModelState{CurrentModelID: model})
	generation := execution.beginStartupAttempt()
	require.NoError(t, mgr.executionStore.Add(execution))
	f := &resetSetupFixture{ctx: ctx, manager: mgr, execution: execution, client: client, request: request, processed: make(chan struct{}, 1)}
	mgr.eventBus.(*MockEventBus).OnPublish = f.observe
	require.NoError(t, client.StreamUpdates(ctx, func(event agentctl.AgentEvent) {
		mgr.handleAgentEventWithStartupGeneration(execution, event, generation)
		f.processed <- struct{}{}
	}, nil, nil))
	f.write = (<-connected).WriteJSON
	return f
}

func (f *resetSetupFixture) observe(_ string, event *bus.Event) {
	switch event.Type {
	case events.AgentBootReady:
		if f.atBootReady != nil {
			f.atBootReady()
		}
	case events.AvailableCommandsUpdated:
		f.commands = append(f.commands, event.Data.(AvailableCommandsEventPayload).AvailableCommands)
		f.setupOrder = append(f.setupOrder, "commands")
	case events.AgentRunning:
		f.running++
	case events.AgentStream:
		data := event.Data.(AgentStreamEventPayload).Data
		if data.Type == streams.EventTypePlan {
			f.plans = append(f.plans, data.PlanEntries)
			f.setupOrder = append(f.setupOrder, "plan")
		}
		if attempt := data.MCPAttachmentAttempt; attempt != nil {
			if attempt.AttemptID == resetAttemptB && f.atPreamble != nil {
				atPreamble := f.atPreamble
				f.atPreamble = nil
				atPreamble()
			}
			f.preambles = append(f.preambles, attempt.AttemptID)
			f.setupOrder = append(f.setupOrder, attempt.AttemptID)
			f.history.StartAttempt(*attempt)
		}
		if evidence := data.MCPAttachment; evidence != nil {
			if evidence.AttemptID != resetAttemptA || evidence.ServerName != "outgoing" {
				f.evidence = append(f.evidence, evidence.Kind)
			}
			if evidence.Kind == streams.MCPAttachmentEvidenceInitializeObserved || evidence.Kind == streams.MCPAttachmentEvidenceToolsListObserved {
				f.setupOrder = append(f.setupOrder, string(evidence.Kind))
			}
			f.history.Apply(*evidence)
		}
	}
}

func (f *resetSetupFixture) send(t *testing.T, frames ...map[string]any) {
	t.Helper()
	for _, frame := range frames {
		require.NoError(t, f.write(frame))
		select {
		case <-f.processed:
		case <-f.ctx.Done():
			t.Fatal("agent event did not reach lifecycle ingress")
		}
	}
}

func (f *resetSetupFixture) reset(t *testing.T, early, final []map[string]any) {
	t.Helper()
	// The boot-ready publication is deliberately held until the last batch has
	// reached the in-flight boundary, after both explicit reset drains.
	f.atBootReady = func() { f.send(t, final...) }
	done := make(chan error, 1)
	go func() { done <- f.manager.ResetAgentContext(f.ctx, f.execution.ID) }()
	var request ws.Message
	select {
	case request = <-f.request:
	case <-f.ctx.Done():
		t.Fatal("reset did not reach the public WebSocket request boundary")
	}
	require.Equal(t, "agent.session.reset", request.Action)
	f.send(t, early...)
	response, err := ws.NewResponse(request.ID, request.Action, agentctl.NewSessionResponse{
		Success: true, SessionID: resetNativeB, AttachmentAttemptID: resetAttemptB,
		ModelState: &streams.SessionModelState{CurrentModelID: "original-model"},
	})
	require.NoError(t, err)
	require.NoError(t, f.write(response))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-f.ctx.Done():
		t.Fatal("reset did not finish")
	}
}
