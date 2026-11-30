package instance

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agentctl/server/config"
	"github.com/kandev/kandev/internal/agentctl/server/process"
	"github.com/kandev/kandev/pkg/agent"
)

// An automatic stop (idle reap or legacy delete) disposes a captured producer
// under an internal attempt nobody can acknowledge. Its completed entry must
// not keep the stopped instance or grow the receipt inventory.
func TestInternalDisposalsLeaveNoRetainedLedgerEntries(t *testing.T) {
	log := newTestLogger(t)
	mgr := NewManager(&config.Config{
		Ports:    config.PortConfig{Base: 0, Max: 0},
		Defaults: config.InstanceDefaults{Protocol: agent.ProtocolACP},
	}, log)
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })
	for i := range 3 {
		id := fmt.Sprintf("idle-%d", i)
		procMgr := process.NewManager(&config.InstanceConfig{WorkDir: t.TempDir(), SessionID: id}, log)
		inst := &Instance{ID: id, Status: "running", manager: procMgr, producerID: procMgr.ProcessManagerID()}
		mgr.mu.Lock()
		mgr.instances[id] = inst
		mgr.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := mgr.StopInstance(ctx, id)
		cancel()
		if err != nil {
			t.Fatalf("automatic stop %d: %v", i, err)
		}
	}
	mgr.mu.RLock()
	retained := len(mgr.disposals)
	mgr.mu.RUnlock()
	if retained != 0 || len(mgr.DisposalReceipts()) != 0 {
		t.Fatalf("retained %d internal disposals (%d receipts), want none", retained, len(mgr.DisposalReceipts()))
	}
}
