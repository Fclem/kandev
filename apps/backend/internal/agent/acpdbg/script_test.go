//go:build !windows

package acpdbg

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Environment for the scripted fake agent. The helper process plays a small,
// deterministic OMP-shaped peer so the script engine is exercised over real
// stdio framing, the real recorder, and the real read loop.
const (
	scriptHelperScenarioEnv = "ACPDBG_SCRIPT_SCENARIO"
	scriptHelperMarkerEnv   = "ACPDBG_SCRIPT_MARKER"
	scriptHelperCallEnv     = "ACPDBG_SCRIPT_CALL"
	scriptHelperScratchEnv  = "ACPDBG_SCRIPT_SCRATCH"
	scriptHelperCommandEnv  = "ACPDBG_SCRIPT_COMMAND"
	scriptHelperFileEnv     = "ACPDBG_SCRIPT_FILE"
)

type scriptHelper struct {
	scenario string
	marker   string
	call     string
	command  string
	file     string
	// wantVersion is ScriptOptions.AgentVersion, not helper input.
	wantVersion string
}

func runScriptAgainstHelper(t *testing.T, helper scriptHelper, steps string) (*ScriptResult, string, error) {
	t.Helper()
	script, err := ParseScript([]byte(steps))
	if err != nil {
		t.Fatalf("ParseScript: %v", err)
	}
	return runParsedScriptAgainstHelper(t, helper, script)
}

func runParsedScriptAgainstHelper(t *testing.T, helper scriptHelper, script *Script) (*ScriptResult, string, error) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	scratch := t.TempDir()
	env := append(os.Environ(),
		scriptHelperScenarioEnv+"="+helper.scenario,
		scriptHelperMarkerEnv+"="+helper.marker,
		scriptHelperCallEnv+"="+helper.call,
		scriptHelperScratchEnv+"="+scratch,
		scriptHelperCommandEnv+"="+helper.command,
		scriptHelperFileEnv+"="+helper.file,
	)
	jsonl := filepath.Join(t.TempDir(), "script.jsonl")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	runner, err := NewRunner(ctx, jsonl, RunConfig{
		AgentID:   "omp-acp",
		Command:   []string{self, "-test.run=^TestACPDBGScriptHelperProcess$"},
		Env:       env,
		StartMeta: script.HeaderMeta(),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	result, runErr := RunScript(ctx, runner, script, ScriptOptions{Scratch: scratch, AgentVersion: helper.wantVersion})
	runner.Close("test complete")
	data, err := os.ReadFile(jsonl)
	if err != nil {
		t.Fatalf("read jsonl: %v", err)
	}
	return result, string(data), runErr
}

// bashSteps mirrors the bash-complete fixture: the marker is taken from the
// provider's terminal frame with a bounded regex, never from the reply.
const bashSteps = `{
  "settings": {"defaults": true},
  "steps": [
    {"action": "prompt", "name": "launch", "text": "Launch the job.", "wait": false},
    {"action": "await_frame", "since": "launch", "timeout": "5s",
     "match": {"params.update.rawOutput.details.async.type": "bash", "params.update.rawOutput.details.async.state": "running"},
     "capture": {"call": {"path": "params.update.toolCallId"}}},
    {"action": "await_frame", "since": "launch", "timeout": "5s",
     "match": {"params.update.toolCallId": "${call}", "params.update.rawOutput.details.async.state": "completed"},
     "capture": {"marker": {"path": "params.update.rawOutput.content[0].text", "regex": "([0-9a-f]{24})"}}},
    {"action": "await_result", "prompt": "launch", "expect_stop_reason": "end_turn", "timeout": "5s"},
    {"action": "prompt", "name": "ask", "text": "Which value did the job print?"},
    {"action": "assert_reply_contains", "prompt": "ask", "contains": ["${marker}"]}
  ]
}`

func TestScriptRunsOneStepsFileAgainstDifferentMarkersAndCallIDs(t *testing.T) {
	runs := []scriptHelper{
		{scenario: "bash", marker: "0123456789abcdef01234567", call: "toolu_first"},
		{scenario: "bash", marker: "fedcba9876543210fedcba98", call: "toolu_second"},
	}
	for _, helper := range runs {
		result, jsonl, err := runScriptAgainstHelper(t, helper, bashSteps)
		if err != nil {
			t.Fatalf("RunScript(%s): %v", helper.call, err)
		}
		if result.Steps != 6 {
			t.Fatalf("completed steps = %d, want 6", result.Steps)
		}
		if result.AgentVersion != "19.8.11" {
			t.Fatalf("agent version = %q, want 19.8.11", result.AgentVersion)
		}
		assertCaptureNeverSent(t, jsonl, helper.marker)
		assertHeaderRecordsScript(t, jsonl)
	}
}

func TestScriptReplyAssertionAgainstWrongMarkerFails(t *testing.T) {
	steps := strings.Replace(bashSteps,
		`{"action": "assert_reply_contains", "prompt": "ask", "contains": ["${marker}"]}`,
		`{"action": "assert_reply_contains", "prompt": "ask", "contains": ["aaaaaaaaaaaaaaaaaaaaaaaa"]}`, 1)
	_, _, err := runScriptAgainstHelper(t, scriptHelper{
		scenario: "bash", marker: "0123456789abcdef01234567", call: "toolu_first",
	}, steps)
	if err == nil || !strings.Contains(err.Error(), "assert_reply_contains") {
		t.Fatalf("RunScript error = %v, want assert_reply_contains failure", err)
	}
}

func TestScriptCaptureReferenceDoesNotMatchAnotherFrame(t *testing.T) {
	// The helper settles a second job whose call ID differs from the captured
	// launch. The reference must not match that frame, so the step times out.
	steps := `{"steps": [
    {"action": "prompt", "name": "launch", "text": "Launch two jobs.", "wait": false},
    {"action": "await_frame", "since": "launch", "timeout": "5s",
     "match": {"params.update.rawOutput.details.async.state": "running"},
     "capture": {"call": {"path": "params.update.toolCallId"}}},
    {"action": "await_frame", "since": "launch", "timeout": "300ms",
     "match": {"params.update.toolCallId": "${call}", "params.update.rawOutput.details.async.state": "completed"}}
  ]}`
	_, _, err := runScriptAgainstHelper(t, scriptHelper{
		scenario: "other-job-completes", marker: "0123456789abcdef01234567", call: "toolu_launch",
	}, steps)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("RunScript error = %v, want await_frame timeout", err)
	}
}

