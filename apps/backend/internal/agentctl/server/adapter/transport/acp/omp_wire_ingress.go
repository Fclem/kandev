package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"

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
		stamps: make(chan ompIngressStamp, capacity+2),
	}
	return wire, wire
}

type ompWireIngress struct {
	*acpclient.Client
	adapter *Adapter
	reader  *bufio.Reader
	pending []byte
	stamps  chan ompIngressStamp
}

type ompWireHeader struct {
	JSONRPC string
	ID      *json.RawMessage
	Method  string
	Params  ompWireSession
	Result  ompWireResult
	Error   *acp.RequestError
}

// These headers don't retain update payloads. Invalid params still get a FIFO
// slot: the SDK's raw callback precedes typed notification decoding.
type ompWireSession struct{ SessionID string }

func (s *ompWireSession) UnmarshalJSON(data []byte) error {
	type session ompWireSession
	*s = ompWireSession{}
	_ = json.Unmarshal(data, (*session)(s))
	return nil
}

type ompWireResult struct {
	present, object bool
	StopReason      string
}

func (r *ompWireResult) UnmarshalJSON(data []byte) error {
	type result ompWireResult
	*r = ompWireResult{present: true, object: data[0] == '{'}
	if r.object {
		_ = json.Unmarshal(data, (*result)(r))
	}
	return nil
}

func (h ompWireHeader) requestID() uint64 {
	if h.ID == nil {
		return 0
	}
	// The SDK issues positive integer IDs; OMP echoes them as integers.
	id, err := strconv.ParseUint(string(*h.ID), 10, 64)
	if err != nil {
		return 0
	}
	return id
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
	var frame ompWireHeader
	if json.Unmarshal(line, &frame) != nil {
		return nil // Let the SDK report malformed JSON-RPC.
	}
	s := w.adapter.omp
	switch {
	case frame.ID == nil && frame.Method == acp.ClientMethodSessionUpdate:
		stamp := s.captureIngress(frame.Params.SessionID)
		select {
		case w.stamps <- stamp:
		default:
			return acp.ErrNotificationQueueOverflow
		}
	case frame.Method == "" && frame.JSONRPC == ompJSONRPCVersion && frame.ID != nil:
		s.observeWireResponse(frame)
	}
	return nil
}

func (w *ompWireIngress) HandleRawSessionUpdate(_ context.Context, data json.RawMessage) (bool, error) {
	var stamp ompIngressStamp
	select {
	case stamp = <-w.stamps:
	default:
		return true, acp.NewInvalidRequest(nil)
	}
	var n acp.SessionNotification
	if err := json.Unmarshal(data, &n); err != nil {
		return true, acp.NewInvalidParams(err.Error())
	}
	if err := n.Validate(); err != nil {
		return true, acp.NewInvalidParams(err.Error())
	}
	if string(n.SessionId) != stamp.sessionID {
		return true, acp.NewInvalidParams(nil)
	}
	w.adapter.enqueueStampedACPUpdate(n, &stamp)
	return true, nil
}

// session/update must travel through the ordered notification path above.
func (*ompWireIngress) SessionUpdate(context.Context, acp.SessionNotification) error {
	return acp.NewInvalidRequest(nil)
}
