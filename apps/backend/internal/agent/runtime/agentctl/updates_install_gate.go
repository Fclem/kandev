package client

import (
	"context"
	"errors"
)

// ErrUpdatesStreamSuperseded rejects an updates-stream dial whose caller claim
// was superseded by a newer stream owner.
var ErrUpdatesStreamSuperseded = errors.New("agentctl updates stream claim superseded")

type updatesStreamInstallGateKey struct{}

// WithUpdatesStreamInstallGate binds an updates-stream dial to the caller's
// claim. The client starts and installs the dial only while current reports
// true, checked under the lock that serializes installs, so a claim
// superseded during a stalled preflight never replaces or closes the newer
// stream.
func WithUpdatesStreamInstallGate(ctx context.Context, current func() bool) context.Context {
	return context.WithValue(ctx, updatesStreamInstallGateKey{}, current)
}

func updatesStreamInstallAdmitted(ctx context.Context) bool {
	current, _ := ctx.Value(updatesStreamInstallGateKey{}).(func() bool)
	return current == nil || current()
}
