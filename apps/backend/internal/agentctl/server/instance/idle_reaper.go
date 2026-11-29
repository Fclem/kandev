package instance

import (
	"context"
	"net/http"
	"time"

	"go.uber.org/zap"
)

// idleReaperShutdownTimeout bounds how long an idle StopInstance call can
// take before the reaper moves on. Mirrors the timeout used by the regular
// DELETE /instances/{id} HTTP path (control_server.go), so a stuck
// teardown can't block the periodic sweep.
const idleReaperShutdownTimeout = 15 * time.Second

// activityMiddleware wraps a handler so every request bumps the owning
// instance's lastActivity timestamp and inflight counter. The counter is
// kept above zero for the full duration of long-lived requests
// (WebSocket streams), which is the signal the idle reaper uses to treat
// an instance with an open stream as active even when no new HTTP request
// arrives.
func activityMiddleware(inst *Instance) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			inst.requestMu.Lock()
			if inst.requestClosed && !deliveryTeardownRequest(r) {
				inst.requestMu.Unlock()
				http.Error(w, "instance is closing", http.StatusServiceUnavailable)
				return
			}
			inst.inflightRequests.Add(1)
			inst.MarkActivity()
			inst.requestMu.Unlock()
			defer func() {
				inst.requestMu.Lock()
				inst.MarkActivity()
				inst.inflightRequests.Add(-1)
				inst.requestMu.Unlock()
			}()
			next.ServeHTTP(w, r)
		})
	}
}

func deliveryTeardownRequest(r *http.Request) bool {
	switch r.URL.Path {
	case "/api/v1/agent/delivery/stream/ack", "/api/v1/agent/teardown/stop", "/api/v1/agent/teardown/seal":
		return r.Method == http.MethodPost
	case "/api/v1/agent/delivery", "/api/v1/agent/delivery/stream", "/api/v1/agent/teardown", "/api/v1/status":
		return r.Method == http.MethodGet
	default:
		return false
	}
}

// runIdleReaper periodically scans instances and stops any that have been
// idle (no in-flight requests, no recent activity) for the configured
// idle timeout. Returns when the manager's stop channel closes.
func (m *Manager) runIdleReaper(timeout, interval time.Duration) {
	defer m.reaperWG.Done()
	if timeout <= 0 {
		return
	}
	if interval <= 0 {
		interval = time.Minute
	}
	m.logger.Info("idle reaper started",
		zap.Duration("idle_timeout", timeout),
		zap.Duration("interval", interval))

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-m.reaperStop:
			m.logger.Debug("idle reaper stopped")
			return
		case <-ticker.C:
			m.reapIdleInstances(timeout)
		}
	}
}

// reapIdleInstances identifies and stops every instance that has been idle
// for at least the configured timeout. The scan is snapshotted under the
// instances lock; StopInstance is called outside the lock so a slow
// teardown can't block other Manager operations. The reaper-stop signal
// is polled between each StopInstance so Shutdown doesn't wait for an
// entire idle sweep to drain when callers are trying to exit.
func (m *Manager) reapIdleInstances(timeout time.Duration) {
	now := time.Now()
	idle := m.snapshotIdleInstances(now, timeout)
	for _, candidate := range idle {
		select {
		case <-m.reaperStop:
			return
		default:
		}
		m.reapSingleIdleInstance(candidate, timeout)
	}
}

// reapSingleIdleInstance wraps StopInstance with a bounded context and
// guarantees cancel() runs even on panic. Kept separate so the timeout
// scope is obvious and `defer cancel()` doesn't pin context lifetimes to
// the whole sweep.
func (m *Manager) reapSingleIdleInstance(inst *Instance, timeout time.Duration) {
	if !m.claimIdleInstance(inst, timeout) {
		return
	}
	m.logger.Info("reaping idle agent instance",
		zap.String("instance_id", inst.ID),
		zap.Duration("idle_timeout", timeout))
	ctx, cancel := context.WithTimeout(context.Background(), idleReaperShutdownTimeout)
	defer cancel()
	if err := m.stopInstance(ctx, inst.ID, inst); err != nil {
		m.logger.Warn("idle reaper: failed to stop instance",
			zap.String("instance_id", inst.ID),
			zap.Error(err))
	}
}

func (m *Manager) claimIdleInstance(inst *Instance, timeout time.Duration) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.instances[inst.ID] != inst || inst.disposal != nil {
		return false
	}
	inst.requestMu.Lock()
	defer inst.requestMu.Unlock()
	if inst.requestClosed || !inst.IsIdle(time.Now(), timeout) {
		return false
	}
	inst.requestClosed = true
	return true
}

// snapshotIdleInstances captures exact instance identities for a final
// admission check against requests that arrive after the scan.
func (m *Manager) snapshotIdleInstances(now time.Time, timeout time.Duration) []*Instance {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Instance, 0)
	for _, inst := range m.instances {
		if inst != nil && inst.IsIdle(now, timeout) {
			out = append(out, inst)
		}
	}
	return out
}
