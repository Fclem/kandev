package acp

import "github.com/kandev/kandev/internal/agentctl/types/streams"

// promptOpened runs at the FIFO boundary before a prompt's request is sent.
// A prompt in the scope keeps every bound job running.
func (t *ompJobTracker) promptOpened() (launchQualified bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.promptOpen = true
	t.promptToken++
	t.promptAfterCancel = t.windowClosed
	t.stopTimerLocked()
	for _, b := range t.currentBindingsLocked() {
		b.deadline = timeZero
	}
	return !t.windowClosed
}

// promptClosed runs at the prompt-close notification barrier. Every running
// binding gets its own grace deadline. An observed response of a prompt sent
// after an unacknowledged cancel proves no cancelled-prompt frame can still
// arrive, so the launch window reopens.
func (t *ompJobTracker) promptClosed(responseObserved bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.promptOpen = false
	if responseObserved && t.promptAfterCancel {
		t.windowClosed = false
	}
	t.promptAfterCancel = false
	for _, b := range t.currentBindingsLocked() {
		if b.state == streams.RunStateRunning {
			t.moveDeadlineLocked(b)
		}
	}
}

// cancelUnacknowledged closes the launch window: until a later prompt's
// response is observed, a live tool_call records no launch reference.
func (t *ompJobTracker) cancelUnacknowledged() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.windowClosed = true
}

func (t *ompJobTracker) currentBindingsLocked() []*ompBinding {
	scope := t.scopes[t.current]
	if scope == nil {
		return nil
	}
	return scope.bindings
}

// moveDeadlineLocked sets one binding's grace deadline and re-arms the single
// timer for the earliest deadline.
func (t *ompJobTracker) moveDeadlineLocked(b *ompBinding) {
	if b.retired || b.scope.retired || b.state != streams.RunStateRunning {
		return
	}
	b.deadline = t.clock.Now().Add(t.grace)
	t.armTimerLocked()
}

func (t *ompJobTracker) stopTimerLocked() {
	t.scopeToken++
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
}

func (t *ompJobTracker) armTimerLocked() {
	earliest := timeZero
	for _, b := range t.currentBindingsLocked() {
		if b.deadline.IsZero() {
			continue
		}
		if earliest.IsZero() || b.deadline.Before(earliest) {
			earliest = b.deadline
		}
	}
	t.stopTimerLocked()
	if earliest.IsZero() {
		return
	}
	token := t.scopeToken
	delay := earliest.Sub(t.clock.Now())
	if delay < 0 {
		delay = 0
	}
	t.timer = t.clock.AfterFunc(delay, func() { t.expire(token) })
}

// expire ages due bindings to unknown. The deadline, checked under the
// mutex, is authoritative; the token only fences stale callbacks.
func (t *ompJobTracker) expire(token uint64) {
	t.mu.Lock()
	wake := t.expireLocked(token)
	t.mu.Unlock()
	t.signal(wake)
}

func (t *ompJobTracker) expireLocked(token uint64) bool {
	if token != t.scopeToken || t.frozen || t.promptOpen {
		return false
	}
	t.timer = nil
	now := t.clock.Now()
	wake := false
	for _, b := range t.currentBindingsLocked() {
		if b.deadline.IsZero() || b.deadline.After(now) || b.state != streams.RunStateRunning || b.retired {
			continue
		}
		b.deadline = timeZero
		b.state = streams.RunStateUnknown
		t.emitLocked(b, t.observationLocked(b, streams.RunStateUnknown, nil))
		wake = true
	}
	t.armTimerLocked()
	return wake
}

// retireScope reprojects every binding of the replaced native session at a
// new revision, stamped with the committed replacement session: terminal
// bindings re-emit their outcome, all others are unknown. The slots exist
// before this returns. Nonterminal bindings stay until the process is reaped.
func (t *ompJobTracker) retireScope(oldNativeSessionID, committedNativeSessionID string) *ompScope {
	t.mu.Lock()
	wake := false
	if old := t.scopes[oldNativeSessionID]; old != nil && !old.retired && oldNativeSessionID != committedNativeSessionID {
		old.retired = true
		t.stopTimerLocked()
		t.dropScopeHeldLocked(old)
		for _, b := range old.bindings {
			t.emitLocked(b, t.retirementLocked(b, streams.RunStateUnknown, committedNativeSessionID))
			wake = true
		}
	}
	t.current = committedNativeSessionID
	current := t.scopeLocked(committedNativeSessionID)
	t.mu.Unlock()
	t.signal(wake)
	return current
}

func (t *ompJobTracker) retirementLocked(b *ompBinding, open streams.RunState, nativeSessionID string) streams.WorkloadRunObservation {
	var obs streams.WorkloadRunObservation
	if b.terminal != nil {
		obs = *b.terminal
	} else {
		b.state = open
		b.deadline = timeZero
		obs = t.observationLocked(b, open, nil)
		if open.IsTerminal() {
			finished := t.clock.Now()
			obs.FinishedAt = &finished
		}
	}
	obs.ScopeRetirement = true
	if nativeSessionID != "" {
		obs.NativeSessionID = nativeSessionID
	}
	return obs
}

func (t *ompJobTracker) dropScopeHeldLocked(scope *ompScope) {
	kept := t.held[:0]
	for _, held := range t.held {
		if held.scope != scope {
			kept = append(kept, held)
		}
	}
	clear(t.held[len(kept):])
	t.held = kept
	for key := range t.lostFirst {
		if key.scope == scope {
			delete(t.lostFirst, key)
		}
	}
	scope.lostFirstOverflow = false
}

// freeze stops the tracker at subprocess end or teardown: no frame is
// accepted afterwards, and pending slots are kept.
func (t *ompJobTracker) freeze() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.frozen = true
	t.stopTimerLocked()
	t.held = nil
	t.lostFirst = nil
}

// reap places the final projection of every binding of every scope of this
// process incarnation in its slot, flagged ScopeRetirement: nonterminal
// bindings end with an unknown outcome and terminal ones re-emit their real
// outcome. Only a verified process exit may call it.
func (t *ompJobTracker) reap() {
	t.mu.Lock()
	t.frozen = true
	t.stopTimerLocked()
	t.held = nil
	t.lostFirst = nil
	wake := false
	for _, scope := range t.scopeOrder {
		for _, b := range scope.bindings {
			t.emitLocked(b, t.retirementLocked(b, streams.RunStateEnded, ""))
			wake = true
		}
	}
	t.mu.Unlock()
	t.signal(wake)
}
