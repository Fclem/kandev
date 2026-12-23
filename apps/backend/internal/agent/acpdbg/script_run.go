package acpdbg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// scriptPollInterval bounds how long the engine sleeps between checks of
// prompt results, files, and the frame log.
const scriptPollInterval = 20 * time.Millisecond

// ScriptOptions configures RunScript.
type ScriptOptions struct {
	// Scratch is the capture-local directory for file actions. It is outside
	// the agent workspace so the model cannot read gate or marker files.
	Scratch string
	// AgentVersion, when set, is the only version the agent may report in
	// its initialize response.
	AgentVersion string
}

// ScriptResult summarizes a completed script run.
type ScriptResult struct {
	ProbeResult
	Steps    int
	Captures []string
}

// scriptPrompt is one request sent by the script: a session/prompt or an
// extension method.
type scriptPrompt struct {
	name string
	id   int
	// sentAt and doneAt are frame-log indexes. doneAt is the log length after
	// every notification the child wrote before the response, and -1 while the
	// request is open.
	sentAt int
	doneAt int
	result Frame
	err    error
}

// scriptRun is the single goroutine that drives a script. It owns the frame
// log, the captures, and every write to the child, so frames are written in
// step order and permission replies never race a step's request.
type scriptRun struct {
	r         *Runner
	script    *Script
	scratch   string
	sessionID string

	log      []Frame
	marks    map[string]int
	captures map[string]string
	saved    map[string]Frame
	prompts  map[string]*scriptPrompt
	// turns lists session/prompt requests in send order. The session runs one
	// turn at a time, so a prompt's text starts after every earlier prompt's
	// response.
	turns   []*scriptPrompt
	open    map[int]*scriptPrompt
	failure error
	// usedPermissions holds the indexes of rules that approved a request.
	usedPermissions map[int]bool
	// frames is the prefix already consumed from the reader-ordered queue,
	// including scripted replies and serviced agent requests.
	frames     []Frame
	frameMarks map[string]int
}

// frameMark excludes all frames prior steps already consumed.
func (s *scriptRun) frameMark() int { return len(s.frames) }

// RunScript runs initialize and session/new, then every step in order. Every
// frame is written to the runner's JSONL recorder.
func RunScript(ctx context.Context, r *Runner, script *Script, opts ScriptOptions) (*ScriptResult, error) {
	if err := checkScratch(script, opts.Scratch); err != nil {
		return nil, err
	}
	probe, err := Probe(ctx, r)
	if err != nil {
		return nil, err
	}
	_ = r.rec.Meta("agent_info", map[string]any{"agent_name": probe.AgentName, keyVersion: probe.AgentVersion})
	if opts.AgentVersion != "" && probe.AgentVersion != opts.AgentVersion {
		return nil, fmt.Errorf("agent reports version %q, want %q", probe.AgentVersion, opts.AgentVersion)
	}
	run := &scriptRun{
		r: r, script: script, scratch: opts.Scratch, sessionID: probe.SessionID,
		marks: map[string]int{}, frameMarks: map[string]int{}, captures: map[string]string{},
		saved: map[string]Frame{}, prompts: map[string]*scriptPrompt{},
		usedPermissions: map[int]bool{},
	}
	result := &ScriptResult{ProbeResult: *probe}
	for i, step := range script.Steps {
		err := run.runStep(ctx, step)
		if err == nil {
			// The run-wide invalidation records must stay absent across every
			// step boundary, including the final success.
			err = run.checkFailureFiles(nil)
		}
		outcome := "passed"
		if err != nil {
			outcome = "failed"
		}
		_ = r.rec.Meta("script_step", map[string]any{"index": i + 1, "action": step.Action, keyOutcome: outcome})
		if err != nil {
			return result, fmt.Errorf("%s: %w", step.label(i), err)
		}
		result.Steps++
	}
	for name := range run.captures {
		result.Captures = append(result.Captures, name)
	}
	return result, nil
}

