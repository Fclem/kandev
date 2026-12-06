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

func (s *Server) stageForeignRestoreMCP(
	ctx context.Context, agent adapter.AgentAdapter, servers []types.McpServer, resolution []streams.MCPResolutionEntry,
) context.Context {
	ctx = s.prepareMCPAttachmentAttempt(ctx, servers, resolution)
	attachment, _ := streams.MCPAttachmentContextFromContext(ctx)
	attempt := attachment.Attempt
	if s.mcpServer != nil {
		s.mcpServer.StageAttachmentAttempt(attempt)
		for i, server := range servers {
			if server.Name != kandevMcpServerName && !server.IsInjectedBuiltin() {
				continue
			}
			headers := make(map[string]string, len(server.Headers)+1)
			maps.Copy(headers, server.Headers)
			headers[mcpserver.HeaderAttachmentAttempt] = attempt.AttemptID
			servers[i].Headers = headers
		}
	}
	acptransport.SetForeignRestoreCommit(ctx, func(publish func()) {
		s.resetLoadMCPBackend()
		if s.mcpServer != nil {
			s.mcpServer.PromoteAttachmentAttempt(attempt.AttemptID)
		}
		publish()
		s.finishMCPAttachmentAttempt(ctx, agent, attempt.AttemptID, servers, nil)
	})
	return ctx
}

func (s *Server) finishLoadMCP(ctx context.Context, agent adapter.AgentAdapter, id string, servers []types.McpServer, err error) {
	if !acptransport.IsForeignNativeRestore(ctx) {
		s.finishMCPAttachmentAttempt(ctx, agent, id, servers, err)
		return
	}
	if err != nil && s.mcpServer != nil {
		s.mcpServer.CompleteAttachmentAttempt(id, false)
	}
}
