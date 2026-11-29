package lifecycle

import "context"

// SetBackgroundWorkProducerInstanceResolved wires exact runtime evidence
// before recovery and lifecycle workers start.
func (m *Manager) SetBackgroundWorkProducerInstanceResolved(notify func(sessionID, instanceID string, absent bool)) {
	m.backgroundWorkProducerInstanceResolved = notify
}

func (m *Manager) notifyBackgroundWorkProducerInstanceResolved(sessionID, instanceID string, absent bool) {
	if notify := m.backgroundWorkProducerInstanceResolved; notify != nil {
		notify(sessionID, instanceID, absent)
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
