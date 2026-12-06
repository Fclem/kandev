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
	load := s.installingLoad
	if load != nil && load.wireID != 0 && load.binding.sessionID == sessionID {
		if s.ownsInstallerMetadataLocked(load, mode) {
			return load.binding.epoch
		}
		return 0
	}
	if mode == ompIngressLive && s.metadataBinding.sessionID == sessionID {
		return s.metadataBinding.epoch
	}
	return 0
}

func (s *ompAdapterState) ownsInstallerMetadataLocked(load *ompLoadInstall, mode ompIngressMode) bool {
	if load.rejected || load.ctx.Err() != nil {
		return false
	}
	if mode == ompIngressLoadReplay {
		sessionID := load.binding.sessionID
		return s.replays[sessionID] == 1 && s.loadRequests[load.wireID] == sessionID
	}
	return !load.replay || load.ready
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
	if load := s.installingLoad; load != nil && owner == load.binding.epoch && !load.rejected && load.ctx.Err() == nil {
		if update := item.notif.Update; update.Plan != nil {
			load.metadata.plan = update.Plan
			load.metadata.livePlan = item.ompMode == ompIngressLive
		} else if update.AvailableCommandsUpdate != nil {
			load.metadata.commands = update.AvailableCommandsUpdate
		}
		return false
	}
	return item.ompMode == ompIngressLive && owner == s.metadataBinding.epoch
}

func (s *ompAdapterState) bindMetadataLocked(sessionID string, restoring bool) ompMetadataSnapshot {
	if restoring {
		load := s.installingLoad
		s.installingLoad = nil
		if load != nil && load.ready && load.binding.sessionID == sessionID {
			s.metadataBinding = load.binding
			return load.metadata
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
