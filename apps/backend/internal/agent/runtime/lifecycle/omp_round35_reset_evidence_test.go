package lifecycle

import (
	"fmt"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
	p "github.com/kandev/kandev/internal/mcp/profile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview35ResetAcceptedDeliverySurvivesConfiguredPrefix(t *testing.T) {
	t.Run("before-reply", func(t *testing.T) { testReview35DeliveryPrefix(t, true) })
	t.Run("final-drain", func(t *testing.T) { testReview35DeliveryPrefix(t, false) })
}

func testReview35DeliveryPrefix(t *testing.T, beforeReply bool) {
	t.Helper()
	f := newResetSetupFixture(t)
	start := review35BuiltinPreamble(t, f)
	const count = 300
	frames := make([]map[string]any, 0, 3*(count+1))
	for _, kind := range []streams.MCPAttachmentEvidenceKind{
		streams.MCPAttachmentEvidenceConfigured, streams.MCPAttachmentEvidenceDelivered, streams.MCPAttachmentEvidenceSessionAccepted,
	} {
		for i := range count {
			evidence := streams.MCPAttachmentEvidence{
				Kind: kind, ServerName: fmt.Sprintf("profile-%03d", i), Source: streams.MCPServerSourceProfile,
				Transport: "stdio", Target: "example-server",
			}
			if kind == streams.MCPAttachmentEvidenceConfigured {
				evidence.DefinitionID = fmt.Sprintf("definition-%03d", i)
				evidence.DefinitionRevision = 7
			}
			frames = append(frames, review35Evidence(evidence))
		}
		frames = append(frames, review35Evidence(streams.MCPAttachmentEvidence{
			Kind: kind, ServerName: "kandev", Source: streams.MCPServerSourceKandev, BuiltinPackage: p.PackageCore, Transport: "http",
		}))
	}
	review35ResetWithEvidence(t, f, beforeReply, start, frames)
	require.Equal(t, resetAttemptB, f.history.Current.AttemptID)
	server, exists := f.history.CurrentServer("profile-299")
	assert.True(t, exists, "last configured server was lost")
	assert.Equal(t, "definition-299", server.DefinitionID)
	assert.Equal(t, int64(7), server.DefinitionRevision)
	assert.Equal(t, "stdio", server.Transport)
	assert.NotNil(t, server.ConfiguredAt)
	assert.Equal(t, streams.MCPAttachmentStatusDelivered, server.Status)
	assert.NotNil(t, server.DeliveredAt)
	if assert.NotNil(t, f.history.BuiltinBinding, "accepted builtin was lost") {
		assert.Equal(t, resetAttemptB, f.history.BuiltinBinding.AttemptID)
	}
}

func review35BuiltinPreamble(t *testing.T, f *resetSetupFixture) map[string]any {
	t.Helper()
	start := resetMCPStart(resetNativeB, resetAttemptB)
	attempt := start["mcp_attachment_attempt"].(streams.MCPAttachmentAttempt)
	attempt.TaskID, attempt.SessionID, attempt.ExecutionID = f.execution.TaskID, f.execution.SessionID, f.execution.ID
	attempt.BuiltinPackages = &p.BuiltinManifest{
		Version: 1, CatalogVersion: 1, WorkspaceID: "workspace", TaskID: attempt.TaskID, Surface: p.SurfaceKanbanTask,
		Packages: []p.PackageID{p.PackageCore}, Origins: map[p.PackageID]string{p.PackageCore: "required"},
	}
	start["mcp_attachment_attempt"] = attempt
	f.execution.WorkspaceID = attempt.BuiltinPackages.WorkspaceID
	binding, err := p.MarshalBuiltinBinding(p.Context{Surface: p.SurfaceKanbanTask, BuiltinPackages: attempt.BuiltinPackages})
	require.NoError(t, err)
	f.execution.setMetadataValue(p.BuiltinBindingMetadataKey, binding)
	return start
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview35ResetAcceptedConnectionCloseSurvivesActivityPrefix(t *testing.T) {
	t.Run("before-reply", func(t *testing.T) { testReview35ConnectionPrefix(t, true) })
	t.Run("final-drain", func(t *testing.T) { testReview35ConnectionPrefix(t, false) })
}

func testReview35ConnectionPrefix(t *testing.T, beforeReply bool) {
	t.Helper()
	f := newResetSetupFixture(t)
	closedAt := time.Unix(100, 0).UTC()
	frames := []map[string]any{
		review35Connection(streams.MCPAttachmentEvidenceInitializeObserved, "old", time.Time{}),
		review35Catalog("old", "old-tool"),
	}
	for range 2 * streams.MaxMCPAttachmentEvidenceEvents {
		frames = append(frames, review35Connection(streams.MCPAttachmentEvidenceToolCallObserved, "old", time.Time{}))
	}
	frames = append(frames,
		review35Connection(streams.MCPAttachmentEvidenceConnectionClosed, "old", closedAt),
		review35Connection(streams.MCPAttachmentEvidenceInitializeObserved, "new", time.Time{}),
		review35Catalog("new", "superseded"), review35Catalog("new", "winning-tool"),
		review35Connection(streams.MCPAttachmentEvidenceConnectionClosed, "old", closedAt.Add(time.Second)),
	)
	review35ResetWithEvidence(t, f, beforeReply, resetMCPStart(resetNativeB, resetAttemptB), frames)
	server, exists := f.history.CurrentServer("kandev")
	require.True(t, exists)
	require.Equal(t, resetAttemptB, f.history.Current.AttemptID)
	assert.Equal(t, "new", server.ConnectionID)
	assert.Equal(t, &closedAt, server.DisconnectedAt, "old close must project before reconnect; stale close must not replace it")
	assert.Equal(t, streams.MCPAttachmentStatusActive, server.Status)
	assert.Equal(t, []streams.MCPToolSummary{{Name: "winning-tool"}}, server.Tools)
	assert.NotNil(t, server.UsedAt)
}

func review35ResetWithEvidence(t *testing.T, f *resetSetupFixture, beforeReply bool, start map[string]any, frames []map[string]any) {
	t.Helper()
	if beforeReply {
		f.reset(t, append([]map[string]any{start}, frames...), nil)
		return
	}
	f.atPreamble = func() { f.send(t, frames...) }
	f.reset(t, nil, []map[string]any{start})
}

func review35Evidence(evidence streams.MCPAttachmentEvidence) map[string]any {
	frame := resetMCPEvidence(resetNativeB, resetAttemptB, evidence.ServerName, evidence.Kind)
	evidence.AttemptID = resetAttemptB
	frame["mcp_attachment"] = evidence
	return frame
}

func review35Connection(kind streams.MCPAttachmentEvidenceKind, id string, at time.Time) map[string]any {
	return review35Evidence(streams.MCPAttachmentEvidence{
		Kind: kind, ServerName: "kandev", Source: streams.MCPServerSourceKandev, ConnectionID: id, OccurredAt: at,
	})
}

func review35Catalog(id, name string) map[string]any {
	return review35Evidence(streams.MCPAttachmentEvidence{
		Kind: streams.MCPAttachmentEvidenceToolsListObserved, ServerName: "kandev", Source: streams.MCPServerSourceKandev,
		ConnectionID: id, Tools: []streams.MCPToolSummary{{Name: name}}, ToolCount: 1,
	})
}
