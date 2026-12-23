//go:build !windows

package acpdbg

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	simulatedStepsEnv  = "ACPDBG_SIMULATED_OMP_STEPS"
	simulatedFaultEnv  = "ACPDBG_SIMULATED_OMP_FAULT"
	simulatedMarker    = "0123456789abcdef01234567"
	faultWrongJobID    = "wrong-job-id"
	faultRepeatedCall  = "repeated-call"
	faultReturnSettled = "return-settled"
)

// simulatedGuard is the part of settings.guard that the simulation acts on.
type simulatedGuard struct {
	Calls []struct {
		Tool  string         `json:"tool"`
		Role  string         `json:"role"`
		Agent string         `json:"agent"`
		Input map[string]any `json:"input"`
	} `json:"calls"`
}

// TestCommittedOMPStepsPassAgainstSimulatedOMP plays every committed steps
// file against a synthetic OMP 19.8.11. It proves that the steps can finish in
// the documented order. It is not evidence about the real provider.
func TestCommittedOMPStepsPassAgainstSimulatedOMP(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "..", "agentctl", "server", "adapter", "transport",
		"acp", "testdata", "omp", "*.steps.json"))
	if err != nil || len(paths) != 9 {
		t.Fatalf("glob steps files: %v (found %d, want 9)", err, len(paths))
	}
	for _, path := range paths {
		t.Run(strings.TrimSuffix(filepath.Base(path), ".steps.json"), func(t *testing.T) {
			t.Parallel()
			if err := runSimulatedOMP(t, path, ""); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCommittedOMPStepsRejectWrongJobEvidence(t *testing.T) {
	cases := []struct{ fixture, fault, want string }{
		{"job-cancelled", faultWrongJobID, "timed out"},
		{"bash-complete", faultRepeatedCall, "out-of-scope permission request"},
		{"task-mixed", faultReturnSettled, "timed out"},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join("..", "..", "agentctl", "server", "adapter", "transport",
				"acp", "testdata", "omp", tc.fixture+".steps.json")
			err := runSimulatedOMP(t, path, tc.fault)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RunScript error = %v, want %q", err, tc.want)
			}
		})
	}
}

