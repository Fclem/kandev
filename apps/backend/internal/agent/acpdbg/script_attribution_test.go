//go:build !windows

package acpdbg

import (
	"io"
	"path/filepath"
	"strings"
	"testing"
)

// The helper ends prompt A, then streams more assistant text in the same
// session. That late text belongs to no open prompt and must not satisfy A's
// reply assertion. Text from another native session inside A's window must not
// count either.
func TestScriptReplyExcludesTextAfterResponseAndOtherSessions(t *testing.T) {
	stepsFor := func(want string) string {
		return `{"steps": [
    {"action": "prompt", "name": "a", "text": "Reply."},
    {"action": "await_frame", "since": "a", "timeout": "5s",
     "match": {"params.update.content.text": "LATE"}},
    {"action": "assert_reply_contains", "prompt": "a", "contains": ["` + want + `"]}
  ]}`
	}
	helper := scriptHelper{scenario: "late-text"}
	if _, _, err := runScriptAgainstHelper(t, helper, stepsFor("EARLY")); err != nil {
		t.Fatalf("positive control: RunScript: %v", err)
	}
	for _, want := range []string{"LATE", "FOREIGN"} {
		_, _, err := runScriptAgainstHelper(t, helper, stepsFor(want))
		if err == nil || !strings.Contains(err.Error(), "assert_reply_contains") {
			t.Fatalf("contains %q: RunScript error = %v, want assert_reply_contains failure", want, err)
		}
	}
}

// Prompt B is sent while A's turn is still running. One session runs one turn
// at a time, so text before A's response is A's and text after it is B's.
func TestScriptAttributesOverlappingSameSessionPromptsByTurnOrder(t *testing.T) {
	stepsFor := func(prompt, want string) string {
		return `{"steps": [
    {"action": "prompt", "name": "a", "text": "Start.", "wait": false},
    {"action": "await_frame", "since": "a", "timeout": "5s",
     "match": {"params.update.content.text": "A1"}},
    {"action": "prompt", "name": "b", "text": "Next."},
    {"action": "await_result", "prompt": "a", "timeout": "5s"},
    {"action": "assert_reply_contains", "prompt": "` + prompt + `", "contains": ["` + want + `"]}
  ]}`
	}
	helper := scriptHelper{scenario: "overlap"}
	for _, tc := range []struct{ prompt, want string }{{"a", "A2"}, {"b", "B1"}} {
		if _, _, err := runScriptAgainstHelper(t, helper, stepsFor(tc.prompt, tc.want)); err != nil {
			t.Fatalf("reply of %s contains %s: RunScript: %v", tc.prompt, tc.want, err)
		}
	}
	for _, tc := range []struct{ prompt, want string }{{"b", "A2"}, {"a", "B1"}} {
		_, _, err := runScriptAgainstHelper(t, helper, stepsFor(tc.prompt, tc.want))
		if err == nil || !strings.Contains(err.Error(), "assert_reply_contains") {
			t.Fatalf("reply of %s contains %s: RunScript error = %v, want assert_reply_contains failure", tc.prompt, tc.want, err)
		}
	}
}

// The helper writes the run-wide invalidation record on the final, immediate
// step. A capture whose invalidation record exists at exit is not a success.
func TestScriptInvalidationRecordAfterLastWaitFailsRun(t *testing.T) {
	steps := `{
  "invalid_if_files": ["hook-timeout"],
  "steps": [
    {"action": "prompt", "name": "a", "text": "Reply."},
    {"action": "write_file", "name": "%s", "file": "%s"}
  ]}`
	ok := strings.ReplaceAll(steps, "%s", "unrelated")
	if _, _, err := runScriptAgainstHelper(t, scriptHelper{scenario: "late-text"}, ok); err != nil {
		t.Fatalf("positive control: RunScript: %v", err)
	}
	invalid := strings.ReplaceAll(steps, "%s", "hook-timeout")
	_, _, err := runScriptAgainstHelper(t, scriptHelper{scenario: "late-text"}, invalid)
	if err == nil || !strings.Contains(err.Error(), "capture invalidated") {
		t.Fatalf("RunScript error = %v, want capture invalidated", err)
	}
}

// await_frame sees every received frame in logical order: a matched prompt
// reply and a serviced agent request are recorded like notifications.
func TestScriptAwaitFrameMatchesRepliesAndServicedRequests(t *testing.T) {
	steps := `{
  "permissions": [{"kind": "execute", "input": {"command": "sleep 3; echo ok"}}],
  "steps": [
    {"action": "prompt", "name": "run", "text": "Run the command.", "wait": false},
    {"action": "await_frame", "since": "run", "timeout": "5s", "match": {"method": "session/request_permission"}},
    {"action": "await_frame", "since": "run", "timeout": "5s", "match": {"result.stopReason": "end_turn"}},
    {"action": "assert_reply_contains", "prompt": "run", "contains": ["PERMISSION:opt-once"]}
  ]}`
	if _, _, err := runScriptAgainstHelper(t, scriptHelper{scenario: "permission", command: "sleep 3; echo ok"}, steps); err != nil {
		t.Fatalf("RunScript: %v", err)
	}
}

