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
) context.Context {
	if !staged {
		return s.startMCPAttachmentAttempt(ctx, servers, resolution)
	}
	ctx = s.prepareMCPAttachmentAttempt(ctx, servers, resolution)
	attachment, _ := streams.MCPAttachmentContextFromContext(ctx)
	attempt := attachment.Attempt
	if s.mcpServer != nil {
		s.mcpServer.StageAttachmentAttempt(attempt)
		tagStagedMCPServers(servers, attempt.AttemptID)
	}
	acptransport.SetNativeRestoreAttachmentCommit(ctx, func(publish func()) {
		s.resetLoadMCPBackend()
		if s.mcpServer != nil {
			s.mcpServer.PromoteAttachmentAttempt(attempt.AttemptID)
		}
		publish()
		s.finishMCPAttachmentAttempt(ctx, agent, attempt.AttemptID, servers, nil)
	})
	return ctx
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

func (s *Server) finishRestoreMCP(ctx context.Context, agent adapter.AgentAdapter, id string, servers []types.McpServer, err error, staged bool) {
	if !staged {
		s.finishMCPAttachmentAttempt(ctx, agent, id, servers, err)
		return
	}
	if err != nil && s.mcpServer != nil {
		s.mcpServer.CompleteAttachmentAttempt(id, false)
	}
}