func TestScriptAwaitFrameMatchesBufferedFrameSinceNamedStep(t *testing.T) {
	// The running frame arrives during the blocking prompt, before the await
	// step starts. Matching since the prompt step must still find it.
	steps := `{"steps": [
    {"action": "prompt", "name": "launch", "text": "Launch the job."},
    {"action": "await_frame", "since": "launch", "timeout": "1s",
     "match": {"params.update.rawOutput.details.async.state": "running"}}
  ]}`
	_, _, err := runScriptAgainstHelper(t, scriptHelper{
		scenario: "bash", marker: "0123456789abcdef01234567", call: "toolu_first",
	}, steps)
	if err != nil {
		t.Fatalf("RunScript: %v", err)
	}
}

func TestScriptExtOutcomeAndCancel(t *testing.T) {
	steps := `{"steps": [
    {"action": "prompt", "name": "wait", "text": "Launch and yield.", "wait": false},
    {"action": "await_frame", "since": "wait", "timeout": "5s",
     "match": {"params.update.sessionUpdate": "agent_message_chunk"}},
    {"action": "ext", "method": "_session/steering",
     "params": {"prompt": [{"type": "text", "text": "Reply STEERED"}]}, "expect_outcome": "promptRequired"},
    {"action": "cancel"},
    {"action": "await_result", "prompt": "wait", "expect_stop_reason": "cancelled", "timeout": "5s"}
  ]}`
	if _, _, err := runScriptAgainstHelper(t, scriptHelper{scenario: "ext-cancel"}, steps); err != nil {
		t.Fatalf("RunScript: %v", err)
	}

	wrongOutcome := strings.Replace(steps, `"expect_outcome": "promptRequired"`, `"expect_outcome": "injected"`, 1)
	_, _, err := runScriptAgainstHelper(t, scriptHelper{scenario: "ext-cancel"}, wrongOutcome)
	if err == nil || !strings.Contains(err.Error(), `outcome "promptRequired"`) {
		t.Fatalf("RunScript error = %v, want outcome mismatch", err)
	}
}

