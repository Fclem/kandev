package process

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/server/adapter"
	"github.com/kandev/kandev/internal/agentctl/types/deliverylimits"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

const (
	// inspectionOccupancyNoLimit caps unacknowledged inspection bytes when
	// the journal has no logical limit, as in production.
	inspectionOccupancyNoLimit = 4 << 20
	// inspectionRecheckInterval re-offers held slots without an ACK or new
	// traffic, for pressure that an ACK does not release.
	inspectionRecheckInterval = 5 * time.Second
	inspectionCounterEpochCap = 64
	inspectionTitleMarker     = "… [truncated]"
	// inspectionRecordAllowance bounds the journal record fields around an
	// inspection event's encoded payload.
	inspectionRecordAllowance = 1024
)

// appendArbiter owns every journal append of the agentctl instance.
// Foreground appends wait for at most one inspection append already in
// flight; an inspection append starts only when no foreground append waits.
type appendArbiter struct {
	mu        sync.Mutex
	waiting   atomic.Int32
	onRelease func()
}

// foreground takes the append lock for foreground work.
func (a *appendArbiter) foreground() func() {
	a.waiting.Add(1)
	a.mu.Lock()
	a.waiting.Add(-1)
	return a.release
}

// tryInspection takes the append lock only when it is free and no
// foreground append waits.
func (a *appendArbiter) tryInspection() (func(), bool) {
	if a.waiting.Load() > 0 || !a.mu.TryLock() {
		return nil, false
	}
	if a.waiting.Load() > 0 {
		a.mu.Unlock()
		return nil, false
	}
	return a.release, true
}

func (a *appendArbiter) release() {
	a.mu.Unlock()
	if a.onRelease != nil {
		a.onRelease()
	}
}

// inspectionState is the manager-lifetime inspection transport.
type inspectionState struct {
	arbiter     appendArbiter
	attachEpoch atomic.Uint64
	// headroomOK is the physical-margin hint published by the off-lock disk
	// recheck; the journal still enforces its own guard at append.
	headroomOK atomic.Bool

	epochMu    sync.Mutex
	epochs     map[uint64]string
	epochOrder []uint64

	startOnce sync.Once
	wake      chan struct{}

	mu        sync.Mutex
	sources   []*inspectionSourceEntry
	occupancy map[uint64]int
	occupied  int
}

type inspectionSourceEntry struct {
	source  adapter.InspectionSource
	retired bool
	stop    chan struct{}
}

func (s *inspectionState) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// TrackPromptCounterEpoch records the lifecycle counter epoch that qualifies
// a prompt generation.
func (m *Manager) TrackPromptCounterEpoch(promptGeneration uint64, epoch string) {
	if m == nil || promptGeneration == 0 || epoch == "" {
		return
	}
	state := &m.inspection
	state.epochMu.Lock()
	defer state.epochMu.Unlock()
	if state.epochs == nil {
		state.epochs = make(map[uint64]string)
	}
	if _, exists := state.epochs[promptGeneration]; !exists {
		state.epochOrder = append(state.epochOrder, promptGeneration)
	}
	state.epochs[promptGeneration] = epoch
	for len(state.epochOrder) > inspectionCounterEpochCap {
		delete(state.epochs, state.epochOrder[0])
		state.epochOrder = state.epochOrder[1:]
	}
}

// LaunchReference resolves the submission and counter epoch of a prompt
// generation for an inspection launch reference.
func (m *Manager) LaunchReference(promptGeneration uint64) (string, string) {
	state := &m.inspection
	state.epochMu.Lock()
	epoch := state.epochs[promptGeneration]
	state.epochMu.Unlock()
	return m.submissionForGeneration(promptGeneration), epoch
}

// AttachEpoch is the attach epoch current at frame ingress. A new attachment
// that takes stream ownership allocates the next epoch.
func (m *Manager) AttachEpoch() uint64 {
	return m.inspection.attachEpoch.Load()
}

