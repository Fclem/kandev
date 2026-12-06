package acp

import "github.com/coder/acp-go-sdk"

// A binding identity survives SDK and adapter backlog without aliasing a later
// binding of the same handle. The installer hands this identity to the binding.
type ompMetadataBinding struct {
	sessionID string
	epoch     uint64
}

type ompMetadataSnapshot struct {
	plan     *acp.SessionUpdatePlan
	commands *acp.SessionAvailableCommandsUpdate
	livePlan bool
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
func (s *ompAdapterState) consumeMetadata(item *notifWork) bool {
	owner := item.ompEvidence.metadataOwner
	if owner == 0 {
		return false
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
		return false
	}
	return item.ompMode == ompIngressLive && owner == s.metadataBinding.epoch
}

func (s *ompAdapterState) bindMetadataLocked(sessionID string, restoring bool) ompMetadataSnapshot {
	install := s.installingSession
	if restoring || (install != nil && install.method == acp.AgentMethodSessionNew) {
		s.installingSession = nil
		if install != nil && install.ready && install.binding.sessionID == sessionID {
			s.metadataBinding = install.binding
			return install.metadata
		}
	}
	if restoring || s.metadataBinding.sessionID != sessionID {
		s.metadataBinding = s.nextMetadataBindingLocked(sessionID)
	}
	return ompMetadataSnapshot{}
}

func (a *Adapter) emitOMPBindingMetadata(sessionID string, metadata ompMetadataSnapshot) {
	if metadata.plan != nil && (metadata.livePlan || len(metadata.plan.Entries) != 0) {
		event := convertACPPlan(sessionID, metadata.plan)
		event.OMPPromptOwnerCaptured = true
		a.sendUpdate(*event)
	}
	if metadata.commands != nil {
		event := a.convertAvailableCommands(sessionID, metadata.commands)
		event.OMPPromptOwnerCaptured = true
		a.sendUpdate(*event)
	}
}
