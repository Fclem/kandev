package acp

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

var timeZero time.Time

// observationLocked builds the inspection observation for a binding. A
// terminal frame supplies output and exit code; every observation carries
// the immutable launch association and the scope's native session.
func (t *ompJobTracker) observationLocked(b *ompBinding, state streams.RunState, terminal *ompTerminal) streams.WorkloadRunObservation {
	started := b.startedAt
	obs := streams.WorkloadRunObservation{
		WorkID:                       b.workID,
		RunID:                        b.workID,
		Kind:                         ompWorkloadKind(b.triple.typ),
		Title:                        b.title,
		State:                        state,
		SourceCallID:                 b.triple.callID,
		Capabilities:                 ompCapabilities(b.triple.typ),
		StartedAt:                    &started,
		InspectionOnly:               true,
		RequiresCurrentNativeSession: true,
		NativeSessionID:              b.scope.nativeSessionID,
		LaunchSubmissionID:           b.inv.launch.SubmissionID,
		LaunchPromptGeneration:       b.inv.launch.Generation,
		LaunchCounterEpoch:           b.inv.launch.Epoch,
		AttachEpoch:                  b.lastEpoch,
	}
	if terminal != nil {
		obs.AttachEpoch = terminal.attachEpoch
		obs.ExitCode = terminal.exitCode
		obs.Output, obs.OutputTruncated = terminal.output, terminal.truncated
	}
	return obs
}

// emitLocked advances the binding's revision and places the observation in
// its single pending slot; a newer revision replaces an unsent older one.
func (t *ompJobTracker) emitLocked(b *ompBinding, obs streams.WorkloadRunObservation) {
	b.revision++
	obs.Revision = b.revision
	if b.pending == nil {
		t.slotOrder = append(t.slotOrder, b)
	}
	b.pending = &obs
}

// pendingOffers returns copies of every pending slot in placement order. The
// slots stay owned by the tracker until committed.
func (t *ompJobTracker) pendingOffers() []streams.WorkloadRunObservation {
	t.mu.Lock()
	defer t.mu.Unlock()
	offers := make([]streams.WorkloadRunObservation, 0, len(t.slotOrder))
	for _, b := range t.slotOrder {
		offers = append(offers, *b.pending)
	}
	return offers
}

// committed marks a slot emitted only when the append committed the same
// revision the slot still holds.
func (t *ompJobTracker) committed(workID string, revision int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, b := range t.slotOrder {
		if b.workID != workID || b.pending == nil || b.pending.Revision != revision {
			continue
		}
		b.pending = nil
		t.slotOrder = append(t.slotOrder[:i], t.slotOrder[i+1:]...)
		return
	}
}

func ompWorkloadKind(typ string) streams.WorkloadKind {
	if typ == ompTypeTask {
		return streams.WorkloadKindSubagent
	}
	return streams.WorkloadKindShell
}

func ompCapabilities(typ string) streams.WorkloadCapabilities {
	output := ompOutputSnapshot
	if typ == ompTypeTask {
		output = ompOutputNone
	}
	return streams.WorkloadCapabilities{Discovery: ompDiscoveryEventsOnly, Output: output}
}

// ompTerminal is the compact result of a terminal notification, including
// one that must wait for its launch evidence.
type ompTerminal struct {
	state       streams.RunState
	attachEpoch uint64
	exitCode    *int
	output      string
	truncated   bool
}

func readOMPTerminal(async ompAsync, f ompFrame) ompTerminal {
	result := ompTerminal{state: ompRunState(async.State), attachEpoch: f.attachEpoch, exitCode: ompExitCode(f.rawOutput)}
	if async.Type != ompTypeTask {
		result.output, result.truncated = ompSnapshotOutput(f.rawOutput)
	}
	return result
}

// ompExitCode returns details.exitCode only when it is an integer.
func ompExitCode(raw any) *int {
	details, ok := ompDetails(raw)
	if !ok {
		return nil
	}
	value, ok := details["exitCode"].(float64)
	if !ok || value != math.Trunc(value) || value > math.MaxInt32 || value < math.MinInt32 {
		return nil
	}
	code := int(value)
	return &code
}

