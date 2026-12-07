package lifecycle

import (
	"context"
	"errors"
	"time"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/mcp/profile"
	"github.com/kandev/kandev/internal/task/models"
)

// ErrContextResetFenced means a reset attempt may still have provider-side
// effects, so prompt and session-configuration admission is closed until an
// explicit process restart succeeds.
var ErrContextResetFenced = errors.New("agent context reset requires explicit recovery")

// ErrContextResetNotAdmitted means the outgoing child was not stopped and
// the caller may retry the reset without an uncertain prior restart.
var ErrContextResetNotAdmitted = errors.New("agent context reset was not admitted")

var errContextResetInProgress = errors.New("agent context reset is in progress")

const maxContextResetSetupEvents = 64

const maxContextResetDiagnosticEvents = 4 * streams.MaxMCPAttachmentEvidenceEvents
const maxContextResetBindingCandidates = maxContextResetSetupEvents

// Bound distinct profile servers, not setup frames. Builtin names have their
// own fixed namespace and cannot be crowded out by profile definitions.
const maxContextResetProfileServers = 1024

type contextResetSetupBinding struct {
	sessionID         string
	attemptID         string
	startupGeneration uint64
}

type contextResetFallback struct {
	stop   *retainedRestartStop
	config models.SessionRuntimeConfig
}

type contextResetSnapshot = streams.MCPReplayItem[agentctl.AgentEvent]

// At most one Plan and one catalog snapshot, in their original FIFO order.
// The event type, not payload length, distinguishes an explicit empty update.
type contextResetMetadata [2]contextResetSnapshot

func (m *contextResetMetadata) keep(event agentctl.AgentEvent, order int) {
	if m[1].Value.Type != event.Type {
		m[0] = m[1]
	}
	m[1] = contextResetSnapshot{Order: order, Value: event}
}

type contextResetBatch struct {
	events      []contextResetSnapshot
	connections []contextResetSnapshot
	binding     contextResetSetupBinding
	metadata    *contextResetMetadata
}

func (b *contextResetBatch) replay(sessionID string, emit func(agentctl.AgentEvent)) {
	var pending []contextResetSnapshot
	if b.metadata != nil {
		pending = b.metadata[:]
		if pending[0].Value.Type == "" {
			pending = pending[1:]
		}
	}
	events, connections := b.events, b.connections
	for len(events)+len(connections) > 0 {
		var next *contextResetSnapshot
		if len(events) == 0 || (len(connections) > 0 && connections[0].Order < events[0].Order) {
			next, connections = &connections[0], connections[1:]
		} else {
			next, events = &events[0], events[1:]
		}
		for len(pending) > 0 && pending[0].Order < next.Order {
			emit(pending[0].Value)
			pending = pending[1:]
		}
		event := &next.Value
		if event.OMPSetupAttemptID != "" {
			if b.binding == contextResetSetupOwner(*event) {
				emit(*event)
			}
		} else if contextResetEventForSession(*event, sessionID) {
			emit(*event)
		}
	}
	for _, snapshot := range pending {
		emit(snapshot.Value)
	}
}

func contextResetSetupOwner(event agentctl.AgentEvent) contextResetSetupBinding {
	return contextResetSetupBinding{sessionID: event.SessionID, attemptID: event.OMPSetupAttemptID,
		startupGeneration: event.SessionSettingsSourceGeneration}
}

func (e *AgentExecution) setContextResetBinding(result agentctl.NewSessionResponse, generation uint64) {
	e.contextResetMu.Lock()
	e.contextResetBinding = contextResetSetupBinding{
		sessionID: result.SessionID, attemptID: result.AttachmentAttemptID, startupGeneration: generation,
	}
	e.contextResetBindingAccepted = true
	e.contextResetMCPBinding = contextResetSetupBinding{}
	e.contextResetMu.Unlock()
}

const contextResetLeasePoll = 10 * time.Millisecond

