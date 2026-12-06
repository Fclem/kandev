package acp

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/kandev/kandev/internal/agentctl/types"
)

var errRestoreAfterUnobservedPrompt = errors.New(
	"same-handle restore refused: the previous prompt's response was not observed; replace the transport")

var errOMPForeignResume = errors.New("cannot resume a different native session")

var errOMPForeignRestorePromptActive = errors.New("cannot bind a different native session while a prompt owns the current session")

type ompRestoreClaimKey struct{}

type ompRestoreClaim struct {
	adapter   *Adapter
	sessionID string
	foreign   bool
	held      atomic.Bool
}

func activeOMPRestoreClaim(ctx context.Context) *ompRestoreClaim {
	claim, _ := ctx.Value(ompRestoreClaimKey{}).(*ompRestoreClaim)
	if claim != nil && claim.held.Load() {
		return claim
	}
	return nil
}

// HasOMPNativeRestoreClaim reports that the exact native restore owns the
// transition and can stage an MCP attachment without replacing the live one.
func HasOMPNativeRestoreClaim(ctx context.Context) bool {
	return activeOMPRestoreClaim(ctx) != nil
}

type nativeRestoreAttachmentStageKey struct{}
type nativeRestoreAttachmentCommitKey struct{}

type nativeRestoreAttachmentStage func(context.Context, []types.McpServer) (context.Context, func(func()))

// WithNativeRestoreAttachment stages MCP delivery for each outbound restore
// RPC. The returned commit belongs to that RPC, not to the restore claim.
func WithNativeRestoreAttachment(ctx context.Context, stage nativeRestoreAttachmentStage) context.Context {
	return context.WithValue(ctx, nativeRestoreAttachmentStageKey{}, stage)
}

func stageNativeRestoreAttachment(ctx context.Context, servers []types.McpServer) (context.Context, bool) {
	stage, _ := ctx.Value(nativeRestoreAttachmentStageKey{}).(nativeRestoreAttachmentStage)
	if stage == nil {
		return ctx, false
	}
	staged, commit := stage(ctx, servers)
	return context.WithValue(staged, nativeRestoreAttachmentCommitKey{}, commit), true
}

func publishNativeRestoreAttachment(ctx context.Context, publish func()) {
	if commit, ok := ctx.Value(nativeRestoreAttachmentCommitKey{}).(func(func())); ok {
		commit(publish)
		return
	}
	publish()
}

// ClaimNativeRestore holds the session transition from handle classification
// through binding. Only a restore of the current handle takes the prompt gate.
func (a *Adapter) ClaimNativeRestore(ctx context.Context, sessionID string) (context.Context, func(), error) {
	return a.claimNativeRestore(ctx, sessionID, false)
}

// ClaimNativeResume permits MCP reconfiguration of the bound handle, not replacement.
func (a *Adapter) ClaimNativeResume(ctx context.Context, sessionID string) (context.Context, func(), error) {
	return a.claimNativeRestore(ctx, sessionID, true)
}

func (a *Adapter) claimNativeRestore(ctx context.Context, sessionID string, resumeOnly bool) (context.Context, func(), error) {
	if a.omp == nil {
		return ctx, func() {}, nil
	}
	if err := a.lockSessionTransition(ctx); err != nil {
		return nil, nil, err
	}
	a.mu.RLock()
	current := a.sessionID
	a.mu.RUnlock()
	sameHandle := current != "" && current == sessionID
	foreign := current != "" && !sameHandle
	if err := a.restoreContextError(ctx); err != nil {
		a.sessionTransitionMu.Unlock()
		return nil, nil, err
	}
	if err := a.claimOMPRestoreTarget(ctx, sessionID, sameHandle, foreign && resumeOnly); err != nil {
		a.sessionTransitionMu.Unlock()
		return nil, nil, err
	}
	claim := &ompRestoreClaim{adapter: a, sessionID: sessionID, foreign: foreign}
	claim.held.Store(true)
	release := func() {
		if claim.held.Swap(false) {
			if sameHandle {
				<-a.promptGate
			}
			a.sessionTransitionMu.Unlock()
		}
	}
	return context.WithValue(ctx, ompRestoreClaimKey{}, claim), release, nil
}

func (a *Adapter) claimOMPRestoreTarget(ctx context.Context, sessionID string, sameHandle, foreignResume bool) error {
	if sameHandle {
		return a.claimOMPRestorePrompt(ctx, sessionID)
	}
	if a.omp.unobservedRestoreTarget(sessionID) {
		return errRestoreAfterUnobservedPrompt
	}
	if foreignResume {
		return errOMPForeignResume
	}
	return nil
}

func (a *Adapter) claimOMPRestorePrompt(ctx context.Context, sessionID string) error {
	select {
	case a.promptGate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-a.lifetimeCtx.Done():
		return context.Cause(a.lifetimeCtx)
	}
	err := a.checkOMPRestoreBoundary(ctx, sessionID)
	if err != nil {
		<-a.promptGate
	}
	return err
}

func (a *Adapter) checkOMPRestoreBoundary(ctx context.Context, sessionID string) error {
	if err := a.restoreContextError(ctx); err != nil {
		return err
	}
	if a.omp.unobservedRestoreTarget(sessionID) {
		return errRestoreAfterUnobservedPrompt
	}
	if err := a.waitOMPCancelAdmission(ctx, nil); err != nil {
		return err
	}
	return a.restoreContextError(ctx)
}

func (s *ompAdapterState) unobservedRestoreTarget(sessionID string) bool {
	s.claim.Lock()
	defer s.claim.Unlock()
	_, uncertain := s.uncertainRestores[sessionID]
	return uncertain || s.promptOwnsSessionLocked(sessionID)
}

func (a *Adapter) restoreContextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return context.Cause(a.lifetimeCtx)
}

func (a *Adapter) lockRestoreTransition(ctx context.Context, sessionID string, resumeOnly bool) (context.Context, func(), error) {
	if a.omp == nil {
		if err := a.lockSessionTransition(ctx); err != nil {
			return nil, nil, err
		}
		return ctx, a.sessionTransitionMu.Unlock, nil
	}
	lease, _ := ctx.Value(ompRestoreClaimKey{}).(*ompRestoreClaim)
	if lease != nil && lease.adapter == a && lease.sessionID == sessionID && lease.held.Load() {
		if resumeOnly && lease.foreign {
			return nil, nil, errOMPForeignResume
		}
		return ctx, func() {}, a.restoreContextError(ctx)
	}
	return a.claimNativeRestore(ctx, sessionID, resumeOnly)
}