// ompSnapshotOutput takes the job result text from rawOutput, never from the
// outer ACP content. Truncation comes from OMP's structured detail or from
// the UTF-8-safe cap, which keeps the end of the output.
func ompSnapshotOutput(raw any) (string, bool) {
	result, ok := ompResult(raw)
	if !ok {
		return "", false
	}
	blocks, _ := result["content"].([]any)
	var single [1]string
	parts := single[:0]
	size := -1 // One fewer separator than text blocks.
	for _, block := range blocks {
		entry, _ := block.(map[string]any)
		if entry["type"] != contentTypeText {
			continue
		}
		if text, ok := entry[contentTypeText].(string); ok {
			parts = append(parts, text)
			size += len(text) + 1
		}
	}
	if size <= ompOutputCap {
		return strings.Join(parts, "\n"), ompStructuredTruncation(result)
	}
	return ompClippedOutput(parts, size-ompOutputCap), true
}

// ompClippedOutput skips the discarded prefix before joining, and copies a
// clipped single part because Join would return its original backing storage.
func ompClippedOutput(parts []string, skip int) string {
	for i, part := range parts {
		if skip > len(part) {
			skip -= len(part) + 1
			continue
		}
		tail := part[skip:]
		for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
			tail = tail[1:]
		}
		if i == len(parts)-1 && len(tail) != len(part) {
			return strings.Clone(tail)
		}
		parts[i] = tail
		return strings.Join(parts[i:], "\n")
	}
	return ""
}

func ompStructuredTruncation(result map[string]any) bool {
	details, _ := result["details"].(map[string]any)
	truncation, _ := details["truncation"].(map[string]any)
	truncated, _ := truncation["truncated"].(bool)
	return truncated
}

// ompTitle derives a title from structured launch input: the bash command,
// the eval cell title or language and first line, or the shared task agent.
func ompTitle(typ string, inv *ompInvocation) string {
	var title string
	if titles := inv.launchTitles; titles != nil {
		switch typ {
		case ompTypeBash:
			title = titles.bash
		case ompTypeEval:
			title = titles.eval
		case ompTypeTask:
			title = titles.task
		}
	}
	if strings.TrimSpace(title) != "" {
		return title
	}
	if inv.title != "" {
		return inv.title
	}
	return typ
}

// ompLaunchTitlesFrom keeps only the structured title inputs of a plausible
// launch: an async bash command, an eval cell (eval auto-backgrounds), or a
// task batch. Other tool input is not retained.
func ompLaunchTitlesFrom(raw any) *ompLaunchTitles {
	input, _ := raw.(map[string]any)
	if input == nil {
		return nil
	}
	var titles ompLaunchTitles
	if async, _ := input["async"].(bool); async {
		titles.bash, _ = input["command"].(string)
	}
	if _, cell := input["code"]; cell {
		titles.eval = ompEvalTitle(input)
	}
	if _, batch := input["tasks"]; batch {
		titles.task = ompTaskTitle(input)
	}
	if titles == (ompLaunchTitles{}) {
		return nil
	}
	return &titles
}

func ompEvalTitle(input map[string]any) string {
	if title, _ := input["title"].(string); strings.TrimSpace(title) != "" {
		return title
	}
	code, _ := input["code"].(string)
	first, _, _ := strings.Cut(strings.TrimSpace(code), "\n")
	language, _ := input["language"].(string)
	if first == "" {
		return ""
	}
	if language == "" {
		if len(first) != len(code) {
			return strings.Clone(first)
		}
		return first
	}
	return fmt.Sprintf("%s: %s", language, first)
}

// ompTaskTitle is the agent name when every item names the same agent. A
// count is never used: the input cannot show which items run detached.
func ompTaskTitle(input map[string]any) string {
	items, _ := input["tasks"].([]any)
	agent := ""
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		name, _ := item["agent"].(string)
		if name == "" || (agent != "" && name != agent) {
			return ""
		}
		agent = name
	}
	return agent
}
