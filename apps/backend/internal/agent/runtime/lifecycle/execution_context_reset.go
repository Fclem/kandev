package lifecycle

import (
	"context"
	"errors"
	"time"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// ErrContextResetFenced means a reset attempt may still have provider-side
// effects, so prompt and session-configuration admission is closed until an
// explicit process restart succeeds.
var ErrContextResetFenced = errors.New("agent context reset requires explicit recovery")

var errContextResetInProgress = errors.New("agent context reset is in progress")

const maxContextResetSetupEvents = 64

const maxContextResetDiagnosticEvents = 4 * streams.MaxMCPAttachmentEvidenceEvents
const maxContextResetBindingCandidates = maxContextResetSetupEvents

// Each admitted candidate can retain a full MCP observer batch independently
// of resolution diagnostics or other candidates.
const maxContextResetConnectionEvents = streams.MaxMCPAttachmentEvidenceEvents

type contextResetSetupBinding struct {
	sessionID         string
	attemptID         string
	startupGeneration uint64
}

type contextResetSnapshot struct {
	before int
	event  agentctl.AgentEvent
}

// At most one Plan and one catalog snapshot, in their original FIFO order.
// The event type, not payload length, distinguishes an explicit empty update.
type contextResetMetadata [2]contextResetSnapshot

func (m *contextResetMetadata) keep(event agentctl.AgentEvent, before int) {
	if m[1].event.Type != event.Type {
		m[0] = m[1]
	}
	m[1] = contextResetSnapshot{before: before, event: event}
}

type contextResetBatch struct {
	events   []agentctl.AgentEvent
	binding  contextResetSetupBinding
	metadata *contextResetMetadata
}

func (b *contextResetBatch) replay(sessionID string, emit func(agentctl.AgentEvent)) {
	var pending []contextResetSnapshot
	if b.metadata != nil {
		pending = b.metadata[:]
		if pending[0].event.Type == "" {
			pending = pending[1:]
		}
	}
	for index, event := range b.events {
		for len(pending) > 0 && pending[0].before == index {
			emit(pending[0].event)
			pending = pending[1:]
		}
		if event.OMPSetupAttemptID != "" {
			if b.binding == contextResetSetupOwner(event) {
				emit(event)
			}
		} else if contextResetEventForSession(event, sessionID) {
			emit(event)
		}
	}
	for _, snapshot := range pending {
		emit(snapshot.event)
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
	e.contextResetConnectionCount = e.contextResetMCPPreambles[e.contextResetBinding]
	e.contextResetMCPBinding = contextResetSetupBinding{}
	e.contextResetMu.Unlock()
}

const contextResetLeasePoll = 10 * time.Millisecond

func waitForContextResetLease(ctx context.Context, try func() bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if try() {
			return nil
		}
		timer := time.NewTimer(contextResetLeasePoll)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (e *AgentExecution) acquireContextResetOperation(ctx context.Context) (func(), error) {
	if err := waitForContextResetLease(ctx, e.contextResetAdmissionMu.TryRLock); err != nil {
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
	if err := e.contextResetAdmissionError(); err != nil {
		e.contextResetAdmissionMu.RUnlock()
		return nil, err
	}
	return e.contextResetAdmissionMu.RUnlock, nil
}

func (e *AgentExecution) acquireContextResetExclusive(ctx context.Context) (func(), error) {
	if err := waitForContextResetLease(ctx, e.contextResetAdmissionMu.TryLock); err != nil {
		return nil, err
	}
	if e.teardownAttempt.Load() != nil {
		e.contextResetAdmissionMu.Unlock()
		return nil, ErrExecutionTeardownClosing
	}
	return e.contextResetAdmissionMu.Unlock, nil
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
	e.contextResetSetupEventCount = 0
	e.contextResetDiagnosticCount = 0
	e.contextResetExclusionCount = 0
	e.contextResetConnectionCount = 0
	e.contextResetMCPPreambles = nil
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
	e.clearContextResetEventBuffer()
	if finish && len(batch.events) == 0 && batch.metadata == nil {
		e.contextResetInFlight = false
		return contextResetBatch{}, true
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
	}
}

func (e *AgentExecution) beginContextResetRecovery() {
	e.contextResetMu.Lock()
	e.contextResetRecoveryInFlight = true
	e.contextResetMu.Unlock()
}

func (e *AgentExecution) finishContextResetRecovery(success bool, reason string) {
	e.contextResetMu.Lock()
	defer e.contextResetMu.Unlock()
	e.contextResetRecoveryInFlight = false
	if success {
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
	if e.contextResetFenced {
		return ErrContextResetFenced
	}
	if e.contextResetInFlight {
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
	switch {
	case isContextResetRetiredWorkProjection(event):
		e.contextResetEvents = append(e.contextResetEvents, event)
	case event.OMPSetupAttemptID != "":
		e.bufferOMPResetSetupEvent(event)
	case isContextResetSetupEvent(event) && e.contextResetSetupEventCount < maxContextResetSetupEvents:
		e.contextResetEvents = append(e.contextResetEvents, event)
		e.contextResetSetupEventCount++
	}
	return true
}

func (e *AgentExecution) bufferOMPResetSetupEvent(event agentctl.AgentEvent) {
	owner := contextResetSetupOwner(event)
	if !e.canBufferOMPResetSetupEvent(event, owner) {
		return
	}
	switch {
	case event.MCPAttachmentAttempt != nil:
		if _, duplicate := e.contextResetMCPPreambles[owner]; duplicate || len(e.contextResetMCPPreambles) >= maxContextResetBindingCandidates {
			return
		}
		if e.contextResetMCPPreambles == nil {
			e.contextResetMCPPreambles = make(map[contextResetSetupBinding]int)
		}
		e.contextResetMCPPreambles[owner] = 0
	case event.Type != streams.EventTypeMCPAttachment:
		e.keepContextResetMetadata(owner, event)
		return
	case isContextResetConnectionEvidence(event.MCPAttachment):
		if !e.keepContextResetConnectionEvidence(owner) {
			return
		}
	case event.MCPAttachment.Kind == streams.MCPAttachmentEvidenceFiltered || event.MCPAttachment.Kind == streams.MCPAttachmentEvidenceUnavailable:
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
	e.contextResetEvents = append(e.contextResetEvents, event)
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
	metadata.keep(event, len(e.contextResetEvents))
}

func (e *AgentExecution) keepContextResetConnectionEvidence(owner contextResetSetupBinding) bool {
	if e.contextResetBindingAccepted {
		if e.contextResetConnectionCount >= maxContextResetConnectionEvents {
			return false
		}
		e.contextResetConnectionCount++
		return true
	}
	count, preamble := e.contextResetMCPPreambles[owner]
	if !preamble || count >= maxContextResetConnectionEvents {
		return false
	}
	e.contextResetMCPPreambles[owner] = count + 1
	return true
}

func isContextResetConnectionEvidence(evidence *streams.MCPAttachmentEvidence) bool {
	switch evidence.Kind {
	case streams.MCPAttachmentEvidenceProtocolAccepted, streams.MCPAttachmentEvidenceInitializeObserved,
		streams.MCPAttachmentEvidenceToolsListObserved, streams.MCPAttachmentEvidenceToolCallObserved,
		streams.MCPAttachmentEvidenceConnectionClosed:
		return true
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