func TestScriptFileActionsGateAndReadMarker(t *testing.T) {
	steps := `{"steps": [
    {"action": "prompt", "name": "gated", "text": "Run the gated job.", "wait": false},
    {"action": "write_file", "file": "gate"},
    {"action": "await_file", "file": "record.txt", "timeout": "5s"},
    {"action": "read_file", "file": "record.txt", "capture_as": "marker"},
    {"action": "await_result", "prompt": "gated", "expect_stop_reason": "end_turn", "timeout": "5s"},
    {"action": "assert_reply_contains", "prompt": "gated", "contains": ["${marker}"]}
  ]}`
	_, _, err := runScriptAgainstHelper(t, scriptHelper{
		scenario: "files", marker: "00112233445566778899aabb",
	}, steps)
	if err != nil {
		t.Fatalf("RunScript: %v", err)
	}
}

func TestScriptAwaitTextContainsAccumulatesSplitDeltasAfterStartStep(t *testing.T) {
	steps := `{"steps": [
    {"action": "prompt", "name": "run", "text": "Run.", "wait": false},
    {"action": "await_file", "file": "marker.txt", "timeout": "5s"},
    {"action": "read_file", "file": "marker.txt", "capture_as": "marker"},
    {"action": "await_frame", "since": "run", "timeout": "5s",
     "match": {"params.update.sessionUpdate": "agent_message_chunk"}},
    {"action": "write_file", "name": "gate", "file": "gate"},
    {"action": "await_text_contains", "prompt": "run", "since": "gate", "contains": ["${marker}"], "timeout": "5s"}
  ]}`
	if _, _, err := runScriptAgainstHelper(t, scriptHelper{
		scenario: "split-text", marker: "a1b2c3d4e5f60718293a4b5c",
	}, steps); err != nil {
		t.Fatalf("RunScript: %v", err)
	}

	// The pre-gate chunk already carried the marker, but after the gate the
	// helper never repeats it before ending the prompt. Text before the start
	// step must not count.
	_, _, err := runScriptAgainstHelper(t, scriptHelper{
		scenario: "pre-gate-text-only", marker: "a1b2c3d4e5f60718293a4b5c",
	}, steps)
	if err == nil || !strings.Contains(err.Error(), "await_text_contains") {
		t.Fatalf("RunScript error = %v, want await_text_contains failure", err)
	}
}

func TestScriptApprovesExactPermissionOneShotWhileStepWaits(t *testing.T) {
	steps := `{
  "permissions": [{"kind": "execute", "input": {"command": "sleep 3; echo ok"}}],
  "steps": [
    {"action": "prompt", "name": "run", "text": "Run the command.", "wait": false},
    {"action": "await_result", "prompt": "run", "expect_stop_reason": "end_turn", "timeout": "5s"},
    {"action": "assert_reply_contains", "prompt": "run", "contains": ["PERMISSION:opt-once"]}
  ]}`
	_, jsonl, err := runScriptAgainstHelper(t, scriptHelper{
		scenario: "permission", command: "sleep 3; echo ok",
	}, steps)
	if err != nil {
		t.Fatalf("RunScript: %v", err)
	}
	if strings.Contains(sentScriptFrames(t, jsonl), "opt-always") {
		t.Fatal("allow_always option was sent")
	}
}

