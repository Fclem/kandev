package acp

import "github.com/kandev/kandev/internal/agentctl/types/streams"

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
	if f.toolCall {
		t.startInvocationLocked(scope, f)
		return ompRouteOrdinary, false
	}
	async, ok := readOMPAsync(f.rawOutput)
	if !ok {
		// An ordinary terminal result still closes the invocation's card; it
		// is not workload evidence.
		if f.mode != ompIngressLoadReplay {
			t.recordOrdinaryCardTerminalLocked(scope.currentInvocation(f.callID), f)
		}
		return ompRouteOrdinary, false
	}
	if f.mode == ompIngressLoadReplay {
		scope.possiblyOwned[f.callID] = true
		if scope.match(async, f.callID) != nil {
			return ompRouteJobOnly, false
		}
		return ompRouteOrdinary, false
	}
	inv := scope.currentInvocation(f.callID)
	if b := scope.match(async, f.callID); b != nil {
		return t.observeBoundLocked(b, inv, async, f)
	}
	if b := scope.taskAggregate(inv, async); b != nil {
		// An unfamiliar job ID of a task invocation that already has an
		// aggregate belongs to it, settled or not: card routing and rekeying
		// follow the aggregate, never a fresh binding.
		return t.observeBoundLocked(b, inv, async, f)
	}
	return t.observeUnboundLocked(scope, inv, async, f)
}

func (t *ompJobTracker) stageReplayLocked(f ompFrame) {
	if f.mode != ompIngressLoadReplay || f.nativeSessionID == "" {
		return
	}
	if _, async := readOMPAsync(f.rawOutput); !f.toolCall && !async {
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
// structured title inputs are kept only for a plausible launch. A retired
// scope never binds again, so it records no unseen call IDs.
func (t *ompJobTracker) startInvocationLocked(scope *ompScope, f ompFrame) {
	if f.mode == ompIngressLoadReplay {
		scope.possiblyOwned[f.callID] = true
		return
	}
	history := scope.invocations[f.callID]
	if history == nil && scope.retired {
		return
	}
	inv := &ompInvocation{callID: f.callID, live: true, title: f.title, launchTitles: ompLaunchTitlesFrom(f.rawInput)}
	if t.promptOpen {
		inv.promptToken = t.promptToken
	}
	if !t.windowClosed && f.generation != 0 && t.launchRef != nil {
		inv.launch = t.launchRef(f.generation)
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

// owns reports whether a not-yet-bound frame belongs unambiguously to the
// current invocation.
func (s *ompScope) owns(inv *ompInvocation, callID string) bool {
	history := s.invocations[callID]
	return inv != nil && inv.live && history != nil && history.count == 1 && !s.possiblyOwned[callID]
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
	if b.ambiguous || b.retired || b.scope.retired {
		return routing, false
	}
	b.jobIDs[async.JobID] = true
	if async.terminal() {
		return routing, t.settleLocked(b, async, f)
	}
	return routing, t.refreshRunningLocked(b, f)
}

func (t *ompJobTracker) observeUnboundLocked(scope *ompScope, inv *ompInvocation, async ompAsync, f ompFrame) (ompRouting, bool) {
	owned := scope.owns(inv, f.callID) && !scope.retired
	routing := ompRouteOrdinary
	switch {
	case !owned:
	case t.launchPromptOpenLocked(inv):
		routing = t.forwardLocked(inv, f)
	default:
		routing = ompRouteJobOnly
	}
	if !owned {
		return routing, false
	}
	triple := ompTriple{typ: async.Type, callID: f.callID, jobID: async.JobID}
	if async.terminal() {
		t.holdTerminalLocked(scope, triple, async, f)
		return routing, false
	}
	return routing, t.bindLocked(scope, inv, triple, f)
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
		workID:    ompWorkID(t.incarnation, scope.nativeSessionID, triple),
		title:     ompTitle(triple.typ, inv),
		startedAt: t.clock.Now(),
		lastEpoch: f.attachEpoch,
	}
	scope.bindings = append(scope.bindings, b)
	scope.byTriple[triple] = b
	b.state = streams.RunStateRunning
	t.emitLocked(b, t.observationLocked(b, streams.RunStateRunning, nil))
	if held, ok := t.takeHeldLocked(scope, triple); ok {
		t.settleLocked(b, held.async, held.frame)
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
func (t *ompJobTracker) settleLocked(b *ompBinding, async ompAsync, f ompFrame) bool {
	state := ompRunState(async.State)
	obs := t.observationLocked(b, state, &f)
	finished := t.clock.Now()
	obs.FinishedAt = &finished
	b.state = state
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

// holdTerminalLocked keeps a terminal that arrived before its launch. The
// connection-wide cap discards the oldest; no terminal is ever synthesized
// for it.
func (t *ompJobTracker) holdTerminalLocked(scope *ompScope, triple ompTriple, async ompAsync, f ompFrame) {
	f.rawInput = nil // A held terminal is matched by its triple; its input is not kept.
	for i, held := range t.held {
		if held.scope == scope && held.triple == triple {
			t.held[i] = ompHeld{scope: scope, triple: triple, frame: f, async: async}
			return
		}
	}
	if len(t.held) >= ompHeldTerminalCap {
		t.held[0] = ompHeld{}
		t.held = t.held[1:]
	}
	t.held = append(t.held, ompHeld{scope: scope, triple: triple, frame: f, async: async})
}

func (t *ompJobTracker) takeHeldLocked(scope *ompScope, triple ompTriple) (ompHeld, bool) {
	for i, held := range t.held {
		if held.scope == scope && held.triple == triple {
			t.held = append(t.held[:i], t.held[i+1:]...)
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
	t.held = kept
}
