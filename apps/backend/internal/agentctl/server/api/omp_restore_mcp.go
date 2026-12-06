package api

import (
	"context"
	"maps"

	"github.com/kandev/kandev/internal/agentctl/server/adapter"
	acptransport "github.com/kandev/kandev/internal/agentctl/server/adapter/transport/acp"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	mcpserver "github.com/kandev/kandev/internal/mcp/server"
)

func (s *Server) resetLoadMCPBackend() {
	if s.mcpBackendClient != nil {
		s.mcpBackendClient.Reset()
		s.logger.Debug("reset MCP backend client for loaded session")
	}
}

func (s *Server) prepareRestoreMCP(
	ctx context.Context, agent adapter.AgentAdapter, servers []types.McpServer, resolution []streams.MCPResolutionEntry, staged bool,
) (context.Context, func(error) string) {
	if !staged {
		ctx = s.startMCPAttachmentAttempt(ctx, servers, resolution)
		attachment, _ := streams.MCPAttachmentContextFromContext(ctx)
		id := attachment.Attempt.AttemptID
		return ctx, func(err error) string {
			s.finishMCPAttachmentAttempt(ctx, agent, id, servers, err)
			return id
		}
	}

	var pending, accepted string
	discard := func() {
		if pending != "" && s.mcpServer != nil {
			s.mcpServer.CompleteAttachmentAttempt(pending, false)
		}
	}
	ctx = acptransport.WithNativeRestoreAttachment(ctx, func(ctx context.Context, delivered []types.McpServer) (context.Context, func(func())) {
		// The ACP adapter only stages again after observing refusal. Clear
		// the old tag and evidence before delivery of the fallback request.
		discard()
		ctx = s.prepareMCPAttachmentAttempt(ctx, servers, resolution)
		attachment, _ := streams.MCPAttachmentContextFromContext(ctx)
		attempt := attachment.Attempt
		pending = attempt.AttemptID
		if s.mcpServer != nil {
			s.mcpServer.StageAttachmentAttempt(attempt)
			tagStagedMCPServers(delivered, attempt.AttemptID)
		}
		return ctx, func(publish func()) {
			s.resetLoadMCPBackend()
			if s.mcpServer != nil {
				s.mcpServer.PromoteAttachmentAttempt(attempt.AttemptID)
			}
			publish()
			s.finishMCPAttachmentAttempt(ctx, agent, attempt.AttemptID, servers, nil)
			accepted, pending = attempt.AttemptID, ""
		}
	})
	return ctx, func(error) string {
		discard()
		return accepted
	}
}

func usesOMPCreateInstaller(agent adapter.AgentAdapter) bool {
	installer, ok := agent.(interface{ UsesOMPSessionInstaller() bool })
	return ok && installer.UsesOMPSessionInstaller()
}

func (s *Server) prepareSessionCreateMCP(
	ctx context.Context, agent adapter.AgentAdapter, servers []types.McpServer, resolution []streams.MCPResolutionEntry,
	resetBackendOnCommit bool, staged bool,
) context.Context {
	if !staged {
		return s.startMCPAttachmentAttempt(ctx, servers, resolution)
	}
	ctx = s.prepareMCPAttachmentAttempt(ctx, servers, resolution)
	attachment, _ := streams.MCPAttachmentContextFromContext(ctx)
	attempt := attachment.Attempt
	if s.mcpServer != nil {
		tagStagedMCPServers(servers, attempt.AttemptID)
	}
	stage := func() {
		if s.mcpServer != nil {
			s.mcpServer.StageAttachmentAttempt(attempt)
		}
	}
	publish := func(emit func()) {
		if resetBackendOnCommit {
			s.resetNewSessionMCPBackend()
		}
		if s.mcpServer != nil {
			s.mcpServer.PromoteAttachmentAttempt(attempt.AttemptID)
		}
		emit()
		s.finishMCPAttachmentAttempt(ctx, agent, attempt.AttemptID, servers, nil)
	}
	discard := func() {
		if s.mcpServer != nil {
			s.mcpServer.CompleteAttachmentAttempt(attempt.AttemptID, false)
		}
	}
	return acptransport.WithOMPCreateAttachment(ctx, stage, publish, discard)
}

func tagStagedMCPServers(servers []types.McpServer, attemptID string) {
	for i, server := range servers {
		if server.Name != kandevMcpServerName && !server.IsInjectedBuiltin() {
			continue
		}
		headers := make(map[string]string, len(server.Headers)+1)
		maps.Copy(headers, server.Headers)
		headers[mcpserver.HeaderAttachmentAttempt] = attemptID
		servers[i].Headers = headers
	}
}

func (s *Server) resetNewSessionMCPBackend() {
	if s.mcpBackendClient != nil {
		s.mcpBackendClient.Reset()
		s.logger.Debug("reset MCP backend client for new session")
	}
}