func TestScriptOutOfScopePermissionRequestFailsCapture(t *testing.T) {
	steps := `{
  "permissions": [{"kind": "execute", "input": {"command": "sleep 3; echo ok"}}],
  "steps": [
    {"action": "prompt", "name": "run", "text": "Run the command.", "wait": false},
    {"action": "await_result", "prompt": "run", "timeout": "5s"}
  ]}`
	_, jsonl, err := runScriptAgainstHelper(t, scriptHelper{
		scenario: "permission", command: "rm -rf /",
	}, steps)
	if err == nil || !strings.Contains(err.Error(), "out-of-scope permission request") {
		t.Fatalf("RunScript error = %v, want out-of-scope permission failure", err)
	}
	sent := sentScriptFrames(t, jsonl)
	if !strings.Contains(sent, "opt-reject") || strings.Contains(sent, "opt-once") {
		t.Fatalf("permission reply was not a rejection: %s", sent)
	}
}

func TestScriptApprovesEachPermissionRuleOnce(t *testing.T) {
	const rule = `{"kind": "execute", "input": {"command": "sleep 90"}}`
	const steps = `{
  "permissions": [%RULES%],
  "steps": [
    {"action": "prompt", "name": "one", "text": "Run the command."},
    {"action": "prompt", "name": "two", "text": "Run the command again."}
  ]}`
	helper := scriptHelper{scenario: "permission", command: "sleep 90"}
	if _, _, err := runScriptAgainstHelper(t, helper, strings.Replace(steps, "%RULES%", rule+","+rule, 1)); err != nil {
		t.Fatalf("two rules for two requests: %v", err)
	}
	result, jsonl, err := runScriptAgainstHelper(t, helper, strings.Replace(steps, "%RULES%", rule, 1))
	if err == nil || !strings.Contains(err.Error(), "out-of-scope permission request") || result.Steps != 1 {
		t.Fatalf("RunScript error = %v, want the second request to fail", err)
	}
	if sent := sentScriptFrames(t, jsonl); strings.Count(sent, "opt-once") != 1 || !strings.Contains(sent, "opt-reject") {
		t.Fatalf("permission replies = %s, want one approval and one rejection", sent)
	}
}

func TestScriptStopsBeforeFirstPromptOnOtherAgentVersion(t *testing.T) {
	steps := `{"steps": [{"action": "prompt", "text": "Launch the job."}]}`
	helper := scriptHelper{scenario: "bash", marker: "0123456789abcdef01234567", wantVersion: "19.8.12"}
	_, jsonl, err := runScriptAgainstHelper(t, helper, steps)
	if err == nil || !strings.Contains(err.Error(), `"19.8.11", want "19.8.12"`) {
		t.Fatalf("RunScript error = %v, want a version mismatch", err)
	}
	if strings.Contains(sentScriptFrames(t, jsonl), "session/prompt") {
		t.Fatal("a prompt was sent to another agent version")
	}
	helper.wantVersion = "19.8.11"
	if _, _, err := runScriptAgainstHelper(t, helper, steps); err != nil {
		t.Fatalf("matching version: %v", err)
	}
}

func TestScriptRecordsFileAndReportsInvalidationReason(t *testing.T) {
	steps := `{"steps": [
    {"action": "write_file", "file": "session", "content": "{\"tools\": [\"bash\"]}"},
    {"action": "read_file", "file": "session", "record": true, "capture_as": "session"},
    {"action": "write_file", "file": "note", "content": "plain text"},
    {"action": "await_file", "file": "note", "record": true}
  ]}`
	_, jsonl, err := runScriptAgainstHelper(t, scriptHelper{scenario: "bash"}, steps)
	if err != nil {
		t.Fatalf("RunScript: %v", err)
	}
	for _, want := range []string{`{"content":{"tools":["bash"]},"file":"session"}`, `{"content":"plain text","file":"note"}`} {
		if !strings.Contains(jsonl, want) {
			t.Errorf("jsonl does not carry %s", want)
		}
	}

	_, _, err = runScriptAgainstHelper(t, scriptHelper{scenario: "bash"}, `{"invalid_if_files": ["invalid.json"], "steps": [
    {"action": "write_file", "file": "invalid.json", "content": "job ID is already bound"}]}`)
	if err == nil || !strings.Contains(err.Error(), "job ID is already bound") {
		t.Fatalf("RunScript error = %v, want the recorded reason", err)
	}
}

