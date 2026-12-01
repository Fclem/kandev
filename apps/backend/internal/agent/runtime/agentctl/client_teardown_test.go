package client

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types"
)

func TestGuardedDisposalDistinguishesTargetMismatchFromUncertainReply(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		status       int
		mismatch     bool
	}{
		{"mismatched producer", types.TeardownTargetMismatch, http.StatusConflict, true},
		{"another disposal pending", "manager stopping", http.StatusConflict, false},
		{"missing route", "not found", http.StatusNotFound, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/v1/instances/instance/dispose", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": tc.reason})
			})
			mux.HandleFunc("GET /api/v1/instances", func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(ControlInventory{GuardedDispose: true})
			})
			peer := httptest.NewServer(mux)
			t.Cleanup(peer.Close)
			address, err := url.Parse(peer.URL)
			require.NoError(t, err)
			port, err := strconv.Atoi(address.Port())
			require.NoError(t, err)
			client := NewControlClient(address.Hostname(), port, newTestLogger())
			t.Cleanup(client.Close)
			result, err := client.DisposeGuarded(t.Context(), "instance", types.TeardownRequest{
				AttemptID: "attempt", ProducerID: "producer", Intent: types.TeardownDrain,
			})
			require.Error(t, err)
			require.Empty(t, result.State, "an unverified disposition must not complete the attempt")
			if tc.mismatch {
				require.ErrorIs(t, err, ErrTeardownTargetMismatch)
			} else {
				require.NotErrorIs(t, err, ErrTeardownTargetMismatch)
			}
		})
	}
}
