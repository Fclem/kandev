package process

import (
	"context"
	"errors"
	"time"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/types"
	"go.uber.org/zap"
)

// ErrInspectionTeardownClosing means the exact teardown still owns the
// process or journal. It is not a failed stop or proof of disposal.
var ErrInspectionTeardownClosing = errors.New("inspection teardown is still closing")

type inspectionTeardown struct {
	deadline time.Time
	done     chan struct{}
	err      error
}

// BeginDeliveryStream admits the event transport separately from ordinary
// work. An already admitted stream survives CloseAdmission until journal
// teardown; no new stream can take its place after admission closes.
func (m *Manager) BeginDeliveryStream(parent context.Context) (context.Context, func(), error) {
	m.admissionMu.Lock()
	defer m.admissionMu.Unlock()
	if m.stopping {
		return nil, nil, ErrManagerStopping
	}
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(m.deliveryLifetimeContext(), cancel)
	return ctx, func() { stop(); cancel() }, nil
}

func (m *Manager) deliveryLifetimeContext() context.Context {
	if m.deliveryCtx != nil {
		return m.deliveryCtx
	}
	return m.lifetimeContext()
}

func (m *Manager) stopWithInspectionDrain(ctx context.Context, discard bool) error {
	m.CloseAdmission()
	attempt := m.terminalInspectionTeardown(ctx, discard)
	waitCtx, cancel := context.WithDeadline(ctx, attempt.deadline)
	defer cancel()
	select {
	case <-attempt.done:
		return attempt.err
	case <-waitCtx.Done():
		select {
		case <-attempt.done:
			return attempt.err
		default:
			return ErrInspectionTeardownClosing
		}
	}
}

func (m *Manager) terminalInspectionTeardown(ctx context.Context, discard bool) *inspectionTeardown {
	state := &m.inspection
	state.stopMu.Lock()
	defer state.stopMu.Unlock()
	if attempt := state.stop; attempt != nil {
		select {
		case <-attempt.done:
			if attempt.err == nil {
				return attempt
			}
		default:
			return attempt
		}
	}
	attempt := &inspectionTeardown{deadline: time.Now().Add(types.TeardownDrainBudget), done: make(chan struct{})}
	state.stop = attempt
	go func() {
		defer close(attempt.done)
		drainCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), attempt.deadline)
		defer cancel()
		m.fenceAdapterForTeardown()
		_ = m.WaitForAdmission(context.WithoutCancel(drainCtx))
		if discard {
			m.freezeInspectionProducer()
		}
		attempt.err = m.stopForTeardown(drainCtx, !discard)
	}()
	return attempt
}

// fenceAdapterForTeardown closes the exact adapter before a terminal teardown
// joins its request owners. An owner such as a successful LoadSession can be
// parked on an adapter barrier that ignores request cancellation and only the
// adapter's close releases; joining it first would hold the native reap
// behind a worker blocked on journal I/O. A closed adapter binds nothing late,
// and the stop that follows closes it again idempotently.
func (m *Manager) fenceAdapterForTeardown() {
	if stopping := m.shutdownIntent.Load(); stopping != nil {
		stopping.Store(true)
	}
	if current := m.GetAdapter(); current != nil {
		if err := current.Close(); err != nil {
			m.logger.Debug("failed to close adapter before joining request owners", zap.Error(err))
		}
	}
}

func (m *Manager) drainTerminalInspection(ctx context.Context) {
	m.drainInspection(ctx, true, nil, func(inspectionCheckpoint) {})
}

func (m *Manager) drainInspection(
	ctx context.Context,
	terminal bool,
	source *inspectionSourceEntry,
	onFlushed func(inspectionCheckpoint),
) {
	if !m.inspection.started.Load() || (!terminal && source == nil) {
		onFlushed(inspectionCheckpoint{})
		return
	}
	if terminal {
		m.freezeInspectionProducer()
	}
	state := &m.inspection
	state.passMu.Lock()
	defer state.passMu.Unlock()
	for ctx.Err() == nil {
		changed := state.watchProgress()
		if m.flushInspectionSlots(ctx, terminal, source) {
			break
		}
		select {
		case <-changed:
		case <-ctx.Done():
		}
	}
	target := m.inspectionFlushTarget(ctx)
	onFlushed(target)
	m.waitForInspectionACK(ctx, target)
}

