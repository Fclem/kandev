package acp

import (
	"context"
	"sync"

	"github.com/coder/acp-go-sdk"
	"github.com/google/uuid"

	"github.com/kandev/kandev/internal/agentctl/server/adapter/transport/shared"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// ompAdapterState wires the OMP job tracker into one adapter incarnation.
type ompAdapterState struct {
	tracker *ompJobTracker
	wake    chan struct{}

	// Active ordinary cards carry the exact opening prompt RPC. Adapter.mu
	// guards this map together with activeToolCalls.
	toolOwners map[string]uint64

	// claim serializes frame admission, reduction, and inspection boundaries.
	// Nothing under it waits for the foreground worker or queue capacity.
	claim           sync.Mutex
	host            shared.InspectionHost
	intakeClosed    bool
	scope           *ompScope
	promptSessionID string
	promptRef       ompLaunchRef
	promptWireID    uint64
	promptReplySeen bool
	promptReplied   bool
	launchQualified bool
	promptToolTail  *ompEvidence
	ambiguousText   bool
	provenText      bool
	// A zero value keeps attribution fenced when a reply was already consumed
	// but invalid, so no later duplicate can claim this request's boundary.
	foregroundFence   map[string]uint64
	loadRequests      map[uint64]string
	replays           map[string]int
	installingSession *ompSessionInstall
	metadataBinding   ompMetadataBinding
	attachmentBinding ompAttachmentBinding
	metadataEpoch     uint64
	unreduced         []*ompEvidence

	// A late wire reply can reopen foreground attribution without proving
	// restore safety. That needs a subsequent observed prompt on this handle.
	uncertainRestores map[string]struct{}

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
	toolScope       *ompScope
	launch          ompLaunchRef
	metadataOwner   uint64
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

func (a *Adapter) recordOMPToolOwnerLocked(toolCallID string, wireID uint64) {
	if a.omp == nil {
		return
	}
	if wireID == 0 {
		delete(a.omp.toolOwners, toolCallID)
		return
	}
	if a.omp.toolOwners == nil {
		a.omp.toolOwners = make(map[string]uint64)
	}
	a.omp.toolOwners[toolCallID] = wireID
}

func (a *Adapter) ownsToolForPromptSweepLocked(toolCallID string, turn *promptTurnState) bool {
	if a.omp == nil {
		return true
	}
	owner := a.omp.toolOwners[toolCallID]
	return owner != 0 && turn != nil && turn.ompDispatch != nil && owner == turn.ompDispatch.wireID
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
	if ompMetadataUpdate(&n.Update) {
		evidence.metadataOwner = s.metadataOwnerLocked(sessionID, item.ompMode)
	}
	if n.Update.ToolCall != nil || n.Update.ToolCallUpdate != nil {
		if s.scope != nil && s.scope.nativeSessionID == sessionID {
			evidence.toolScope = s.scope
		}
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
	_, fenced := s.foregroundFence[sessionID]
	owner.uncertain = fenced || (ownsSession && s.promptReplied)
	if ownsSession && !owner.uncertain {
		owner.ref = s.promptRef
		owner.wireID = s.promptWireID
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
	a.omp.promptWireID, a.omp.promptReplySeen, a.omp.promptReplied = id, false, false
	a.omp.ambiguousText, a.omp.provenText = false, false
	a.omp.launchQualified = a.omp.tracker.promptOpened()
}

// ompPromptClosed reduces the admitted prefix without waiting for forwarding.
// The tracker keeps its own launch fence through the successor's response,
// even if the exact predecessor reply has already established foreground origin.
func (a *Adapter) ompPromptClosed(wireID uint64, responseObserved, cancelAbandoned bool) (bool, *ompEvidence, bool) {
	if a.omp == nil {
		return false, nil, false
	}
	a.omp.claim.Lock()
	defer a.omp.claim.Unlock()
	if a.omp.promptWireID != wireID || a.omp.promptSessionID == "" {
		return false, nil, false
	}
	unproven, tail := a.ompPromptClosedLocked(responseObserved, cancelAbandoned)
	return unproven, tail, true
}

func (a *Adapter) ompPromptClosedLocked(responseObserved, cancelAbandoned bool) (bool, *ompEvidence) {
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
		if s.promptReplySeen {
			s.foregroundFence[s.promptSessionID] = 0
		}
	}
	s.noteRestoreBoundaryLocked(responseObserved)
	s.promptWireID, s.promptReplySeen, s.promptReplied = 0, false, false
	s.promptSessionID, s.promptRef = "", ompLaunchRef{}
	if cancelAbandoned {
		a.omp.tracker.cancelUnacknowledged()
	}
	a.omp.tracker.promptClosed(responseObserved)
	return lostAnswer, toolTail
}

func (s *ompAdapterState) noteRestoreBoundaryLocked(observed bool) {
	if observed {
		delete(s.uncertainRestores, s.promptSessionID)
	} else if s.promptSessionID != "" {
		if s.uncertainRestores == nil {
			s.uncertainRestores = make(map[string]struct{})
		}
		s.uncertainRestores[s.promptSessionID] = struct{}{}
	}
}

func (s *ompAdapterState) readPromptReply(wireID uint64) bool {
	s.claim.Lock()
	defer s.claim.Unlock()
	return wireID != 0 && s.promptWireID == wireID && s.promptReplied
}

// ompBindScope reduces the old ingress prefix before the accepted binding
// becomes active. The worker holds Adapter.mu until both identities agree.
func (a *Adapter) ompBindScope(previousSessionID, sessionID string, restoring bool) ompMetadataSnapshot {
	if a.omp == nil {
		return ompMetadataSnapshot{}
	}
	a.omp.claim.Lock()
	defer a.omp.claim.Unlock()
	a.ompReducePendingLocked()
	metadata := a.omp.bindMetadataLocked(sessionID, restoring)
	if previousSessionID != "" && previousSessionID != sessionID {
		if a.omp.promptOwnsSessionLocked(previousSessionID) {
			a.ompPromptClosedLocked(false, false)
		}
		a.omp.scope = a.omp.tracker.retireScope(previousSessionID, sessionID)
		return metadata
	}
	a.omp.scope = a.omp.tracker.setCurrentScope(sessionID)
	return metadata
}

type ompSessionInstall struct {
	ctx      context.Context
	binding  ompMetadataBinding
	wireID   uint64
	method   string
	ready    bool
	rejected bool
	metadata ompMetadataSnapshot
}

// The transition serializes installers. A fallback starts a new installer;
// ending either installer does not retire any outstanding replay request.
func (s *ompAdapterState) beginLoadInstall(ctx context.Context, sessionID string, replay bool) {
	s.claim.Lock()
	defer s.claim.Unlock()
	method := acp.AgentMethodSessionResume
	if replay {
		method = acp.AgentMethodSessionLoad
	}
	s.installingSession = &ompSessionInstall{ctx: ctx, binding: s.nextMetadataBindingLocked(sessionID), method: method}
}

func (s *ompAdapterState) endLoadInstall() {
	s.claim.Lock()
	defer s.claim.Unlock()
	s.installingSession = nil
}

func (s *ompAdapterState) loadInstallReady(sessionID string) bool {
	s.claim.Lock()
	defer s.claim.Unlock()
	install := s.installingSession
	return install != nil && install.ready && install.binding.sessionID == sessionID
}

func (s *ompAdapterState) noteResumeWrite(sessionID string, id uint64) {
	s.claim.Lock()
	defer s.claim.Unlock()
	if load := s.installingSession; load != nil && load.method == acp.AgentMethodSessionResume && load.binding.sessionID == sessionID {
		load.wireID = id
	}
}

func (s *ompAdapterState) noteLoadWrite(sessionID string, id uint64) {
	s.claim.Lock()
	defer s.claim.Unlock()
	if s.loadRequests == nil {
		s.loadRequests = make(map[uint64]string)
	}
	s.loadRequests[id] = sessionID
	if load := s.installingSession; load != nil && load.method == acp.AgentMethodSessionLoad && load.binding.sessionID == sessionID {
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
	id := frame.requestID()
	if id == 0 {
		return
	}
	s.claim.Lock()
	defer s.claim.Unlock()
	if handle, ok := s.loadRequests[id]; ok {
		s.observeLoadReplyLocked(frame, id, handle)
		return
	}
	if install := s.installingSession; install != nil && install.wireID == id && !install.ready && !install.rejected {
		if install.method == acp.AgentMethodSessionNew {
			s.qualifyNewSessionReplyLocked(install, frame)
			return
		}
		s.qualifyLoadMetadataLocked(frame, id, frame.decodeResponse(&acp.ResumeSessionResponse{}))
		return
	}
	// The SDK consumes the first parseable response envelope for this ID,
	// even when strict validation or the typed result decoder rejects it.
	if id == s.promptWireID {
		if !s.promptReplySeen {
			s.promptReplySeen = true
			s.promptReplied = frame.isPromptResponse()
			if s.promptReplied {
				delete(s.foregroundFence, s.promptSessionID)
			}
		}
		return
	}
	for handle, predecessor := range s.foregroundFence {
		if id == predecessor {
			if frame.isPromptResponse() {
				delete(s.foregroundFence, handle)
			} else {
				s.foregroundFence[handle] = 0
			}
			return
		}
	}
}

func (s *ompAdapterState) observeLoadReplyLocked(frame ompWireHeader, id uint64, handle string) {
	delete(s.loadRequests, id)
	valid := frame.decodeResponse(&acp.LoadSessionResponse{})
	s.qualifyLoadMetadataLocked(frame, id, valid)
	if !valid {
		return
	}
	if s.replays[handle] <= 1 {
		delete(s.replays, handle)
	} else {
		s.replays[handle]--
	}
}

func (s *ompAdapterState) qualifyLoadMetadataLocked(frame ompWireHeader, id uint64, valid bool) {
	if load := s.installingSession; load != nil && load.wireID == id {
		if !valid || frame.Error != nil {
			load.rejected = true
		} else {
			load.ready = true
		}
	}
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
