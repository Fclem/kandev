package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"

	"github.com/coder/acp-go-sdk"
)

// The prompt gate owns dispatch; promptTurnMu arbitrates its write against
// cancellation. Closing ready publishes the decision to the FIFO start marker.
type ompPromptDispatch struct {
	ctx            context.Context
	ready          chan struct{}
	sessionID      string
	pendingContext string
	committed      bool
	written        bool
	cancelWire     chan struct{}
	cancelError    error
}

func (a *Adapter) admitOMPPromptStart(turn *promptTurnState, sessionID string) error {
	dispatch := turn.ompDispatch
	if err := a.waitOMPCancelAdmission(dispatch.ctx, turn.abortCh); err != nil {
		return err
	}
	select {
	case a.notifQueue <- notifWork{afterBarrier: func() {
		select {
		case <-dispatch.ready:
			if dispatch.written {
				a.recordPromptTurnStart(sessionID)
				a.emitPromptTurnStarted(sessionID)
			}
		case <-a.lifetimeCtx.Done():
		}
	}}:
		return nil
	case <-turn.abortCh:
		return errPromptAbandonedAfterCancel
	case <-dispatch.ctx.Done():
		return dispatch.ctx.Err()
	case <-a.lifetimeCtx.Done():
		return context.Cause(a.lifetimeCtx)
	}
}

func (a *Adapter) waitOMPCancelAdmission(ctx context.Context, abort <-chan struct{}) error {
	if a.omp.cancelQueued == nil {
		return nil
	}
	select {
	case <-a.omp.cancelQueued:
		a.omp.cancelQueued = nil
		return nil
	case <-abort:
		return errPromptAbandonedAfterCancel
	case <-ctx.Done():
		return ctx.Err()
	case <-a.lifetimeCtx.Done():
		return context.Cause(a.lifetimeCtx)
	}
}

func (a *Adapter) commitOMPPromptDispatch(turn *promptTurnState, sessionID, pendingContext string) error {
	a.promptTurnMu.Lock()
	defer a.promptTurnMu.Unlock()
	dispatch := turn.ompDispatch
	if dispatch.cancelWire != nil || a.promptTurn != turn {
		return errPromptAbandonedAfterCancel
	}
	if err := dispatch.ctx.Err(); err != nil {
		return err
	}
	if err := a.lifetimeCtx.Err(); err != nil {
		return err
	}
	dispatch.sessionID, dispatch.committed = sessionID, true
	dispatch.pendingContext = pendingContext
	return nil
}

// The SDK calls this writer with a complete frame under its outbound write
// lock. Arbitrate here so a session/cancel cannot get ahead of an admitted
// session/prompt (and a cancelled admission never writes a prompt at all).
func (a *Adapter) ompPromptWriter(w io.Writer) io.Writer {
	if a.omp == nil {
		return w
	}
	return ompPromptWireWriter{Writer: w, adapter: a}
}

type ompPromptWireWriter struct {
	io.Writer
	adapter *Adapter
}

func (w ompPromptWireWriter) Write(frame []byte) (int, error) {
	if bytes.Contains(frame, []byte(`"method":"session/prompt"`)) {
		var header struct{ Method string }
		if json.Unmarshal(frame, &header) == nil && header.Method == acp.AgentMethodSessionPrompt {
			if !w.adapter.startOMPPromptWrite() {
				return 0, errPromptAbandonedAfterCancel
			}
		}
	}
	return w.Writer.Write(frame)
}

func (a *Adapter) startOMPPromptWrite() bool {
	a.promptTurnMu.Lock()
	turn := a.promptTurn
	if turn == nil || turn.ompDispatch == nil || !turn.ompDispatch.committed {
		a.promptTurnMu.Unlock()
		return false
	}
	dispatch := turn.ompDispatch
	if dispatch.cancelWire != nil || dispatch.ctx.Err() != nil || a.lifetimeCtx.Err() != nil {
		a.promptTurnMu.Unlock()
		return false
	}
	dispatch.written = true
	a.promptTurnMu.Unlock()
	a.consumeOMPPendingContext(dispatch)
	a.recordPromptDispatchTime(dispatch.sessionID)
	a.ompPromptOpened(turn.promptGeneration)
	close(dispatch.ready)
	return true
}

func (a *Adapter) consumeOMPPendingContext(dispatch *ompPromptDispatch) {
	if dispatch.pendingContext == "" {
		return
	}
	a.mu.Lock()
	if a.sessionID == dispatch.sessionID && a.pendingContext == dispatch.pendingContext {
		a.pendingContext = ""
	}
	a.mu.Unlock()
}

