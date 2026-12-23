package acpdbg

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Script actions accepted by `acpdbg script`.
const (
	actionPrompt              = "prompt"
	actionExt                 = "ext"
	actionCancel              = "cancel"
	actionAwaitFrame          = "await_frame"
	actionAwaitResult         = "await_result"
	actionAwaitFile           = "await_file"
	actionWriteFile           = "write_file"
	actionReadFile            = "read_file"
	actionAssertReplyContains = "assert_reply_contains"
	actionAssertFrameContains = "assert_frame_contains"
	actionAwaitTextContains   = "await_text_contains"
	actionSleep               = "sleep"
)

// defaultStepTimeout bounds a waiting step that does not name its own timeout.
const defaultStepTimeout = 30 * time.Second

// Wire field names and values the script engine writes or reads.
const (
	keyJSONRPC     = "jsonrpc"
	jsonRPCVersion = "2.0"
	keyMethod      = "method"
	keyParams      = "params"
	keySessionID   = "sessionId"
	keyPrompt      = "prompt"
	keyText        = "text"
	keyKind        = "kind"
	keyOptionID    = "optionId"
	keyOutcome     = "outcome"
	keyRawInput    = "rawInput"
	keyVersion     = "version"
	keyResult      = "result"
	keyType        = "type"
	keyFile        = "file"
	keyContent     = "content"

	methodSessionCancel = "session/cancel"
	outcomeCancelled    = "cancelled"
)

// captureRef matches a `${name}` reference to a harness-held capture.
var captureRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// Script is a parsed steps file. It is recorded verbatim in the JSONL header
// so a fixture carries the exact procedure that produced it.
type Script struct {
	Description string           `json:"description,omitempty"`
	Settings    map[string]any   `json:"settings,omitempty"`
	Metadata    map[string]any   `json:"metadata,omitempty"`
	Permissions []PermissionRule `json:"permissions,omitempty"`
	// InvalidIfFiles name capture-local records whose existence invalidates
	// the capture, such as an extension hook-timeout record.
	InvalidIfFiles []string     `json:"invalid_if_files,omitempty"`
	Steps          []ScriptStep `json:"steps"`
}

// PermissionRule allows one request with one exact structured tool input. The
// matching ACP permission request is approved with its one-shot option only; a
// second identical request needs a second rule.
type PermissionRule struct {
	Kind  string         `json:"kind,omitempty"`
	Input map[string]any `json:"input"`
}

// CaptureSpec stores a value from a matched frame. Regex, when set, must have
// exactly one group and only bounded repetition.
type CaptureSpec struct {
	Path  string `json:"path"`
	Regex string `json:"regex,omitempty"`
}

// ScriptStep is one action. Fields are interpreted per action.
type ScriptStep struct {
	Action string `json:"action"`
	Name   string `json:"name,omitempty"`

	// prompt
	Text string `json:"text,omitempty"`
	Wait *bool  `json:"wait,omitempty"`

	// ext
	Method        string         `json:"method,omitempty"`
	Params        map[string]any `json:"params,omitempty"`
	ExpectOutcome string         `json:"expect_outcome,omitempty"`

	// await_frame
	Since   string                 `json:"since,omitempty"`
	Match   map[string]any         `json:"match,omitempty"`
	Capture map[string]CaptureSpec `json:"capture,omitempty"`
	Save    string                 `json:"save,omitempty"`

	// await_result, assert_reply_contains, await_text_contains
	Prompt           string `json:"prompt,omitempty"`
	ExpectStopReason string `json:"expect_stop_reason,omitempty"`

	// file actions
	File      string `json:"file,omitempty"`
	Content   string `json:"content,omitempty"`
	CaptureAs string `json:"capture_as,omitempty"`
	// Record copies the file's content into the JSONL as a meta entry.
	Record bool `json:"record,omitempty"`

	// assert_frame_contains
	Frame string `json:"frame,omitempty"`
	Path  string `json:"path,omitempty"`

	// assertions: literals, with `${name}` capture references
	Contains []string `json:"contains,omitempty"`

	// FailIfFiles fail a waiting step as soon as any named record exists.
	FailIfFiles []string `json:"fail_if_files,omitempty"`

	Timeout  Duration `json:"timeout,omitempty"`
	Duration Duration `json:"duration,omitempty"`
}

