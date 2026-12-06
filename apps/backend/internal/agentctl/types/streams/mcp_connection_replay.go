package streams

import (
	"cmp"
	"slices"

	"github.com/kandev/kandev/internal/mcp/profile"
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
	// Legacy connection IDs belong to the finite builtin runtime namespace.
	// A later batch cannot compact the close of a lifetime already published.
	frontier map[string]*mcpReplayFrontier[T]
}

type mcpReplayFrontier[T any] struct {
	id     string
	order  int
	close  MCPReplayItem[T]
	closed bool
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
	if connection.id != "" && r.keepPublishedClose(connection, key.kind, order, value) {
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

func (r *MCPConnectionReplay[T]) keepPublishedClose(connection mcpReplayConnection, kind MCPAttachmentEvidenceKind, order int, value *T) bool {
	current := r.frontier[connection.server]
	if current == nil || current.id != connection.id {
		return false
	}
	if current.closed || current.close.Order != 0 {
		return true
	}
	if kind != MCPAttachmentEvidenceConnectionClosed {
		return false
	}
	current.close = MCPReplayItem[T]{Order: order, Value: *value}
	return true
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
		if published := r.frontier[key.server]; published != nil && key.id == published.id {
			continue
		}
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

// Drain transfers the retained events in stream order, retaining the consumer's
// connection frontier for frames arriving while this batch is published.
func (r *MCPConnectionReplay[T]) Drain() []MCPReplayItem[T] {
	count := 0
	for _, current := range r.frontier {
		if current.close.Order != 0 {
			count++
		}
	}
	for _, bucket := range r.buckets {
		count += len(bucket)
	}
	if count == 0 {
		return nil
	}
	items := make([]MCPReplayItem[T], 0, count)
	for _, current := range r.frontier {
		if current.close.Order != 0 {
			items = append(items, current.close)
			current.close = MCPReplayItem[T]{}
			current.closed = true
		}
	}
	for _, bucket := range r.buckets {
		for key, item := range bucket {
			items = append(items, item)
			r.advanceFrontier(key, item.Order)
		}
	}
	for _, current := range r.frontier {
		current.order = 0
	}
	slices.SortFunc(items, func(a, b MCPReplayItem[T]) int { return cmp.Compare(a.Order, b.Order) })
	r.buckets = [mcpReplayClassCount]map[mcpReplayKey]MCPReplayItem[T]{}
	return items
}

func (r *MCPConnectionReplay[T]) advanceFrontier(key mcpReplayKey, order int) {
	if key.id == "" || profile.BuiltinPackageForRuntimeName(key.server) == "" {
		return
	}
	if key.kind == MCPAttachmentEvidenceConnectionClosed {
		return
	}
	current := r.frontier[key.server]
	if current == nil {
		current = new(mcpReplayFrontier[T])
		if r.frontier == nil {
			r.frontier = make(map[string]*mcpReplayFrontier[T])
		}
		r.frontier[key.server] = current
	}
	if order > current.order {
		current.closed = r.closeOrder(key.mcpReplayConnection) > order || (current.id == key.id && current.closed)
		current.id, current.order = key.id, order
	}
}
