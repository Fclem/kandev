package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/coder/acp-go-sdk"
	acpclient "github.com/kandev/kandev/internal/agentctl/server/acp"
)

const (
	ompMaxWireLine    = 64 << 20 // ACP SDK's JSON-RPC line limit.
	ompJSONRPCVersion = "2.0"
)

// The SDK waits for its notification watermark only while a request still has
// a waiter. This tap sees the same read order even after local cancellation.
// The SDK still owns RPC dispatch and the ordered, bounded notification queue.
func (a *Adapter) ompWireIngress(client *acpclient.Client, reader io.Reader, capacity int) (acp.Client, io.Reader) {
	if a.omp == nil {
		return client, reader
	}
	wire := &ompWireIngress{
		Client: client, adapter: a, reader: bufio.NewReader(reader),
		// One notification may be executing and one may be ahead of SDK admission.
		updates: make(chan ompWireUpdate, capacity+2),
	}
	return wire, wire
}

type ompWireIngress struct {
	*acpclient.Client
	adapter *Adapter
	reader  *bufio.Reader
	pending []byte
	updates chan ompWireUpdate
}

type ompWireHeader struct {
	JSONRPC string
	ID      *json.RawMessage
	Method  string
	Result  json.RawMessage
	Error   json.RawMessage
}

// Keep a FIFO slot even for invalid params: the SDK invokes the raw handler
// before typed decoding. Decode valid notifications only once, at read time.
type ompWireUpdate struct {
	evidence *ompEvidence
	err      error
}

type ompWireNotification struct {
	notif acp.SessionNotification
	err   error
}

func (n *ompWireNotification) UnmarshalJSON(data []byte) error {
	n.err = json.Unmarshal(data, &n.notif)
	return nil
}

type ompWireSession struct{ SessionID string }

func (s *ompWireSession) UnmarshalJSON(data []byte) error {
	type session ompWireSession
	*s = ompWireSession{}
	_ = json.Unmarshal(data, (*session)(s))
	return nil
}

// Match the SDK's typed result decoder and strict remote-error envelope.
// The tap also sees replies after the SDK has dropped the local waiter.
func (h ompWireHeader) decodeResponse(result any) bool {
	if h.JSONRPC != ompJSONRPCVersion || (h.Result == nil) == (h.Error == nil) {
		return false
	}
	if h.Error == nil {
		return json.Unmarshal(h.Result, result) == nil
	}
	var remote struct {
		Code    *int    `json:"code"`
		Message *string `json:"message"`
	}
	return json.Unmarshal(h.Error, &remote) == nil && remote.Code != nil && remote.Message != nil
}

func (h ompWireHeader) isPromptResponse() bool {
	var response acp.PromptResponse
	return h.decodeResponse(&response) && (h.Error != nil || response.StopReason != "")
}

func (h ompWireHeader) requestID() uint64 {
	if h.ID == nil {
		return 0
	}
	raw := string(*h.ID)
	if id, err := strconv.ParseUint(raw, 10, 64); err == nil {
		return id
	}
	return ompNumericReplyAlias(raw)
}

// The SDK matches exact numeric aliases (2.0 and 2e0 can consume request 2).
// Apply its bounds before reducing a numeric alias to our positive integer ID.
func ompNumericReplyAlias(raw string) uint64 {
	const sdkIDLimit = 4096
	if raw == "" || raw[0] < '0' || raw[0] > '9' {
		return 0
	}
	exponent := 0
	if at := strings.IndexAny(raw, "eE"); at >= 0 {
		var err error
		exponent, err = strconv.Atoi(raw[at+1:])
		if err != nil || exponent < -sdkIDLimit || exponent > sdkIDLimit {
			return 0
		}
		raw = raw[:at]
	}
	whole, fraction, _ := strings.Cut(raw, ".")
	exponent -= len(fraction)
	whole = strings.TrimLeft(whole, "0")
	if whole == "" {
		fraction = strings.TrimLeft(fraction, "0")
	}
	if len(whole)+len(fraction) > sdkIDLimit {
		return 0
	}
	tail := strings.TrimRight(fraction, "0")
	exponent += len(fraction) - len(tail)
	if tail == "" {
		head := strings.TrimRight(whole, "0")
		exponent += len(whole) - len(head)
		whole = head
	}
	digits := len(whole) + len(tail)
	if digits == 0 || exponent < 0 || exponent > 20-digits {
		return 0
	}
	if id, err := strconv.ParseUint(whole+tail+strings.Repeat("0", exponent), 10, 64); err == nil {
		return id
	}
	return 0
}

func (w *ompWireIngress) Read(dst []byte) (int, error) {
	if len(w.pending) == 0 {
		line, err := w.readLine()
		if err != nil {
			return 0, err
		}
		if err := w.observeLine(line); err != nil {
			return 0, err
		}
		w.pending = line
	}
	n := copy(dst, w.pending)
	if n == len(w.pending) {
		w.pending = nil
	} else {
		w.pending = w.pending[n:]
	}
	return n, nil
}

func (w *ompWireIngress) readLine() ([]byte, error) {
	line, err := w.reader.ReadSlice('\n')
	if err == bufio.ErrBufferFull {
		line = append([]byte(nil), line...)
		for err == bufio.ErrBufferFull && len(line) <= ompMaxWireLine {
			var chunk []byte
			chunk, err = w.reader.ReadSlice('\n')
			line = append(line, chunk...)
		}
	}
	if len(line) > ompMaxWireLine {
		return nil, fmt.Errorf("ACP JSON-RPC line exceeds %d bytes", ompMaxWireLine)
	}
	if err == io.EOF && len(line) != 0 {
		return line, nil
	}
	return line, err
}

func (w *ompWireIngress) observeLine(line []byte) error {
	var frame struct {
		ompWireHeader
		Params ompWireNotification
	}
	if json.Unmarshal(line, &frame) != nil {
		return nil // Let the SDK report malformed JSON-RPC.
	}
	s := w.adapter.omp
	switch {
	case frame.ID == nil && frame.Method == acp.ClientMethodSessionUpdate:
		if len(w.updates) == cap(w.updates) { // Only this reader sends.
			return acp.ErrNotificationQueueOverflow
		}
		update := ompWireUpdate{err: frame.Params.err}
		if update.err == nil {
			update.err = frame.Params.notif.Validate()
		}
		if update.err == nil {
			update.evidence = s.admit(frame.Params.notif)
		}
		w.updates <- update
	case frame.Method == "" && frame.ID != nil:
		s.observeWireResponse(frame.ompWireHeader)
	}
	return nil
}

func (w *ompWireIngress) HandleRawSessionUpdate(context.Context, json.RawMessage) (bool, error) {
	select {
	case update := <-w.updates:
		if update.err != nil {
			return true, acp.NewInvalidParams(update.err.Error())
		}
		w.adapter.enqueueNotifWork(update.evidence.item)
		return true, nil
	default:
		return true, acp.NewInvalidRequest(nil)
	}
}

// session/update must travel through the ordered notification path above.
func (*ompWireIngress) SessionUpdate(context.Context, acp.SessionNotification) error {
	return acp.NewInvalidRequest(nil)
}