func runSimulatedOMP(t *testing.T, stepsPath, fault string) error {
	t.Helper()
	script, err := LoadScript(stepsPath)
	if err != nil {
		t.Fatal(err)
	}
	// Nothing in the simulation takes a minute, so a missing frame fails fast.
	for i := range script.Steps {
		script.Steps[i].Timeout = Duration(min(script.Steps[i].timeout(), 3*time.Second))
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The simulated agent has another working directory.
	stepsPath, err = filepath.Abs(stepsPath)
	if err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	runner, err := NewRunner(ctx, filepath.Join(t.TempDir(), "script.jsonl"), RunConfig{
		AgentID: "omp-acp",
		Command: []string{self, "-test.run=^TestSimulatedOMPProcess$"},
		Env: append(os.Environ(), simulatedStepsEnv+"="+stepsPath, simulatedFaultEnv+"="+fault,
			scriptHelperScratchEnv+"="+scratch),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close("test complete")
	_, err = RunScript(ctx, runner, script, ScriptOptions{Scratch: scratch, AgentVersion: "19.8.11"})
	return err
}

// TestSimulatedOMPProcess is the simulated agent. It is inert unless a test
// names a steps file.
func TestSimulatedOMPProcess(t *testing.T) {
	path := os.Getenv(simulatedStepsEnv)
	if path == "" {
		return
	}
	script, err := LoadScript(path)
	if err != nil {
		t.Fatal(err)
	}
	var guard simulatedGuard
	data, _ := json.Marshal(script.Settings["guard"])
	if err := json.Unmarshal(data, &guard); err != nil {
		t.Fatal(err)
	}
	sim := &simulatedOMP{
		fakeScriptAgent: fakeScriptAgent{
			enc: json.NewEncoder(os.Stdout), in: bufio.NewScanner(os.Stdin),
			scratch: os.Getenv(scriptHelperScratchEnv),
		},
		guard: guard, fault: os.Getenv(simulatedFaultEnv),
		permissions: make(chan bool), jobs: map[string]simulatedJob{},
	}
	sim.in.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	sim.run()
	os.Exit(0)
}

type simulatedJob struct{ id, call, tool string }

type simulatedOMP struct {
	fakeScriptAgent
	guard       simulatedGuard
	fault       string
	permissions chan bool
	jobs        map[string]simulatedJob
	launched    bool

	mu sync.Mutex
	// open is the unanswered prompt; cancelled says that the launching prompt
	// was cancelled while its job ran.
	open      any
	cancelled bool
}

func (s *simulatedOMP) send(write func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	write()
}

func (s *simulatedOMP) run() {
	for {
		request, ok := s.read()
		if !ok {
			return
		}
		switch request["method"] {
		case nil:
			outcome, _ := resolveJSONPath(request, "result.outcome.optionId")
			s.permissions <- outcome == "opt-once"
		case "session/new":
			s.writeFile("session-ok", "{}")
			s.send(func() { s.respond(request["id"], map[string]any{"sessionId": "s1"}) })
		case "session/prompt":
			s.send(func() { s.open = request["id"] })
			if s.launched {
				go s.laterPrompt()
			} else {
				s.launched = true
				go s.launchPrompt()
			}
		case methodSessionCancel:
			s.send(func() {
				s.cancelled = true
				s.respond(s.open, map[string]any{"stopReason": outcomeCancelled})
			})
		default:
			s.send(func() { s.handle(request) })
		}
	}
}

func (s *simulatedOMP) end() {
	s.send(func() { s.respond(s.open, map[string]any{"stopReason": "end_turn"}) })
}

// laterPrompt answers a question about the job, or prompt B of
// cancel-then-prompt, which stays open until A's job settles.
func (s *simulatedOMP) laterPrompt() {
	job := s.jobs["job"]
	gated := !simulatedExists(filepath.Join(s.scratch, "gate"))
	if gated {
		s.send(func() { s.text("STEER"); s.text("ED") })
		s.waitForFile("gate")
		s.settle(job, "completed", simulatedMarker)
	} else {
		s.writeFile("first-request-has-job", "{}")
		s.writeFile("provider-request-has-marker", "{}")
		s.send(func() { s.text(simulatedMarker) })
	}
	s.end()
}

func (s *simulatedOMP) launchPrompt() {
	for i, call := range s.guard.Calls {
		if call.Agent != "" || call.Role == "" {
			continue
		}
		job := simulatedJob{id: "job-" + string(rune('a'+i)), call: "toolu_" + call.Role, tool: call.Tool}
		s.jobs[call.Role] = job
		s.send(func() {
			s.update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": job.call, "status": "pending", "rawInput": call.Input})
		})
		if call.Tool == "task" {
			s.runTask(job)
			return
		}
		if call.Tool == "bash" && !s.approved(job, call.Input) {
			return
		}
		if s.fault == faultRepeatedCall {
			s.approved(job, call.Input)
			return
		}
		recorded := job.id
		if s.fault == faultWrongJobID {
			recorded = "another-job"
		}
		s.writeFile("job-"+call.Role, recorded)
		s.send(func() { s.asyncFrame(job, "running", "Backgrounded", nil) })
	}
	if target, ok := s.jobs["target"]; ok {
		s.settle(target, outcomeCancelled, "")
		s.holdUntilReleased("keeper", "KEEPER")
		s.writeFile("delivery-keeper-1", "{}")
		s.end()
		return
	}
	s.holdUntilReleased("job", simulatedMarker)
}

// holdUntilReleased pauses for the role's job, waits for its gate, and settles
// it the way its command does. A job whose prompt was cancelled settles without
// a frame unless a later prompt reports it.
func (s *simulatedOMP) holdUntilReleased(role, output string) {
	job := s.jobs[role]
	source := ""
	for _, call := range s.guard.Calls {
		if call.Role == role {
			for _, value := range call.Input {
				if text, ok := value.(string); ok && strings.Contains(text, "/capture/") {
					source = text
				}
			}
		}
	}
	s.writeFile("pause-"+role, "{}")
	s.waitForFile(regexp.MustCompile(`/capture/([a-z-]*gate)`).FindStringSubmatch(source)[1])
	if match := regexp.MustCompile(`/capture/([a-z-]*marker)`).FindStringSubmatch(source); match != nil {
		s.writeFile(match[1], simulatedMarker)
	}
	var cancelled bool
	s.send(func() { cancelled = s.cancelled })
	if cancelled {
		s.writeFile("async-result-idle-"+role, "{}")
		return
	}
	state := "completed"
	if strings.Contains(source, "exit 3") || strings.Contains(source, "raise ") {
		state, output = "failed", "KANDEV_EVAL_FAILED "+output
	}
	s.settle(job, state, output)
	if role == "job" {
		s.end()
	}
}

func (s *simulatedOMP) runTask(job simulatedJob) {
	s.send(func() { s.asyncFrame(job, "running", "Spawned", nil) })
	mixed := len(s.guard.Calls) > 1
	if mixed {
		s.writeFile("inline-entry", "entered\n")
		s.writeFile("detached-entry", "entered\n")
		s.waitForFile("inline-gate")
	}
	s.writeFile("job-batch", job.id)
	s.writeFile("task-return", job.call)
	s.waitForFile("task-return-gate")
	state := "running"
	if s.fault == faultReturnSettled {
		state = "completed"
	}
	s.send(func() {
		s.asyncFrame(job, state, "Spawned", map[string]any{
			"kandevCaptureReturn": true, "results": []any{map[string]any{"output": "INLINE"}},
		})
	})
	if mixed {
		s.waitForFile("detached-gate")
	}
	s.settle(job, "completed", "done")
	s.end()
}

func (s *simulatedOMP) approved(job simulatedJob, input map[string]any) bool {
	s.send(func() {
		s.write(map[string]any{
			"jsonrpc": "2.0", "id": 900, "method": "session/request_permission",
			"params": map[string]any{
				"sessionId": "s1",
				"toolCall":  map[string]any{"toolCallId": job.call, "kind": "execute", "rawInput": input},
				"options": []any{
					map[string]any{"optionId": "opt-once", "kind": "allow_once"},
					map[string]any{"optionId": "opt-reject", "kind": "reject_once"},
				},
			},
		})
	})
	return <-s.permissions
}

func (s *simulatedOMP) settle(job simulatedJob, state, output string) {
	s.send(func() { s.asyncFrame(job, state, output, nil) })
}

func (s *simulatedOMP) asyncFrame(job simulatedJob, state, text string, extra map[string]any) {
	details := map[string]any{"async": map[string]any{"state": state, "jobId": job.id, "type": job.tool}}
	for key, value := range extra {
		details[key] = value
	}
	s.update(map[string]any{
		"sessionUpdate": "tool_call_update", "toolCallId": job.call, "status": "completed",
		"rawOutput": map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}, "details": details},
	})
}

func simulatedExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
