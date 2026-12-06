package acp

import (
	"context"
	"errors"
	"sync/atomic"
)

var errRestoreAfterUnobservedPrompt = errors.New(
	"same-handle restore refused: the previous prompt's response was not observed; replace the transport")

type ompRestoreClaimKey struct{}

type ompRestoreClaim struct {
	adapter   *Adapter
	sessionID string
	held      atomic.Bool
}

// ClaimNativeRestore holds the session transition from handle classification
// through binding. Only a restore of the current handle takes the prompt gate.
func (a *Adapter) ClaimNativeRestore(ctx context.Context, sessionID string) (context.Context, func(), error) {
	if a.omp == nil {
		return ctx, func() {}, nil
	}
	if err := a.lockSessionTransition(ctx); err != nil {
		return nil, nil, err
	}
	a.mu.RLock()
	sameHandle := a.sessionID != "" && a.sessionID == sessionID
	a.mu.RUnlock()
	if err := a.restoreContextError(ctx); err != nil {
		a.sessionTransitionMu.Unlock()
		return nil, nil, err
	}
	if sameHandle {
		if err := a.claimOMPRestorePrompt(ctx, sessionID); err != nil {
			a.sessionTransitionMu.Unlock()
			return nil, nil, err
		}
	}
	claim := &ompRestoreClaim{adapter: a, sessionID: sessionID}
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
	a.omp.claim.Lock()
	_, uncertain := a.omp.uncertainRestores[sessionID]
	a.omp.claim.Unlock()
	if uncertain {
		return errRestoreAfterUnobservedPrompt
	}
	if err := a.waitOMPCancelAdmission(ctx, nil); err != nil {
		return err
	}
	return a.restoreContextError(ctx)
}

func (a *Adapter) restoreContextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return context.Cause(a.lifetimeCtx)
}

func (a *Adapter) lockRestoreTransition(ctx context.Context, sessionID string) (func(), error) {
	if a.omp == nil {
		if err := a.lockSessionTransition(ctx); err != nil {
			return nil, err
		}
		return a.sessionTransitionMu.Unlock, nil
	}
	lease, _ := ctx.Value(ompRestoreClaimKey{}).(*ompRestoreClaim)
	if lease != nil && lease.adapter == a && lease.sessionID == sessionID && lease.held.Load() {
		return func() {}, a.restoreContextError(ctx)
	}
	_, release, err := a.ClaimNativeRestore(ctx, sessionID)
	return release, err
}
