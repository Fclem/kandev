package executor

import (
	"context"
	"errors"
	"fmt"

	runtimeapi "github.com/kandev/kandev/internal/agent/runtime"
	"github.com/kandev/kandev/internal/task/models"
)

// RecoveryActionFreshStart is the explicit recovery action that replaces the
// session's native conversation.
const RecoveryActionFreshStart = "fresh_start"

type harnessSessionGenerationReader interface {
	GetCurrentHarnessSessionGeneration(context.Context, string, string) (*models.HarnessSessionGeneration, error)
}

// applyDeliveryIdentity resolves the durable stream owner before an executor
// launch. A process replacement keeps the same generation and stream; an
// explicit context continuation or fresh start advances the generation before
// its new native conversation can publish events.
func (e *Executor) applyDeliveryIdentity(
	ctx context.Context,
	req *LaunchAgentRequest,
	session *models.TaskSession,
) error {
	if req == nil || session == nil {
		return nil
	}
	incarnationID := session.QueueIncarnationID
	if incarnationID == "" {
		incarnationID = session.ID
	}
	current, generation, err := e.loadDeliveryGeneration(ctx, session.ID, incarnationID)
	if err != nil {
		return err
	}
	if err := applyIdleResetDeliveryIdentity(req, session, incarnationID, current); err != nil {
		return err
	}
	if current != nil {
		req.RuntimeAdapterVersion = current.AdapterVersion
		if req.RuntimeAdapterVersion == "" {
			req.RuntimeAdapterVersion = models.ACPAdapterVersionForNativeSession(
				session.Metadata, current.NativeSessionID,
			)
		}
	} else {
		nativeSessionID := req.RequiredNativeConversationID
		if nativeSessionID == "" {
			nativeSessionID = req.ACPSessionID
		}
		if nativeSessionID == "" {
			nativeSessionID = session.DownstreamACPSessionID
		}
		req.RuntimeAdapterVersion = models.ACPAdapterVersionForNativeSession(session.Metadata, nativeSessionID)
	}
	if current != nil && current.OriginalWorkspace != "" {
		req.OriginalWorkspacePath = current.OriginalWorkspace
	} else if req.OriginalWorkspacePath == "" {
		req.OriginalWorkspacePath = session.WorkspacePath
	}
	// Without a committed predecessor, a fresh start is the first generation.
	req.ReplaceNativeConversation = req.ReplaceNativeConversation && current != nil
	if (req.ForceContextContinuation || req.ReplaceNativeConversation) && current != nil {
		generation++
	}
	if req.InterruptedSubmissionID != "" {
		if current == nil || req.RequiredNativeConversationID == "" || current.NativeSessionID != req.RequiredNativeConversationID || uint64(current.Generation) != req.InterruptedHarnessGeneration || req.InterruptedStreamID == "" || req.ForceContextContinuation {
			return errors.New("interrupted native continuation identity changed")
		}
		generation = current.Generation + 1
	}
	req.DeliveryIncarnationID = incarnationID
	req.DeliveryHarnessGeneration = uint64(generation)
	req.DeliveryStreamID = fmt.Sprintf("%s:g%d", incarnationID, generation)
	return nil
}

func applyIdleResetDeliveryIdentity(req *LaunchAgentRequest, session *models.TaskSession, incarnation string, current *models.HarnessSessionGeneration) error {
	if !req.StartAgent || session.Metadata[models.SessionMetaKeyIdleContextReset] == nil {
		return nil
	}
	intent, ok := models.LoadIdleContextResetIntent(session.Metadata)
	if !ok || !intent.MatchesGeneration(incarnation, current) {
		return models.ErrExecutionRotated
	}
	if req.ForceContextContinuation || req.RequiredNativeConversationID != "" || req.InterruptedSubmissionID != "" {
		return errors.New("context reset requires a fresh native conversation")
	}
	req.ReplaceNativeConversation = current != nil
	req.ResumePassthrough = false
	req.ACPSessionID = ""
	return nil
}

// CheckIdleResetResume is shared by passive status and focus admission. The
// executor validates the same intent again when it builds the actual launch.
func (e *Executor) CheckIdleResetResume(ctx context.Context, session *models.TaskSession, running *models.ExecutorRunning) error {
	incarnation := session.QueueIncarnationID
	if incarnation == "" {
		incarnation = session.ID
	}
	current, _, err := e.loadDeliveryGeneration(ctx, session.ID, incarnation)
	if err != nil {
		return err
	}
	intent, valid := models.LoadIdleContextResetIntent(session.Metadata)
	if !valid || !intent.MatchesGeneration(incarnation, current) {
		return models.ErrExecutionRotated
	}
	return checkIdleResetRuntime(session, running, intent)
}

func checkIdleResetRuntime(session *models.TaskSession, running *models.ExecutorRunning, intent models.IdleContextResetIntent) error {
	if running == nil {
		return nil
	}
	if running.TaskID != session.TaskID {
		return models.ErrExecutionRotated
	}
	if running.AgentExecutionID == intent.RetiredExecutionID {
		if running.ResumeToken != "" {
			return models.ErrExecutionRotated
		}
	} else if candidate, launched := models.LoadIdleContextResetIntent(running.Metadata); !launched || candidate != intent {
		return models.ErrExecutionRotated
	}
	return runtimeapi.CheckIdleContextReset(running, session.QueueIncarnationID)
}

func bindIdleResetRuntime(req *LaunchAgentRequest, intent models.IdleContextResetIntent) {
	if req.Metadata == nil {
		req.Metadata = make(map[string]any)
	}
	req.Metadata[models.SessionMetaKeyIdleContextReset] = intent
	// Resume request assembly may have found a token on a failed candidate.
	// Until the generation commits, every retry still starts fresh.
	req.ACPSessionID = ""
	if req.RecoveryAction != RecoveryActionFreshStart {
		req.TaskDescription = ""
	}
}

func refreshIdleResetIntent(session, fresh *models.TaskSession) error {
	key := models.SessionMetaKeyIdleContextReset
	intent := fresh.Metadata[key]
	if intent == nil {
		if session.Metadata[key] != nil {
			return models.ErrExecutionRotated
		}
		return nil
	}
	if session.QueueIncarnationID != fresh.QueueIncarnationID {
		return models.ErrExecutionRotated
	}
	if session.Metadata[key] != nil {
		previous, known := models.LoadIdleContextResetIntent(session.Metadata)
		current, valid := models.LoadIdleContextResetIntent(fresh.Metadata)
		if !known || !valid || previous != current {
			return models.ErrExecutionRotated
		}
	}
	if session.Metadata == nil {
		session.Metadata = make(map[string]any)
	}
	session.Metadata[key] = intent
	return nil
}

func (e *Executor) loadDeliveryGeneration(
	ctx context.Context,
	sessionID, incarnationID string,
) (*models.HarnessSessionGeneration, int64, error) {
	generation := int64(0)
	var current *models.HarnessSessionGeneration
	reader, ok := e.repo.(harnessSessionGenerationReader)
	if !ok {
		return nil, 1, nil
	}
	loaded, err := reader.GetCurrentHarnessSessionGeneration(ctx, sessionID, incarnationID)
	switch {
	case err == nil && loaded != nil:
		current = loaded
		generation = loaded.Generation
	case err == nil:
	case errors.Is(err, models.ErrTaskSessionNotFound):
	default:
		return nil, 0, fmt.Errorf("load current harness generation for delivery: %w", err)
	}
	if generation <= 0 {
		generation = 1
	}
	return current, generation, nil
}