// Duration is a time.Duration that reads Go duration strings from JSON.
type Duration time.Duration

// UnmarshalJSON accepts strings such as "500ms" or "2m".
func (d *Duration) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return fmt.Errorf("duration must be a string such as \"5s\": %w", err)
	}
	parsed, err := time.ParseDuration(text)
	if err != nil {
		return err
	}
	if parsed < 0 {
		return errors.New("duration must not be negative")
	}
	*d = Duration(parsed)
	return nil
}

// MarshalJSON writes the duration back as a Go duration string.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

func (s ScriptStep) waits() bool { return s.Wait == nil || *s.Wait }

func (s ScriptStep) timeout() time.Duration {
	if s.Timeout > 0 {
		return time.Duration(s.Timeout)
	}
	return defaultStepTimeout
}

func (s ScriptStep) label(index int) string {
	if s.Name != "" {
		return fmt.Sprintf("step %d %s %q", index+1, s.Action, s.Name)
	}
	return fmt.Sprintf("step %d %s", index+1, s.Action)
}

// HeaderMeta returns the script payload for the JSONL start entry.
func (s *Script) HeaderMeta() map[string]any {
	return map[string]any{"script": s}
}

// LoadScript reads and validates a steps file.
func LoadScript(path string) (*Script, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read steps: %w", err)
	}
	script, err := ParseScript(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return script, nil
}

// ParseScript decodes a steps file and rejects unsafe or malformed steps
// before any process starts.
func ParseScript(data []byte) (*Script, error) {
	var script Script
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&script); err != nil {
		return nil, fmt.Errorf("parse steps: %w", err)
	}
	if err := script.validate(); err != nil {
		return nil, err
	}
	return &script, nil
}

// scriptScope tracks names defined by earlier steps during validation.
type scriptScope struct {
	steps    map[string]bool
	prompts  map[string]bool
	frames   map[string]bool
	captures map[string]bool
}

func (s *Script) validate() error {
	for i, rule := range s.Permissions {
		if len(rule.Input) == 0 {
			return fmt.Errorf("permission rule %d must declare the exact tool input", i+1)
		}
	}
	for _, file := range s.InvalidIfFiles {
		if err := validateScratchFile(file); err != nil {
			return fmt.Errorf("invalid_if_files: %w", err)
		}
	}
	scope := scriptScope{
		steps: map[string]bool{}, prompts: map[string]bool{},
		frames: map[string]bool{}, captures: map[string]bool{},
	}
	for i, step := range s.Steps {
		if err := step.validate(&scope); err != nil {
			return fmt.Errorf("%s: %w", step.label(i), err)
		}
		if step.Name != "" {
			if scope.steps[step.Name] {
				return fmt.Errorf("%s: duplicate step name", step.label(i))
			}
			scope.steps[step.Name] = true
		}
	}
	return nil
}

func (s ScriptStep) validate(scope *scriptScope) error {
	if err := s.validateCommon(scope); err != nil {
		return err
	}
	switch s.Action {
	case actionPrompt:
		return s.validatePrompt(scope)
	case actionExt:
		return s.validateExt()
	case actionCancel, actionSleep:
		return nil
	case actionAwaitFrame:
		return s.validateAwaitFrame(scope)
	case actionAwaitResult, actionAssertReplyContains, actionAwaitTextContains:
		return requireName("prompt", s.Prompt, scope.prompts)
	case actionAwaitFile, actionWriteFile, actionReadFile:
		return s.validateFileAction(scope)
	case actionAssertFrameContains:
		if err := requireName("frame", s.Frame, scope.frames); err != nil {
			return err
		}
		if s.Path == "" {
			return errors.New("assert_frame_contains requires path")
		}
		return nil
	default:
		return fmt.Errorf("unknown action %q", s.Action)
	}
}

