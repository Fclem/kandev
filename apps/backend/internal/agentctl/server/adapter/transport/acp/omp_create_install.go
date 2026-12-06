package acp

import (
	"context"
	"errors"
	"fmt"

	"github.com/coder/acp-go-sdk"
)

var errOMPUnobservedNewSessionResponse = errors.New("session/new did not return a qualified native session ID")

type ompCreateAttachmentKey struct{}

type ompCreateAttachment struct {
	stage   func()
	publish func(func())
	discard func()
}

// UsesOMPSessionInstaller reports whether New and Reset use the tracked OMP binding path.
func (a *Adapter) UsesOMPSessionInstaller() bool { return a.omp != nil }

// WithOMPCreateAttachment stages MCP evidence inside the existing native
// transition and publishes it only at the installer's commit boundary.
func WithOMPCreateAttachment(ctx context.Context, stage func(), publish func(func()), discard func()) context.Context {
	return context.WithValue(ctx, ompCreateAttachmentKey{}, ompCreateAttachment{stage: stage, publish: publish, discard: discard})
}

func (s *ompAdapterState) beginNewSessionInstall(ctx context.Context) func() {
	s.claim.Lock()
	install := &ompSessionInstall{ctx: ctx, method: acp.AgentMethodSessionNew}
	s.installingSession = install
	s.claim.Unlock()
	return func() {
		s.claim.Lock()
		if s.installingSession == install {
			s.installingSession = nil
		}
		s.claim.Unlock()
	}
}

func (s *ompAdapterState) noteNewSessionWrite(id uint64) {
	s.claim.Lock()
	defer s.claim.Unlock()
	if install := s.installingSession; install != nil && install.method == acp.AgentMethodSessionNew {
		install.wireID = id
	}
}

func (s *ompAdapterState) qualifyNewSessionReplyLocked(install *ompSessionInstall, frame ompWireHeader) {
	var response acp.NewSessionResponse
	if frame.Error != nil || !frame.decodeResponse(&response) || response.SessionId == "" {
		install.rejected = true
		return
	}
	install.binding = s.nextMetadataBindingLocked(string(response.SessionId))
	install.ready = true
}

func (s *ompAdapterState) newSessionReplyObserved(sessionID string) bool {
	s.claim.Lock()
	defer s.claim.Unlock()
	install := s.installingSession
	return install != nil && install.method == acp.AgentMethodSessionNew && install.ready && install.binding.sessionID == sessionID
}

func (a *Adapter) commitOMPNewSession(ctx context.Context, sessionID string, prepare, publish func()) error {
	if !a.omp.newSessionReplyObserved(sessionID) {
		return errOMPUnobservedNewSessionResponse
	}
	if a.commitNativeBinding(sessionID, false, a.copilotNativeSessionEvents, &nativeBindingCommit{
		ctx: ctx, cancelWait: true, prepare: prepare, publish: publish,
	}) {
		return nil
	}
	err := ctx.Err()
	if err == nil {
		err = a.sessionBindingShutdown()
	}
	return fmt.Errorf("failed to bind new session notifications: %w", err)
}
