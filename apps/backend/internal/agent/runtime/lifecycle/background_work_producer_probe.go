package lifecycle

import (
	"context"

	agentctltypes "github.com/kandev/kandev/internal/agentctl/types"
)

// SetBackgroundWorkProducerInstanceResolved wires exact runtime evidence
// before recovery and lifecycle workers start. producerID is the producer
// captured on the resolved owner, or empty when the owner carried none.
func (m *Manager) SetBackgroundWorkProducerInstanceResolved(notify func(sessionID, incarnationID, instanceID, producerID string, absent bool)) {
	m.backgroundWorkProducerInstanceResolved = notify
}

func (m *Manager) notifyBackgroundWorkProducerInstanceResolved(sessionID, incarnationID, instanceID string, metadata map[string]interface{}, absent bool) {
	if notify := m.backgroundWorkProducerInstanceResolved; notify != nil {
		notify(sessionID, incarnationID, instanceID, getMetadataString(metadata, metadataAgentctlProducerID), absent)
	}
}

// SetBackgroundWorkProducerDisposed installs the durable exact-producer
// fence writer used before acknowledging disposal receipts.
func (m *Manager) SetBackgroundWorkProducerDisposed(notify func(context.Context, string, string) error) {
	m.backgroundWorkProducerDisposed = notify
	if m.executorRegistry == nil {
		return
	}
	callback := func(ctx context.Context, sessionID string, result agentctltypes.TeardownResult) error {
		if notify == nil {
			return nil
		}
		return notify(ctx, sessionID, result.ProducerID)
	}
	for _, runtime := range m.executorRegistry.List() {
		backend, err := m.executorRegistry.GetBackend(runtime)
		if err != nil {
			continue
		}
		switch b := backend.(type) {
		case *DockerExecutor:
			b.producerDisposed = callback
		case *StandaloneExecutor:
			b.producerDisposed = callback
		case *KubernetesExecutor:
			b.producerDisposed = callback
		}
	}
}

// ProbeBackgroundWorkProducer probes one exact background-work producer
// through the agentctl instance that reported it, never the session's current
// execution. The instance is alive for the producer when it reports the same
// process-manager ID, and the producer is dead when the instance reports
// another one. An untracked instance or a failed probe is inconclusive.
func (m *Manager) ProbeBackgroundWorkProducer(
	ctx context.Context, instanceID, producerID string,
) (alive, dead bool, err error) {
	execution, ok := m.executionStore.Get(instanceID)
	if !ok || producerID == "" {
		return false, false, nil
	}
	client, release := execution.AcquireAgentCtlClient()
	if client == nil {
		return false, false, nil
	}
	defer release()
	status, err := client.GetDeliveryStatus(ctx, execution.DeliveryStreamID)
	if err != nil || status == nil || status.ProcessManagerID == "" {
		return false, false, err
	}
	if err := validateAuthenticatedDeliveryDescriptor(execution, status); err != nil {
		return false, false, err
	}
	if status.ProcessManagerID == producerID {
		return true, false, nil
	}
	return false, true, nil
}
