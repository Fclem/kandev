package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kandev/kandev/internal/agentctl/server/config"
	"github.com/kandev/kandev/internal/agentctl/server/instance"
	"github.com/kandev/kandev/internal/agentctl/server/process"
	"github.com/kandev/kandev/internal/common/logger"
	"github.com/kandev/kandev/pkg/agent"
)

func TestGuardedDisposalReceiptDoesNotDisposeReusedInstanceID(t *testing.T) {
	log := newTestLogger()
	mgr := instance.NewManager(&config.Config{
		Ports: config.PortConfig{Base: 0, Max: 0}, Defaults: config.InstanceDefaults{Protocol: agent.ProtocolACP},
	}, log)
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })
	mgr.SetServerFactory(func(*config.InstanceConfig, *process.Manager, *logger.Logger) http.Handler {
		return http.NotFoundHandler()
	})
	router := NewControlServer(&config.Config{AuthToken: "owner-token"}, mgr, log).Router()
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v1/instances/reusable"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer owner-token")
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}
	type identity struct {
		Producer string `json:"producer_id"`
		Guarded  bool   `json:"guarded_dispose"`
		State    string `json:"state"`
	}
	create := func() identity {
		t.Helper()
		_, err := mgr.CreateInstance(t.Context(), &instance.CreateRequest{ID: "reusable", WorkspacePath: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		response := do(http.MethodGet, "", "")
		var info identity
		if err := json.Unmarshal(response.Body.Bytes(), &info); err != nil || response.Code != http.StatusOK || info.Producer == "" || !info.Guarded {
			t.Fatalf("authenticated inventory has no producer identity: %d %s (%v)", response.Code, response.Body, err)
		}
		return info
	}
	a := create()
	stop := func(attempt string) *httptest.ResponseRecorder {
		return do(http.MethodPost, "/dispose", `{"producer_id":"`+a.Producer+`","attempt_id":"`+attempt+`","intent":"no-drain"}`)
	}
	first := stop("dispose-a")
	if first.Code != http.StatusOK {
		t.Fatalf("dispose exact instance A = %d: %s", first.Code, first.Body)
	}
	b := create()
	if a.Producer == b.Producer {
		t.Fatal("recreated instance reused the producer identity")
	}
	retry := stop("dispose-a")
	var receipt identity
	if err := json.Unmarshal(retry.Body.Bytes(), &receipt); err != nil || retry.Code != http.StatusOK || receipt.Producer != a.Producer || receipt.State != "disposed" {
		t.Fatalf("lost reply did not resolve to A's receipt: %d %s (%v)", retry.Code, retry.Body, err)
	}
	stale := stop("new-attempt-for-a")
	if stale.Code != http.StatusConflict {
		t.Fatalf("new attempt targeting replaced producer = %d: %s", stale.Code, stale.Body)
	}
	if _, ok := mgr.GetInstance("reusable"); !ok {
		t.Fatal("a request for A disposed of the live B instance")
	}
}
