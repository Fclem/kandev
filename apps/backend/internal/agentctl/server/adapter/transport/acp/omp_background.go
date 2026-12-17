package acp

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"sync"
	"time"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// ompAgentID is the registry ID of the Oh My Pi ACP agent.
const ompAgentID = "omp-acp"

const (
	// ompJobPromptGrace is how long a running job stays running after the last
	// prompt in its scope closes without fresh evidence. OMP sends job frames
	// only while a prompt is open, so silence past the grace is unknown.
	ompJobPromptGrace = 10 * time.Second
	// ompHeldTerminalCap is the shared early-evidence cap per connection for
	// terminal frames that arrive before their launch.
	ompHeldTerminalCap = 256
	// ompOutputCap bounds snapshot output, UTF-8 safe.
	ompOutputCap = 64 * 1024
	// ompWorkPrefix starts every OMP work and run ID.
	ompWorkPrefix = "omp:"
	// details.async states, which ACP tool statuses mirror.
	ompStateRun       = "running"
	ompStateCompleted = "completed"
	ompStateFailed    = "failed"
	ompStateCancelled = "cancelled"
	ompTypeBash       = "bash"
	ompTypeEval       = "eval"
	ompTypeTask       = "task"
	ompStatusDone     = ompStateCompleted
	ompStatusError    = ompStateFailed
	// Inspection-only capability values.
	ompDiscoveryEventsOnly = "events_only"
	ompOutputSnapshot      = "snapshot"
	ompOutputNone          = "none"
)

// ompTrackerEnabled gates the job tracker to OMP with shared background work
// enabled.
func ompTrackerEnabled(agentID string, backgroundWorkEnabled bool) bool {
	return agentID == ompAgentID && backgroundWorkEnabled
}

// ompAsync is a validated `details.async` value from an OMP tool result.
type ompAsync struct {
	State string
	JobID string
	Type  string
}

func (a ompAsync) terminal() bool { return a.State != ompStateRun }

// readOMPAsync extracts `details.async` from an ACP rawOutput value. It
// accepts the `{rawOutput: ...}` envelope and never parses human-readable
// text. Anything outside the documented shape is ignored.
func readOMPAsync(raw any) (ompAsync, bool) {
	details, ok := ompDetails(raw)
	if !ok {
		return ompAsync{}, false
	}
	async, ok := details["async"].(map[string]any)
	if !ok {
		return ompAsync{}, false
	}
	state, _ := async["state"].(string)
	jobID, _ := async["jobId"].(string)
	typ, _ := async["type"].(string)
	switch state {
	case ompStateRun, ompStateCompleted, ompStateFailed, ompStateCancelled:
	default:
		return ompAsync{}, false
	}
	switch typ {
	case ompTypeBash, ompTypeEval, ompTypeTask:
	default:
		return ompAsync{}, false
	}
	if jobID == "" {
		return ompAsync{}, false
	}
	return ompAsync{State: state, JobID: jobID, Type: typ}, true
}

// ompResult unwraps the optional `{rawOutput: ...}` envelope.
func ompResult(raw any) (map[string]any, bool) {
	result, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	if inner, wrapped := result["rawOutput"].(map[string]any); wrapped {
		if _, hasDetails := result["details"]; !hasDetails {
			return inner, true
		}
	}
	return result, true
}

func ompDetails(raw any) (map[string]any, bool) {
	result, ok := ompResult(raw)
	if !ok {
		return nil, false
	}
	details, ok := result["details"].(map[string]any)
	return details, ok
}

// ompIngressMode is the restore mode stamped on a notification at ingress.
type ompIngressMode int

const (
	ompIngressLive ompIngressMode = iota
	ompIngressLoadReplay
)

// ompRouting decides whether a frame also follows the ordinary tool path.
type ompRouting int

const (
	ompRouteOrdinary ompRouting = iota
	ompRouteJobOnly
)

// ompFrame is the raw evidence the tracker reads before tool-state
// normalization touches the call.
type ompFrame struct {
	nativeSessionID string
	mode            ompIngressMode
	toolCall        bool
	callID          string
	status          string
	title           string
	rawInput        any
	rawOutput       any
	launch          ompLaunchRef
	attachEpoch     uint64
	outsidePrompt   bool
}

// ompLaunchRef is the immutable prompt identity captured for live ACP frames.
type ompLaunchRef struct {
	SubmissionID string
	Generation   uint64
	Epoch        string
}

type ompTriple struct {
	typ, callID, jobID string
}

// ompInvocation is one `tool_call` on a raw call ID.
type ompInvocation struct {
	callID                string
	live                  bool
	promptToken           uint64
	launch                ompLaunchRef
	cardTerminal          bool
	inlineResultForwarded bool
	title                 string
	// launchTitles is set only for a plausible launch.
	launchTitles *ompLaunchTitles
}

// ompLaunchTitles holds the structured title inputs of a plausible launch,
// already reduced to the title each job type would use.
type ompLaunchTitles struct {
	bash, eval, task string
}

// ompCallHistory is the compact ownership evidence of one raw call ID: its
// current invocation and how many tool_calls reused the ID.
type ompCallHistory struct {
	current *ompInvocation
	count   int
}

