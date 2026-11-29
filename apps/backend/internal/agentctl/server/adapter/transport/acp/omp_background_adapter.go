package acp

import (
	"context"
	"errors"
	"sync"

	"github.com/coder/acp-go-sdk"
	"github.com/google/uuid"

	"github.com/kandev/kandev/internal/agentctl/server/adapter/transport/shared"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// errRestoreAfterUnobservedPrompt refuses a same-handle restore while a
// prompt's session/prompt response was never observed: OMP handles
// session/load independently of its prompt queue, so the remote prompt may
// still be open and its live job frames would be indistinguishable from
// replay. Only a transport replacement clears it.
var errRestoreAfterUnobservedPrompt = errors.New(
	"same-handle restore refused: the previous prompt's response was not observed; replace the transport")

// ompAdapterState wires the OMP job tracker into one adapter incarnation.
type ompAdapterState struct {
	tracker *ompJobTracker
	wake    chan struct{}

	// mu orders ingress-mode stamps with mode transitions and the cutoff.
	mu           sync.Mutex
	mode         ompIngressMode
	responseSeen bool
	host         shared.InspectionHost
	stamped      uint64
	intakeClosed bool

	// claim orders the worker's per-item reduction with the teardown
	// reducer; claimCond wakes the reducer once the worker reduces an item it
	// dequeued before the cutoff, or exits.
	claim           sync.Mutex
	claimCond       *sync.Cond
	observedThrough uint64
	workerDone      bool
	// intake is held shared across each frame's stamp and queue send, and
	// exclusively by the cutoff, so every frame stamped before the cutoff is
	// queued when the reducer drains, and later frames queue behind the
	// items it hands back.
	intake sync.RWMutex
}

func newOMPAdapterState(agentID string, backgroundWorkEnabled bool) *ompAdapterState {
	if !ompTrackerEnabled(agentID, backgroundWorkEnabled) {
		return nil
	}
	state := &ompAdapterState{wake: make(chan struct{}, 1), responseSeen: true}
	state.claimCond = sync.NewCond(&state.claim)
	state.tracker = newOMPJobTracker(uuid.NewString(), nil, state.launchReference, state.signal)
	return state
}

func (s *ompAdapterState) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *ompAdapterState) launchReference(generation uint64) ompLaunchRef {
	s.mu.Lock()
	host := s.host
	s.mu.Unlock()
	if host == nil || generation == 0 {
		return ompLaunchRef{}
	}
	submissionID, epoch := host.LaunchReference(generation)
	return ompLaunchRef{SubmissionID: submissionID, Generation: generation, Epoch: epoch}
}