func waitForContextResetLease(ctx context.Context, try func() (bool, error)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if acquired, err := try(); acquired || err != nil {
			return err
		}
		if ticker == nil {
			ticker = time.NewTicker(contextResetLeasePoll)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (e *AgentExecution) acquireContextResetOperation(ctx context.Context) (func(), error) {
	if err := waitForContextResetLease(ctx, e.tryContextResetOperation); err != nil {
		return nil, err
	}
	if e.teardownAttempt.Load() != nil {
		e.contextResetAdmissionMu.RUnlock()
		return nil, ErrExecutionTeardownClosing
	}
	if e.idleSuspensionInProgress.Load() {
		e.contextResetAdmissionMu.RUnlock()
		return nil, ErrIdleSuspensionInProgress
	}
	return e.contextResetAdmissionMu.RUnlock, nil
}

func (e *AgentExecution) tryContextResetOperation() (bool, error) {
	e.contextResetMu.Lock()
	defer e.contextResetMu.Unlock()
	if err := e.contextResetAdmissionErrorLocked(); err != nil {
		return false, err
	}
	// TryRLock never waits while holding the intent lock. An operation that
	// takes the lease here was admitted before a subsequent reset intent.
	return e.contextResetAdmissionMu.TryRLock(), nil
}

func (e *AgentExecution) acquireContextResetExclusive(ctx context.Context) (func(), error) {
	if err := waitForContextResetLease(ctx, func() (bool, error) {
		return e.contextResetAdmissionMu.TryLock(), nil
	}); err != nil {
		return nil, err
	}
	if e.teardownAttempt.Load() != nil {
		e.contextResetAdmissionMu.Unlock()
		return nil, ErrExecutionTeardownClosing
	}
	return e.contextResetAdmissionMu.Unlock, nil
}

func (e *AgentExecution) reserveContextResetIntent() (*contextResetFallback, error) {
	e.contextResetMu.Lock()
	defer e.contextResetMu.Unlock()
	if saved := e.contextResetFallback; saved != nil && !e.contextResetIntent && !e.contextResetInFlight &&
		sameRetainedRestart(saved.stop, e.restartStop.Load()) {
		e.contextResetIntent = true
		return saved, nil
	}
	if err := e.contextResetAdmissionErrorLocked(); err != nil {
		return nil, err
	}
	e.contextResetIntent = true
	return nil, nil
}

func (e *AgentExecution) releaseContextResetIntent() bool {
	e.contextResetMu.Lock()
	defer e.contextResetMu.Unlock()
	e.contextResetIntent = false
	return !e.contextResetFenced
}

func (e *AgentExecution) beginContextReset() error {
	e.contextResetMu.Lock()
	defer e.contextResetMu.Unlock()
	if e.contextResetFenced {
		return ErrContextResetFenced
	}
	if e.contextResetInFlight {
		return errContextResetInProgress
	}
	e.contextResetInFlight = true
	e.contextResetBindingAccepted = false
	e.clearContextResetEventBuffer()
	return nil
}

func (e *AgentExecution) clearContextResetEventBuffer() {
	e.contextResetEvents = nil
	e.contextResetEventOrder = 0
	e.contextResetSetupEventCount = 0
	e.contextResetDiagnosticCount = 0
	e.contextResetExclusionCount = 0
	e.contextResetMCPReplay = nil
	e.contextResetMetadata = nil
}

// takeContextResetEvents filters the buffered prefix against the exact
// accepted result. When finishing, a final nonempty batch keeps the boundary
// closed until publication so live evidence cannot overtake its preamble.
func (e *AgentExecution) takeContextResetEvents(finish bool) (contextResetBatch, bool) {
	e.contextResetMu.Lock()
	defer e.contextResetMu.Unlock()
	batch := contextResetBatch{
		events: e.contextResetEvents, binding: e.contextResetBinding,
		metadata: e.contextResetMetadata[e.contextResetBinding],
	}
	replays := e.contextResetMCPReplay
	mcp := replays[batch.binding]
	if mcp != nil {
		batch.connections = mcp.connections.Drain()
		mcp.setup = nil
		mcp.profileServers = 0
	}
	e.clearContextResetEventBuffer()
	if finish && len(batch.events)+len(batch.connections) == 0 && batch.metadata == nil {
		e.contextResetInFlight = false
		return contextResetBatch{}, true
	}
	if mcp != nil {
		clear(replays)
		replays[batch.binding] = mcp
		e.contextResetMCPReplay = replays
	}
	return batch, false
}

func (e *AgentExecution) drainContextResetEvents(newSessionID string, emit func(agentctl.AgentEvent)) {
	batch, _ := e.takeContextResetEvents(false)
	batch.replay(newSessionID, emit)
}

func (e *AgentExecution) finishContextReset(newSessionID string, replay func(agentctl.AgentEvent)) {
	for {
		batch, finished := e.takeContextResetEvents(true)
		if finished {
			return
		}
		batch.replay(newSessionID, replay)
	}
}

func contextResetEventForSession(event agentctl.AgentEvent, sessionID string) bool {
	if work := event.BackgroundWork; work != nil && work.InspectionOnly {
		return isContextResetRetiredWorkProjection(event)
	}
	return event.SessionID == "" || event.SessionID == sessionID
}

func (e *AgentExecution) failContextReset(fence bool, reason string) {
	e.contextResetMu.Lock()
	defer e.contextResetMu.Unlock()
	e.contextResetInFlight = false
	e.contextResetRecoveryInFlight = false
	e.clearContextResetEventBuffer()
	if fence {
		e.contextResetFenced = true
		e.contextResetFenceReason = reason
	} else {
		e.contextResetBindingAccepted = e.contextResetBinding.sessionID != ""
	}
}

func (e *AgentExecution) rememberContextResetFallback(config models.SessionRuntimeConfig) {
	if pending := e.restartStop.Load(); pending != nil {
		e.contextResetMu.Lock()
		e.contextResetFallback = &contextResetFallback{stop: pending, config: config}
		e.contextResetMu.Unlock()
	}
}

func (e *AgentExecution) beginContextResetRecovery() {
	e.contextResetMu.Lock()
	e.contextResetRecoveryInFlight = true
	e.contextResetMu.Unlock()
}

func (e *AgentExecution) finishContextResetRecovery(ready bool, reason string) {
	e.contextResetMu.Lock()
	defer e.contextResetMu.Unlock()
	e.contextResetRecoveryInFlight = false
	if ready || e.restartStop.Load() == nil {
		e.contextResetFallback = nil
	}
	if ready {
		e.contextResetFenced = false
		e.contextResetFenceReason = ""
		return
	}
	if e.contextResetFenced {
		e.contextResetFenceReason = reason
	}
}

func (e *AgentExecution) contextResetAdmissionError() error {
	e.contextResetMu.Lock()
	defer e.contextResetMu.Unlock()
	return e.contextResetAdmissionErrorLocked()
}

func (e *AgentExecution) contextResetAdmissionErrorLocked() error {
	if e.restartStop.Load() != nil {
		return ErrExecutionTeardownClosing
	}
	if e.contextResetFenced {
		return ErrContextResetFenced
	}
	if e.contextResetIntent || e.contextResetInFlight {
		return errContextResetInProgress
	}
	return nil
}

func (e *AgentExecution) contextResetFencedState() bool {
	e.contextResetMu.Lock()
	defer e.contextResetMu.Unlock()
	return e.contextResetFenced
}

// bufferOrDropContextResetEvent returns true when the event was consumed by
// the reset boundary and must not enter ordinary lifecycle handling.
func (e *AgentExecution) bufferOrDropContextResetEvent(event agentctl.AgentEvent) bool {
	e.contextResetMu.Lock()
	defer e.contextResetMu.Unlock()
	if e.contextResetFenced {
		if e.contextResetRecoveryInFlight && (isContextResetSetupEvent(event) || e.validOMPBindingSetupEvent(event)) {
			return false
		}
		return true
	}
	if !e.contextResetInFlight {
		return false
	}
	e.contextResetEventOrder++
	switch {
	case isContextResetRetiredWorkProjection(event):
		e.keepContextResetEvent(event)
	case event.OMPSetupAttemptID != "":
		e.bufferOMPResetSetupEvent(event)
	case isContextResetSetupEvent(event) && e.contextResetSetupEventCount < maxContextResetSetupEvents:
		e.keepContextResetEvent(event)
		e.contextResetSetupEventCount++
	}
	return true
}

func (e *AgentExecution) keepContextResetEvent(event agentctl.AgentEvent) {
	e.contextResetEvents = append(e.contextResetEvents, contextResetSnapshot{Order: e.contextResetEventOrder, Value: event})
}

func (e *AgentExecution) bufferOMPResetSetupEvent(event agentctl.AgentEvent) {
	owner := contextResetSetupOwner(event)
	if !e.canBufferOMPResetSetupEvent(event, owner) {
		return
	}
	if event.Type != streams.EventTypeMCPAttachment {
		e.keepContextResetMetadata(owner, event)
		return
	}
	mcp := e.contextResetMCPReplayFor(owner, event.MCPAttachmentAttempt != nil)
	if mcp == nil {
		return
	}
	if event.MCPAttachmentAttempt != nil {
		if !mcp.preambled {
			mcp.preambled = true
			e.keepContextResetEvent(event)
		}
		return
	}
	e.bufferContextResetMCPEvidence(mcp, event)
}

func (e *AgentExecution) bufferContextResetMCPEvidence(mcp *contextResetMCPReplay, event agentctl.AgentEvent) {
	evidence := event.MCPAttachment
	fact := contextResetSetupFact(evidence.Kind)
	switch {
	case isContextResetConnectionEvidence(evidence):
		mcp.connections.Keep(e.contextResetEventOrder, evidence, &event)
		return
	case fact != 0:
		if !mcp.keepSetupFact(evidence.ServerName, fact) {
			return
		}
	case evidence.Kind == streams.MCPAttachmentEvidenceFiltered || evidence.Kind == streams.MCPAttachmentEvidenceUnavailable:
		if e.contextResetExclusionCount >= maxContextResetDiagnosticEvents {
			return
		}
		e.contextResetExclusionCount++
	default:
		if e.contextResetDiagnosticCount >= maxContextResetDiagnosticEvents {
			return
		}
		e.contextResetDiagnosticCount++
	}
	e.keepContextResetEvent(event)
}

func (e *AgentExecution) canBufferOMPResetSetupEvent(event agentctl.AgentEvent, owner contextResetSetupBinding) bool {
	if !e.validOMPBindingSetupEvent(event) || event.OMPPreviousMCPAttachmentAttemptID != "" {
		return false
	}
	if e.contextResetBindingAccepted {
		return owner == e.contextResetBinding
	}
	return owner != e.contextResetBinding && owner != e.contextResetMCPBinding
}

func (e *AgentExecution) keepContextResetMetadata(owner contextResetSetupBinding, event agentctl.AgentEvent) {
	metadata := e.contextResetMetadata[owner]
	if metadata == nil {
		if !e.contextResetBindingAccepted && len(e.contextResetMetadata) >= maxContextResetBindingCandidates {
			return
		}
		if e.contextResetMetadata == nil {
			e.contextResetMetadata = make(map[contextResetSetupBinding]*contextResetMetadata)
		}
		metadata = new(contextResetMetadata)
		e.contextResetMetadata[owner] = metadata
	}
	metadata.keep(event, e.contextResetEventOrder)
}

type contextResetMCPReplay struct {
	preambled      bool
	profileServers int
	setup          map[string]uint8
	connections    streams.MCPConnectionReplay[agentctl.AgentEvent]
}

func (e *AgentExecution) contextResetMCPReplayFor(owner contextResetSetupBinding, preamble bool) *contextResetMCPReplay {
	if mcp := e.contextResetMCPReplay[owner]; mcp != nil {
		return mcp
	}
	if !e.contextResetBindingAccepted && (!preamble || len(e.contextResetMCPReplay) >= maxContextResetBindingCandidates) {
		return nil
	}
	mcp := new(contextResetMCPReplay)
	if e.contextResetMCPReplay == nil {
		e.contextResetMCPReplay = make(map[contextResetSetupBinding]*contextResetMCPReplay)
	}
	e.contextResetMCPReplay[owner] = mcp
	return mcp
}

func contextResetSetupFact(kind streams.MCPAttachmentEvidenceKind) uint8 {
	switch kind {
	case streams.MCPAttachmentEvidenceConfigured:
		return 1
	case streams.MCPAttachmentEvidenceDelivered:
		return 2
	case streams.MCPAttachmentEvidenceSessionAccepted:
		return 4
	default:
		return 0
	}
}

func (m *contextResetMCPReplay) keepSetupFact(name string, fact uint8) bool {
	seen := m.setup[name]
	if name == "" || seen&fact != 0 {
		return false
	}
	if seen == 0 && profile.BuiltinPackageForRuntimeName(name) == "" {
		if m.profileServers >= maxContextResetProfileServers {
			return false
		}
		m.profileServers++
	}
	if m.setup == nil {
		m.setup = make(map[string]uint8)
	}
	m.setup[name] = seen | fact
	return true
}

func isContextResetConnectionEvidence(evidence *streams.MCPAttachmentEvidence) bool {
	switch evidence.Kind {
	case streams.MCPAttachmentEvidenceProtocolAccepted, streams.MCPAttachmentEvidenceInitializeObserved,
		streams.MCPAttachmentEvidenceToolsListObserved, streams.MCPAttachmentEvidenceToolCallObserved,
		streams.MCPAttachmentEvidenceConnectionClosed:
		return true
	case streams.MCPAttachmentEvidenceSessionAccepted:
		return evidence.ConnectionID != ""
	case streams.MCPAttachmentEvidenceExplicitError:
		return evidence.Source == streams.MCPServerSourceKandev && evidence.ReasonCode == ""
	default:
		return false
	}
}

func (e *AgentExecution) validOMPBindingSetupEvent(event agentctl.AgentEvent) bool {
	if e.AgentID != ompAgentID || event.SessionID == "" || event.OMPSetupAttemptID == "" {
		return false
	}
	switch event.Type {
	case streams.EventTypePlan, streams.EventTypeAvailableCommands:
		return true
	case streams.EventTypeMCPAttachment:
		if start := event.MCPAttachmentAttempt; start != nil {
			return event.MCPAttachment == nil && start.AttemptID == event.OMPSetupAttemptID &&
				start.ACPSessionID == event.SessionID && (start.ExecutionID == "" || start.ExecutionID == e.ID)
		}
		return event.MCPAttachment != nil && event.MCPAttachment.AttemptID == event.OMPSetupAttemptID
	default:
		return false
	}
}

// The reset reply owns scoped setup in the same startup generation. Later
// process startups have their own stream authority and do not inherit it.
func (e *AgentExecution) admitOMPBindingSetupEvent(event agentctl.AgentEvent) bool {
	if !e.validOMPBindingSetupEvent(event) {
		return false
	}
	e.contextResetMu.Lock()
	defer e.contextResetMu.Unlock()
	owner := contextResetSetupOwner(event)
	binding := e.contextResetBinding
	resetScoped := binding.sessionID != "" && binding.startupGeneration == owner.startupGeneration
	if event.Type != streams.EventTypeMCPAttachment {
		return !resetScoped || binding == owner
	}
	if event.MCPAttachmentAttempt == nil {
		return !resetScoped || e.contextResetMCPBinding == owner
	}
	if resetScoped && !e.admitResetMCPPreamble(owner, event.OMPPreviousMCPAttachmentAttemptID) {
		return false
	}
	e.contextResetMCPBinding = owner
	return true
}

func (e *AgentExecution) admitResetMCPPreamble(owner contextResetSetupBinding, previous string) bool {
	current := e.contextResetMCPBinding
	if previous == "" {
		return current.attemptID == "" && e.contextResetBinding == owner
	}
	return owner.attemptID != previous && current == (contextResetSetupBinding{
		sessionID: owner.sessionID, attemptID: previous, startupGeneration: owner.startupGeneration,
	})
}

// isContextResetRetiredWorkProjection reports a retirement projection the
// reset buffer keeps: a monitor or subagent retired as unknown, or an OMP
// ScopeRetirement whose state is in the shared positive allowlist.
func isContextResetRetiredWorkProjection(event agentctl.AgentEvent) bool {
	work := event.BackgroundWork
	if event.Type != streams.EventTypeBackgroundWorkUpdated || event.SessionID == "" || work == nil || work.WorkID == "" {
		return false
	}
	if work.InspectionOnly {
		return work.ScopeRetirement && streams.ScopeRetirementStateAllowed(work.State)
	}
	return (work.Kind == streams.WorkloadKindMonitor || work.Kind == streams.WorkloadKindSubagent) &&
		work.State == streams.RunStateUnknown && work.RunID != "" && work.SourceCallID != ""
}

func isContextResetSetupEvent(event agentctl.AgentEvent) bool {
	switch event.Type {
	case streams.EventTypeSessionStatus,
		streams.EventTypeSessionMode,
		streams.EventTypeSessionModels,
		streams.EventTypeAgentCapabilities,
		streams.EventTypeAvailableCommands,
		streams.EventTypeContextWindow:
		return true
	default:
		return false
	}
}
