package mcp

import (
	"context"
	"maps"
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

func TestReview36StagedHTTP(t *testing.T) {
	t.Run("connection-pressure", testReview36StagedHTTPPressure)
	t.Run("registered-owner", testReview36RegisteredOwner)
	t.Run("initialize-snapshot", testReview36InitializeSnapshot)
}

func testReview36StagedHTTPPressure(t *testing.T) {
	s, router, observations := review36HTTPFixture(t)
	const owner, losing, winning = "staged", "transient_catalog", "winning_catalog"
	s.StageAttachmentAttempt(streams.MCPAttachmentAttempt{AttemptID: owner})
	s.mcpServer.DeleteTools(slices.Collect(maps.Keys(s.mcpServer.ListTools()))...)
	for range 40 {
		id := initReview35StagedHTTP(t, router, owner)
		listReview35StagedTools(t, router, owner, id)
		closeReview36StagedHTTP(t, router, owner, id)
	}
	left := initReview35StagedHTTP(t, router, owner)
	right := initReview35StagedHTTP(t, router, owner)
	addReview35StagedTool(s, losing)
	for range 80 {
		listReview35StagedTools(t, router, owner, left)
		listReview35StagedTools(t, router, owner, right)
	}
	closeReview36StagedHTTP(t, router, owner, right)
	s.mcpServer.DeleteTools(losing)
	addReview35StagedTool(s, winning)
	listReview35StagedTools(t, router, owner, left)
	require.Empty(t, *observations)
	s.PromoteAttachmentAttempt(owner)
	require.Empty(t, *observations, "replay preceded the attempt preamble")
	s.CompleteAttachmentAttempt(owner, true)
	assertReview36WinningHTTP(t, *observations, owner, left, right, winning)
}

func assertReview36WinningHTTP(t *testing.T, events []streams.MCPAttachmentEvidence, owner, left, right, winning string) {
	t.Helper()
	var history streams.MCPAttachmentHistory
	history.StartAttempt(streams.MCPAttachmentAttempt{AttemptID: owner})
	var initialized, closed, listed int
	for i, evidence := range events {
		require.True(t, history.Apply(evidence))
		switch {
		case evidence.ConnectionID == opaqueMCPConnectionID(left) && evidence.Kind == streams.MCPAttachmentEvidenceInitializeObserved:
			initialized = i + 1
		case evidence.ConnectionID == opaqueMCPConnectionID(right) && evidence.Kind == streams.MCPAttachmentEvidenceConnectionClosed:
			closed = i + 1
		case evidence.ConnectionID == opaqueMCPConnectionID(left) && evidence.Kind == streams.MCPAttachmentEvidenceToolsListObserved:
			listed = i + 1
		}
	}
	assert.Positive(t, initialized)
	assert.Greater(t, closed, initialized, "authoritative close was lost in staged HTTP churn")
	assert.Greater(t, listed, closed, "latest catalog did not follow close")
	server, exists := history.CurrentServer("kandev")
	require.True(t, exists)
	assert.Equal(t, opaqueMCPConnectionID(left), server.ConnectionID)
	assert.Equal(t, streams.MCPAttachmentStatusActive, server.Status)
	assert.True(t, slices.ContainsFunc(server.Tools, func(tool streams.MCPToolSummary) bool { return tool.Name == winning }))
}

func testReview36RegisteredOwner(t *testing.T) {
	s, router, observations := review36HTTPFixture(t)
	const a, b = "registered-A", "staged-B"
	s.SetAttachmentAttempt(streams.MCPAttachmentAttempt{AttemptID: a})
	old := initReview35StagedHTTP(t, router, a)
	s.StageAttachmentAttempt(streams.MCPAttachmentAttempt{AttemptID: b})
	listReview35StagedTools(t, router, b, old)
	listReview35StagedTools(t, router, "", old)
	closeReview36StagedHTTP(t, router, b, old)
	next := initReview35StagedHTTP(t, router, b)
	listReview35StagedTools(t, router, b, next)
	closeReview36StagedHTTP(t, router, b, next)
	s.PromoteAttachmentAttempt(b)
	s.CompleteAttachmentAttempt(b, true)

	var lists, closes []string
	owners := map[string]string{opaqueMCPConnectionID(old): a, opaqueMCPConnectionID(next): b}
	for _, evidence := range *observations {
		assert.Equal(t, owners[evidence.ConnectionID], evidence.AttemptID, "legacy connection evidence crossed owners: %s", evidence.Kind)
		switch evidence.Kind {
		case streams.MCPAttachmentEvidenceToolsListObserved:
			lists = append(lists, evidence.AttemptID)
		case streams.MCPAttachmentEvidenceConnectionClosed:
			closes = append(closes, evidence.AttemptID)
		}
	}
	assert.Equal(t, []string{a, b}, lists)
	assert.Equal(t, []string{a, b}, closes)
}

func testReview36InitializeSnapshot(t *testing.T) {
	s, router, observations := review36HTTPFixture(t)
	const before, after = "before-initialize", "after-initialize"
	s.SetAttachmentAttempt(streams.MCPAttachmentAttempt{AttemptID: before})
	s.mcpServer.GetHooks().AddBeforeInitialize(func(context.Context, any, *mcp.InitializeRequest) {
		s.SetAttachmentAttempt(streams.MCPAttachmentAttempt{AttemptID: after})
	})
	id := initReview35StagedHTTP(t, router, "")
	listReview35StagedTools(t, router, "", id)
	closeReview36StagedHTTP(t, router, "", id)
	require.Len(t, *observations, 4)
	for _, evidence := range *observations {
		assert.Equal(t, before, evidence.AttemptID, "request snapshot was lost for %s", evidence.Kind)
		assert.Equal(t, opaqueMCPConnectionID(id), evidence.ConnectionID)
	}
}

func review36HTTPFixture(t *testing.T) (*Server, http.Handler, *[]streams.MCPAttachmentEvidence) {
	t.Helper()
	s := newProtocolCompatibilityServer(t)
	router := gin.New()
	s.RegisterRoutes(router)
	var observations []streams.MCPAttachmentEvidence
	s.SetAttachmentReporter(func(e streams.MCPAttachmentEvidence) { observations = append(observations, e) })
	return s, router, &observations
}

func closeReview36StagedHTTP(t *testing.T, router http.Handler, attempt, connection string) {
	t.Helper()
	request := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
	for name, value := range review35StageHeaders(attempt, connection) {
		request.Header.Set(name, value)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
}