func (a *Adapter) finishOMPPromptDispatch(turn *promptTurnState) bool {
	a.promptTurnMu.Lock()
	owns := a.promptTurn == turn && turn.gateOwned
	turn.finishing = true
	dispatch := turn.ompDispatch
	cancelWire := dispatch.cancelWire
	a.promptTurnMu.Unlock()
	if cancelWire != nil {
		<-cancelWire
	}
	return owns
}

func (a *Adapter) finishOMPPromptRPC(turn *promptTurnState, sessionID string,
	resp *acp.PromptResponse, waitErr error, rpcErr *error,
) (bool, error) {
	if turn.ompDispatch == nil {
		return false, nil
	}
	if !a.finishOMPPromptDispatch(turn) {
		return true, nil
	}
	// Only read the RPC result after the waiter has joined its writer.
	var err error
	if waitErr == nil {
		err = *rpcErr
	}
	return a.settleOMPPromptRPC(turn, sessionID, resp, waitErr, err)
}

func (a *Adapter) cancelOMPPrompt(ctx context.Context, conn *acp.ClientSideConnection) error {
	a.promptTurnMu.Lock()
	turn := a.promptTurn
	if turn == nil || turn.ompDispatch == nil || turn.finishing {
		a.promptTurnMu.Unlock()
		return nil
	}
	dispatch := turn.ompDispatch
	if done := dispatch.cancelWire; done != nil {
		a.promptTurnMu.Unlock()
		<-done
		return a.joinOMPPromptCancel(turn)
	}
	dispatch.cancelWire = make(chan struct{})
	committed, written := dispatch.committed, dispatch.written
	a.promptTurnMu.Unlock()

	if written {
		dispatch.cancelError = conn.Cancel(ctx, acp.CancelNotification{SessionId: acp.SessionId(dispatch.sessionID)})
	}
	if written || !committed {
		close(turn.abortCh)
	}
	close(dispatch.cancelWire)
	return a.joinOMPPromptCancel(turn)
}

func (a *Adapter) joinOMPPromptCancel(turn *promptTurnState) error {
	dispatch := turn.ompDispatch
	if dispatch.cancelError != nil {
		return dispatch.cancelError
	}
	// Once cancellation claims dispatch, the writer either already owns
	// the wire or will refuse the prompt before writing it.
	if !dispatch.written {
		return nil
	}
	return a.waitForPromptRPCAfterCancel(turn)
}

// The cancelled turn owns this marker before it releases the gate. The next
// prompt can wait cancellably for its admission; neither control call waits
// for the marker to execute or for the tool cards to be forwarded.
func (a *Adapter) queueOMPCancelForeground(turn *promptTurnState, foreground func()) {
	queued := make(chan struct{})
	a.omp.cancelQueued = queued
	go func() {
		defer close(queued)
		// The SDK can send its own session/cancel after local context
		// cancellation. Keep it on this side of the successor's write.
		select {
		case <-turn.rpcDone:
		case <-a.lifetimeCtx.Done():
			return
		}
		select {
		case a.notifQueue <- notifWork{afterBarrier: foreground}:
		case <-a.lifetimeCtx.Done():
		}
	}()
}

// A wire refusal must not open or close the inspection window. An abandoned
// wire request, unlike a pre-wire cancellation, fences same-handle restore.
func (a *Adapter) settleOMPPromptRPC(turn *promptTurnState, sessionID string, resp *acp.PromptResponse, waitErr, rpcErr error) (bool, error) {
	dispatch := turn.ompDispatch
	if !dispatch.written {
		if dispatch.cancelWire != nil {
			return true, errPromptAbandonedAfterCancel
		}
		if err := dispatch.ctx.Err(); err != nil {
			return true, err
		}
		return true, rpcErr
	}
	observed := promptResponseObserved(waitErr, rpcErr)
	a.ompPromptClosed(observed, !observed)
	if dispatch.cancelWire == nil {
		return false, waitErr
	}
	if !observed {
		a.queueOMPCancelForeground(turn, func() { a.cancelActiveToolCalls(sessionID) })
		return true, errPromptAbandonedAfterCancel
	}
	if rpcErr == nil && resp.StopReason == acp.StopReasonCancelled {
		a.queueOMPCancelForeground(turn, func() {
			a.cancelActiveToolCalls(sessionID)
			a.emitPromptCompletion(turn, sessionID, string(resp.StopReason), resp)
		})
		return true, nil
	}
	return false, waitErr
}
