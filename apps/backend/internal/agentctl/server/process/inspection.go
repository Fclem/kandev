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

// appendArbiter orders inspection and foreground journal attempts, including
// explicit settlement. A capacity retry waits without owning the arbiter.
// Inspection starts only when no foreground attempt owns or waits for it.
type appendArbiter struct {
	mu      sync.Mutex
	waiting atomic.Int32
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
	started   atomic.Bool

	// passMu serializes automatic offers with the terminal flush without
	// holding the state lock across storage I/O.
	passMu   sync.Mutex
	frozen   atomic.Bool
	terminal atomic.Bool

	mu        sync.Mutex
	sources   []*inspectionSourceEntry
	occupancy map[inspectionCheckpoint]int
	occupied  int
	lastACK   inspectionCheckpoint
	changed   chan struct{}

	stopMu sync.Mutex
	stop   *inspectionTeardown
}

type inspectionSourceEntry struct {
	source   adapter.InspectionSource
	retired  bool
	reapOnce sync.Once
	stop     chan struct{}
}

type inspectionCheckpoint struct {
	streamID string
	sequence uint64
}

func (s *inspectionState) signalProgress() {
	s.mu.Lock()
	wake := s.wake
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
	s.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
}

func (s *inspectionState) watchProgress() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.changed == nil {
		s.changed = make(chan struct{})
	}
	return s.changed
}

func (m *Manager) acquireForegroundAppend() func() {
	release := m.inspection.arbiter.foreground()
	return func() {
		release()
		if m.inspection.started.Load() {
			m.inspection.signalProgress()
		}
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
	return m.submissionForGeneration(promptGeneration), m.promptCounterEpoch(promptGeneration)
}

func (m *Manager) promptCounterEpoch(generation uint64) string {
	state := &m.inspection
	state.epochMu.Lock()
	defer state.epochMu.Unlock()
	return state.epochs[generation]
}

// AttachEpoch is the attach epoch current at frame ingress. A new attachment
// that takes stream ownership allocates the next epoch.
func (m *Manager) AttachEpoch() uint64 {
	return m.inspection.attachEpoch.Load()
}

// registerInspectionSource starts delivering an adapter's inspection slots.
func (m *Manager) registerInspectionSource(source adapter.InspectionSource) {
	wake := source.InspectionWake()
	if wake == nil {
		return
	}
	state := &m.inspection
	state.startOnce.Do(func() {
		state.mu.Lock()
		state.wake = make(chan struct{}, 1)
		state.mu.Unlock()
		state.headroomOK.Store(true)
		state.started.Store(true)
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
			case <-wake:
				state.signalProgress()
			case <-entry.stop:
				return
			case <-m.deliveryLifetimeContext().Done():
				return
			}
		}
	}()
	state.signalProgress()
}

// reapInspectionSource runs after a verified process exit: it places the
// final projections and keeps the source until every slot is appended,
// whether or not a successor starts.
func (m *Manager) reapInspectionSource(agent adapter.AgentAdapter) {
	source, ok := agent.(adapter.InspectionSource)
	if !ok {
		return
	}
	entry := m.inspectionEntry(source)
	if entry == nil {
		return
	}
	entry.reapOnce.Do(func() {
		entry.source.ReapInspection()
		m.inspection.mu.Lock()
		entry.retired = true
		m.inspection.mu.Unlock()
		m.inspection.signalProgress()
	})
}

func (m *Manager) inspectionEntry(source adapter.InspectionSource) *inspectionSourceEntry {
	state := &m.inspection
	state.mu.Lock()
	defer state.mu.Unlock()
	for _, entry := range state.sources {
		if entry.source == source {
			return entry
		}
	}
	return nil
}

// DeliveryAcknowledged releases inspection occupancy at or below an
// acknowledged sequence and re-offers held slots.
func (m *Manager) DeliveryAcknowledged(streamID string, sequence uint64) {
	if streamID != m.DeliveryStreamID() {
		return
	}
	state := &m.inspection
	state.mu.Lock()
	if state.lastACK.streamID != streamID || state.lastACK.sequence < sequence {
		state.lastACK = inspectionCheckpoint{streamID: streamID, sequence: sequence}
	}
	for checkpoint, size := range state.occupancy {
		if checkpoint.streamID == streamID && checkpoint.sequence <= sequence {
			state.occupied -= size
			delete(state.occupancy, checkpoint)
		}
	}
	state.mu.Unlock()
	state.signalProgress()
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
			state.signalProgress()
		case <-m.deliveryLifetimeContext().Done():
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
	ok, err := deliveryJournal.SampleInspectionHeadroom(m.deliveryLifetimeContext())
	if err != nil {
		return
	}
	m.inspection.headroomOK.Store(ok)
}

// flushInspection offers every pending slot in source order. A refused offer
// stays in its slot and ends the pass; the next wake re-offers it.
func (m *Manager) flushInspection() {
	state := &m.inspection
	if state.terminal.Load() {
		return
	}
	state.passMu.Lock()
	defer state.passMu.Unlock()
	if !state.terminal.Load() {
		m.flushInspectionSlots(m.deliveryLifetimeContext(), false, nil)
	}
}

