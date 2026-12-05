package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

func TestDeliveryCancelAPIRepairsUnretainedCompletion(t *testing.T) {
	ctx := t.Context()
	server, manager, store := newDurableDeliveryTestServer(t)
	session, incarnation, generation := manager.DeliverySubmissionIdentity()
	stream := manager.DeliveryStreamID()
	_, err := store.PutSubmission(ctx, journal.Submission{ID: "cancelled-prompt", Hash: "immutable", StreamID: stream,
		SessionID: session, IncarnationID: incarnation, HarnessGeneration: generation, State: journal.SubmissionCompleted})
	require.NoError(t, err)
	require.True(t, manager.DeliveryCapability().Unresolved)

	for range 2 {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/submissions/cancelled-prompt/cancel", nil)
		req.Header.Set(journal.DeliveryProtocolHeader, "2")
		response := httptest.NewRecorder()
		server.Router().ServeHTTP(response, req)
		require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/agent/delivery/stream?stream_id="+stream, nil)
	req.Header.Set(journal.DeliveryProtocolHeader, "2")
	response := httptest.NewRecorder()
	server.Router().ServeHTTP(response, req)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var page struct{ Events []journal.Event }
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
	require.Len(t, page.Events, 1)
	require.True(t, page.Events[0].Terminal)
	require.Equal(t, "cancelled-prompt", page.Events[0].SubmissionID)
	var terminal streams.AgentEvent
	require.NoError(t, json.Unmarshal(page.Events[0].Payload, &terminal))
	require.Equal(t, "cancelled", terminal.Data["stop_reason"])
	require.False(t, manager.DeliveryCapability().Unresolved)
}
