package acp

import (
	"slices"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// observe reduces one frame into the tracker and returns its card routing.
// The tracker evaluates every frame independently of card status; routing
// only decides whether the frame is also forwarded as a tool update.
func (t *ompJobTracker) observe(f ompFrame) ompRouting {
	t.mu.Lock()
	routing, wake := t.observeLocked(f)
	t.mu.Unlock()
	t.signal(wake)
	return routing
}

func (t *ompJobTracker) observeLocked(f ompFrame) (ompRouting, bool) {
	if t.frozen || f.callID == "" {
		return ompRouteOrdinary, false
	}
	// Only an installed native session owns evidence: a handle that was
	// never bound creates no scope, binding, or retirement. A load replays
	// its target before installing it, so replayed call IDs are staged as
	// possibly-owned evidence for that target's scope.
	scope := t.scopes[f.nativeSessionID]
	if scope == nil {
		t.stageReplayLocked(f)
		return ompRouteOrdinary, false
	}
	if f.mode == ompIngressLoadReplay || scope.retired {
		if !scope.possiblyOwned[f.callID] {
			scope.possiblyOwned[f.callID] = true
			t.dropHeldLocked(scope, f.callID)
		}
		if !f.toolCall && scope.matchesKnownJob(f) {
			return ompRouteJobOnly, false
		}
		return ompRouteOrdinary, false
	}
	return t.observeLiveFrameLocked(scope, f)
}

func (t *ompJobTracker) observeLiveFrameLocked(scope *ompScope, f ompFrame) (ompRouting, bool) {
	if f.toolCall {
		t.startInvocationLocked(scope, f)
		return ompRouteOrdinary, false
	}
	inv := scope.currentInvocation(f.callID)
	if inv == nil && !scope.possiblyOwned[f.callID] {
		// Retain the ID for a possible future rebind, not as a live start.
		scope.invocations[f.callID] = nil
	}
	async, ok := readOMPAsync(f.rawOutput)
	if !ok {
		if scope.previous != nil && scope.possiblyOwned[f.callID] {
			// A rebound handle may still receive ordinary results from the old binding.
			return ompRouteJobOnly, false
		}
		// An ordinary terminal result still closes the invocation's card; it
		// is not workload evidence.
		t.recordOrdinaryCardTerminalLocked(inv, f)
		return ompRouteOrdinary, false
	}
	if b := scope.match(async, f.callID); b != nil {
		return t.observeBoundLocked(b, inv, async, f)
	}
	if scope.matchesRetiredJob(async, f.callID) {
		return ompRouteJobOnly, false
	}
	if b := scope.taskAggregate(inv, async); b != nil {
		// An unfamiliar ID can only join the aggregate while the call
		// is unambiguous. Exact matches above need no alias inference.
		if !scope.owns(inv, f.callID) {
			return ompRouteJobOnly, false
		}
		return t.observeBoundLocked(b, inv, async, f)
	}
	return t.observeUnboundLocked(scope, inv, async, f)
}

func (t *ompJobTracker) stageReplayLocked(f ompFrame) {
	if f.mode != ompIngressLoadReplay || f.nativeSessionID == "" {
		return
	}
	if t.replayStaged == nil {
		t.replayStaged = map[string]map[string]bool{}
	}
	staged := t.replayStaged[f.nativeSessionID]
	if staged == nil {
		staged = map[string]bool{}
		t.replayStaged[f.nativeSessionID] = staged
	}
	staged[f.callID] = true
}

func (t *ompJobTracker) recordOrdinaryCardTerminalLocked(inv *ompInvocation, f ompFrame) {
	if inv != nil && inv.live && t.launchPromptOpenLocked(inv) && (f.status == ompStatusDone || f.status == ompStatusError) {
		inv.cardTerminal = true
	}
}

// startInvocationLocked makes a new tool_call current for its raw call ID.
// Reusing a raw call ID makes every earlier binding on it ambiguous and drops
// held terminals for it. A call keeps only compact ownership evidence; its
// structured title inputs are kept only for a plausible launch.
func (t *ompJobTracker) startInvocationLocked(scope *ompScope, f ompFrame) {
	history := scope.invocations[f.callID]
	inv := &ompInvocation{callID: f.callID, live: true, title: f.title, launchTitles: ompLaunchTitlesFrom(f.rawInput), launch: f.launch}
	if t.promptOpen && !f.outsidePrompt {
		inv.promptToken = t.promptToken
	}
	if history != nil {
		for _, b := range scope.bindings {
			if b.triple.callID == f.callID {
				b.ambiguous = true
			}
		}
		t.dropHeldLocked(scope, f.callID)
	} else {
		history = &ompCallHistory{}
		scope.invocations[f.callID] = history
	}
	history.current = inv
	history.count++
}

func (s *ompScope) currentInvocation(callID string) *ompInvocation {
	if history := s.invocations[callID]; history != nil {
		return history.current
	}
	return nil
}

// match finds the binding a frame belongs to. Task bindings belong to their
// invocation and match any job ID they have reported.
func (s *ompScope) match(async ompAsync, callID string) *ompBinding {
	if async.Type != ompTypeTask {
		return s.byTriple[ompTriple{typ: async.Type, callID: callID, jobID: async.JobID}]
	}
	for _, b := range s.bindings {
		if b.triple.typ == ompTypeTask && b.triple.callID == callID && b.jobIDs[async.JobID] {
			return b
		}
	}
	return nil
}

func (s *ompScope) matchesKnownJob(f ompFrame) bool {
	async, ok := readOMPAsync(f.rawOutput)
	return ok && (s.match(async, f.callID) != nil || s.matchesRetiredJob(async, f.callID))
}

func (s *ompScope) matchesRetiredJob(async ompAsync, callID string) bool {
	if !s.possiblyOwned[callID] {
		return false
	}
	for prior := s.previous; prior != nil; prior = prior.previous {
		if prior.match(async, callID) != nil {
			return true
		}
		// A possibly-owned call ID has no qualified current invocation.
		// The retired aggregate can still identify a new task alias.
		if async.Type == ompTypeTask && prior.hasTaskCall(callID) {
			return true
		}
	}
	return false
}

func (s *ompScope) hasTaskCall(callID string) bool {
	for _, b := range s.bindings {
		if b.triple.typ == ompTypeTask && b.triple.callID == callID {
			return true
		}
	}
	return false
}

// owns reports whether a not-yet-bound frame belongs unambiguously to the
// current invocation.
func (s *ompScope) owns(inv *ompInvocation, callID string) bool {
	history := s.invocations[callID]
	return inv != nil && inv.live && history != nil && history.current == inv && history.count == 1 && !s.possiblyOwned[callID]
}

func (t *ompJobTracker) launchPromptOpenLocked(inv *ompInvocation) bool {
	return inv != nil && t.promptOpen && inv.promptToken != 0 && inv.promptToken == t.promptToken
}

func (t *ompJobTracker) forwardLocked(inv *ompInvocation, f ompFrame) ompRouting {
	if f.status == ompStatusDone || f.status == ompStatusError {
		inv.cardTerminal = true
	}
	return ompRouteOrdinary
}

func (t *ompJobTracker) observeBoundLocked(b *ompBinding, inv *ompInvocation, async ompAsync, f ompFrame) (ompRouting, bool) {
	routing := ompRouteJobOnly
	if b.inv == inv && !inv.cardTerminal && t.launchPromptOpenLocked(inv) {
		routing = t.forwardLocked(inv, f)
	}
	if b.ambiguous {
		return routing, false
	}
	if !b.jobIDs[async.JobID] {
		// A qualified alias of a retired aggregate is routing evidence only.
		b.jobIDs[async.JobID] = true
		triple := ompTriple{typ: async.Type, callID: f.callID, jobID: async.JobID}
		lost := t.lostFirstTerminalLocked(inv, ompHeldKey{scope: b.scope, triple: triple})
		if held, ok := t.takeHeldLocked(b.scope, triple); ok && !b.retired {
			return routing, t.settleLocked(b, held.terminal)
		}
		if lost && async.terminal() {
			// This frame adopted the alias; it is not post-bind evidence.
			return routing, false
		}
	}
	if b.retired {
		return routing, false
	}
	if async.terminal() {
		return routing, t.settleLocked(b, readOMPTerminal(async, f))
	}
	return routing, t.refreshRunningLocked(b, f)
}

func (t *ompJobTracker) observeUnboundLocked(scope *ompScope, inv *ompInvocation, async ompAsync, f ompFrame) (ompRouting, bool) {
	if scope.previous != nil && scope.possiblyOwned[f.callID] {
		// A retired invocation may have sent just its tool_call, with no
		// running evidence to identify this job. Never credit the new prompt.
		return ompRouteJobOnly, false
	}
	if !scope.owns(inv, f.callID) {
		return ompRouteOrdinary, false
	}
	triple := ompTriple{typ: async.Type, callID: f.callID, jobID: async.JobID}
	terminal := async.terminal()
	inLaunchPrompt := t.launchPromptOpenLocked(inv)
	mayForward := !inv.cardTerminal
	if terminal {
		prior := t.holdTerminalLocked(inv, ompHeldKey{scope: scope, triple: triple}, async, f)
		// In a zero-registration mixed task only the return has inline
		// results; known detached work goes through the bound path.
		if inLaunchPrompt && !inv.inlineResultForwarded && async.Type == ompTypeTask &&
			async.State == ompStateFailed && ompHasInlineTaskResult(f.rawOutput) {
			mayForward = mayForward || prior == streams.RunStateFailed
			inv.inlineResultForwarded = mayForward
		}
	}
	routing := ompRouteJobOnly
	if inLaunchPrompt && mayForward {
		routing = t.forwardLocked(inv, f)
	}
	if terminal {
		return routing, false
	}
	return routing, t.bindLocked(scope, inv, triple, f)
}

func ompHasInlineTaskResult(raw any) bool {
	details, _ := ompDetails(raw)
	results, _ := details["results"].([]any)
	for _, entry := range results {
		result, _ := entry.(map[string]any)
		if id, _ := result["id"].(string); id != "" {
			return true
		}
	}
	return false
}

// taskAggregate finds the task binding of the current invocation, including
// its settled tombstone.
func (s *ompScope) taskAggregate(inv *ompInvocation, async ompAsync) *ompBinding {
	if inv == nil || async.Type != ompTypeTask {
		return nil
	}
	for _, b := range s.bindings {
		if b.inv == inv && b.triple.typ == ompTypeTask {
			return b
		}
	}
	return nil
}

// bindLocked creates a binding for an unseen triple first seen running, and
// settles it at once when its terminal arrived first.
func (t *ompJobTracker) bindLocked(scope *ompScope, inv *ompInvocation, triple ompTriple, f ompFrame) bool {
	b := &ompBinding{
		scope:     scope,
		inv:       inv,
		triple:    triple,
		jobIDs:    map[string]bool{triple.jobID: true},
		workID:    ompWorkID(t.incarnation, scope.bindingID, triple),
		title:     ompTitle(triple.typ, inv),
		startedAt: t.clock.Now(),
		lastEpoch: f.attachEpoch,
	}
	scope.bindings = append(scope.bindings, b)
	scope.byTriple[triple] = b
	b.state = streams.RunStateRunning
	t.emitLocked(b, t.observationLocked(b, streams.RunStateRunning, nil))
	if held, ok := t.takeHeldLocked(scope, triple); ok {
		t.settleLocked(b, held.terminal)
		return true
	}
	if !t.promptOpen {
		t.moveDeadlineLocked(b)
	}
	return true
}

// refreshRunningLocked applies live running evidence to an open binding: it
// revives an unknown row, refreshes once per new attach epoch, and moves
// only this binding's deadline while no prompt is open.
func (t *ompJobTracker) refreshRunningLocked(b *ompBinding, f ompFrame) bool {
	wake := false
	if b.state == streams.RunStateUnknown || f.attachEpoch != b.lastEpoch {
		b.state = streams.RunStateRunning
		b.lastEpoch = f.attachEpoch
		t.emitLocked(b, t.observationLocked(b, streams.RunStateRunning, nil))
		wake = true
	}
	if !t.promptOpen {
		t.moveDeadlineLocked(b)
	}
	return wake
}

// settleLocked emits one terminal observation and retires the binding.
func (t *ompJobTracker) settleLocked(b *ompBinding, result ompTerminal) bool {
	obs := t.observationLocked(b, result.state, &result)
	finished := t.clock.Now()
	obs.FinishedAt = &finished
	b.state = result.state
	b.retired = true
	b.deadline = timeZero
	terminal := obs
	b.terminal = &terminal
	t.emitLocked(b, obs)
	return true
}

func ompRunState(state string) streams.RunState {
	switch state {
	case ompStateCompleted:
		return streams.RunStateCompleted
	case ompStateFailed:
		return streams.RunStateFailed
	case ompStateCancelled:
		return streams.RunStateInterrupted
	default:
		return streams.RunStateRunning
	}
}

// holdTerminalLocked keeps the first terminal for an unbound triple and
// returns its state on a repeat. Overflow discards only the oldest payload.
func (t *ompJobTracker) holdTerminalLocked(inv *ompInvocation, key ompHeldKey, async ompAsync, f ompFrame) streams.RunState {
	for _, held := range t.held {
		if held.ompHeldKey == key {
			return held.terminal.state
		}
	}
	if t.lostFirstTerminalLocked(inv, key) {
		return ""
	}
	if len(t.held) >= ompHeldTerminalCap {
		t.markLostFirstTerminalLocked(t.held[0].ompHeldKey)
		t.held[0] = ompHeld{}
		t.held = t.held[1:]
	}
	t.held = append(t.held, ompHeld{ompHeldKey: key, terminal: readOMPTerminal(async, f)})
	return ""
}

func (t *ompJobTracker) lostFirstTerminalLocked(inv *ompInvocation, key ompHeldKey) bool {
	_, lost := t.lostFirst[key]
	return lost || inv.lostFirstUncertain
}

func (t *ompJobTracker) markLostFirstTerminalLocked(key ompHeldKey) {
	// Only the unambiguous current invocation can have held evidence.
	inv := key.scope.currentInvocation(key.triple.callID)
	if inv.lostFirstUncertain {
		return
	}
	if len(t.lostFirst) >= ompHeldTerminalCap {
		inv.lostFirstUncertain = true
		return
	}
	if t.lostFirst == nil {
		t.lostFirst = make(map[ompHeldKey]struct{})
	}
	t.lostFirst[key] = struct{}{}
}

func (t *ompJobTracker) takeHeldLocked(scope *ompScope, triple ompTriple) (ompHeld, bool) {
	key := ompHeldKey{scope: scope, triple: triple}
	delete(t.lostFirst, key)
	for i, held := range t.held {
		if held.ompHeldKey == key {
			t.held = slices.Delete(t.held, i, i+1)
			return held, true
		}
	}
	return ompHeld{}, false
}

func (t *ompJobTracker) dropHeldLocked(scope *ompScope, callID string) {
	kept := t.held[:0]
	for _, held := range t.held {
		if held.scope != scope || held.triple.callID != callID {
			kept = append(kept, held)
		}
	}
	clear(t.held[len(kept):])
	t.held = kept
	for key := range t.lostFirst {
		if key.scope == scope && key.triple.callID == callID {
			delete(t.lostFirst, key)
		}
	}
}
