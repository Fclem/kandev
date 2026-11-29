package lifecycle

import (
	"sync"

	"github.com/google/uuid"
)

// executionCounterEpoch is a random identity for one AgentExecution object,
// which owns the prompt-generation counter. A rebuilt object gets a new epoch
// even when it reuses the same AgentExecutionID.
type executionCounterEpoch struct {
	once  sync.Once
	value string
}

// CounterEpoch returns this execution object's counter epoch, created on
// first use.
func (e *AgentExecution) CounterEpoch() string {
	e.counterEpoch.once.Do(func() { e.counterEpoch.value = uuid.NewString() })
	return e.counterEpoch.value
}