func (s ScriptStep) validateCommon(scope *scriptScope) error {
	if s.Since != "" && !scope.steps[s.Since] {
		return fmt.Errorf("since names no earlier step %q", s.Since)
	}
	for _, file := range s.FailIfFiles {
		if err := validateScratchFile(file); err != nil {
			return fmt.Errorf("fail_if_files: %w", err)
		}
	}
	for _, value := range s.Contains {
		if err := requireCaptureRefs(value, scope.captures); err != nil {
			return err
		}
	}
	return nil
}

func (s ScriptStep) validatePrompt(scope *scriptScope) error {
	if s.Text == "" {
		return errors.New("prompt requires text")
	}
	if containsCaptureRef(s.Text) {
		return errors.New("a capture reference never enters a model prompt")
	}
	if !s.waits() && s.Name == "" {
		return errors.New("a non-blocking prompt needs a name")
	}
	if s.Name != "" {
		scope.prompts[s.Name] = true
	}
	return nil
}

func (s ScriptStep) validateExt() error {
	if s.Method == "" {
		return errors.New("ext requires method")
	}
	data, err := json.Marshal(s.Params)
	if err != nil {
		return fmt.Errorf("ext params: %w", err)
	}
	if containsCaptureRef(string(data)) {
		return errors.New("a capture reference never enters a model prompt")
	}
	return nil
}

func (s ScriptStep) validateAwaitFrame(scope *scriptScope) error {
	if len(s.Match) == 0 {
		return errors.New("await_frame requires match")
	}
	for path, want := range s.Match {
		if _, err := parseJSONPath(path); err != nil {
			return err
		}
		if text, ok := want.(string); ok {
			if err := requireCaptureRefs(text, scope.captures); err != nil {
				return err
			}
		}
	}
	for name, spec := range s.Capture {
		if err := spec.validate(); err != nil {
			return fmt.Errorf("capture %q: %w", name, err)
		}
		if err := scope.defineCapture(name); err != nil {
			return err
		}
	}
	if s.Save != "" {
		scope.frames[s.Save] = true
	}
	return nil
}

func (s ScriptStep) validateFileAction(scope *scriptScope) error {
	if err := validateScratchFile(s.File); err != nil {
		return err
	}
	if s.Action == actionReadFile && s.CaptureAs == "" {
		return errors.New("read_file requires capture_as")
	}
	if s.Action == actionWriteFile && s.CaptureAs != "" {
		return errors.New("write_file cannot capture")
	}
	if s.CaptureAs != "" {
		return scope.defineCapture(s.CaptureAs)
	}
	return nil
}

// defineCapture rejects a second capture of the same name, so a reference
// always means one value.
func (s *scriptScope) defineCapture(name string) error {
	if s.captures[name] {
		return fmt.Errorf("duplicate capture %q", name)
	}
	s.captures[name] = true
	return nil
}

func requireName(field, name string, defined map[string]bool) error {
	if name == "" {
		return fmt.Errorf("requires %s", field)
	}
	if !defined[name] {
		return fmt.Errorf("%s names no earlier step %q", field, name)
	}
	return nil
}

func containsCaptureRef(text string) bool {
	return strings.Contains(text, "${")
}

func requireCaptureRefs(text string, defined map[string]bool) error {
	for _, match := range captureRef.FindAllStringSubmatch(text, -1) {
		if !defined[match[1]] {
			return fmt.Errorf("${%s} names no earlier capture", match[1])
		}
	}
	return nil
}

// validateScratchFile keeps every file action inside the capture scratch
// directory.
func validateScratchFile(name string) error {
	if name == "" {
		return errors.New("file is required")
	}
	if filepath.IsAbs(name) {
		return fmt.Errorf("file %q must be relative to the scratch directory", name)
	}
	clean := filepath.Clean(name)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("file %q escapes the scratch directory", name)
	}
	return nil
}