// stamp reads the restore mode and attach epoch at ingress, under the lock
// that switches the mode, and numbers the frame in ingress order. A frame
// stamped after the teardown cutoff closes intake carries no inspection
// evidence.
func (s *ompAdapterState) stamp() (mode ompIngressMode, epoch, seq uint64, open bool) {
	if s == nil {
		return ompIngressLive, 0, 0, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.host != nil {
		epoch = s.host.AttachEpoch()
	}
	s.stamped++
	return s.mode, epoch, s.stamped, !s.intakeClosed
}

func (s *ompAdapterState) setMode(mode ompIngressMode) {
	s.mu.Lock()
	s.mode = mode
	s.mu.Unlock()
}

// observeOMPFrame is the single raw tap. It runs on the update worker before
// replay suppression and tool-state normalization, and reports whether the
// frame must stay off the tool path.
func (a *Adapter) observeOMPFrame(n acp.SessionNotification, work notifWork) bool {
	if a.omp == nil {
		return false
	}
	frame := ompFrame{
		nativeSessionID: string(n.SessionId),
		mode:            work.ompMode,
		generation:      work.promptGeneration,
		attachEpoch:     work.attachEpoch,
	}
	switch {
	case n.Update.ToolCall != nil:
		call := n.Update.ToolCall
		frame.toolCall = true
		frame.callID = string(call.ToolCallId)
		frame.status = string(call.Status)
		frame.title = call.Title
		frame.rawInput = call.RawInput
		frame.rawOutput = call.RawOutput
	case n.Update.ToolCallUpdate != nil:
		update := n.Update.ToolCallUpdate
		frame.callID = string(update.ToolCallId)
		if update.Status != nil {
			frame.status = string(*update.Status)
		}
		frame.rawInput = update.RawInput
		frame.rawOutput = update.RawOutput
	default:
		return false
	}
	return a.omp.tracker.observe(frame) == ompRouteJobOnly
}

// ompPromptOpened runs at the FIFO boundary before a prompt request is sent.
func (a *Adapter) ompPromptOpened() {
	if a.omp == nil {
		return
	}
	if !a.syncNotifQueueThen(a.omp.tracker.promptOpened) {
		a.omp.tracker.promptOpened()
	}
}

// ompPromptClosed runs at the prompt-close notification barrier. An observed
// response is the prompt's peer terminal boundary for restore gating; an
// abandoned cancel closes the launch window until a later prompt's response
// proves no cancelled-prompt frame can still arrive.
func (a *Adapter) ompPromptClosed(responseObserved, cancelAbandoned bool) {
	if a.omp == nil {
		return
	}
	a.omp.mu.Lock()
	a.omp.responseSeen = responseObserved
	a.omp.mu.Unlock()
	if cancelAbandoned {
		a.omp.tracker.cancelUnacknowledged()
	}
	closeTracker := func() { a.omp.tracker.promptClosed(responseObserved) }
	if !a.syncNotifQueueThen(closeTracker) {
		closeTracker()
	}
}

// promptResponseObserved reports whether the RPC returned with a response the
// peer sent, as opposed to a locally abandoned request.
func promptResponseObserved(waitErr, rpcErr error) bool {
	if waitErr != nil {
		return false
	}
	if rpcErr == nil {
		return true
	}
	_, remote := remotePromptRequestError(rpcErr)
	return remote
}

// ompBindScope runs on the update worker when a native session is bound. A
// different handle retires the previous scope with projections stamped with
// the committed session; the slots exist before the session call returns.
func (a *Adapter) ompBindScope(previousSessionID, sessionID string) {
	if a.omp == nil {
		return
	}
	if previousSessionID != "" && previousSessionID != sessionID {
		a.omp.tracker.retireScope(previousSessionID, sessionID)
		return
	}
	a.omp.tracker.setCurrentScope(sessionID)
}

// ompBeginLoadReplay marks frames enqueued from now on as replayed history.
func (a *Adapter) ompBeginLoadReplay() {
	if a.omp != nil {
		a.omp.setMode(ompIngressLoadReplay)
	}
}

// ompEndLoadReplay returns ingress to live after this load's own response
// watermark was observed. A load that ended by local timeout or error never
// calls it, so its handle stays in load-replay for the transport's life.
func (a *Adapter) ompEndLoadReplay() {
	if a.omp != nil {
		a.omp.setMode(ompIngressLive)
	}
}

// ClaimNativeRestore takes the prompt gate before any restore side effect. A
// same-handle restore while the tracker runs needs the previous prompt's
// response to have been observed; other restores keep today's behavior.
func (a *Adapter) ClaimNativeRestore(ctx context.Context, sessionID string) (func(), error) {
	if a.omp == nil {
		return func() {}, nil
	}
	a.mu.RLock()
	sameHandle := a.sessionID != "" && a.sessionID == sessionID
	a.mu.RUnlock()
	if !sameHandle {
		return func() {}, nil
	}
	select {
	case a.promptGate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-a.lifetimeCtx.Done():
		return nil, context.Cause(a.lifetimeCtx)
	}
	a.omp.mu.Lock()
	seen := a.omp.responseSeen
	a.omp.mu.Unlock()
	if !seen {
		<-a.promptGate
		return nil, errRestoreAfterUnobservedPrompt
	}
	var once sync.Once
	return func() { once.Do(func() { <-a.promptGate }) }, nil
}

// SetInspectionHost installs the process manager's launch and attach-epoch
// source.
func (a *Adapter) SetInspectionHost(host shared.InspectionHost) {
	if a.omp == nil {
		return
	}
	a.omp.mu.Lock()
	a.omp.host = host
	a.omp.mu.Unlock()
}

// InspectionOffers copies every pending inspection slot.
func (a *Adapter) InspectionOffers() []streams.WorkloadRunObservation {
	if a.omp == nil {
		return nil
	}
	return a.omp.tracker.pendingOffers()
}

// InspectionCommitted releases a slot whose append committed this revision.
func (a *Adapter) InspectionCommitted(workID string, revision int64) {
	if a.omp != nil {
		a.omp.tracker.committed(workID, revision)
	}
}

// InspectionWake signals new or replaced slots. It never fires when the
// tracker is disabled.
func (a *Adapter) InspectionWake() <-chan struct{} {
	if a.omp == nil {
		return nil
	}
	return a.omp.wake
}

// FreezeInspection closes intake, reduces the evidence of every frame
// accepted before that, then stops the tracker and keeps its pending slots.
func (a *Adapter) FreezeInspection() {
	if a.omp != nil {
		a.ompCutoff()
		a.omp.tracker.freeze()
	}
}

// ReapInspection closes intake, reduces the evidence of every frame accepted
// before that, then places every final projection of this incarnation.
func (a *Adapter) ReapInspection() {
	if a.omp != nil {
		a.ompCutoff()
		a.omp.tracker.reap()
	}
}

var (
	_ shared.InspectionSource     = (*Adapter)(nil)
	_ shared.NativeRestoreClaimer = (*Adapter)(nil)
)