func (m *Manager) flushInspectionSlots(ctx context.Context, terminal bool, only *inspectionSourceEntry) bool {
	state := &m.inspection
	var sources []*inspectionSourceEntry
	if only != nil {
		sources = []*inspectionSourceEntry{only}
	} else {
		state.mu.Lock()
		sources = append(sources, state.sources...)
		state.mu.Unlock()
	}
	for _, entry := range sources {
		for _, offer := range entry.source.InspectionOffers() {
			if ctx.Err() != nil || (!terminal && state.terminal.Load()) || !m.appendInspection(ctx, offer, terminal) {
				return false
			}
			entry.source.InspectionCommitted(offer.WorkID, offer.Revision)
		}
		state.mu.Lock()
		retired := entry.retired
		state.mu.Unlock()
		if retired && len(entry.source.InspectionOffers()) == 0 {
			m.removeInspectionSource(entry)
		}
	}
	return true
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
func (m *Manager) appendInspection(ctx context.Context, obs streams.WorkloadRunObservation, terminal bool) bool {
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
	occupancyLimit := inspectionOccupancyLimit(deliveryJournal.InspectionBudget(deliveryWriterBatchBytes))
	event, size, fits := fitInspectionEvent(event, inspectionSizeLimits(deliveryJournal, eventLimit, occupancyLimit))
	if !fits {
		m.logger.Warn("inspection observation cannot fit the journal size ceiling", zap.String("work_id", obs.WorkID))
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
	if !terminal && !m.reserveInspectionOccupancy(occupancyLimit, size) {
		return false
	}
	committed, err := m.persistDeliveryBatchRaw(ctx, []adapter.AgentEvent{event})
	if err != nil {
		if !terminal {
			m.releaseInspectionReservation(size)
		}
		m.logger.Debug("inspection append held", zap.String("work_id", obs.WorkID), zap.Error(err))
		return false
	}
	if !terminal {
		m.recordInspectionOccupancy(committed[0].DeliveryStreamID, committed[0].DeliverySequence, size)
	}
	return true
}

// inspectionOccupancyLimit is the cap on unacknowledged inspection bytes: the
// journal's inspection budget, or the fixed cap when no logical limit is set.
// A zero budget disables inspection appends for this configuration.
func inspectionOccupancyLimit(budget int64) int64 {
	if budget == journal.InspectionBudgetUnlimited {
		return inspectionOccupancyNoLimit
	}
	return budget
}

// inspectionLimits bounds one inspection event. payload bounds its JSON
// payload by the journal's event limit; record bounds its encoded outer
// record by the single-item replay page and the occupancy room of an empty
// journal. An event within both can always be appended once older inspection
// records are acknowledged.
type inspectionLimits struct {
	payload, record int
}

func inspectionSizeLimits(deliveryJournal *journal.Journal, eventLimit, occupancyLimit int64) inspectionLimits {
	if eventLimit <= 0 {
		eventLimit = deliverylimits.MaxEventBytes
	}
	return inspectionLimits{
		payload: int(min(eventLimit, deliveryJournal.MaxEventBytes())),
		record:  int(min(deliveryJournal.InspectionReplayRecordBytes(), occupancyLimit)),
	}
}

// reserveInspectionOccupancy admits size bytes under limit.
func (m *Manager) reserveInspectionOccupancy(limit int64, size int) bool {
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

func (m *Manager) recordInspectionOccupancy(streamID string, sequence uint64, size int) {
	state := &m.inspection
	state.mu.Lock()
	defer state.mu.Unlock()
	if streamID == state.lastACK.streamID && sequence <= state.lastACK.sequence {
		state.occupied -= size
		return
	}
	if state.occupancy == nil {
		state.occupancy = make(map[inspectionCheckpoint]int)
	}
	state.occupancy[inspectionCheckpoint{streamID: streamID, sequence: sequence}] = size
}

// fitInspectionEvent applies the size fallback: drop the output and mark it
// truncated, then cut the title UTF-8-safely with a visible marker. It
// returns the encoded record size.
func fitInspectionEvent(event adapter.AgentEvent, limits inspectionLimits) (adapter.AgentEvent, int, bool) {
	size := measureInspectionEvent(event)
	if size.within(limits) {
		return event, size.record, true
	}
	obs := *event.BackgroundWork
	// The fallback is cumulative: an event over a limit never carries
	// output, and its flag stays set when the title is cut as well.
	obs.Output = ""
	obs.OutputTruncated = true
	event.BackgroundWork = &obs
	size = measureInspectionEvent(event)
	for !size.within(limits) && len(obs.Title) > len(inspectionTitleMarker) {
		cut := max(0, len(obs.Title)-size.overshoot(limits)-len(inspectionTitleMarker))
		for cut > 0 && !utf8.RuneStart(obs.Title[cut]) {
			cut--
		}
		obs.Title = obs.Title[:cut] + inspectionTitleMarker
		event.BackgroundWork = &obs
		size = measureInspectionEvent(event)
		if cut == 0 {
			break
		}
	}
	return event, size.record, size.within(limits)
}

// inspectionSize is an event's JSON payload length and the size of the outer
// journal record that carries it base64-encoded.
type inspectionSize struct {
	payload, record int
}

func measureInspectionEvent(event adapter.AgentEvent) inspectionSize {
	payload, err := json.Marshal(event)
	if err != nil {
		return inspectionSize{payload: int(^uint(0) >> 1), record: int(^uint(0) >> 1)}
	}
	return inspectionSize{payload: len(payload), record: 4*((len(payload)+2)/3) + inspectionRecordAllowance}
}

func (s inspectionSize) within(limits inspectionLimits) bool {
	return s.payload <= limits.payload && s.record <= limits.record
}

// overshoot is the payload bytes to remove so the event fits both limits; a
// payload byte costs 4/3 of a byte in the encoded record.
func (s inspectionSize) overshoot(limits inspectionLimits) int {
	return max(s.payload-limits.payload, (3*(s.record-limits.record)+3)/4, 1)
}
