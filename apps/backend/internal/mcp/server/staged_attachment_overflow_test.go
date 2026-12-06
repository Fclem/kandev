package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReview35SpeculativeHTTPRetainsCloseReconnectAndCatalog(t *testing.T) {
	s := newProtocolCompatibilityServer(t)
	router := gin.New()
	s.RegisterRoutes(router)
	var observations []streams.MCPAttachmentEvidence
	s.SetAttachmentReporter(func(e streams.MCPAttachmentEvidence) { observations = append(observations, e) })
	const refused, accepted = "stage-refused", "stage-accepted"
	s.StageAttachmentAttempt(streams.MCPAttachmentAttempt{AttemptID: refused})
	initReview35StagedHTTP(t, router, refused)
	s.CompleteAttachmentAttempt(refused, false)
	s.StageAttachmentAttempt(streams.MCPAttachmentAttempt{AttemptID: accepted})
	old := initReview35StagedHTTP(t, router, accepted)
	addReview35StagedTool(s, protocolEchoToolName)
	listReview35StagedTools(t, router, accepted, old)
	for id := range 2 * streams.MaxMCPAttachmentEvidenceEvents {
		reply := postMCPRequest(t, router, map[string]any{
			"jsonrpc": "2.0", "id": id + 10, "method": "tools/call",
			"params": map[string]any{"name": protocolEchoToolName, "arguments": map[string]any{}},
		}, review35StageHeaders(accepted, old))
		require.Equal(t, http.StatusOK, reply.Code)
		require.Contains(t, reply.Body.String(), `"result":`)
	}
	request := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
	for name, value := range review35StageHeaders(accepted, old) {
		request.Header.Set(name, value)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)

	next := initReview35StagedHTTP(t, router, accepted)
	listReview35StagedTools(t, router, accepted, next)
	const winning = "winning_staged_tool"
	addReview35StagedTool(s, winning)
	listReview35StagedTools(t, router, accepted, next)
	initReview35StagedHTTP(t, router, refused)
	require.Empty(t, observations, "unpromoted evidence escaped the staging boundary")
	s.PromoteAttachmentAttempt(accepted)
	require.Empty(t, observations, "promotion must wait for preamble publication")
	s.CompleteAttachmentAttempt(accepted, true)
	assertReview35HTTPProjection(t, observations, accepted, old, next, winning)
}

func assertReview35HTTPProjection(t *testing.T, observations []streams.MCPAttachmentEvidence, attempt, old, next, winning string) {
	t.Helper()
	var history streams.MCPAttachmentHistory
	history.StartAttempt(streams.MCPAttachmentAttempt{AttemptID: attempt})
	var closed, reinitialized int
	for i, evidence := range observations {
		require.Equal(t, attempt, evidence.AttemptID, "refused stage leaked into accepted replay")
		history.Apply(evidence)
		if evidence.Kind == streams.MCPAttachmentEvidenceConnectionClosed && evidence.ConnectionID == opaqueMCPConnectionID(old) {
			closed = i + 1
		}
		if evidence.Kind == streams.MCPAttachmentEvidenceInitializeObserved && evidence.ConnectionID == opaqueMCPConnectionID(next) {
			reinitialized = i + 1
		}
	}
	assert.Positive(t, closed, "accepted close after activity overflow was lost")
	assert.Greater(t, reinitialized, closed, "reconnect did not follow close")
	server, exists := history.CurrentServer("kandev")
	require.True(t, exists)
	assert.NotNil(t, server.DisconnectedAt)
	assert.Equal(t, opaqueMCPConnectionID(next), server.ConnectionID)
	assert.Equal(t, streams.MCPAttachmentStatusActive, server.Status)
	assert.True(t, slices.ContainsFunc(server.Tools, func(tool streams.MCPToolSummary) bool { return tool.Name == winning }))
}

func initReview35StagedHTTP(t *testing.T, handler http.Handler, attempt string) string {
	t.Helper()
	response := postMCPRequest(t, handler, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": legacyProtocolVersion, "capabilities": map[string]any{},
			"clientInfo": map[string]any{"name": "omp", "version": "1"},
		},
	}, review35StageHeaders(attempt, ""))
	require.Equal(t, http.StatusOK, response.Code)
	id := response.Header().Get("Mcp-Session-Id")
	require.NotEmpty(t, id)
	return id
}

func listReview35StagedTools(t *testing.T, handler http.Handler, attempt, session string) {
	t.Helper()
	response := postMCPRequest(t, handler, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": map[string]any{},
	}, review35StageHeaders(attempt, session))
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), `"result":`)
}

func review35StageHeaders(attempt, session string) map[string]string {
	headers := map[string]string{protocolVersionHeader: legacyProtocolVersion, HeaderAttachmentAttempt: attempt}
	if session != "" {
		headers["Mcp-Session-Id"] = session
	}
	return headers
}

func addReview35StagedTool(s *Server, name string) {
	s.mcpServer.AddTool(mcp.NewTool(name), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
}