// A restart's original deadline bounds the request, not the proof. Only this
// reaped child's slots may continue under retained (capped) admission.
func (m *Manager) drainRestartInspection(source *inspectionSourceEntry, attempt *guardedStop) {
	ctx := m.lifetimeContext()
	state := &m.inspection
	for ctx.Err() == nil {
		changed := state.watchProgress()
		if target, proven := m.restartInspectionCheckpoint(ctx, source, attempt); proven {
			attempt.publishFlushTarget(target)
			if target.sequence == 0 || m.awaitRestartInspectionACK(ctx, target) {
				attempt.mu.Lock()
				attempt.result.FlushComplete = true
				attempt.mu.Unlock()
			}
			return
		}
		select {
		case <-ctx.Done():
		case <-changed:
		}
	}
	// Terminal teardown canceled the continuation, not the ACK.
	attempt.publishFlushTarget(inspectionCheckpoint{})
}

func (m *Manager) restartInspectionCheckpoint(ctx context.Context, source *inspectionSourceEntry, attempt *guardedStop) (inspectionCheckpoint, bool) {
	attempt.setRestartDrainIO(true)
	defer attempt.setRestartDrainIO(false)
	m.inspection.passMu.Lock()
	defer m.inspection.passMu.Unlock()
	if source != nil && !m.flushInspectionSlots(ctx, false, source) {
		return inspectionCheckpoint{}, false
	}
	store, _, configured, _ := m.deliveryWriteState()
	if !configured {
		return inspectionCheckpoint{}, true
	}
	if store == nil {
		return inspectionCheckpoint{}, false
	}
	stream, err := store.GetStream(ctx, m.DeliveryStreamID())
	switch {
	case errors.Is(err, journal.ErrStreamNotFound):
		return inspectionCheckpoint{}, true
	case err != nil:
		return inspectionCheckpoint{}, false
	case stream.Acknowledged == stream.HighWater:
		return inspectionCheckpoint{}, true
	default:
		return inspectionCheckpoint{streamID: stream.StreamID, sequence: stream.HighWater}, true
	}
}

func (m *Manager) awaitRestartInspectionACK(ctx context.Context, target inspectionCheckpoint) bool {
	for {
		changed := m.inspection.watchProgress()
		if m.inspectionAcknowledged(target) {
			return true
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return false
		}
	}
}

func (m *Manager) freezeInspectionProducer() {
	state := &m.inspection
	state.terminal.Store(true)
	state.mu.Lock()
	sources := append([]*inspectionSourceEntry(nil), state.sources...)
	state.mu.Unlock()
	for _, entry := range sources {
		entry.source.FreezeInspection()
	}
	state.frozen.Store(true)
}

func (m *Manager) inspectionFlushTarget(ctx context.Context) inspectionCheckpoint {
	if ctx.Err() != nil {
		return inspectionCheckpoint{}
	}
	store, err := m.DeliveryJournal()
	if err != nil {
		return inspectionCheckpoint{}
	}
	stream, err := store.GetStream(ctx, m.DeliveryStreamID())
	if err != nil || stream.Acknowledged >= stream.HighWater {
		return inspectionCheckpoint{}
	}
	return inspectionCheckpoint{streamID: stream.StreamID, sequence: stream.HighWater}
}

func (m *Manager) waitForInspectionACK(ctx context.Context, target inspectionCheckpoint) {
	if target.sequence == 0 {
		return
	}
	for {
		changed := m.inspection.watchProgress()
		attachment := m.AttachmentSnapshot()
		if !attachment.Attached || m.inspectionAcknowledged(target) {
			return
		}
		select {
		case <-changed:
		case <-attachment.ChangeCh:
		case <-ctx.Done():
			return
		}
	}
}

func (m *Manager) inspectionAcknowledged(target inspectionCheckpoint) bool {
	state := &m.inspection
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.lastACK.streamID == target.streamID && state.lastACK.sequence >= target.sequence
}

// StopForReplacement permanently stops the producer without sending an
// inspection flush for an owner the backend can no longer admit.
func (m *Manager) StopForReplacement(ctx context.Context) error {
	return m.stopWithInspectionDrain(ctx, true)
}

// AwaitInstanceTeardown waits for the exact owned terminal operation, not for
// a request that may have timed out while bbolt still owns the file.
func (m *Manager) AwaitInstanceTeardown(ctx context.Context) error {
	state := &m.inspection
	state.stopMu.Lock()
	attempt := state.stop
	state.stopMu.Unlock()
	if attempt == nil {
		return nil
	}
	select {
	case <-attempt.done:
		return attempt.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// AbandonInstanceTeardown closes transport only when the process and
// producer are known to have stopped. It does not release the journal.
func (m *Manager) AbandonInstanceTeardown() bool {
	if !m.nativeTeardownReaped() || !m.inspection.frozen.Load() {
		return false
	}
	if m.deliveryCancel != nil {
		m.deliveryCancel()
	}
	return true
}
