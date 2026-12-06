package lifecycle

import (
	"strconv"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/stretchr/testify/require"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview37FinalResetDrainRetainsPublishedClose(t *testing.T) {
	for _, nextCatalog := range []bool{false, true} {
		t.Run(strconv.FormatBool(nextCatalog), func(t *testing.T) { testReview37FinalClose(t, nextCatalog) })
	}
}

func testReview37FinalClose(t *testing.T, nextCatalog bool) {
	t.Helper()
	f := newResetSetupFixture(t)
	const old = "published"
	closedAt := time.Unix(100, 0).UTC()
	early := []map[string]any{
		resetMCPStart(resetNativeB, resetAttemptB),
		review35Connection(streams.MCPAttachmentEvidenceInitializeObserved, old, time.Time{}),
		review35Catalog(old, "published-tool"),
	}
	final := []map[string]any{review35Connection(streams.MCPAttachmentEvidenceConnectionClosed, old, closedAt)}
	var newest string
	for i := range 80 {
		newest = "open-" + strconv.Itoa(i)
		final = append(final, review35Connection(streams.MCPAttachmentEvidenceInitializeObserved, newest, time.Time{}))
	}
	if nextCatalog {
		final = append(final, review35Catalog(newest, "successor-tool"))
	}
	f.reset(t, early, final)
	require.Equal(t, resetAttemptB, f.history.Current.AttemptID)
	server, exists := f.history.CurrentServer("kandev")
	require.True(t, exists)
	require.Equal(t, newest, server.ConnectionID)
	require.Equal(t, &closedAt, server.DisconnectedAt)
	if nextCatalog {
		require.Equal(t, streams.MCPAttachmentStatusActive, server.Status)
		require.Equal(t, []streams.MCPToolSummary{{Name: "successor-tool"}}, server.Tools)
	} else {
		require.Equal(t, streams.MCPAttachmentStatusConnected, server.Status)
	}
}
