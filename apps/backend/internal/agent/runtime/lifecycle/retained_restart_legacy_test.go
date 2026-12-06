package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/server/process"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/stretchr/testify/require"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview37LegacyDurableHelperMayStillRestart(t *testing.T) {
	for _, tc := range []struct {
		name          string
		inventoryCode int
		supportsStop  bool
		wrongProducer bool
		noDescriptor  bool
		wantStop      bool
	}{
		{name: "exact integrated base", inventoryCode: http.StatusNotFound, wantStop: true},
		{name: "supporting hidden route", inventoryCode: http.StatusNotFound, supportsStop: true},
		{name: "different owner", inventoryCode: http.StatusNotFound, wrongProducer: true},
		{name: "no exact descriptor", inventoryCode: http.StatusNotFound, noDescriptor: true},
		{name: "inventory unavailable", inventoryCode: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const producer = "producer-A"
			var legacyStops atomic.Int32
			descriptor := journal.RecoveryDescriptor{
				StorageCapability: journal.StorageCapability{Version: journal.CurrentProtocolVersion, Durable: true},
				ProcessManagerID:  producer, SessionID: crashSessionID, IncarnationID: crashIncarnation,
				HarnessGeneration: 1, StreamID: crashStreamID,
			}
			if tc.wrongProducer {
				descriptor.ProcessManagerID = "producer-B"
			}
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer review37-token" || r.Header.Get("X-Instance-ID") != "execution" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				switch r.URL.Path {
				case "/api/v1/agent/teardown":
					w.WriteHeader(tc.inventoryCode)
				case "/api/v1/agent/delivery":
					if tc.noDescriptor {
						http.NotFound(w, r)
						return
					}
					_ = json.NewEncoder(w).Encode(descriptor)
				case "/api/v1/status":
					status := map[string]any{"agent_status": "running", "process_info": map[string]any{"pid": 101, "status": "running"}}
					if tc.supportsStop {
						status["guarded_stop"] = true
					}
					_ = json.NewEncoder(w).Encode(status)
				case "/api/v1/stop":
					legacyStops.Add(1)
					_, _ = w.Write([]byte(`{"success":true}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(peer.Close)
			host, rawPort, err := net.SplitHostPort(peer.Listener.Addr().String())
			require.NoError(t, err)
			port, err := strconv.Atoi(rawPort)
			require.NoError(t, err)
			client := agentctl.NewClient(host, port, newTestLogger(),
				agentctl.WithExecutionID("execution"), agentctl.WithAuthToken("review37-token"))
			t.Cleanup(client.Close)
			execution := attachCrashExecution(client)
			execution.setMetadataValue(metadataAgentctlProducerID, producer)
			err = newTestManager(t).stopAgentProcessForRestart(t.Context(), execution, client)
			if tc.wantStop {
				require.NoError(t, err)
				require.EqualValues(t, 1, legacyStops.Load())
			} else {
				require.Error(t, err)
				require.Zero(t, legacyStops.Load())
			}
		})
	}
}

func TestReview38GuardedOnlyHelperDeclinesBeforeReaping(t *testing.T) {
	var dispatched atomic.Int32
	var peer *review36RestartPeer
	peer = newReview36RestartPeer(t, true, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/agent/teardown":
				inventory := peer.process.TeardownInventory()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"producer_id": inventory.ProducerID, "child_generation": inventory.ChildGeneration,
					"guarded_dispose": true,
				})
				return
			case "/api/v1/agent/teardown/stop":
				dispatched.Add(1)
				// Former helpers decoded the same route without the restart flag.
				var old struct {
					AttemptID       string               `json:"attempt_id"`
					ProducerID      string               `json:"producer_id"`
					ChildGeneration uint64               `json:"child_generation"`
					Intent          types.TeardownIntent `json:"intent"`
				}
				if err := json.NewDecoder(r.Body).Decode(&old); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				payload, _ := json.Marshal(old)
				r.Body = io.NopCloser(bytes.NewReader(payload))
			}
			next.ServeHTTP(w, r)
		})
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	manager, execution, repo := startReview37RestartExecution(t, ctx, peer)
	require.Error(t, manager.RestartAgentProcess(ctx, execution.ID))
	require.Zero(t, dispatched.Load(), "a guarded-only decoder must never receive restart intent")
	require.Zero(t, peer.legacyStops.Load())
	require.Equal(t, process.StatusRunning, peer.process.Status())
	row, err := repo.GetExecutorRunningBySessionID(ctx, execution.SessionID)
	require.NoError(t, err)
	require.False(t, hasRetainedRestart(row))
}
