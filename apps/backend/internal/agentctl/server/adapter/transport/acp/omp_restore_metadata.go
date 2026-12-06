package acp

import (
	"github.com/coder/acp-go-sdk"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// A binding identity survives SDK and adapter backlog without aliasing a later
// binding of the same handle. The installer hands this identity to the binding.
type ompMetadataBinding struct {
	sessionID string
	epoch     uint64
	attemptID string
}

// An MCP reconnect advances the attachment without replacing the native
// binding that owns Plan and available commands.
type ompAttachmentBinding struct {
	attemptID         string
	previousAttemptID string
}

type ompMetadataSnapshot struct {
	plan      *acp.SessionUpdatePlan
	commands  *acp.SessionAvailableCommandsUpdate
	livePlan  bool
	attemptID string
}

func ompMetadataUpdate(update *acp.SessionUpdate) bool {
	return update.Plan != nil || update.AvailableCommandsUpdate != nil
}

func (s *ompAdapterState) nextMetadataBindingLocked(sessionID string) ompMetadataBinding {
	s.metadataEpoch++
	return ompMetadataBinding{sessionID: sessionID, epoch: s.metadataEpoch}
}

func (s *ompAdapterState) metadataOwnerLocked(sessionID string, mode ompIngressMode) uint64 {
	install := s.installingSession
	if install != nil && install.wireID != 0 && install.binding.sessionID == sessionID {
		if s.ownsInstallerMetadataLocked(install, mode) {
			return install.binding.epoch
		}
		return 0
	}
	if mode == ompIngressLive && s.metadataBinding.sessionID == sessionID {
		return s.metadataBinding.epoch
	}
	return 0
}

func (s *ompAdapterState) ownsInstallerMetadataLocked(install *ompSessionInstall, mode ompIngressMode) bool {
	if install.rejected || install.ctx.Err() != nil {
		return false
	}
	if mode == ompIngressLoadReplay {
		sessionID := install.binding.sessionID
		return s.replays[sessionID] == 1 && s.loadRequests[install.wireID] == sessionID
	}
	return install.method == acp.AgentMethodSessionResume || install.ready
}

// Only the worker stages or emits metadata. A live frame queued behind the
// binding barrier can use the installer's promoted identity; replay cannot.
func (s *ompAdapterState) consumeMetadata(item *notifWork) (bool, ompMetadataSnapshot) {
	owner := item.ompEvidence.metadataOwner
	if owner == 0 {
		return false, ompMetadataSnapshot{}
	}
	s.claim.Lock()
	defer s.claim.Unlock()
	if install := s.installingSession; install != nil && owner == install.binding.epoch && !install.rejected && install.ctx.Err() == nil {
		if update := item.notif.Update; update.Plan != nil {
			install.metadata.plan = update.Plan
			install.metadata.livePlan = item.ompMode == ompIngressLive
		} else if update.AvailableCommandsUpdate != nil {
			install.metadata.commands = update.AvailableCommandsUpdate
		}
		return false, ompMetadataSnapshot{}
	}
	if item.ompMode != ompIngressLive || owner != s.metadataBinding.epoch {
		return false, ompMetadataSnapshot{}
	}
	if s.metadataBinding.attemptID == "" || !item.ompEvidence.outsidePrompt || item.ompPrompt.uncertain {
		return true, ompMetadataSnapshot{}
	}
	return false, ompMetadataSnapshot{
		plan: item.notif.Update.Plan, commands: item.notif.Update.AvailableCommandsUpdate,
		livePlan: true, attemptID: s.metadataBinding.attemptID,
	}
}

func (s *ompAdapterState) bindMetadataLocked(sessionID string, restoring bool) ompMetadataSnapshot {
	install := s.installingSession
	if restoring || (install != nil && install.method == acp.AgentMethodSessionNew) {
		s.installingSession = nil
		if install != nil && install.ready && install.binding.sessionID == sessionID {
			attachment, _ := streams.MCPAttachmentContextFromContext(install.ctx)
			sameBinding := install.method != acp.AgentMethodSessionNew && s.metadataBinding.sessionID == sessionID
			s.bindAttachmentLocked(attachment.Attempt.AttemptID, sameBinding)
			attemptID := s.metadataBinding.attemptID
			if !sameBinding || attemptID == "" {
				attemptID = attachment.Attempt.AttemptID
			}
			install.binding.attemptID = attemptID
			install.metadata.attemptID = attemptID
			s.metadataBinding = install.binding
			return install.metadata
		}
	}
	if restoring || s.metadataBinding.sessionID != sessionID {
		s.metadataBinding = s.nextMetadataBindingLocked(sessionID)
		s.attachmentBinding = ompAttachmentBinding{}
	}
	return ompMetadataSnapshot{}
}

func (s *ompAdapterState) bindAttachmentLocked(attemptID string, sameBinding bool) {
	if !sameBinding {
		s.attachmentBinding = ompAttachmentBinding{attemptID: attemptID}
	} else if attemptID != "" && attemptID != s.attachmentBinding.attemptID {
		s.attachmentBinding = ompAttachmentBinding{attemptID: attemptID, previousAttemptID: s.attachmentBinding.attemptID}
	}
}

func (a *Adapter) emitOMPBindingMetadata(sessionID string, metadata ompMetadataSnapshot) {
	if metadata.plan != nil && (metadata.livePlan || len(metadata.plan.Entries) != 0) {
		event := convertACPPlan(sessionID, metadata.plan)
		event.OMPPromptOwnerCaptured = true
		event.OMPSetupAttemptID = metadata.attemptID
		a.sendUpdate(*event)
	}
	if metadata.commands != nil {
		event := a.convertAvailableCommands(sessionID, metadata.commands)
		event.OMPPromptOwnerCaptured = true
		event.OMPSetupAttemptID = metadata.attemptID
		a.sendUpdate(*event)
	}
}

// The HTTP observer already owns an immutable attachment attempt. Only the
// matching native binding can qualify it as setup; an older observation
// cannot inherit the new handle from the adapter's current session alone.
func (a *Adapter) qualifyOMPAttachmentEvent(event *AgentEvent) bool {
	if a.omp == nil {
		return true
	}
	var attemptID string
	switch {
	case event.MCPAttachmentAttempt != nil:
		attemptID = event.MCPAttachmentAttempt.AttemptID
	case event.MCPAttachment != nil:
		attemptID = event.MCPAttachment.AttemptID
	}
	a.omp.claim.Lock()
	binding, sessionID := a.omp.attachmentBinding, a.omp.metadataBinding.sessionID
	a.omp.claim.Unlock()
	if attemptID == "" || attemptID != binding.attemptID {
		return event.MCPAttachment == nil || !event.MCPAttachment.NativeBindingScoped
	}
	event.SessionID = sessionID
	event.OMPSetupAttemptID = attemptID
	event.OMPPromptOwnerCaptured = true
	if event.MCPAttachmentAttempt != nil {
		event.MCPAttachmentAttempt.ACPSessionID = sessionID
		event.OMPPreviousMCPAttachmentAttemptID = binding.previousAttemptID
	}
	return true
}