func TestScriptRejectsEmptyCapture(t *testing.T) {
	steps := `{"steps": [
    {"action": "write_file", "file": "marker", "content": "\n"},
    {"action": "read_file", "file": "marker", "capture_as": "marker"}
  ]}`
	_, _, err := runScriptAgainstHelper(t, scriptHelper{scenario: "bash"}, steps)
	if err == nil || !strings.Contains(err.Error(), `capture "marker" is empty`) {
		t.Fatalf("RunScript error = %v, want an empty capture to fail", err)
	}
}

func TestCommittedOMPStepsFilesParse(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "..", "agentctl", "server", "adapter", "transport",
		"acp", "testdata", "omp", "*.steps.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("glob steps files: %v (found %d)", err, len(paths))
	}
	for _, path := range paths {
		if _, err := LoadScript(path); err != nil {
			t.Errorf("LoadScript(%s): %v", filepath.Base(path), err)
		}
	}
}

func TestTaskMixedStepsFailWhenInlineChildReturnsWithoutEntryRecord(t *testing.T) {
	script, err := LoadScript(filepath.Join("..", "..", "agentctl", "server", "adapter", "transport",
		"acp", "testdata", "omp", "task-mixed.steps.json"))
	if err != nil {
		t.Fatalf("LoadScript: %v", err)
	}
	entry, returnRecord := firstGuardedAwaitFile(t, script)
	_, _, err = runParsedScriptAgainstHelper(t, scriptHelper{
		scenario: "inline-return-without-entry", file: returnRecord,
	}, script)
	if err == nil || !strings.Contains(err.Error(), returnRecord) {
		t.Fatalf("RunScript error = %v, want failure naming %s before %s", err, returnRecord, entry)
	}
}

func firstGuardedAwaitFile(t *testing.T, script *Script) (string, string) {
	t.Helper()
	for _, step := range script.Steps {
		if step.Action == actionAwaitFile && len(step.FailIfFiles) > 0 {
			return step.File, step.FailIfFiles[0]
		}
	}
	t.Fatal("task-mixed steps have no await_file guarded by fail_if_files")
	return "", ""
}

func TestParseScriptRejectsUnsafeSteps(t *testing.T) {
	cases := map[string]string{
		"capture in prompt": `{"steps": [
      {"action": "read_file", "file": "m", "capture_as": "marker"},
      {"action": "prompt", "text": "Repeat ${marker}"}]}`,
		"read_file without use": `{"steps": [{"action": "read_file", "file": "m"}]}`,
		"capture in ext params": `{"steps": [
      {"action": "read_file", "file": "m", "capture_as": "marker"},
      {"action": "ext", "method": "_session/steering", "params": {"text": "${marker}"}}]}`,
		"two regex groups": `{"steps": [{"action": "await_frame", "match": {"a": 1},
      "capture": {"m": {"path": "a", "regex": "([0-9]{2})([0-9]{2})"}}}]}`,
		"unbounded regex": `{"steps": [{"action": "await_frame", "match": {"a": 1},
      "capture": {"m": {"path": "a", "regex": "([0-9a-f]+)"}}}]}`,
		"unknown since":     `{"steps": [{"action": "await_frame", "since": "nope", "match": {"a": 1}}]}`,
		"undefined capture": `{"steps": [{"action": "await_frame", "match": {"a": "${call}"}}]}`,
		"escaping file":     `{"steps": [{"action": "write_file", "file": "../outside"}]}`,
		"absolute file":     `{"steps": [{"action": "write_file", "file": "/etc/passwd"}]}`,
		"capture reused": `{"steps": [
      {"action": "read_file", "file": "a", "capture_as": "job"},
      {"action": "read_file", "file": "b", "capture_as": "job"}]}`,
		"unknown action":     `{"steps": [{"action": "teleport"}]}`,
		"unnamed async":      `{"steps": [{"action": "prompt", "text": "x", "wait": false}]}`,
		"rule without input": `{"permissions": [{"kind": "execute"}], "steps": []}`,
	}
	for name, steps := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseScript([]byte(steps)); err == nil {
				t.Fatal("ParseScript accepted an unsafe steps file")
			}
		})
	}
}

