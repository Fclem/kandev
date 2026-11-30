package process

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/server/adapter"
)

// cancelledTailCase fills one logical limit, admits the active submission, and
// returns a manager whose real writer is ready. The ACK stays withheld.
func cancelledTailManager(t *testing.T, cfg journal.Config) (*Manager, *journal.Journal) {
	t.Helper()
	m, original := pressureTestManager(t)
	if err := original.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.Path = filepath.Join(t.TempDir(), "limited")
	// The terminal reserve is capped at a tenth of each limit, so the limits
	// are large enough for a terminal with its submission record.
	cfg.MaxEventBytes, cfg.ReserveBytes = 2048, 3072
	j, err := journal.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	m.deliveryJournal = j
	m.adapter = &pressureCancelAdapter{stubAdapter: &stubAdapter{}, cancelled: make(chan struct{}, 4)}
	if _, err := m.AdmitDeliverySubmission(context.Background(), journal.Submission{
		ID: "active", SessionID: "session", IncarnationID: "session", HarnessGeneration: 1, Hash: "hash", Payload: []byte("prompt"),
	}); err != nil {
		t.Fatal(err)
	}
	m.deliveryActiveID = "active"
	fillToLogicalLimit(t, j)
	return m, j
}

func fillToLogicalLimit(t *testing.T, j *journal.Journal) {
	t.Helper()
	for {
		_, err := j.Append(context.Background(), journal.Event{SessionID: "session", IncarnationID: "session", HarnessGeneration: 1,
			StreamID: "session", Type: adapter.EventTypeMessageChunk, Payload: make([]byte, 400)})
		if errors.Is(err, journal.ErrStreamFull) || errors.Is(err, journal.ErrJournalFull) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

var cancelledTailLimits = map[string]journal.Config{
	"stream limit":  {MaxStreamBytes: 32 << 10},
	"journal limit": {MaxJournalBytes: 32 << 10},
}

func activeChunk() adapter.AgentEvent {
	return adapter.AgentEvent{Type: adapter.EventTypeMessageChunk, Text: strings.Repeat("x", 400), DeliverySubmissionID: "active"}
}

func activeTerminal() adapter.AgentEvent {
	return adapter.AgentEvent{Type: adapter.EventTypeComplete, DeliverySubmissionID: "active"}
}

func requireTerminalRetained(t *testing.T, j *journal.Journal) {
	t.Helper()
	retained, err := j.GetSubmission(context.Background(), "active")
	if err != nil || !retained.TerminalEventRetained {
		t.Fatalf("submission = %+v, %v; want its terminal retained without an ACK", retained, err)
	}
}

// A refused nonterminal of a pressure-cancelled submission returns a typed
// refusal instead of waiting for an ACK, so the terminal behind it commits
// alone through the real writer.
func TestPressureCancelledTailRefusedSoTerminalBehindCommits(t *testing.T) {
	for name, cfg := range cancelledTailLimits {
		t.Run(name, func(t *testing.T) {
			m, j := cancelledTailManager(t, cfg)
			done := make(chan error, 1)
			go func() {
				_, err := m.persistDeliveryEvent(activeChunk())
				done <- err
			}()
			select {
			case err := <-done:
				if !errors.Is(err, errDeliveryCancelledTail) {
					t.Fatalf("refused tail error = %v, want errDeliveryCancelledTail", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the cancelled submission's nonterminal waited for an ACK")
			}
			requireCommitsWithoutACK(t, m, activeTerminal())
			requireTerminalRetained(t, j)
		})
	}
}

func requireCommitsWithoutACK(t *testing.T, m *Manager, update adapter.AgentEvent) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := m.persistDeliveryEvent(update)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("terminal behind the refused tail: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the terminal waited for an ACK")
	}
}

// A mixed batch of the cancelled submission splits: its nonterminal is refused
// and its terminal commits by itself, using the terminal reserve.
func TestPressureCancelledMixedBatchCommitsTerminalAlone(t *testing.T) {
	for name, cfg := range cancelledTailLimits {
		t.Run(name, func(t *testing.T) {
			m, j := cancelledTailManager(t, cfg)
			if err := m.refreshDeliveryPressure(context.Background(), j, "active"); err != nil {
				t.Fatal(err)
			}
			writer := newDeliveryEventWriter(m)
			t.Cleanup(writer.close)
			chunk := deliveryWriteRequest{update: activeChunk(), result: make(chan deliveryWriteResult, 1)}
			terminal := deliveryWriteRequest{update: activeTerminal(), result: make(chan deliveryWriteResult, 1)}
			committed := make(chan struct{})
			go func() {
				writer.commit([]deliveryWriteRequest{chunk, terminal})
				close(committed)
			}()
			select {
			case <-committed:
			case <-time.After(5 * time.Second):
				t.Fatal("the mixed batch waited for an ACK")
			}
			if result := <-chunk.result; !errors.Is(result.err, errDeliveryCancelledTail) {
				t.Fatalf("nonterminal result = %v, want errDeliveryCancelledTail", result.err)
			}
			if result := <-terminal.result; result.err != nil || result.update.DeliverySequence == 0 {
				t.Fatalf("terminal result = %+v, want committed", result)
			}
			requireTerminalRetained(t, j)
		})
	}
}
