package lifecycle

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
)

const metadataAgentctlProducerID = "agentctl_producer_id"

type producerDisposalNotifier func(context.Context, string, types.TeardownResult) error

type guardedDisposalClient interface {
	DisposeGuarded(context.Context, string, types.TeardownRequest) (types.TeardownResult, error)
	AckDisposalReceipt(context.Context, string, types.TeardownRequest) error
}

func (instance *ExecutorInstance) disposeAgentctl(ctx context.Context, control *agentctl.ControlClient, instanceID string) error {
	request := instance.teardownRequest
	if request.ProducerID == "" {
		request.ProducerID = getMetadataString(instance.Metadata, metadataAgentctlProducerID)
		if request.ProducerID == "" {
			return disposeLegacyAgentctl(ctx, control, instanceID, instance.SessionID)
		}
		request.AttemptID = uuid.NewString()
		request.Intent = types.TeardownDrain
		instance.teardownRequest = request
	}
	return disposeAgentctlProducer(ctx, control, instanceID, instance.SessionID, request, instance.producerDisposed)
}

func disposeLegacyAgentctl(ctx context.Context, control *agentctl.ControlClient, instanceID, sessionID string) error {
	info, err := control.GetInstance(ctx, instanceID)
	if err != nil {
		return fmt.Errorf("identify legacy agentctl disposal target: %w", err)
	}
	if info.ID != instanceID || info.SessionID != sessionID || info.GuardedDispose || info.ProducerID != "" {
		return errTeardownPeerChanged
	}
	return control.DeleteInstance(ctx, instanceID)
}

func disposeAgentctlProducer(
	ctx context.Context, control guardedDisposalClient, instanceID, sessionID string,
	request types.TeardownRequest, notify producerDisposalNotifier,
) error {
	result, err := control.DisposeGuarded(ctx, instanceID, request)
	if err != nil {
		return err
	}
	if result.State == types.TeardownDisposed || result.State == types.TeardownAbandoned {
		if !result.Reaped || result.ProducerID != request.ProducerID {
			return errors.New("guarded disposal did not prove exact producer termination")
		}
		if notify != nil {
			if err = notify(ctx, sessionID, result); err != nil {
				return fmt.Errorf("record exact producer termination: %w", err)
			}
		}
	}
	if result.State != types.TeardownDisposed {
		if result.CleanupError != "" {
			return fmt.Errorf("guarded disposal is %s: %s", result.State, result.CleanupError)
		}
		return ErrExecutionTeardownClosing
	}
	// The exact receipt is no longer needed once its evidence is durable.
	// A lost receipt acknowledgement does not undo the verified disposal.
	if notify != nil {
		_ = control.AckDisposalReceipt(ctx, instanceID, request)
	}
	return nil
}

type legacyAgentctlDisposal interface {
	DeleteInstance(context.Context, string) error
}

func disposeCapturedAgentctl(
	ctx context.Context, control legacyAgentctlDisposal, info *agentctl.InstanceInfo,
	intent types.TeardownIntent, notify producerDisposalNotifier,
) error {
	if info == nil || info.ID == "" {
		return errors.New("no authenticated agentctl disposal target")
	}
	if !info.GuardedDispose && info.ProducerID == "" {
		return control.DeleteInstance(ctx, info.ID)
	}
	guarded, ok := control.(guardedDisposalClient)
	if !ok || !info.GuardedDispose || info.ProducerID == "" {
		return errors.New("guarded agentctl disposal is unavailable for the captured producer")
	}
	identity := "kandev/guarded-dispose/v1/" + info.ProducerID + "\x00" + info.ID + "\x00" + string(intent)
	request := types.TeardownRequest{AttemptID: uuid.NewSHA1(uuid.NameSpaceOID, []byte(identity)).String(), ProducerID: info.ProducerID, Intent: intent}
	return disposeAgentctlProducer(ctx, guarded, info.ID, info.SessionID, request, notify)
}

func checkRetainedTeardownCandidate(info *agentctl.InstanceInfo) error {
	if info == nil {
		return nil
	}
	if info.JournalHeldPath != "" || info.Status == string(types.TeardownAbandoned) {
		return ErrRetainedJournalHeld
	}
	// A stopping or closing instance may be disposing at instance level,
	// which its process ledger does not list.
	if info.Status == instanceStatusStopping || info.Status == string(types.TeardownClosing) {
		return ErrExecutionTeardownClosing
	}
	if info.JournalIOStalled {
		return ErrRetainedStorageBusy
	}
	for _, attempt := range info.TeardownAttempts {
		if attempt.State == types.TeardownClosing || attempt.State == types.TeardownRunning {
			return ErrExecutionTeardownClosing
		}
	}
	return nil
}

// instanceStatusStopping is agentctl's instance status while a stop runs.
const instanceStatusStopping = "stopping"

func capturedAgentctlProducer(metadata map[string]interface{}, capable bool, producerID string) map[string]interface{} {
	if !capable {
		delete(metadata, metadataAgentctlProducerID)
		return metadata
	}
	if metadata == nil {
		metadata = make(map[string]interface{})
	}
	metadata[metadataAgentctlProducerID] = producerID
	return metadata
}
