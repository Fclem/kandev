package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kandev/kandev/internal/agentctl/types"
)

func TestGuardedStopRefusesForeignProducerAndSealedAttempt(t *testing.T) {
	server := newTestServer(t)
	t.Cleanup(server.procMgr.CloseAdmission)
	post := func(path string, attempt types.TeardownRequest) *httptest.ResponseRecorder {
		body, err := json.Marshal(attempt)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/api/v1/agent/teardown/"+path, bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.Router().ServeHTTP(response, request)
		return response
	}
	foreign := post("stop", types.TeardownRequest{ProducerID: "previous-producer", AttemptID: "old-stop", Intent: types.TeardownTerminal})
	if foreign.Code != http.StatusConflict {
		t.Fatalf("guarded stop for predecessor = %d: %s", foreign.Code, foreign.Body)
	}
	producer := server.procMgr.ProcessManagerID()
	wrongChild := post("stop", types.TeardownRequest{
		ProducerID: producer, AttemptID: "wrong-child", Intent: types.TeardownRetained,
		ChildGeneration: server.procMgr.ProcessGeneration() + 1,
	})
	if wrongChild.Code != http.StatusConflict {
		t.Fatalf("guarded stop for another child generation = %d: %s", wrongChild.Code, wrongChild.Body)
	}
	attempt := types.TeardownRequest{ProducerID: producer, AttemptID: "delayed-stop", Intent: types.TeardownTerminal}
	sealed := post("seal", attempt)
	var result types.TeardownResult
	if err := json.Unmarshal(sealed.Body.Bytes(), &result); err != nil || sealed.Code != http.StatusOK || result.State != types.TeardownSealed {
		t.Fatalf("seal before delayed stop = %d: %s (%v)", sealed.Code, sealed.Body, err)
	}
	delayed := post("stop", attempt)
	if err := json.Unmarshal(delayed.Body.Bytes(), &result); err != nil || delayed.Code != http.StatusConflict || result.State != types.TeardownSealed {
		t.Fatalf("sealed stop was not refused without side effects: %d: %s (%v)", delayed.Code, delayed.Body, err)
	}
	_, release, err := server.procMgr.BeginOwnedOperation(t.Context())
	if err != nil {
		t.Fatalf("a refused teardown closed the successor's work admission: %v", err)
	}
	release()
}
