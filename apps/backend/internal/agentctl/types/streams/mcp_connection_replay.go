package streams

import (
	"cmp"
	"slices"
)

// MCPReplayItem keeps a retained observation at its original stream position.
type MCPReplayItem[T any] struct {
	Order int
	Value T
}

// MCPConnectionReplay buffers one attachment attempt until its preamble is
// published. Callers own synchronization and keep attempts in separate buffers.
// A connection transition starts a new coalescing segment for that server.
type MCPConnectionReplay[T any] struct {
	items     []MCPReplayItem[T]
	servers   map[string]mcpReplaySegment
	lastOrder int
	counts    [mcpReplayClassCount]int
	reordered bool
}

type mcpReplaySegment struct {
	connection string
	slots      [mcpReplayTransition]int // one-based indices; zero is absent
}

const (
	mcpReplayProtocol = iota
	mcpReplayCatalog
	mcpReplayUsage
	mcpReplayTransition
	mcpReplayClassCount
)

// These are independent bounds on retained slots, not on incoming frames.
// Neither hot tool calls nor repeated catalogs can spend the transition budget.
const maxMCPConnectionReplaySlotsPerClass = 64

// Keep retains connection evidence. Pass zero for local arrival order, or an
// external increasing ordinal when replay also contains non-connection events.
func (r *MCPConnectionReplay[T]) Keep(order int, evidence *MCPAttachmentEvidence, value *T) {
	if order == 0 {
		order = r.lastOrder + 1
	}
	r.lastOrder = order
	class := mcpReplayClass(evidence.Kind)
	if class == mcpReplayTransition {
		if r.append(class, order, value) {
			delete(r.servers, evidence.ServerName)
		}
		return
	}
	segment := r.servers[evidence.ServerName]
	if segment.connection != evidence.ConnectionID {
		segment = mcpReplaySegment{connection: evidence.ConnectionID}
	}
	if slot := segment.slots[class]; slot != 0 {
		// Protocol acceptance establishes the first observation. Usage and
		// catalog snapshots carry the newest evidence in this segment.
		if class != mcpReplayProtocol {
			r.items[slot-1] = MCPReplayItem[T]{Order: order, Value: *value}
			r.reordered = r.reordered || slot != len(r.items)
		}
		return
	}
	if r.append(class, order, value) {
		segment.slots[class] = len(r.items)
		if r.servers == nil {
			r.servers = make(map[string]mcpReplaySegment)
		}
		r.servers[evidence.ServerName] = segment
	}
}

func mcpReplayClass(kind MCPAttachmentEvidenceKind) int {
	switch kind {
	case MCPAttachmentEvidenceProtocolAccepted:
		return mcpReplayProtocol
	case MCPAttachmentEvidenceToolsListObserved:
		return mcpReplayCatalog
	case MCPAttachmentEvidenceToolCallObserved:
		return mcpReplayUsage
	default:
		return mcpReplayTransition
	}
}

func (r *MCPConnectionReplay[T]) append(class, order int, value *T) bool {
	if r.counts[class] >= maxMCPConnectionReplaySlotsPerClass {
		return false
	}
	r.counts[class]++
	r.items = append(r.items, MCPReplayItem[T]{Order: order, Value: *value})
	return true
}

// Drain transfers the retained events in stream order and resets the buffer.
func (r *MCPConnectionReplay[T]) Drain() []MCPReplayItem[T] {
	items := r.items
	if r.reordered {
		slices.SortFunc(items, func(a, b MCPReplayItem[T]) int { return cmp.Compare(a.Order, b.Order) })
	}
	*r = MCPConnectionReplay[T]{}
	return items
}
