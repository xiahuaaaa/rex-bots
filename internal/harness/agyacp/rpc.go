package agyacp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// RPCError represents a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) ErrorCode() int {
	if e == nil {
		return 0
	}
	return e.Code
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	if len(e.Data) > 0 {
		return fmt.Sprintf("jsonrpc error %d: %s (%s)", e.Code, e.Message, string(e.Data))
	}
	return fmt.Sprintf("jsonrpc error %d: %s", e.Code, e.Message)
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type rpcRequestMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  any             `json:"params,omitempty"`
}

type rpcNotificationMsg struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponseMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type rpcResult struct {
	raw json.RawMessage
	err error
}

type rpcRequestHandler func(id json.RawMessage, method string, params json.RawMessage)
type rpcNotifyHandler func(method string, params json.RawMessage)

// rpcConn is a thread-safe NDJSON JSON-RPC 2.0 transport over stdio.
// All JSON-RPC IDs are kept as raw json.RawMessage so string IDs such as
// "jetski-acp-front:2" are preserved verbatim.
type rpcConn struct {
	r         io.Reader
	w         io.Writer
	onRequest rpcRequestHandler
	onNotify  rpcNotifyHandler

	writeMu sync.Mutex
	nextID  atomic.Int64

	mu       sync.Mutex
	pending  map[string]chan rpcResult
	closed   bool
	closeErr error

	readDone chan struct{}
}

func newRPCConn(r io.Reader, w io.Writer, onRequest rpcRequestHandler, onNotify rpcNotifyHandler) *rpcConn {
	c := &rpcConn{
		r:         r,
		w:         w,
		onRequest: onRequest,
		onNotify:  onNotify,
		pending:   make(map[string]chan rpcResult),
		readDone:  make(chan struct{}),
	}
	go c.readLoop()
	return c
}

func normalizeRawID(raw json.RawMessage) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false
	}
	cp := make(json.RawMessage, len(trimmed))
	copy(cp, trimmed)
	return cp, true
}

func (c *rpcConn) writeLine(payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	data = append(data, '\n')

	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	_, err = c.w.Write(data)
	return err
}

// Call sends a JSON-RPC request and blocks until a response arrives, ctx expires,
// or the underlying stream closes.
func (c *rpcConn) Call(ctx context.Context, method string, params any, out any) error {
	idNum := c.nextID.Add(1)
	rawID := json.RawMessage(strconv.FormatInt(idNum, 10))
	key := string(rawID)

	ch := make(chan rpcResult, 1)

	c.mu.Lock()
	if c.closed {
		err := c.closeErr
		c.mu.Unlock()
		if err == nil {
			err = io.EOF
		}
		return err
	}
	c.pending[key] = ch
	c.mu.Unlock()

	msg := rpcRequestMsg{
		JSONRPC: "2.0",
		ID:      rawID,
		Method:  method,
		Params:  params,
	}
	if err := c.writeLine(msg); err != nil {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return fmt.Errorf("jsonrpc write %s: %w", method, err)
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return res.err
		}
		if out != nil && len(res.raw) > 0 && !bytes.Equal(bytes.TrimSpace(res.raw), []byte("null")) {
			if err := json.Unmarshal(res.raw, out); err != nil {
				return fmt.Errorf("jsonrpc decode %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return ctx.Err()
	}
}

// Notify sends a JSON-RPC notification (no id, no response expected).
func (c *rpcConn) Notify(method string, params any) error {
	c.mu.Lock()
	closed := c.closed
	closeErr := c.closeErr
	c.mu.Unlock()
	if closed {
		if closeErr != nil {
			return closeErr
		}
		return io.EOF
	}
	return c.writeLine(rpcNotificationMsg{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
}

// Respond sends a JSON-RPC response using the exact raw ID supplied by the peer.
func (c *rpcConn) Respond(rawID json.RawMessage, result any, rpcErr *RPCError) error {
	id, ok := normalizeRawID(rawID)
	if !ok {
		return errors.New("jsonrpc respond: missing id")
	}
	msg := rpcResponseMsg{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
		Error:   rpcErr,
	}
	if rpcErr == nil && result == nil {
		msg.Result = json.RawMessage("{}")
	}
	return c.writeLine(msg)
}

func (c *rpcConn) readLoop() {
	defer close(c.readDone)

	br := bufio.NewReaderSize(c.r, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				c.handleLine(trimmed)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				c.failAll(io.EOF)
			} else {
				c.failAll(err)
			}
			return
		}
	}
}

func (c *rpcConn) handleLine(line []byte) {
	var env rpcEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		// Ignore non-JSON noise lines that a subprocess might emit.
		return
	}

	rawID, hasID := normalizeRawID(env.ID)

	// Case 1: Response to one of our outgoing requests.
	if env.Method == "" && hasID {
		key := string(rawID)
		c.mu.Lock()
		ch, ok := c.pending[key]
		if ok {
			delete(c.pending, key)
		}
		c.mu.Unlock()
		if ok {
			if env.Error != nil {
				ch <- rpcResult{err: env.Error}
			} else {
				raw := make(json.RawMessage, len(env.Result))
				copy(raw, env.Result)
				ch <- rpcResult{raw: raw}
			}
		}
		return
	}

	// Case 2: Incoming peer-to-host request (e.g. session/request_permission with string ID).
	if env.Method != "" && hasID {
		if c.onRequest != nil {
			params := cloneRaw(env.Params)
			c.onRequest(rawID, env.Method, params)
		} else {
			_ = c.Respond(rawID, nil, &RPCError{
				Code:    -32601,
				Message: "method not found: " + env.Method,
			})
		}
		return
	}

	// Case 3: Notification (no ID).
	if env.Method != "" {
		if c.onNotify != nil {
			c.onNotify(env.Method, cloneRaw(env.Params))
		}
	}
}

func (c *rpcConn) failAll(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.closeErr = err
	pending := c.pending
	c.pending = make(map[string]chan rpcResult)
	c.mu.Unlock()

	for _, ch := range pending {
		ch <- rpcResult{err: err}
	}
}

func (c *rpcConn) close(err error) {
	if err == nil {
		err = io.EOF
	}
	c.failAll(err)
}

func (c *rpcConn) waitReadDone() {
	<-c.readDone
}

// waitReadDoneTimeout waits up to timeout for readLoop to exit, returning true
// if it finished within the bound or false if it timed out (for example when a
// grandchild process inherited stdout and keeps the pipe open).
func (c *rpcConn) waitReadDoneTimeout(timeout time.Duration) bool {
	if timeout <= 0 {
		select {
		case <-c.readDone:
			return true
		default:
			return false
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-c.readDone:
		return true
	case <-timer.C:
		return false
	}
}

func cloneRaw(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	cp := make(json.RawMessage, len(trimmed))
	copy(cp, trimmed)
	return cp
}
