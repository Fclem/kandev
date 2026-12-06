package mcp

import (
	"context"

	"github.com/gin-gonic/gin"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// HeaderAttachmentAttempt correlates evidence on injected MCP transports. It
// is not authorization and never changes the session used to run a tool.
const HeaderAttachmentAttempt = "X-Kandev-Attachment-Attempt"

type stagedAttachmentContextKey struct{}

// StageAttachmentAttempt buffers evidence without changing the owner of the
// bound session's connections or untagged requests.
func (s *Server) StageAttachmentAttempt(attempt streams.MCPAttachmentAttempt) {
	attempt.BuiltinPackages = s.Profile().BuiltinPackages
	attempt.NativeBindingScoped = true
	s.attachmentMu.Lock()
	defer s.attachmentMu.Unlock()
	s.stagedAttachmentAttempt = attempt
	s.pendingAttachmentEvidence[attempt.AttemptID] = new(streams.MCPConnectionReplay[streams.MCPAttachmentEvidence])
}

// PromoteAttachmentAttempt selects only the staged attempt that was bound.
// Evidence stays buffered until the adapter publishes the attempt preamble.
func (s *Server) PromoteAttachmentAttempt(id string) {
	s.attachmentMu.Lock()
	defer s.attachmentMu.Unlock()
	if s.stagedAttachmentAttempt.AttemptID == id {
		s.attachmentAttempt = s.stagedAttachmentAttempt
		s.stagedAttachmentAttempt = streams.MCPAttachmentAttempt{}
	}
}

func (s *Server) discardStagedAttachmentLocked(id string) {
	if s.stagedAttachmentAttempt.AttemptID != id {
		return
	}
	s.stagedAttachmentAttempt = streams.MCPAttachmentAttempt{}
	for connection, attempt := range s.attachmentAttempts {
		if attempt.AttemptID == id {
			delete(s.attachmentAttempts, connection)
		}
	}
}

func (s *Server) scopeAttachmentRequest(c *gin.Context) {
	if id := c.GetHeader(HeaderAttachmentAttempt); id != "" {
		var attempt streams.MCPAttachmentAttempt
		s.attachmentMu.RLock()
		switch id {
		case s.stagedAttachmentAttempt.AttemptID:
			attempt = s.stagedAttachmentAttempt
		case s.attachmentAttempt.AttemptID:
			attempt = s.attachmentAttempt
		}
		s.attachmentMu.RUnlock()
		// An expired tag must never fall back to the currently bound attempt.
		ctx := context.WithValue(c.Request.Context(), stagedAttachmentContextKey{}, attempt)
		c.Request = c.Request.WithContext(ctx)
	}
	c.Next()
}

// attachmentForRequestLocked prefers the exact tagged request over the
// untagged compatibility path. An invalid tag deliberately selects nothing.
func (s *Server) attachmentForRequestLocked(ctx context.Context) streams.MCPAttachmentAttempt {
	if attempt, scoped := ctx.Value(stagedAttachmentContextKey{}).(streams.MCPAttachmentAttempt); scoped {
		return attempt
	}
	return s.attachmentAttempt
}