// registerInspectionSource starts delivering an adapter's inspection slots.
func (m *Manager) registerInspectionSource(source adapter.InspectionSource) {
	state := &m.inspection
	state.startOnce.Do(func() {
		state.wake = make(chan struct{}, 1)
		state.arbiter.onRelease = state.signal
		state.headroomOK.Store(true)
		go m.runInspectionWriter()
	})
	source.SetInspectionHost(m)
	entry := &inspectionSourceEntry{source: source, stop: make(chan struct{})}
	state.mu.Lock()
	state.sources = append(state.sources, entry)
	state.mu.Unlock()
	go func() {
		for {
			select {
			case <-source.InspectionWake():
				state.signal()
			case <-entry.stop:
				return
			case <-m.lifetimeContext().Done():
				return
			}
		}
	}()
	state.signal()
}

// reapInspectionSource runs after a verified process exit: it places the
// final projections and keeps the source until every slot is appended,
// whether or not a successor starts.
func (m *Manager) reapInspectionSource(agent adapter.AgentAdapter) {
	source, ok := agent.(adapter.InspectionSource)
	if !ok {
		return
	}
	source.ReapInspection()
	state := &m.inspection
	state.mu.Lock()
	for _, entry := range state.sources {
		if entry.source == source {
			entry.retired = true
		}
	}
	state.mu.Unlock()
	state.signal()
}

// DeliveryAcknowledged releases inspection occupancy at or below an
// acknowledged sequence and re-offers held slots.
func (m *Manager) DeliveryAcknowledged(sequence uint64) {
	state := &m.inspection
	state.mu.Lock()
	for seq, size := range state.occupancy {
		if seq <= sequence {
			state.occupied -= size
			delete(state.occupancy, seq)
		}
	}
	state.mu.Unlock()
	if state.wake != nil {
		state.signal()
	}
}

func (m *Manager) lifetimeContext() context.Context {
	if m.lifetimeCtx == nil {
		return context.Background()
	}
	return m.lifetimeCtx
}

func (m *Manager) runInspectionWriter() {
	state := &m.inspection
	ticker := time.NewTicker(inspectionRecheckInterval)
	defer ticker.Stop()
	m.recheckInspectionHeadroom()
	for {
		m.flushInspection()
		select {
		case <-state.wake:
		case <-ticker.C:
			m.recheckInspectionHeadroom()
		case <-m.lifetimeContext().Done():
			return
		}
	}
}

// recheckInspectionHeadroom samples the disk without the journal's capacity
// mutex and republishes the physical-margin hint, so held slots move once
// headroom returns without an ACK or new traffic.
func (m *Manager) recheckInspectionHeadroom() {
	deliveryJournal, _, configured, _ := m.deliveryWriteState()
	if !configured || deliveryJournal == nil {
		return
	}
	ok, err := deliveryJournal.SampleInspectionHeadroom(m.lifetimeContext())
	if err != nil {
		return
	}
	m.inspection.headroomOK.Store(ok)
}

// flushInspection offers every pending slot in source order. A refused offer
// stays in its slot and ends the pass; the next wake re-offers it.
func (m *Manager) flushInspection() {
	state := &m.inspection
	state.mu.Lock()
	sources := append([]*inspectionSourceEntry(nil), state.sources...)
	state.mu.Unlock()
	for _, entry := range sources {
		for _, offer := range entry.source.InspectionOffers() {
			if !m.appendInspection(offer) {
				return
			}
			entry.source.InspectionCommitted(offer.WorkID, offer.Revision)
		}
		if entry.retired && len(entry.source.InspectionOffers()) == 0 {
			m.removeInspectionSource(entry)
		}
	}
}

func (m *Manager) removeInspectionSource(entry *inspectionSourceEntry) {
	state := &m.inspection
	state.mu.Lock()
	defer state.mu.Unlock()
	for i, candidate := range state.sources {
		if candidate == entry {
			state.sources = append(state.sources[:i], state.sources[i+1:]...)
			close(entry.stop)
			return
		}
	}
}