// A step without since starts after every frame an earlier step consumed, so
// it cannot match the reply its preceding prompt already collected.
func TestScriptAwaitFrameStartsAfterConsumedReply(t *testing.T) {
	steps := `{"steps": [
    {"action": "prompt", "name": "a", "text": "Reply."},
    {"action": "await_frame", "timeout": "150ms", "match": {"result.stopReason": "end_turn"}}
  ]}`
	if _, _, err := runScriptAgainstHelper(t, scriptHelper{scenario: "bash"}, steps); err == nil {
		t.Fatal("await_frame matched a reply the previous step already consumed")
	}
}

// Adjacent replies keep their reader order independently of request order.
func TestScriptFrameHistoryKeepsWireOrderOfAdjacentReplies(t *testing.T) {
	r := &Runner{pending: make(map[int]chan Frame)}
	for _, id := range []int{1, 2} {
		if err := r.registerResponse(id, nil); err != nil {
			t.Fatal(err)
		}
	}
	s := &scriptRun{r: r, open: map[int]*scriptPrompt{1: {}, 2: {}}}
	r.routeResponse(Frame{"id": float64(2), "result": map[string]any{"tag": "first on the wire"}})
	r.routeResponse(Frame{"id": float64(1), "result": map[string]any{"tag": "second on the wire"}})
	if err := s.drain(); err != nil {
		t.Fatal(err)
	}
	if len(s.frames) != 2 || s.frames[0].ID() != float64(2) || s.frames[1].ID() != float64(1) {
		t.Fatalf("frame history = %+v, want reply 2 then reply 1", s.frames)
	}
}

func TestScriptFramePrefixIncludesRoutedReplyBeforeLaterNotification(t *testing.T) {
	rec, err := NewRecorder(filepath.Join(t.TempDir(), "frames.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rec.Close() })
	r := &Runner{rec: rec, framer: NewFramer(io.Discard, strings.NewReader("")), pending: make(map[int]chan Frame)}
	s := &scriptRun{r: r, script: &Script{}, saved: map[string]Frame{}, frameMarks: map[string]int{}}
	r.pushOOB(Frame{"method": "already-consumed", "jsonrpc": "2.0"})
	if err := s.drain(); err != nil {
		t.Fatal(err)
	}
	s.frameMarks["exclusive"] = s.frameMark()
	call, err := s.sendRequest("session/prompt", nil)
	if err != nil {
		t.Fatal(err)
	}
	// No reply was available at the last drain. The next reader prefix
	// includes both routes, with the reply before the new notification.
	r.routeResponse(Frame{"id": float64(call.id), "jsonrpc": "2.0", "result": map[string]any{"stopReason": "end_turn"}})
	r.pushOOB(Frame{"method": "arrived-later", "jsonrpc": "2.0"})
	if err := s.drainFrames(); err != nil {
		t.Fatal(err)
	}
	if len(s.frames) != 3 || s.frames[1].ID() != float64(call.id) {
		t.Fatalf("reader prefix omitted or reordered reply: %+v", s.frames)
	}
	step := ScriptStep{Since: "exclusive", Save: "match", Match: map[string]any{"jsonrpc": "2.0"}}
	if err := s.stepAwaitFrame(t.Context(), step); err != nil {
		t.Fatal(err)
	}
	if got := s.saved["match"].ID(); got != float64(call.id) {
		t.Fatalf("matched frame %v, want the first reply after the exclusive mark", s.saved["match"])
	}
}

func (a *fakeScriptAgent) lateTextPrompt(id any) {
	a.text("EARLY")
	a.write(map[string]any{
		"jsonrpc": "2.0", "method": "session/update",
		"params": map[string]any{"sessionId": "s2", "update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": "FOREIGN"},
		}},
	})
	a.respond(id, map[string]any{"stopReason": "end_turn"})
	a.text("LATE")
}

func (a *fakeScriptAgent) overlapPrompt(id any) {
	if a.prompts == 1 {
		a.text("A1")
		a.pendingPrompt = id
		return
	}
	a.text("A2")
	a.respond(a.pendingPrompt, map[string]any{"stopReason": "end_turn"})
	a.pendingPrompt = nil
	a.text("B1")
	a.respond(id, map[string]any{"stopReason": "end_turn"})
}
