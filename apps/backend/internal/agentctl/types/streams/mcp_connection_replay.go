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
// Activity never opens a new coalescing segment for another connection.
type MCPConnectionReplay[T any] struct {
	buckets   [mcpReplayClassCount]map[mcpReplayKey]MCPReplayItem[T]
	lastOrder int
}

type mcpReplayConnection struct {
	server string
	id     string
}

type mcpReplayKey struct {
	mcpReplayConnection
	kind MCPAttachmentEvidenceKind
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
	connection := mcpReplayConnection{server: evidence.ServerName, id: evidence.ConnectionID}
	key := mcpReplayKey{connection, evidence.Kind}
	if connection.id != "" && r.closeOrder(connection) != 0 {
		return
	}
	class := mcpReplayClass(key.kind)
	bucket := r.buckets[class]
	if _, ok := bucket[key]; ok {
		switch key.kind {
		case MCPAttachmentEvidenceProtocolAccepted, MCPAttachmentEvidenceInitializeObserved,
			MCPAttachmentEvidenceSessionAccepted, MCPAttachmentEvidenceConnectionClosed:
			return // Keep the first evidence of each boundary.
		}
	} else if len(bucket) == maxMCPConnectionReplaySlotsPerClass {
		r.makeRoom(bucket, connection.server)
	}
	if bucket == nil {
		bucket = make(map[mcpReplayKey]MCPReplayItem[T])
		r.buckets[class] = bucket
	}
	bucket[key] = MCPReplayItem[T]{Order: order, Value: *value}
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

func (r *MCPConnectionReplay[T]) closeOrder(connection mcpReplayConnection) int {
	return r.buckets[mcpReplayTransition][mcpReplayKey{connection, MCPAttachmentEvidenceConnectionClosed}].Order
}

// Under pressure reclaim an obsolete lifetime before replacing live evidence.
// Prefer compaction within the same server so churn cannot erase unrelated
// servers' close/reconnect evidence while it has obsolete evidence of its own.
func (r *MCPConnectionReplay[T]) makeRoom(bucket map[mcpReplayKey]MCPReplayItem[T], server string) {
	var victim mcpReplayKey
	var priority, oldest int
	for key, item := range bucket {
		rank, order := 0, item.Order
		if closed := r.closeOrder(key.mcpReplayConnection); key.id != "" && closed != 0 {
			order = closed
			rank = 1
			if key.server == server {
				rank = 2
			}
		}
		if oldest == 0 || rank > priority || (rank == priority && order < oldest) {
			victim, priority, oldest = key, rank, order
		}
	}
	if priority == 0 {
		delete(bucket, victim)
		return
	}
	for _, retained := range r.buckets {
		for key := range retained {
			if key.mcpReplayConnection == victim.mcpReplayConnection {
				delete(retained, key)
			}
		}
	}
}

// Drain transfers the retained events in stream order and resets the buffer.
func (r *MCPConnectionReplay[T]) Drain() []MCPReplayItem[T] {
	count := 0
	for _, bucket := range r.buckets {
		count += len(bucket)
	}
	if count == 0 {
		return nil
	}
	items := make([]MCPReplayItem[T], 0, count)
	for _, bucket := range r.buckets {
		for _, item := range bucket {
			items = append(items, item)
		}
	}
	slices.SortFunc(items, func(a, b MCPReplayItem[T]) int { return cmp.Compare(a.Order, b.Order) })
	*r = MCPConnectionReplay[T]{}
	return items
}