type ompBinding struct {
	scope     *ompScope
	inv       *ompInvocation
	triple    ompTriple
	jobIDs    map[string]bool
	workID    string
	title     string
	state     streams.RunState
	revision  int64
	startedAt time.Time
	// ambiguous: a newer tool_call reused the raw call ID, so provider frames
	// matching this triple neither revive nor settle it.
	ambiguous bool
	retired   bool
	terminal  *streams.WorkloadRunObservation
	deadline  time.Time
	lastEpoch uint64
	pending   *streams.WorkloadRunObservation
}

type ompScope struct {
	nativeSessionID string
	bindingID       string
	previous        *ompScope
	retired         bool
	invocations     map[string]*ompCallHistory
	possiblyOwned   map[string]bool
	bindings        []*ompBinding
	byTriple        map[ompTriple]*ompBinding
	// Once exact lost-first tracking saturates, no new pre-bind terminal
	// can be proven first in this scope. Exact held and bound evidence still wins.
	lostFirstOverflow bool
}

type ompHeldKey struct {
	scope  *ompScope
	triple ompTriple
}

type ompHeld struct {
	ompHeldKey
	terminal ompTerminal
}

// ompClock abstracts time for the grace timer.
type ompClock interface {
	Now() time.Time
	AfterFunc(d time.Duration, f func()) ompTimer
}

type ompTimer interface{ Stop() bool }

type ompRealClock struct{}

func (ompRealClock) Now() time.Time { return time.Now() }

func (ompRealClock) AfterFunc(d time.Duration, f func()) ompTimer { return time.AfterFunc(d, f) }

// ompJobTracker turns OMP `details.async` evidence into workload-only
// inspection observations. One mutex serializes validation, state, revision,
// and slot placement; emission happens outside it through pending slots.
type ompJobTracker struct {
	mu          sync.Mutex
	incarnation string
	clock       ompClock
	grace       time.Duration
	wake        func()

	frozen bool
	scopes map[string]*ompScope
	// scopeOrder keeps every scope of this process incarnation in creation
	// order for reap.
	scopeOrder []*ompScope
	// replayStaged holds the raw call IDs a load replayed for a native
	// session before it was installed. They are only possibly-owned evidence
	// and move into that session's scope when it is bound.
	replayStaged map[string]map[string]bool
	current      string
	held         []ompHeld
	lostFirst    map[ompHeldKey]struct{}

	promptOpen   bool
	promptToken  uint64
	windowClosed bool
	// promptAfterCancel marks the open prompt as sent while the launch window
	// was closed; its observed response reopens the window.
	promptAfterCancel bool

	timer      ompTimer
	scopeToken uint64
	slotOrder  []*ompBinding
}

func newOMPJobTracker(incarnation string, clock ompClock, wake func()) *ompJobTracker {
	if clock == nil {
		clock = ompRealClock{}
	}
	return &ompJobTracker{
		incarnation: incarnation,
		clock:       clock,
		grace:       ompJobPromptGrace,
		wake:        wake,
		scopes:      map[string]*ompScope{},
	}
}

func (t *ompJobTracker) signal(wake bool) {
	if wake && t.wake != nil {
		t.wake()
	}
}

// setCurrentScope installs the native session that live frames belong to.
func (t *ompJobTracker) setCurrentScope(nativeSessionID string) *ompScope {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.current = nativeSessionID
	return t.scopeLocked(nativeSessionID)
}

func (t *ompJobTracker) scopeLocked(nativeSessionID string) *ompScope {
	scope := t.scopes[nativeSessionID]
	if scope == nil {
		return t.newScopeLocked(nativeSessionID, nil)
	}
	if scope.retired {
		return t.newScopeLocked(nativeSessionID, scope)
	}
	return scope
}

func (t *ompJobTracker) newScopeLocked(nativeSessionID string, previous *ompScope) *ompScope {
	possiblyOwned := t.replayStaged[nativeSessionID]
	delete(t.replayStaged, nativeSessionID)
	if previous != nil {
		// Once a handle is reused, any ID seen in an earlier binding may
		// still carry delayed updates. Its old bindings remain reapable.
		possiblyOwned = previous.possiblyOwned
		for id := range previous.invocations {
			possiblyOwned[id] = true
		}
	}
	if possiblyOwned == nil {
		possiblyOwned = map[string]bool{}
	}
	scope := &ompScope{
		nativeSessionID: nativeSessionID,
		bindingID:       strconv.Itoa(len(t.scopeOrder) + 1),
		previous:        previous,
		invocations:     map[string]*ompCallHistory{},
		possiblyOwned:   possiblyOwned,
		byTriple:        map[ompTriple]*ompBinding{},
	}
	t.scopes[nativeSessionID] = scope
	t.scopeOrder = append(t.scopeOrder, scope)
	return scope
}

// ompWorkID is `omp:` plus a stable hash of the launch identity in its scope.
func ompWorkID(incarnation, bindingID string, triple ompTriple) string {
	sum := sha256.Sum256([]byte(incarnation + "\x00" + bindingID + "\x00" +
		triple.typ + "\x00" + triple.callID + "\x00" + triple.jobID))
	return ompWorkPrefix + hex.EncodeToString(sum[:16])
}
