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

	// claim serializes frame admission, reduction, and inspection boundaries.
	// Nothing under it waits for the foreground worker or queue capacity.
	claim           sync.Mutex
	host            shared.InspectionHost
	intakeClosed    bool
	promptSessionID string
	promptRef       ompLaunchRef
	promptUncertain bool
	promptWireID    uint64
	promptReplied   bool
	launchQualified bool
	promptToolTail  *ompEvidence
	ambiguousText   bool
	provenText      bool
	foregroundFence map[string]uint64
	loadRequests    map[uint64]string
	replays         map[string]int
	installingLoad  *ompLoadInstall
	unreduced       []*ompEvidence

	// Only the prompt-gate owner reads or replaces this admission fence.
	cancelQueued <-chan struct{}

	// One SDK prompt may be awaiting the writer, even after its turn has
	// released the foreground gate. promptTurnMu guards the exact request.
	rpcSlot chan struct{}
	request *promptTurnState
}

// Inspection reduction is guarded by claim. The worker alone consumes the
// foreground receipt and any sweep deferred to it.
type ompEvidence struct {
	item            notifWork
	launch          ompLaunchRef
	replayLoad      *ompLoadInstall
	reduced         bool
	outsidePrompt   bool
	jobOnly         bool
	foregroundDone  bool
	afterForeground func()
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

// admit captures foreground and inspection ownership at read time. The SDK
// still owns FIFO delivery to the adapter; inspection boundaries can reduce
// already-read evidence without waiting for either queue.
func (s *ompAdapterState) admit(n acp.SessionNotification) *ompEvidence {
	s.claim.Lock()
	defer s.claim.Unlock()
	sessionID := string(n.SessionId)
	owner := s.capturePromptLocked(sessionID)
	evidence := &ompEvidence{reduced: true}
	item := &evidence.item
	item.notif, item.ompPrompt, item.promptGeneration = n, owner, owner.ref.Generation
	item.ompEvidence = evidence
	if s.host != nil {
		item.attachEpoch = s.host.AttachEpoch()
	}
	if s.replays[sessionID] != 0 {
		item.ompMode = ompIngressLoadReplay
	}
	inPrompt := item.ompMode == ompIngressLive && s.promptOwnsSessionLocked(sessionID) && !s.promptReplied
	evidence.outsidePrompt = !inPrompt
	if inPrompt && s.promptWireID != 0 {
		s.notePromptTextLocked(n.Update.AgentMessageChunk, owner.uncertain)
	}
	if item.ompMode == ompIngressLoadReplay && (n.Update.Plan != nil || n.Update.AvailableCommandsUpdate != nil) {
		evidence.replayLoad = s.uniqueReplayInstallLocked(sessionID)
	}
	if n.Update.ToolCall != nil || n.Update.ToolCallUpdate != nil {
		s.admitToolEvidenceLocked(evidence)
	}
	return evidence
}

func (s *ompAdapterState) notePromptTextLocked(text *acp.SessionUpdateAgentMessageChunk, uncertain bool) {
	if text == nil || text.Content.Text == nil || text.Content.Text.Text == "" {
		return
	}
	if uncertain {
		s.ambiguousText = true
	} else {
		s.provenText = true
	}
}

func (s *ompAdapterState) admitToolEvidenceLocked(evidence *ompEvidence) {
	if !evidence.outsidePrompt && !evidence.item.ompPrompt.uncertain {
		s.promptToolTail = evidence
		if s.launchQualified {
			evidence.launch = evidence.item.ompPrompt.ref
		}
	}
	if !s.intakeClosed {
		evidence.reduced = false
		s.unreduced = append(s.unreduced, evidence)
	}
}

func (s *ompAdapterState) promptOwnsSessionLocked(sessionID string) bool {
	return s.promptSessionID != "" && s.promptSessionID == sessionID
}

func (s *ompAdapterState) capturePromptLocked(sessionID string) ompIngressPrompt {
	owner := ompIngressPrompt{captured: true}
	if s.replays[sessionID] != 0 {
		return owner
	}
	ownsSession := s.promptOwnsSessionLocked(sessionID)
	owner.uncertain = s.foregroundFence[sessionID] != 0 || (ownsSession && s.promptReplied)
	if ownsSession && !owner.uncertain {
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
	return s.capturePromptLocked(sessionID)
}

// observeOMPFrame reduces raw evidence before replay suppression and tool-state
// normalization, and reports whether the frame must stay off the tool path.
func (a *Adapter) observeOMPFrame(evidence *ompEvidence) bool {
	if a.omp == nil {
		return false
	}
	work := &evidence.item
	n := &work.notif
	frame := ompFrame{
		nativeSessionID: string(n.SessionId),
		mode:            work.ompMode,
		launch:          work.ompEvidence.launch,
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
func (a *Adapter) ompPromptOpened(sessionID string, ref ompLaunchRef, id uint64) {
	if a.omp == nil {
		return
	}
	a.omp.claim.Lock()
	defer a.omp.claim.Unlock()
	a.ompReducePendingLocked()
	a.omp.promptSessionID, a.omp.promptRef = sessionID, ref
	a.omp.promptWireID, a.omp.promptReplied = id, false
	a.omp.ambiguousText, a.omp.provenText = false, false
	a.omp.launchQualified = a.omp.tracker.promptOpened()
}

// ompPromptClosed reduces the admitted prefix without waiting for forwarding.
// The tracker keeps its own launch fence through the successor's response,
// even if the exact predecessor reply has already established foreground origin.
func (a *Adapter) ompPromptClosed(responseObserved, cancelAbandoned bool) (bool, *ompEvidence) {
	if a.omp == nil {
		return false, nil
	}
	a.omp.claim.Lock()
	defer a.omp.claim.Unlock()
	a.ompReducePendingLocked()
	s := a.omp
	lostAnswer := s.ambiguousText && !s.provenText
	toolTail := s.promptToolTail
	s.promptToolTail = nil
	if s.promptWireID != 0 && !s.promptReplied {
		if s.foregroundFence == nil {
			s.foregroundFence = make(map[string]uint64)
		}
		s.foregroundFence[s.promptSessionID] = s.promptWireID
	}
	s.promptWireID, s.promptReplied = 0, false
	a.omp.promptSessionID, a.omp.promptRef = "", ompLaunchRef{}
	a.omp.promptUncertain = !responseObserved
	if cancelAbandoned {
		a.omp.tracker.cancelUnacknowledged()
	}
	a.omp.tracker.promptClosed(responseObserved)
	return lostAnswer, toolTail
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

type ompLoadInstall struct {
	ctx       context.Context
	sessionID string
	epoch     uint64
	wireID    uint64 // guarded by claim
}

// LoadSession serializes installing restores, and the SDK writes the request
// synchronously. A local timeout ends the installer, not its wire request.
func (a *Adapter) beginOMPReplayInstall(ctx context.Context, sessionID string) bool {
	if a.omp == nil {
		return false
	}
	a.mu.RLock()
	epoch, installing := a.loadEpoch, a.isLoadingSession && a.loadingSessionID == sessionID
	a.mu.RUnlock()
	if !installing {
		return false
	}
	a.omp.claim.Lock()
	a.omp.installingLoad = &ompLoadInstall{ctx: ctx, sessionID: sessionID, epoch: epoch}
	a.omp.claim.Unlock()
	return true
}

func (s *ompAdapterState) endReplayInstall() {
	s.claim.Lock()
	s.installingLoad = nil
	s.claim.Unlock()
}

func (s *ompAdapterState) uniqueReplayInstallLocked(sessionID string) *ompLoadInstall {
	load := s.installingLoad
	if load != nil && load.sessionID == sessionID && load.wireID != 0 &&
		s.replays[sessionID] == 1 && s.loadRequests[load.wireID] == sessionID && load.ctx.Err() == nil {
		return load
	}
	return nil
}

func (s *ompAdapterState) noteLoadWrite(sessionID string, id uint64) {
	s.claim.Lock()
	defer s.claim.Unlock()
	if s.loadRequests == nil {
		s.loadRequests = make(map[uint64]string)
	}
	s.loadRequests[id] = sessionID
	if load := s.installingLoad; load != nil && load.sessionID == sessionID {
		load.wireID = id
	}
	if s.replays == nil {
		s.replays = make(map[string]int)
	}
	s.replays[sessionID]++
}

func (s *ompAdapterState) loadReplayPending(sessionID string) bool {
	s.claim.Lock()
	defer s.claim.Unlock()
	return s.replays[sessionID] != 0
}

func (s *ompAdapterState) observeWireResponse(frame ompWireHeader) {
	remoteError := frame.Error != nil && !frame.Result.present
	validResult := frame.Error == nil && frame.Result.object
	if !remoteError && !validResult {
		return
	}
	id := frame.requestID()
	if id == 0 {
		return
	}
	s.claim.Lock()
	defer s.claim.Unlock()
	if handle, ok := s.loadRequests[id]; ok {
		delete(s.loadRequests, id)
		if s.replays[handle] <= 1 {
			delete(s.replays, handle)
		} else {
			s.replays[handle]--
		}
		return
	}
	if !remoteError && frame.Result.StopReason == "" {
		return
	}
	if id == s.promptWireID {
		s.promptReplied = true
		delete(s.foregroundFence, s.promptSessionID)
		return
	}
	for handle, predecessor := range s.foregroundFence {
		if id == predecessor {
			delete(s.foregroundFence, handle)
			return
		}
	}
}

// Only the exact installer stamped at ingress may consume replay UI. The
// outstanding replay fence itself is independent and survives local timeout.
func (a *Adapter) ompReplayUIUpdate(update *acp.SessionUpdate, load *ompLoadInstall) bool {
	if load == nil || load.ctx.Err() != nil {
		return false
	}
	a.mu.Lock()
	installing := a.isLoadingSession && a.loadEpoch == load.epoch && a.loadingSessionID == load.sessionID
	if installing && update.Plan != nil {
		a.loadReplayPlan = update.Plan
	}
	a.mu.Unlock()
	return installing && update.AvailableCommandsUpdate != nil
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
	a.omp.claim.Lock()
	a.omp.host = host
	a.omp.claim.Unlock()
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
