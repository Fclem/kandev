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

	// mu guards restore replay mode and the inspection host.
	mu      sync.Mutex
	replays map[string]ompLoadReplay
	host    shared.InspectionHost

	// claim serializes frame admission, reduction, and inspection boundaries.
	// Nothing under it waits for the foreground worker or queue capacity.
	claim           sync.Mutex
	intakeClosed    bool
	promptSessionID string
	promptRef       ompLaunchRef
	promptUncertain bool
	unreduced       []*ompEvidence

	// Only the prompt-gate owner reads or replaces this admission fence.
	cancelQueued <-chan struct{}

	// One SDK prompt may be awaiting the writer, even after its turn has
	// released the foreground gate. promptTurnMu guards the exact request.
	rpcSlot chan struct{}
	request *promptTurnState
}

// An abandoned load can still emit replay on this transport. Only the exact
// target is fenced; a successful later load cannot clear an earlier failure.
type ompLoadReplay struct {
	open   int
	fenced bool
}

// ompEvidence is one admitted frame's inspection evidence. reduced and
// jobOnly are guarded by ompAdapterState.claim.
type ompEvidence struct {
	item          notifWork
	reduced       bool
	outsidePrompt bool
	jobOnly       bool
}

func newOMPAdapterState(agentID string, backgroundWorkEnabled bool) *ompAdapterState {
	if !ompTrackerEnabled(agentID, backgroundWorkEnabled) {
		return nil
	}
	state := &ompAdapterState{wake: make(chan struct{}, 1), rpcSlot: make(chan struct{}, 1)}
	state.tracker = newOMPJobTracker(uuid.NewString(), nil, state.signal)
	return state
}

func (s *ompAdapterState) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// admit stamps a frame at ingress with the restore mode and attach epoch,
// read under the lock that switches the mode, and registers its evidence in
// ingress order. A frame admitted after the teardown cutoff closed intake
// carries no inspection evidence.
func (s *ompAdapterState) admit(item *notifWork) {
	if s == nil {
		return
	}
	s.claim.Lock()
	defer s.claim.Unlock()
	s.mu.Lock()
	if replay, ok := s.replays[string(item.notif.SessionId)]; ok && (replay.open != 0 || replay.fenced) {
		item.ompMode = ompIngressLoadReplay
	}
	if s.host != nil {
		item.attachEpoch = s.host.AttachEpoch()
	}
	s.mu.Unlock()
	sessionID := string(item.notif.SessionId)
	inPrompt := s.promptOwnsSessionLocked(sessionID) && item.ompMode == ompIngressLive
	item.ompPrompt = s.capturePromptLocked(inPrompt, item.ompMode)
	item.promptGeneration = item.ompPrompt.ref.Generation
	evidence := &ompEvidence{}
	item.ompEvidence = evidence
	if s.intakeClosed {
		evidence.reduced = true
		return
	}
	evidence.item = *item
	evidence.outsidePrompt = !inPrompt
	s.unreduced = append(s.unreduced, evidence)
}

func (s *ompAdapterState) promptOwnsSessionLocked(sessionID string) bool {
	return s.promptSessionID != "" && s.promptSessionID == sessionID
}

func (s *ompAdapterState) capturePromptLocked(inPrompt bool, mode ompIngressMode) ompIngressPrompt {
	owner := ompIngressPrompt{captured: true, uncertain: s.promptUncertain && mode == ompIngressLive}
	if inPrompt && !owner.uncertain {
		owner.ref = s.promptRef
	}
	return owner
}

func (s *ompAdapterState) capturePrompt(sessionID string) ompIngressPrompt {
	if s == nil {
		return ompIngressPrompt{}
	}
	s.claim.Lock()
	defer s.claim.Unlock()
	return s.capturePromptLocked(s.promptOwnsSessionLocked(sessionID), ompIngressLive)
}

// observeOMPFrame reduces raw evidence before replay suppression and tool-state
// normalization, and reports whether the frame must stay off the tool path.
func (a *Adapter) observeOMPFrame(n acp.SessionNotification, work notifWork) bool {
	if a.omp == nil {
		return false
	}
	frame := ompFrame{
		nativeSessionID: string(n.SessionId),
		mode:            work.ompMode,
		launch:          work.ompPrompt.ref,
		attachEpoch:     work.attachEpoch,
		outsidePrompt:   work.ompEvidence.outsidePrompt,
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

// ompPromptOpened orders inspection at admission, not foreground delivery.
func (a *Adapter) ompPromptOpened(sessionID string, ref ompLaunchRef) {
	if a.omp == nil {
		return
	}
	a.omp.claim.Lock()
	defer a.omp.claim.Unlock()
	a.ompReducePendingLocked()
	a.omp.promptSessionID, a.omp.promptRef = sessionID, ref
	a.omp.tracker.promptOpened()
}

// ompPromptClosed reduces the admitted prefix without waiting for forwarding.
// An observed response is the prompt's peer terminal boundary for restore gating; an
// abandoned cancel closes the launch window until a later prompt's response
// proves no cancelled-prompt frame can still arrive.
func (a *Adapter) ompPromptClosed(responseObserved, cancelAbandoned bool) {
	if a.omp == nil {
		return
	}
	a.omp.claim.Lock()
	defer a.omp.claim.Unlock()
	a.ompReducePendingLocked()
	a.omp.promptSessionID, a.omp.promptRef = "", ompLaunchRef{}
	a.omp.promptUncertain = !responseObserved
	if cancelAbandoned {
		a.omp.tracker.cancelUnacknowledged()
	}
	a.omp.tracker.promptClosed(responseObserved)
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

// ompBeginLoadReplay marks this target's frames as replayed history.
func (a *Adapter) ompBeginLoadReplay(sessionID string) {
	if a.omp == nil {
		return
	}
	a.omp.mu.Lock()
	if a.omp.replays == nil {
		a.omp.replays = make(map[string]ompLoadReplay)
	}
	replay := a.omp.replays[sessionID]
	replay.open++
	a.omp.replays[sessionID] = replay
	a.omp.mu.Unlock()
}

func (a *Adapter) ompEndLoadReplay(sessionID string, succeeded bool) {
	if a.omp == nil {
		return
	}
	a.omp.mu.Lock()
	defer a.omp.mu.Unlock()
	replay := a.omp.replays[sessionID]
	replay.open--
	replay.fenced = replay.fenced || !succeeded
	if replay.open == 0 && !replay.fenced {
		delete(a.omp.replays, sessionID)
	} else {
		a.omp.replays[sessionID] = replay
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
	a.omp.claim.Lock()
	uncertain := a.omp.promptUncertain
	a.omp.claim.Unlock()
	if uncertain {
		<-a.promptGate
		return nil, errRestoreAfterUnobservedPrompt
	}
	if err := a.waitOMPCancelAdmission(ctx, nil); err != nil {
		<-a.promptGate
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(func() { <-a.promptGate }) }, nil
}

// SetInspectionHost installs the process manager's attach-epoch source.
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
