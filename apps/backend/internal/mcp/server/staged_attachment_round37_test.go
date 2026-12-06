package mcp

import (
	"sync"
	"testing"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/stretchr/testify/require"
)

func TestReview37StagedCloseOfPublishedConnectionSurvivesOpenConnectionChurn(t *testing.T) {
	for _, nextCatalog := range []bool{false, true} {
		name := "initialize-only"
		if nextCatalog {
			name = "successor-catalog"
		}
		t.Run(name, func(t *testing.T) { testReview37StagedClose(t, nextCatalog) })
	}
}

func testReview37StagedClose(t *testing.T, nextCatalog bool) {
	t.Helper()
	s, router, _ := review36HTTPFixture(t)
	const owner = "review37-staged"
	var history streams.MCPAttachmentHistory
	history.StartAttempt(streams.MCPAttachmentAttempt{AttemptID: owner})
	published, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	var once sync.Once
	s.SetAttachmentReporter(func(e streams.MCPAttachmentEvidence) {
		history.Apply(e)
		if e.Kind == streams.MCPAttachmentEvidenceToolsListObserved {
			once.Do(func() { close(published); <-resume })
		}
	})
	s.StageAttachmentAttempt(streams.MCPAttachmentAttempt{AttemptID: owner})
	old := initReview35StagedHTTP(t, router, owner)
	listReview35StagedTools(t, router, owner, old)
	s.PromoteAttachmentAttempt(owner)
	go func() { defer close(done); s.CompleteAttachmentAttempt(owner, true) }()
	<-published
	server, _ := history.CurrentServer("kandev")
	require.Equal(t, streams.MCPAttachmentStatusActive, server.Status)

	closeReview36StagedHTTP(t, router, owner, old)
	var last string
	for range 80 {
		last = initReview35StagedHTTP(t, router, owner)
	}
	if nextCatalog {
		addReview35StagedTool(s, "successor_catalog")
		listReview35StagedTools(t, router, owner, last)
	}
	release()
	<-done
	server, _ = history.CurrentServer("kandev")
	require.Equal(t, opaqueMCPConnectionID(last), server.ConnectionID)
	require.NotNil(t, server.DisconnectedAt, "the already-published lifetime must close before reconnect")
	if nextCatalog {
		require.Equal(t, streams.MCPAttachmentStatusActive, server.Status)
		require.Contains(t, review37CatalogNames(server.Tools), "successor_catalog")
	} else {
		require.Equal(t, streams.MCPAttachmentStatusConnected, server.Status)
	}
}

func review37CatalogNames(tools []streams.MCPToolSummary) []string {
	names := make([]string, len(tools))
	for i, tool := range tools {
		names[i] = tool.Name
	}
	return names
}
