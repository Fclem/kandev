package client

import "context"

type promptCounterEpochKey struct{}

// WithPromptCounterEpoch attaches the lifecycle execution's counter epoch to
// a prompt request. agentctl records it beside the prompt generation, so an
// inspection-only launch reference can be resolved only within the same
// execution object that owns the generation counter.
func WithPromptCounterEpoch(ctx context.Context, epoch string) context.Context {
	if epoch == "" {
		return ctx
	}
	return context.WithValue(ctx, promptCounterEpochKey{}, epoch)
}

// PromptCounterEpochFromContext returns the epoch set by WithPromptCounterEpoch.
func PromptCounterEpochFromContext(ctx context.Context) string {
	epoch, _ := ctx.Value(promptCounterEpochKey{}).(string)
	return epoch
}
