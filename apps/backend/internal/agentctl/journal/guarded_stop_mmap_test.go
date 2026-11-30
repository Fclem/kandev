package journal_test

import (
	"bytes"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/server/config"
	"github.com/kandev/kandev/internal/agentctl/server/process"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/common/logger"
)

func TestGuardedStopDuringBoltRemap(t *testing.T) {
	for _, intent := range []types.TeardownIntent{types.TeardownRetained, types.TeardownTerminal} {
		t.Run(string(intent), func(t *testing.T) {
			testGuardedStopDuringBoltRemap(t, intent)
		})
	}
}

func testGuardedStopDuringBoltRemap(t *testing.T, intent types.TeardownIntent) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	log, err := logger.NewLogger(logger.LoggingConfig{Level: "error", Format: "json"})
	require.NoError(t, err)
	cfg := &config.InstanceConfig{
		WorkDir: root, SessionID: "session", DeliveryStreamID: "stream", DeliveryIncarnationID: "incarnation",
		DeliveryHarnessGeneration: 1, DurableJournalPath: filepath.Join(root, "delivery.bbolt"),
	}
	manager := process.NewManager(cfg, log)
	store, err := manager.DeliveryJournal()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	rollback, err := journal.HoldReadTransactionForTest(store)
	require.NoError(t, err)
	unpin := sync.OnceFunc(func() { require.NoError(t, rollback()) })
	t.Cleanup(unpin)

	appended := make(chan struct{})
	go func() {
		defer close(appended)
		manager.SendErrorEvent(strings.Repeat("x", 128<<10), 1)
	}()
	if !waitForBoltRemap() {
		stack := make([]byte, 256<<10)
		t.Fatalf("journal writer did not reach bbolt mmap:\n%s", stack[:runtime.Stack(stack, true)])
	}
	request := types.TeardownRequest{
		AttemptID: "mmap-stop", ProducerID: manager.ProcessManagerID(), Intent: intent, ChildGeneration: manager.ProcessGeneration(),
	}
	result, err := manager.GuardedStop(ctx, request)
	require.NoError(t, err)
	require.True(t, result.Reaped)
	require.Equal(t, request, result.TeardownRequest)
	require.Eventually(t, func() bool {
		inventory := manager.TeardownInventory()
		return len(inventory.TeardownAttempts) == 1 && inventory.TeardownAttempts[0].State == types.TeardownClosing
	}, types.TeardownDrainBudget+time.Second, 10*time.Millisecond)
	if intent == types.TeardownRetained {
		require.Eventually(t, func() bool {
			inventory := manager.TeardownInventory()
			return inventory.JournalIOStalled && inventory.TeardownAttempts[0].State == types.TeardownRetainedState
		}, types.TeardownHardLimit, 50*time.Millisecond)
	}
	select {
	case <-appended:
		t.Fatal("teardown released the in-flight writer while the mmap reader still pinned it")
	default:
	}
	unpin()
	select {
	case <-appended:
	case <-time.After(5 * time.Second):
		t.Fatal("releasing the read transaction did not unblock the writer")
	}
	require.Eventually(t, func() bool {
		inventory := manager.TeardownInventory()
		return !inventory.JournalIOStalled && inventory.TeardownAttempts[0].State == types.TeardownRetainedState
	}, 5*time.Second, 10*time.Millisecond)
	rows, _, err := store.Replay(ctx, "stream", 0, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1, "the actual bbolt append must complete before releasing the stop attempt")
}

func waitForBoltRemap() bool {
	stack := make([]byte, 256<<10)
	deadline := time.After(5 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline:
			return false
		case <-ticker.C:
			for _, goroutine := range bytes.Split(stack[:runtime.Stack(stack, true)], []byte("\n\n")) {
				if bytes.Contains(goroutine, []byte("go.etcd.io/bbolt.(*DB).mmap(")) {
					return true
				}
			}
		}
	}
}