func TestRegexCaptureExtractsMarkerFromOMPTextBlock(t *testing.T) {
	spec := CaptureSpec{Path: "params.update.rawOutput.content[0].text", Regex: "([0-9a-f]{24})"}
	for _, marker := range []string{"0123456789abcdef01234567", "ffffffffffffffffffffffff", "a0a0a0a0a0a0a0a0a0a0a0a0"} {
		frame := ompTerminalFrame("toolu_1", "[Output from background job sleep]\n"+marker+"\n\nWall time: 3.01 seconds")
		got, err := spec.extract(frame)
		if err != nil {
			t.Fatalf("extract(%s): %v", marker, err)
		}
		if got != marker {
			t.Fatalf("extract = %q, want %q", got, marker)
		}
	}
	frame := ompTerminalFrame("toolu_1", "no marker here\n\nWall time: 3.01 seconds")
	if _, err := spec.extract(frame); err == nil {
		t.Fatal("extract succeeded on a block without a marker")
	}
}

func TestAssertFrameContainsChecksOnlyTheExactStringPath(t *testing.T) {
	const path = "params.update.rawOutput.content[0].text"
	marker := "0123456789abcdef01234567"
	done := ompTerminalFrame("toolu_1", "Traceback: boom "+marker)
	if err := frameStringContains(done, path, []string{"boom", marker}); err != nil {
		t.Fatalf("frameStringContains: %v", err)
	}
	if err := frameStringContains(done, path, []string{"bbbbbbbbbbbbbbbbbbbbbbbb"}); err == nil {
		t.Fatal("wrong independent marker passed")
	}

	// The marker is present only in rawOutput metadata and the outer ACP
	// content, never at the asserted path.
	elsewhere := ompTerminalFrame("toolu_1", "Traceback: boom")
	update := elsewhere["params"].(map[string]any)["update"].(map[string]any)
	update["content"] = []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": marker}}}
	update["rawOutput"].(map[string]any)["details"].(map[string]any)["meta"] = marker
	if err := frameStringContains(elsewhere, path, []string{marker}); err == nil {
		t.Fatal("marker outside the asserted path passed")
	}
	if err := frameStringContains(elsewhere, "params.update.rawOutput", []string{marker}); err == nil {
		t.Fatal("object-valued path passed")
	}
}