func checkScratch(script *Script, scratch string) error {
	needsScratch := len(script.InvalidIfFiles) > 0
	for _, step := range script.Steps {
		if step.File != "" || len(step.FailIfFiles) > 0 {
			needsScratch = true
		}
	}
	if !needsScratch {
		return nil
	}
	if scratch == "" {
		return errors.New("steps use files: --scratch is required")
	}
	info, err := os.Stat(scratch)
	if err != nil {
		return fmt.Errorf("scratch directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("scratch %s is not a directory", scratch)
	}
	return nil
}

func (s *scriptRun) runStep(ctx context.Context, step ScriptStep) error {
	if err := s.drain(); err != nil {
		return err
	}
	if step.Name != "" {
		s.marks[step.Name] = len(s.log)
		s.frameMarks[step.Name] = s.frameMark()
	}
	switch step.Action {
	case actionPrompt:
		return s.stepPrompt(ctx, step)
	case actionExt:
		return s.stepExt(ctx, step)
	case actionCancel:
		return s.send(Frame{keyJSONRPC: jsonRPCVersion, keyMethod: methodSessionCancel,
			keyParams: map[string]any{keySessionID: s.sessionID}})
	case actionAwaitFrame:
		return s.stepAwaitFrame(ctx, step)
	case actionAwaitResult:
		return s.stepAwaitResult(ctx, step)
	case actionAwaitFile, actionWriteFile, actionReadFile:
		return s.stepFile(ctx, step)
	case actionAssertReplyContains:
		return s.stepAssertReply(step)
	case actionAssertFrameContains:
		return s.stepAssertFrame(step)
	case actionAwaitTextContains:
		return s.stepAwaitText(ctx, step)
	case actionSleep:
		return s.waitUntil(ctx, time.Duration(step.Duration)+time.Second, nil, sleepUntil(time.Duration(step.Duration)))
	}
	return fmt.Errorf("unknown action %q", step.Action)
}

func sleepUntil(d time.Duration) func() (bool, error) {
	deadline := time.Now().Add(d)
	return func() (bool, error) { return !time.Now().Before(deadline), nil }
}

// send records and writes a frame. Only the script goroutine writes.
func (s *scriptRun) send(frame Frame) error {
	if err := s.r.rec.Sent(frame); err != nil {
		return err
	}
	return s.r.framer.Write(frame)
}

// sendRequest routes its response into the same reader queue as notifications.
func (s *scriptRun) sendRequest(method string, params map[string]any) (*scriptPrompt, error) {
	frame, id := s.r.Framer().NewRequest(method, params)
	if err := s.r.registerResponse(id, nil); err != nil {
		return nil, err
	}
	call := &scriptPrompt{id: id, sentAt: len(s.log), doneAt: -1}
	if err := s.send(frame); err != nil {
		s.r.mu.Lock()
		delete(s.r.pending, id)
		s.r.mu.Unlock()
		return nil, err
	}
	if s.open == nil {
		s.open = make(map[int]*scriptPrompt)
	}
	s.open[id] = call
	return call, nil
}

func (s *scriptRun) stepPrompt(ctx context.Context, step ScriptStep) error {
	prompt, err := s.sendRequest("session/prompt", map[string]any{
		keySessionID: s.sessionID,
		keyPrompt:    []any{map[string]any{keyType: keyText, keyText: step.Text}},
	})
	if err != nil {
		return err
	}
	prompt.name = step.Name
	s.turns = append(s.turns, prompt)
	if step.Name != "" {
		s.prompts[step.Name] = prompt
	}
	if !step.waits() {
		return nil
	}
	return s.awaitCall(ctx, prompt, step)
}

func (s *scriptRun) stepExt(ctx context.Context, step ScriptStep) error {
	params := map[string]any{}
	for key, value := range step.Params {
		params[key] = value
	}
	if _, ok := params[keySessionID]; !ok {
		params[keySessionID] = s.sessionID
	}
	call, err := s.sendRequest(step.Method, params)
	if err != nil {
		return err
	}
	if err := s.waitUntil(ctx, step.timeout(), step.FailIfFiles, func() (bool, error) {
		return call.doneAt >= 0, nil
	}); err != nil {
		return err
	}
	if call.err != nil {
		return call.err
	}
	if errMap, ok := call.result["error"].(map[string]any); ok {
		return fmt.Errorf("%s returned error: %v", step.Method, errMap["message"])
	}
	if step.ExpectOutcome == "" {
		return nil
	}
	outcome, _ := resolveJSONPath(call.result, "result.outcome")
	if outcome != step.ExpectOutcome {
		return fmt.Errorf("%s returned outcome %q, want %q", step.Method, outcome, step.ExpectOutcome)
	}
	return nil
}

func (s *scriptRun) stepAwaitResult(ctx context.Context, step ScriptStep) error {
	return s.awaitCall(ctx, s.prompts[step.Prompt], step)
}

// awaitCall waits for a prompt's response and checks its stop reason.
func (s *scriptRun) awaitCall(ctx context.Context, prompt *scriptPrompt, step ScriptStep) error {
	if err := s.waitUntil(ctx, step.timeout(), step.FailIfFiles, func() (bool, error) {
		return prompt.doneAt >= 0, nil
	}); err != nil {
		return err
	}
	if prompt.err != nil {
		return prompt.err
	}
	if errMap, ok := prompt.result["error"].(map[string]any); ok {
		return fmt.Errorf("session/prompt returned error: %v", errMap["message"])
	}
	if step.ExpectStopReason == "" {
		return nil
	}
	reason, _ := resolveJSONPath(prompt.result, "result.stopReason")
	if reason != step.ExpectStopReason {
		return fmt.Errorf("stop reason %q, want %q", reason, step.ExpectStopReason)
	}
	return nil
}

func (s *scriptRun) stepAwaitFrame(ctx context.Context, step ScriptStep) error {
	since := s.frameMark()
	if step.Since != "" {
		since = s.frameMarks[step.Since]
	}
	return s.waitUntil(ctx, step.timeout(), step.FailIfFiles, func() (bool, error) {
		for _, frame := range s.frames[since:] {
			matched, err := frameMatches(frame, step.Match, s.captures)
			if err != nil {
				return false, err
			}
			if matched {
				return true, s.captureFrame(step, frame)
			}
		}
		return false, nil
	})
}

// captureFrame stores a matched frame's captures. A capture that cannot be
// taken from the matched frame fails the step instead of waiting for another.
func (s *scriptRun) captureFrame(step ScriptStep, frame Frame) error {
	for name, spec := range step.Capture {
		value, err := spec.extract(frame)
		if err != nil {
			return fmt.Errorf("capture %q: %w", name, err)
		}
		if err := s.setCapture(name, value); err != nil {
			return err
		}
	}
	if step.Save != "" {
		s.saved[step.Save] = frame
	}
	return nil
}

// setCapture rejects an empty value: every text contains it, so an assertion
// on it would always pass.
func (s *scriptRun) setCapture(name, value string) error {
	if value == "" {
		return fmt.Errorf("capture %q is empty", name)
	}
	s.captures[name] = value
	return nil
}

func (s *scriptRun) stepAssertReply(step ScriptStep) error {
	wants, err := s.resolveContains(step.Contains)
	if err != nil {
		return err
	}
	prompt := s.prompts[step.Prompt]
	reply, attributable := s.promptText(prompt, prompt.sentAt)
	if !attributable {
		return fmt.Errorf("assert_reply_contains: reply of %q cannot be attributed while an earlier prompt is open", step.Prompt)
	}
	for _, want := range wants {
		if !strings.Contains(reply, want) {
			return fmt.Errorf("assert_reply_contains: reply of %q does not contain %q", step.Prompt, want)
		}
	}
	return nil
}

func (s *scriptRun) stepAssertFrame(step ScriptStep) error {
	wants, err := s.resolveContains(step.Contains)
	if err != nil {
		return err
	}
	if err := frameStringContains(s.saved[step.Frame], step.Path, wants); err != nil {
		return fmt.Errorf("assert_frame_contains %q: %w", step.Frame, err)
	}
	return nil
}

func (s *scriptRun) stepAwaitText(ctx context.Context, step ScriptStep) error {
	wants, err := s.resolveContains(step.Contains)
	if err != nil {
		return err
	}
	prompt := s.prompts[step.Prompt]
	from := prompt.sentAt
	if step.Since != "" && s.marks[step.Since] > from {
		from = s.marks[step.Since]
	}
	return s.waitUntil(ctx, step.timeout(), step.FailIfFiles, func() (bool, error) {
		text, attributable := s.promptText(prompt, from)
		if !attributable {
			return false, nil
		}
		for _, want := range wants {
			if !strings.Contains(text, want) {
				if prompt.doneAt >= 0 {
					return false, fmt.Errorf("prompt %q ended without text containing %q", step.Prompt, want)
				}
				return false, nil
			}
		}
		return true, nil
	})
}

func (s *scriptRun) resolveContains(values []string) ([]string, error) {
	out := make([]string, 0, len(values))
	for _, value := range values {
		resolved, err := substituteCaptures(value, s.captures)
		if err != nil {
			return nil, err
		}
		out = append(out, resolved)
	}
	return out, nil
}

// promptText concatenates the native session's assistant text chunks logged in
// the prompt's turn, starting no earlier than from. The turn starts after every
// earlier prompt's response; attributable is false while one of those is open.
func (s *scriptRun) promptText(prompt *scriptPrompt, from int) (string, bool) {
	for _, earlier := range s.turns {
		if earlier == prompt {
			break
		}
		if earlier.doneAt < 0 {
			return "", false
		}
		from = max(from, earlier.doneAt)
	}
	end := len(s.log)
	if prompt.doneAt >= 0 {
		end = prompt.doneAt
	}
	var text strings.Builder
	for i := from; i < end; i++ {
		if frameSessionID(s.log[i]) == s.sessionID {
			text.WriteString(extractTextChunk(s.log[i]))
		}
	}
	return text.String(), true
}

func frameSessionID(frame Frame) string {
	params, _ := frame[keyParams].(map[string]any)
	id, _ := params[keySessionID].(string)
	return id
}

func (s *scriptRun) stepFile(ctx context.Context, step ScriptStep) error {
	path := filepath.Join(s.scratch, step.File)
	switch step.Action {
	case actionWriteFile:
		return os.WriteFile(path, []byte(step.Content), 0o600)
	case actionAwaitFile:
		if err := s.waitUntil(ctx, step.timeout(), step.FailIfFiles, func() (bool, error) {
			return fileExists(path)
		}); err != nil {
			return err
		}
	}
	if step.CaptureAs == "" && !step.Record {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if step.CaptureAs != "" {
		if err := s.setCapture(step.CaptureAs, strings.TrimSpace(string(data))); err != nil {
			return err
		}
	}
	if step.Record {
		return s.r.rec.Meta("file_record", map[string]any{keyFile: step.File, keyContent: recordContent(data)})
	}
	return nil
}

// recordContent keeps JSON files structured in the JSONL and any other file
// as text.
func recordContent(data []byte) any {
	if json.Valid(data) {
		return json.RawMessage(data)
	}
	return string(data)
}

func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// waitUntil services the child until done reports true. Every iteration logs
// new frames, answers permission requests, collects prompt responses, and
// checks failure records, so permissions are serviced while any step waits.
func (s *scriptRun) waitUntil(ctx context.Context, timeout time.Duration, failIfFiles []string, done func() (bool, error)) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(scriptPollInterval)
	defer ticker.Stop()
	for {
		if err := s.drain(); err != nil {
			return err
		}
		if err := s.checkFailureFiles(failIfFiles); err != nil {
			return err
		}
		finished, err := done()
		if err != nil || finished {
			return err
		}
		select {
		case <-s.r.oobWake:
		case <-ticker.C:
		case <-deadline.C:
			return fmt.Errorf("timed out after %s", timeout)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *scriptRun) checkFailureFiles(stepFiles []string) error {
	for _, name := range s.script.InvalidIfFiles {
		if exists, err := fileExists(filepath.Join(s.scratch, name)); err != nil || exists {
			if err != nil {
				return err
			}
			return fmt.Errorf("capture invalidated: record %s exists: %s", name, s.recordExcerpt(name))
		}
	}
	for _, name := range stepFiles {
		if exists, err := fileExists(filepath.Join(s.scratch, name)); err != nil || exists {
			if err != nil {
				return err
			}
			return fmt.Errorf("record %s appeared before the awaited condition", name)
		}
	}
	return nil
}

// recordExcerpt returns the start of a failure record, which says why the
// capture is unusable.
func (s *scriptRun) recordExcerpt(name string) string {
	const limit = 2000
	data, err := os.ReadFile(filepath.Join(s.scratch, name))
	if err != nil {
		return err.Error()
	}
	return string(data[:min(len(data), limit)])
}

// drain consumes the reader's ordered prefix, servicing requests and ending
// each script call's text window at its own reply.
func (s *scriptRun) drain() error {
	if s.failure != nil {
		return s.failure
	}
	if err := s.drainFrames(); err != nil {
		s.failure = err
		return err
	}
	if len(s.open) != 0 && s.r.oobFinished() {
		err := s.readLoopError()
		for id, call := range s.open {
			call.doneAt, call.err = len(s.log), err
			delete(s.open, id)
		}
	}
	return nil
}

func (s *scriptRun) drainFrames() error {
	for {
		frame, ok, _ := s.r.popOOB()
		if !ok {
			return nil
		}
		s.frames = append(s.frames, frame)
		if frame.IsResponse() && s.finishResponse(frame) {
			continue
		}
		if isHumanQuestionFrame(s.r.cfg.AgentID, frame) {
			return ErrHumanQuestionPending
		}
		if frame.Method() != "" && frame.ID() != nil {
			if err := s.answerRequest(frame); err != nil {
				return err
			}
			continue
		}
		s.log = append(s.log, frame)
	}
}

func (s *scriptRun) finishResponse(frame Frame) bool {
	id, ok := frame.ID().(float64)
	if !ok {
		return false
	}
	call := s.open[int(id)]
	if call == nil {
		return false
	}
	delete(s.open, int(id))
	call.result, call.doneAt = frame, len(s.log)
	return true
}

func (s *scriptRun) readLoopError() error {
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	if s.r.readLoopEr != nil {
		return fmt.Errorf("read loop exited: %w", s.r.readLoopEr)
	}
	return fmt.Errorf("read loop exited: %w", io.EOF)
}
