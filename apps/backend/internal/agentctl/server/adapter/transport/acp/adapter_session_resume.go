package acp

import (
	"context"
	"errors"

	"github.com/coder/acp-go-sdk"
	"github.com/kandev/kandev/internal/agentctl/server/adapter/transport/shared"
	"github.com/kandev/kandev/internal/agentctl/types"
	"go.opentelemetry.io/otel/attribute"
	"go.uber.org/zap"
)

// restoreSessionState uses advertised session/resume to restore the provider
// conversation without transferring history that Kandev already stores.
func (a *Adapter) restoreSessionState(
	ctx context.Context,
	conn *acp.ClientSideConnection,
	capabilities acp.AgentCapabilities,
	req acp.LoadSessionRequest,
	servers []types.McpServer,
) (context.Context, acp.LoadSessionResponse, error) {
	staged, _ := stageNativeRestoreAttachment(ctx, servers)
	req.McpServers = toACPMcpServers(servers)
	if capabilities.SessionCapabilities.Resume == nil {
		resp, err := a.loadSessionWithReplay(staged, conn, req)
		return staged, resp, err
	}
	a.logger.Info("resuming session without history replay", zap.String("session_id", string(req.SessionId)))
	resumeCtx, span := shared.TraceProtocolRequest(staged, shared.ProtocolACP, a.agentID, "session.resume")
	span.SetAttributes(attribute.String("session_id", string(req.SessionId)))
	if a.omp != nil {
		a.omp.beginLoadInstall(staged, string(req.SessionId), false)
	}
	resp, err := conn.ResumeSession(resumeCtx, acp.ResumeSessionRequest{
		SessionId:  req.SessionId,
		Cwd:        req.Cwd,
		McpServers: req.McpServers,
		Meta:       req.Meta,
	})
	if err != nil {
		span.RecordError(err)
	}
	span.End()
	var requestErr *acp.RequestError
	if ctx.Err() == nil && capabilities.LoadSession && errors.As(err, &requestErr) && requestErr.Code == -32601 {
		a.logger.Warn("advertised session/resume unsupported, loading session history",
			zap.String("session_id", string(req.SessionId)))
		if fallback, stagedFallback := stageNativeRestoreAttachment(ctx, servers); stagedFallback {
			staged = fallback
			req.McpServers = toACPMcpServers(servers)
		}
		loaded, loadErr := a.loadSessionWithReplay(staged, conn, req)
		return staged, loaded, loadErr
	}
	return staged, acp.LoadSessionResponse(resp), err
}

// loadSessionWithReplay traces the history transfer separately from a preceding resume attempt.
func (a *Adapter) loadSessionWithReplay(
	ctx context.Context,
	conn *acp.ClientSideConnection,
	req acp.LoadSessionRequest,
) (acp.LoadSessionResponse, error) {
	ctx, span := shared.TraceProtocolRequest(ctx, shared.ProtocolACP, a.agentID, "session.load")
	defer span.End()
	span.SetAttributes(attribute.String("session_id", string(req.SessionId)))
	if a.omp != nil {
		a.omp.beginLoadInstall(ctx, string(req.SessionId), true)
	}
	resp, err := conn.LoadSession(ctx, req)
	if err != nil {
		span.RecordError(err)
		return resp, err
	}
	return resp, nil
}