func ompTerminalFrame(callID, text string) Frame {
	raw := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{
    "sessionUpdate":"tool_call_update","toolCallId":"` + callID + `","status":"completed",
    "rawOutput":{"content":[{"type":"text","text":` + mustJSON(text) + `}],
      "details":{"async":{"state":"completed","jobId":"sleep","type":"bash"}}}}}}`
	var frame Frame
	if err := json.Unmarshal([]byte(raw), &frame); err != nil {
		panic(err)
	}
	return frame
}

func mustJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(data)
}

// sentScriptFrames returns every frame the harness sent, one JSON per line.
func sentScriptFrames(t *testing.T, jsonl string) string {
	t.Helper()
	var sent strings.Builder
	for _, line := range strings.Split(strings.TrimSpace(jsonl), "\n") {
		var entry Entry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("parse jsonl line: %v", err)
		}
		if entry.Direction == DirSent {
			data, _ := json.Marshal(entry.Frame)
			sent.Write(data)
			sent.WriteByte('\n')
		}
	}
	return sent.String()
}

func assertCaptureNeverSent(t *testing.T, jsonl, marker string) {
	t.Helper()
	if strings.Contains(sentScriptFrames(t, jsonl), marker) {
		t.Fatalf("captured marker %s appeared in a frame the harness sent", marker)
	}
}

func assertHeaderRecordsScript(t *testing.T, jsonl string) {
	t.Helper()
	first := strings.SplitN(jsonl, "\n", 2)[0]
	var entry Entry
	if err := json.Unmarshal([]byte(first), &entry); err != nil {
		t.Fatalf("parse header: %v", err)
	}
	if entry.Event != "start" || entry.Meta["script"] == nil {
		t.Fatalf("header = %s, want start meta carrying the script", first)
	}
	if !strings.Contains(jsonl, `"event":"agent_info"`) || !strings.Contains(jsonl, `"19.8.11"`) {
		t.Fatal("jsonl does not record the agent version")
	}
}

// TestACPDBGScriptHelperProcess is the scripted fake agent. It is inert
// unless the scenario environment variable is set by a script test.
func TestACPDBGScriptHelperProcess(t *testing.T) {
	scenario := os.Getenv(scriptHelperScenarioEnv)
	if scenario == "" {
		return
	}
	agent := &fakeScriptAgent{
		enc:      json.NewEncoder(os.Stdout),
		in:       bufio.NewScanner(os.Stdin),
		scenario: scenario,
		marker:   os.Getenv(scriptHelperMarkerEnv),
		call:     os.Getenv(scriptHelperCallEnv),
		scratch:  os.Getenv(scriptHelperScratchEnv),
		command:  os.Getenv(scriptHelperCommandEnv),
		file:     os.Getenv(scriptHelperFileEnv),
	}
	agent.in.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	agent.serve()
	os.Exit(0)
}

type fakeScriptAgent struct {
	enc      *json.Encoder
	in       *bufio.Scanner
	scenario string
	marker   string
	call     string
	scratch  string
	command  string
	file     string
	prompts  int
	// pendingPrompt is a prompt held open until session/cancel resolves it.
	pendingPrompt any
}

func (a *fakeScriptAgent) serve() {
	for {
		request, ok := a.read()
		if !ok {
			return
		}
		a.handle(request)
	}
}

func (a *fakeScriptAgent) read() (map[string]any, bool) {
	if !a.in.Scan() {
		return nil, false
	}
	var request map[string]any
	if err := json.Unmarshal(a.in.Bytes(), &request); err != nil {
		os.Exit(1)
	}
	return request, true
}

func (a *fakeScriptAgent) handle(request map[string]any) {
	switch request["method"] {
	case "initialize":
		a.respond(request["id"], map[string]any{
			"protocolVersion": 1,
			"agentInfo":       map[string]any{"name": "omp", "version": "19.8.11"},
		})
	case "session/new":
		if a.scenario == "inline-return-without-entry" {
			// The capture extension checks the session at its start.
			a.writeFile("session-ok", "{}")
		}
		a.respond(request["id"], map[string]any{"sessionId": "s1"})
	case "session/prompt":
		a.prompts++
		a.prompt(request["id"])
	case "_session/steering":
		a.respond(request["id"], map[string]any{"outcome": "promptRequired", "queue": "steering"})
	case "session/cancel":
		if a.pendingPrompt != nil {
			a.respond(a.pendingPrompt, map[string]any{"stopReason": "cancelled"})
			a.pendingPrompt = nil
		}
	}
}

func (a *fakeScriptAgent) prompt(id any) {
	switch a.scenario {
	case "bash":
		a.bashPrompt(id)
	case "other-job-completes":
		a.toolCall(a.call)
		a.asyncUpdate(a.call, "running", "sleep", "Backgrounded as job sleep")
		a.asyncUpdate("toolu_other", "completed", "sleep-2", a.marker+"\n\nWall time: 1.00 seconds")
		a.respond(id, map[string]any{"stopReason": "end_turn"})
	case "ext-cancel":
		a.text("Started.")
		a.pendingPrompt = id
	case "files":
		a.waitForFile("gate")
		a.writeFile("record.txt", a.marker+"\n")
		a.text("The job printed " + a.marker)
		a.respond(id, map[string]any{"stopReason": "end_turn"})
	case "split-text", "pre-gate-text-only":
		a.writeFile("marker.txt", a.marker)
		a.text("Early mention " + a.marker + ". ")
		a.waitForFile("gate")
		if a.scenario == "split-text" {
			a.text("Result: " + a.marker[:10])
			a.text(a.marker[10:] + ".")
		} else {
			a.text("No result yet.")
		}
		a.respond(id, map[string]any{"stopReason": "end_turn"})
	case "permission":
		a.permissionPrompt(id)
	case "inline-return-without-entry":
		a.writeFile(a.file, `{"toolCallId":"toolu_task"}`)
		a.text("Inline child returned.")
		a.pendingPrompt = id
	case "late-text":
		a.lateTextPrompt(id)
	case "overlap":
		a.overlapPrompt(id)
	}
}

func (a *fakeScriptAgent) bashPrompt(id any) {
	if a.prompts == 1 {
		a.toolCall(a.call)
		a.asyncUpdate(a.call, "running", "sleep", "Backgrounded as job sleep")
		a.text("Started.")
		a.asyncUpdate(a.call, "completed", "sleep", "[Output]\n"+a.marker+"\n\nWall time: 3.01 seconds")
		a.text("Done.")
		a.respond(id, map[string]any{"stopReason": "end_turn"})
		return
	}
	a.text("The job printed " + a.marker[:12])
	a.text(a.marker[12:] + ".")
	a.respond(id, map[string]any{"stopReason": "end_turn"})
}

func (a *fakeScriptAgent) permissionPrompt(id any) {
	a.write(map[string]any{
		"jsonrpc": "2.0", "id": 900, "method": "session/request_permission",
		"params": map[string]any{
			"sessionId": "s1",
			"toolCall": map[string]any{
				"toolCallId": "toolu_perm", "kind": "execute", "title": a.command,
				"rawInput": map[string]any{"command": a.command},
			},
			"options": []any{
				map[string]any{"optionId": "opt-once", "name": "Allow once", "kind": "allow_once"},
				map[string]any{"optionId": "opt-always", "name": "Always", "kind": "allow_always"},
				map[string]any{"optionId": "opt-reject", "name": "Reject", "kind": "reject_once"},
			},
		},
	})
	reply, ok := a.read()
	if !ok {
		return
	}
	result, _ := reply["result"].(map[string]any)
	outcome, _ := result["outcome"].(map[string]any)
	choice, _ := outcome["optionId"].(string)
	a.text("PERMISSION:" + choice)
	a.respond(id, map[string]any{"stopReason": "end_turn"})
}

func (a *fakeScriptAgent) toolCall(callID string) {
	a.update(map[string]any{
		"sessionUpdate": "tool_call", "toolCallId": callID, "status": "pending", "kind": "execute",
		"title": "bash", "rawInput": map[string]any{"command": "sleep 90"},
	})
}

func (a *fakeScriptAgent) asyncUpdate(callID, state, jobID, text string) {
	status := "in_progress"
	if state != "running" {
		status = "completed"
	}
	a.update(map[string]any{
		"sessionUpdate": "tool_call_update", "toolCallId": callID, "status": status,
		"rawOutput": map[string]any{
			"content": []any{map[string]any{"type": "text", "text": text}},
			"details": map[string]any{"async": map[string]any{"state": state, "jobId": jobID, "type": "bash"}},
		},
	})
}

func (a *fakeScriptAgent) text(chunk string) {
	a.update(map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]any{"type": "text", "text": chunk},
	})
}

func (a *fakeScriptAgent) update(update map[string]any) {
	a.write(map[string]any{
		"jsonrpc": "2.0", "method": "session/update",
		"params": map[string]any{"sessionId": "s1", "update": update},
	})
}

func (a *fakeScriptAgent) respond(id any, result map[string]any) {
	a.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (a *fakeScriptAgent) write(frame map[string]any) {
	if err := a.enc.Encode(frame); err != nil {
		os.Exit(1)
	}
}

// writeFile publishes a complete file, as the capture extension does: the
// harness reads a file as soon as its name exists.
func (a *fakeScriptAgent) writeFile(name, content string) {
	path := filepath.Join(a.scratch, name)
	if os.WriteFile(path+".tmp", []byte(content), 0o600) != nil || os.Rename(path+".tmp", path) != nil {
		os.Exit(1)
	}
}

func (a *fakeScriptAgent) waitForFile(name string) {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(a.scratch, name)); err == nil {
			return
		} else if !errors.Is(err, os.ErrNotExist) {
			os.Exit(1)
		}
		time.Sleep(20 * time.Millisecond)
	}
	os.Exit(1)
}
