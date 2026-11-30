package journal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/server/api"
	"github.com/kandev/kandev/internal/agentctl/server/config"
	"github.com/kandev/kandev/internal/agentctl/server/process"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/common/logger"
	"github.com/kandev/kandev/pkg/agent"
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
		AuthToken:                 forceToken,
		DeliveryHarnessGeneration: 1, DurableJournalPath: filepath.Join(root, "delivery.bbolt"),
	}
	configureRemapChild(t, cfg)
	manager := process.NewManager(cfg, log)
	store, err := manager.DeliveryJournal()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		require.NoError(t, manager.StopForTeardown(stopCtx))
	})
	require.NoError(t, manager.Start(ctx))
	require.NotZero(t, manager.ProcessGeneration())
	require.Equal(t, process.StatusRunning, manager.Status())
	mux := http.NewServeMux()
	mux.Handle("/", api.NewServer(cfg, manager, nil, nil, log).Router())
	mux.HandleFunc("GET /api/v1/instances/"+forceExecutionID, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+forceToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(agentctl.InstanceInfo{
			ID: forceExecutionID, SessionID: forceSessionID, TaskID: forceTaskID,
			Port: 41001, TeardownInventory: manager.TeardownInventory(),
		})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	host, portString, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portString)
	require.NoError(t, err)
	client := agentctl.NewClient(host, port, log, agentctl.WithAuthToken(forceToken))
	t.Cleanup(client.Close)
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/v1/agent/stream?inspection_attach=1"
	conn, handshake, err := websocket.DefaultDialer.Dial(wsURL, http.Header{
		journal.DeliveryProtocolHeader: {"2"}, "Authorization": {"Bearer " + forceToken},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.Equal(t, "1", handshake.Header.Get(streams.InspectionAttachHeader))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	var hello streams.InspectionAttach
	require.NoError(t, conn.ReadJSON(&hello))
	require.Equal(t, manager.ProcessManagerID(), hello.ProducerID)
	require.NotZero(t, hello.Epoch)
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
	result, err := client.StopGuarded(ctx, request)
	require.NoError(t, err)
	if !result.Reaped {
		stack := make([]byte, 256<<10)
		t.Fatalf("guarded stop did not reap the child before closing: %+v\n%s", result, stack[:runtime.Stack(stack, true)])
	}
	require.Equal(t, request, result.TeardownRequest)
	require.Eventually(t, func() bool {
		inventory, err := client.GetTeardownInventory(ctx)
		if err != nil {
			return false
		}
		return len(inventory.TeardownAttempts) == 1 && inventory.TeardownAttempts[0].State == types.TeardownClosing
	}, types.TeardownDrainBudget+time.Second, 10*time.Millisecond)
	var waitForDisposal func()
	if intent == types.TeardownTerminal {
		waitForDisposal = startGuardedForceOwner(t, log, request, portString)
	}
	if intent == types.TeardownRetained {
		require.Eventually(t, func() bool {
			inventory, err := client.GetTeardownInventory(ctx)
			return err == nil && len(inventory.TeardownAttempts) == 1 &&
				inventory.JournalIOStalled && inventory.TeardownAttempts[0].State == types.TeardownRetainedState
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
		inventory, err := client.GetTeardownInventory(ctx)
		return err == nil && len(inventory.TeardownAttempts) == 1 &&
			!inventory.JournalIOStalled && inventory.TeardownAttempts[0].State == types.TeardownRetainedState
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	var event streams.AgentEvent
	require.NoError(t, conn.ReadJSON(&event))
	require.Equal(t, cfg.DeliveryStreamID, event.DeliveryStreamID)
	require.EqualValues(t, 1, event.DeliverySequence, "the actual append must cross the negotiated stream")
	require.NoError(t, client.AcknowledgeDelivery(ctx, event.DeliveryStreamID, event.DeliverySequence))
	descriptor, err := store.GetStream(ctx, cfg.DeliveryStreamID)
	require.NoError(t, err)
	require.Equal(t, event.DeliverySequence, descriptor.Acknowledged)
	if waitForDisposal != nil {
		waitForDisposal()
	}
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

func configureRemapChild(t *testing.T, cfg *config.InstanceConfig) {
	t.Helper()
	home := t.TempDir()
	cfg.AgentType, cfg.Protocol = "omp-acp", agent.ProtocolACP
	cfg.AgentEnv = []string{"HOME=" + home, "XDG_CACHE_HOME=" + filepath.Join(home, "cache"), "PATH=" + os.Getenv("PATH")}
	if binary := os.Getenv("KANDEV_TEST_OMP_BINARY"); binary != "" {
		cfg.AgentArgs = []string{binary, "acp"}
		return
	}
	binary, err := os.Executable()
	require.NoError(t, err)
	cfg.AgentArgs = []string{binary, "-test.run=^TestGuardedRemapChildProcess$"}
	cfg.AgentEnv = append(cfg.AgentEnv, "KANDEV_TEST_REMAP_CHILD=1")
}

func TestGuardedRemapChildProcess(t *testing.T) {
	if os.Getenv("KANDEV_TEST_REMAP_CHILD") != "1" {
		return
	}
	_, err := io.Copy(io.Discard, os.Stdin)
	require.NoError(t, err)
}
