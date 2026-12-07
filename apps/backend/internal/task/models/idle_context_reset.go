package models

import (
	"context"
	"encoding/json"
)

const SessionMetaKeyIdleContextReset = "idle_context_reset"

// IdleContextResetIntent authorizes one new native conversation after the
// exact committed generation, without retiring that generation's history.
type IdleContextResetIntent struct {
	IncarnationID      string `json:"incarnation_id"`
	Predecessor        int64  `json:"predecessor_generation"`
	NativeSessionID    string `json:"native_session_id,omitempty"`
	RetiredExecutionID string `json:"retired_execution_id,omitempty"`
}

func LoadIdleContextResetIntent(metadata map[string]any) (IdleContextResetIntent, bool) {
	raw := metadata[SessionMetaKeyIdleContextReset]
	if raw == nil {
		return IdleContextResetIntent{}, false
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return IdleContextResetIntent{}, false
	}
	var intent IdleContextResetIntent
	if err := json.Unmarshal(data, &intent); err != nil || !intent.Valid() {
		return IdleContextResetIntent{}, false
	}
	return intent, true
}

func (i IdleContextResetIntent) Valid() bool {
	return i.IncarnationID != "" && i.Predecessor >= 0 && (i.Predecessor == 0) == (i.NativeSessionID == "")
}

func (i IdleContextResetIntent) MatchesGeneration(incarnation string, current *HarnessSessionGeneration) bool {
	if i.IncarnationID != incarnation {
		return false
	}
	if current == nil {
		return i.Predecessor == 0
	}
	return i.Predecessor == current.Generation && i.NativeSessionID == current.NativeSessionID
}

func (i IdleContextResetIntent) AllowsSuccessor(executionID, nativeSessionID string) bool {
	return executionID != "" && executionID != i.RetiredExecutionID &&
		nativeSessionID != "" && nativeSessionID != i.NativeSessionID
}

type idleContextResetLaunchKey struct{}

// IdleContextResetLaunch is the inventory observed before starting a candidate.
// Runtime registration compares it before replacing that row.
type IdleContextResetLaunch struct {
	Intent   IdleContextResetIntent
	Previous *ExecutorRunning
}

func WithIdleContextResetLaunch(ctx context.Context, intent IdleContextResetIntent, previous *ExecutorRunning) context.Context {
	return context.WithValue(ctx, idleContextResetLaunchKey{}, IdleContextResetLaunch{Intent: intent, Previous: previous})
}

func IdleContextResetLaunchFromContext(ctx context.Context) (IdleContextResetLaunch, bool) {
	launch, ok := ctx.Value(idleContextResetLaunchKey{}).(IdleContextResetLaunch)
	return launch, ok
}
