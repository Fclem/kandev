//go:build !windows

package acpdbg

import (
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
