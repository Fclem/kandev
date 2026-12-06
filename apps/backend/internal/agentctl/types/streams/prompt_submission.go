package streams

import (
	"context"
	"errors"
)

type promptSubmissionKey struct{}

func WithPromptSubmissionID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, promptSubmissionKey{}, id)
}

func PromptSubmissionID(ctx context.Context) string {
	id, _ := ctx.Value(promptSubmissionKey{}).(string)
	return id
}

type promptCounterEpochKey struct{}

func WithPromptCounterEpoch(ctx context.Context, epoch string) context.Context {
	return context.WithValue(ctx, promptCounterEpochKey{}, epoch)
}

func PromptCounterEpoch(ctx context.Context) string {
	epoch, _ := ctx.Value(promptCounterEpochKey{}).(string)
	return epoch
}

// ErrPromptCancellationTerminalPending reports a peer-acknowledged cancel
// whose terminal is owned by the ordered stream, not the prompt call.
var ErrPromptCancellationTerminalPending = errors.New("acknowledged prompt cancellation pending ordered terminal")

// ReportedPromptFailure is an accepted turn failure already emitted on the
// adapter's ordered event stream.
type ReportedPromptFailure struct{ Message string }

func (e *ReportedPromptFailure) Error() string                  { return e.Message }
func (*ReportedPromptFailure) DeterministicPromptFailure() bool { return true }
