package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/coder/acp-go-sdk"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

type ompPromptBoundaryError string

func (e ompPromptBoundaryError) Error() string { return string(e) }

func (ompPromptBoundaryError) DeterministicPromptFailure() bool { return true }

const (
	errOMPLoadReplayPending = ompPromptBoundaryError("OMP history replay has no response boundary for this session")
	errOMPUnprovenOutput    = ompPromptBoundaryError("OMP prompt ended without an attributable answer after an unacknowledged cancel")
)

var errOMPUnobservedPromptResponse = errors.New("OMP prompt response did not establish a terminal boundary")

// The prompt gate owns dispatch; promptTurnMu arbitrates its write against
// cancellation. Closing ready publishes the decision to the FIFO start marker.
type ompPromptDispatch struct {
	ctx              context.Context
	ready            chan struct{}
	sessionID        string
	nativeGeneration uint64
	submissionID     string
	counterEpoch     string
	pendingContext   string
	committed        bool
	refused          bool
	written          bool
	wireID           uint64
	replyJoined      bool // Written before rpcDone closes.
	cancelWire       chan struct{}
	cancelError      error
	writeError       error
	outputUnproven   bool
}

func (a *Adapter) admitOMPPromptStart(turn *promptTurnState, sessionID string) error {
	dispatch := turn.ompDispatch
	if err := a.waitOMPCancelAdmission(dispatch.ctx, turn.abortCh); err != nil {
		return err
	}
	if a.omp.loadReplayPending(sessionID) {
		return errOMPLoadReplayPending
	}
	select {
	case a.notifQueue <- notifWork{afterBarrier: func() {
		select {
		case <-dispatch.ready:
			if dispatch.written {
				a.recordPromptTurnStart(sessionID)
				a.emitPromptTurnStarted(sessionID, turn)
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

func qualifiedOMPPromptEvent(turn *promptTurnState, event AgentEvent) AgentEvent {
	if turn != nil && turn.ompDispatch != nil {
		event.PromptGeneration = turn.promptGeneration
		event.DeliverySubmissionID = turn.ompDispatch.submissionID
		event.PromptCounterEpoch = turn.ompDispatch.counterEpoch
		event.OMPPromptOwnerCaptured = true
	}
	return event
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

func (a *Adapter) commitOMPPromptDispatch(turn *promptTurnState, sessionID, pendingContext string, nativeGeneration uint64) error {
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
	dispatch.nativeGeneration = nativeGeneration
	dispatch.pendingContext = pendingContext
	return nil
}

func (a *Adapter) callPromptRPC(ctx context.Context, conn *acp.ClientSideConnection,
	turn *promptTurnState, req acp.PromptRequest,
) (acp.PromptResponse, error) {
	if turn.ompDispatch == nil {
		return conn.Prompt(ctx, req)
	}
	select {
	case a.omp.rpcSlot <- struct{}{}:
	case <-turn.abortCh:
		return acp.PromptResponse{}, errPromptAbandonedAfterCancel
	case <-ctx.Done():
		return acp.PromptResponse{}, ctx.Err()
	case <-a.lifetimeCtx.Done():
		return acp.PromptResponse{}, context.Cause(a.lifetimeCtx)
	}
	defer func() { <-a.omp.rpcSlot }()
	a.promptTurnMu.Lock()
	if turn.ompDispatch.refused {
		a.promptTurnMu.Unlock()
		return acp.PromptResponse{}, errPromptAbandonedAfterCancel
	}
	a.omp.request = turn
	a.promptTurnMu.Unlock()
	defer func() {
		a.promptTurnMu.Lock()
		a.omp.request = nil
		a.promptTurnMu.Unlock()
	}()
	resp, err := conn.Prompt(ctx, req)
	return resp, a.qualifyOMPPromptReply(turn.ompDispatch, resp, err)
}

// Only a reader-qualified reply joined through the SDK's notification
// watermark can settle the prompt. The SDK can decode an empty result as
// a successful zero-value response.
func (a *Adapter) qualifyOMPPromptReply(dispatch *ompPromptDispatch, resp acp.PromptResponse, err error) error {
	if err != nil {
		if _, remote := remotePromptRequestError(err); !remote {
			return err
		}
	}
	dispatch.replyJoined = (err != nil || resp.StopReason != "") && a.omp.readPromptReply(dispatch.wireID)
	if !dispatch.replyJoined {
		return errOMPUnobservedPromptResponse
	}
	return err
}

func (a *Adapter) resolveUnwrittenOMPPrompt(turn *promptTurnState) {
	a.promptTurnMu.Lock()
	turn.ompDispatch.refuseWrite()
	a.promptTurnMu.Unlock()
}

// refuseWrite is guarded by promptTurnMu. Once the writer claims the request,
// only it can release the start marker, after opening the inspection window.
func (d *ompPromptDispatch) refuseWrite() {
	if !d.written && !d.refused {
		d.refused = true
		close(d.ready)
	}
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
	if bytes.Contains(frame, []byte(acp.AgentMethodSessionPrompt)) ||
		bytes.Contains(frame, []byte(acp.AgentMethodSessionLoad)) ||
		bytes.Contains(frame, []byte(acp.AgentMethodSessionResume)) ||
		bytes.Contains(frame, []byte(acp.AgentMethodSessionNew)) {
		var header struct {
			ompWireHeader
			Params ompWireSession
		}
		if json.Unmarshal(frame, &header) == nil {
			switch header.Method {
			case acp.AgentMethodSessionPrompt:
				if err := w.adapter.startOMPPromptWrite(header.requestID()); err != nil {
					return 0, err
				}
			case acp.AgentMethodSessionLoad:
				w.adapter.omp.noteLoadWrite(header.Params.SessionID, header.requestID())
			case acp.AgentMethodSessionResume:
				w.adapter.omp.noteResumeWrite(header.Params.SessionID, header.requestID())
			case acp.AgentMethodSessionNew:
				w.adapter.omp.noteNewSessionWrite(header.requestID())
			}
		}
	}
	return w.Writer.Write(frame)
}

func (a *Adapter) startOMPPromptWrite(id uint64) error {
	a.promptTurnMu.Lock()
	turn := a.omp.request
	if turn == nil {
		a.promptTurnMu.Unlock()
		return errPromptAbandonedAfterCancel
	}
	dispatch := turn.ompDispatch
	if dispatch.refused || dispatch.ctx.Err() != nil || a.lifetimeCtx.Err() != nil {
		a.promptTurnMu.Unlock()
		return errPromptAbandonedAfterCancel
	}
	if a.omp.loadReplayPending(dispatch.sessionID) {
		dispatch.writeError = errOMPLoadReplayPending
		dispatch.refuseWrite()
		a.promptTurnMu.Unlock()
		return errOMPLoadReplayPending
	}
	if !a.openOMPPromptWrite(turn, id) {
		dispatch.writeError = errPromptAbandonedAfterCancel
		dispatch.refuseWrite()
		a.promptTurnMu.Unlock()
		return errPromptAbandonedAfterCancel
	}
	dispatch.written, dispatch.wireID = true, id
	a.promptTurnMu.Unlock()
	a.consumeOMPPendingContext(dispatch)
	a.recordPromptDispatchTime(dispatch.sessionID)
	close(dispatch.ready)
	return nil
}

// Hold the accepted native identity through opening the reader's prompt window.
// The binding barrier either retires this exact wire request or precedes it.
func (a *Adapter) openOMPPromptWrite(turn *promptTurnState, id uint64) bool {
	dispatch := turn.ompDispatch
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.closed || a.sessionID != dispatch.sessionID || a.nativeGeneration != dispatch.nativeGeneration {
		return false
	}
	a.ompPromptOpened(dispatch.sessionID, ompLaunchRef{
		SubmissionID: dispatch.submissionID, Generation: turn.promptGeneration, Epoch: dispatch.counterEpoch,
	}, id)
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
	if !dispatch.written {
		dispatch.refuseWrite()
		close(turn.abortCh)
		close(dispatch.cancelWire)
		a.promptTurnMu.Unlock()
		return nil
	}
	a.promptTurnMu.Unlock()

	dispatch.cancelError = conn.Cancel(ctx, acp.CancelNotification{SessionId: acp.SessionId(dispatch.sessionID)})
	close(turn.abortCh)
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
	if err := a.waitForPromptRPCAfterCancel(turn); err != nil {
		return err
	}
	if !dispatch.replyJoined {
		return ErrTurnCancelNotAcknowledged
	}
	return nil
}

// The marker owns its adapter FIFO position before the successor writes. The
// worker defers the sweep itself if the exact tool prefix is still in the SDK
// FIFO; neither prompt control call waits for that prefix to be forwarded.
func (a *Adapter) queueOMPCancelForeground(turn *promptTurnState, tail *ompEvidence, foreground func()) {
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
		case a.notifQueue <- notifWork{afterBarrier: func() {
			if tail != nil && !tail.foregroundDone {
				tail.afterForeground = foreground
				return
			}
			foreground()
		}}:
		case <-a.lifetimeCtx.Done():
		}
	}()
}

func (a *Adapter) finishOMPForeground(receipt *ompEvidence) {
	receipt.item = notifWork{}
	receipt.foregroundDone = true
	if sweep := receipt.afterForeground; sweep != nil {
		receipt.afterForeground = nil
		a.flushShellSnapshot()
		if a.lifetimeCtx.Err() == nil {
			sweep()
		}
	}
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
		if dispatch.writeError != nil {
			return true, dispatch.writeError
		}
		return true, rpcErr
	}
	observed := waitErr == nil && dispatch.replyJoined
	unproven, tail, owns := a.ompPromptClosed(dispatch.wireID, observed, !observed)
	if !owns {
		return true, nil
	}
	dispatch.outputUnproven = unproven
	if dispatch.cancelWire == nil {
		return false, waitErr
	}
	if !observed {
		a.queueOMPCancelForeground(turn, tail, func() { a.cancelActiveToolCallsPreservingHandoff(sessionID, false, turn) })
		return true, errPromptAbandonedAfterCancel
	}
	if rpcErr == nil && resp.StopReason == acp.StopReasonCancelled {
		a.queueOMPCancelForeground(turn, tail, func() {
			a.cancelActiveToolCallsPreservingHandoff(sessionID, false, turn)
			terminal := a.promptCompletionEvent(turn, sessionID, string(resp.StopReason), resp)
			terminal.DeferredPromptCancellation = dispatch.submissionID != ""
			a.sendUpdate(terminal)
		})
		if dispatch.submissionID != "" {
			return true, streams.ErrPromptCancellationTerminalPending
		}
		return true, nil
	}
	return false, waitErr
}