// appendInspection appends one observation in its own batch. Durable
// delivery admits it only through the arbiter and the inspection occupancy
// cap; legacy delivery forwards it unsequenced without blocking.
func (m *Manager) appendInspection(obs streams.WorkloadRunObservation) bool {
	obs.ProducerID = m.ProcessManagerID()
	event := adapter.AgentEvent{Type: streams.EventTypeBackgroundWorkUpdated, SessionID: obs.NativeSessionID, BackgroundWork: &obs}
	deliveryJournal, eventLimit, configured, _ := m.deliveryWriteState()
	if !configured {
		select {
		case m.updatesCh <- event:
			return true
		default:
			return false
		}
	}
	if deliveryJournal == nil {
		return false
	}
	if eventLimit <= 0 {
		eventLimit = deliverylimits.MaxEventBytes
	}
	eventLimit = min(eventLimit, deliveryJournal.MaxInspectionEventBytes())
	event, size, fits := fitInspectionEvent(event, int(eventLimit))
	if !fits {
		m.logger.Warn("inspection observation cannot fit the journal event limit", zap.String("work_id", obs.WorkID))
		return true
	}
	if !m.inspection.headroomOK.Load() {
		// The off-lock recheck republishes headroom every few seconds.
		return false
	}
	release, ok := m.inspection.arbiter.tryInspection()
	if !ok {
		return false
	}
	defer release()
	if !m.reserveInspectionOccupancy(deliveryJournal.InspectionBudget(deliveryWriterBatchBytes), size) {
		return false
	}
	committed, err := m.persistDeliveryBatchRaw(m.lifetimeContext(), []adapter.AgentEvent{event})
	if err != nil {
		m.releaseInspectionReservation(size)
		m.logger.Debug("inspection append held", zap.String("work_id", obs.WorkID), zap.Error(err))
		return false
	}
	m.recordInspectionOccupancy(committed[0].DeliverySequence, size)
	return true
}

// reserveInspectionOccupancy admits size bytes under the journal's
// inspection budget, or the fixed cap when no logical limit is set. A zero
// budget disables inspection appends for this configuration.
func (m *Manager) reserveInspectionOccupancy(budget int64, size int) bool {
	limit := int64(inspectionOccupancyNoLimit)
	if budget != journal.InspectionBudgetUnlimited {
		limit = budget
	}
	state := &m.inspection
	state.mu.Lock()
	defer state.mu.Unlock()
	if int64(state.occupied+size) > limit {
		return false
	}
	state.occupied += size
	return true
}

func (m *Manager) releaseInspectionReservation(size int) {
	state := &m.inspection
	state.mu.Lock()
	state.occupied -= size
	state.mu.Unlock()
}

// inspectionOccupiedBytes is a lower bound on the committed, unacknowledged
// inspection bytes, which the foreground pressure guard excludes: only the
// encoded payload of each committed event counts, never the allowance for
// record fields or an in-flight reservation, so foreground pressure is never
// under-measured.
func (m *Manager) inspectionOccupiedBytes() int64 {
	state := &m.inspection
	state.mu.Lock()
	defer state.mu.Unlock()
	total := int64(0)
	for _, size := range state.occupancy {
		total += int64(max(0, size-inspectionRecordAllowance))
	}
	return total
}

func (m *Manager) recordInspectionOccupancy(sequence uint64, size int) {
	state := &m.inspection
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.occupancy == nil {
		state.occupancy = make(map[uint64]int)
	}
	state.occupancy[sequence] = size
}

// fitInspectionEvent applies the size fallback: drop the output and mark it
// truncated, then cut the title UTF-8-safely with a visible marker.
func fitInspectionEvent(event adapter.AgentEvent, limit int) (adapter.AgentEvent, int, bool) {
	size := inspectionEventSize(event)
	if size <= limit {
		return event, size, true
	}
	obs := *event.BackgroundWork
	if obs.Output != "" {
		obs.Output = ""
		obs.OutputTruncated = true
	}
	event.BackgroundWork = &obs
	size = inspectionEventSize(event)
	for size > limit && len(obs.Title) > len(inspectionTitleMarker) {
		cut := len(obs.Title) - (size - limit) - len(inspectionTitleMarker)
		if cut < 0 {
			cut = 0
		}
		for cut > 0 && !utf8.RuneStart(obs.Title[cut]) {
			cut--
		}
		obs.Title = obs.Title[:cut] + inspectionTitleMarker
		event.BackgroundWork = &obs
		size = inspectionEventSize(event)
		if cut == 0 {
			break
		}
	}
	return event, size, size <= limit
}

// inspectionEventSize measures the journaled payload as base64, the encoding
// the outer journal record uses.
func inspectionEventSize(event adapter.AgentEvent) int {
	payload, err := json.Marshal(event)
	if err != nil {
		return int(^uint(0) >> 1)
	}
	return 4*((len(payload)+2)/3) + inspectionRecordAllowance
}
