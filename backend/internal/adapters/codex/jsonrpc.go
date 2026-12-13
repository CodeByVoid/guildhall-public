package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const maxRPCLineBytes = 16 * 1024 * 1024 // 16 MiB cap for JSON-RPC 2.0 lines

// RPCError represents a JSON-RPC 2.0 error object returned by `codex app-server`.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("jsonrpc error %d: %s", e.Code, e.Message)
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type rpcCallResult struct {
	result json.RawMessage
	err    error
}

// RPCClient implements a bidirectional line-delimited JSON-RPC 2.0 client over stdio.
// Outbound requests are correlated by numeric ID, inbound notifications are delivered in strict
// wire order, and inbound server-to-client requests (e.g. approval requests) are handled
// concurrently without blocking the reader loop.
type RPCClient struct {
	stdin  io.WriteCloser
	stdout io.ReadCloser

	onNotification func(method string, params json.RawMessage)
	onRequest      func(ctx context.Context, rawID json.RawMessage, method string, params json.RawMessage) (any, *RPCError)
	onClosed       func(err error)

	writeMu sync.Mutex
	nextID  atomic.Int64

	pendMu   sync.Mutex
	pending  map[string]chan rpcCallResult
	closed   bool
	closeErr error

	reqCtx    context.Context
	reqCancel context.CancelFunc
	reqWG     sync.WaitGroup
	readDone  chan struct{}
	closeOnce sync.Once
}

// NewRPCClient constructs and starts reading from stdout on an RPCClient.
func NewRPCClient(
	stdin io.WriteCloser,
	stdout io.ReadCloser,
	onNotification func(method string, params json.RawMessage),
	onRequest func(ctx context.Context, rawID json.RawMessage, method string, params json.RawMessage) (any, *RPCError),
	onClosed func(err error),
) *RPCClient {
	reqCtx, reqCancel := context.WithCancel(context.Background())
	c := &RPCClient{
		stdin:          stdin,
		stdout:         stdout,
		onNotification: onNotification,
		onRequest:      onRequest,
		onClosed:       onClosed,
		pending:        make(map[string]chan rpcCallResult),
		reqCtx:         reqCtx,
		reqCancel:      reqCancel,
		readDone:       make(chan struct{}),
	}
	go c.readLoop()
	return c
}

// Call sends a JSON-RPC 2.0 request and waits for its correlated response or ctx cancellation.
func (c *RPCClient) Call(ctx context.Context, method string, params any, resultOut any) error {
	id := c.nextID.Add(1)
	idKey := strconv.FormatInt(id, 10)
	ch := make(chan rpcCallResult, 1)

	c.pendMu.Lock()
	if c.closed {
		err := c.closeErr
		c.pendMu.Unlock()
		if err == nil {
			err = io.EOF
		}
		return fmt.Errorf("codex rpc %s: connection closed: %w", method, err)
	}
	c.pending[idKey] = ch
	c.pendMu.Unlock()

	msg := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	if err := c.writeJSON(msg); err != nil {
		c.pendMu.Lock()
		delete(c.pending, idKey)
		c.pendMu.Unlock()
		return fmt.Errorf("codex rpc %s write: %w", method, err)
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return res.err
		}
		if resultOut != nil && len(res.result) > 0 && string(res.result) != "null" {
			if err := json.Unmarshal(res.result, resultOut); err != nil {
				return fmt.Errorf("codex rpc %s decode result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.pendMu.Lock()
		delete(c.pending, idKey)
		c.pendMu.Unlock()
		return ctx.Err()
	}
}

// Notify sends a one-way JSON-RPC 2.0 notification (no ID, no response expected).
func (c *RPCClient) Notify(method string, params any) error {
	msg := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	return c.writeJSON(msg)
}

// Close closes the underlying stdio pipes and cancels any in-flight RPC calls or request handlers.
func (c *RPCClient) Close() error {
	c.closeOnce.Do(func() {
		c.reqCancel()
		if c.stdin != nil {
			_ = c.stdin.Close()
		}
		if c.stdout != nil {
			_ = c.stdout.Close()
		}
		<-c.readDone
		c.reqWG.Wait()
	})
	return nil
}

// Done returns a channel closed when the stdout read loop terminates.
func (c *RPCClient) Done() <-chan struct{} {
	return c.readDone
}

func (c *RPCClient) writeJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.stdin == nil {
		return errors.New("codex rpc: stdin unavailable")
	}
	_, err = c.stdin.Write(raw)
	return err
}

func (c *RPCClient) readLoop() {
	var readErr error
	defer func() {
		c.reqCancel()
		c.pendMu.Lock()
		c.closed = true
		c.closeErr = readErr
		pending := c.pending
		c.pending = make(map[string]chan rpcCallResult)
		c.pendMu.Unlock()

		closeErr := readErr
		if closeErr == nil {
			closeErr = io.EOF
		}
		for _, ch := range pending {
			ch <- rpcCallResult{err: closeErr}
		}
		close(c.readDone)
		if c.onClosed != nil {
			c.onClosed(readErr)
		}
	}()

	if c.stdout == nil {
		readErr = io.EOF
		return
	}
	reader := bufio.NewReaderSize(c.stdout, 64*1024)
	for {
		line, err := readBoundedLine(reader, maxRPCLineBytes)
		if len(line) > 0 {
			c.dispatchLine(line)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			return
		}
	}
}

func (c *RPCClient) dispatchLine(line []byte) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return
	}
	var env rpcEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		if c.onNotification != nil {
			c.onNotification("invalid_json", nil)
		}
		return
	}

	hasID := hasNonNullID(env.ID)
	hasMethod := strings.TrimSpace(env.Method) != ""

	switch {
	case hasMethod && !hasID:
		// Server -> Client notification (delivered in wire order).
		if c.onNotification != nil {
			c.onNotification(env.Method, env.Params)
		}

	case hasMethod && hasID:
		// Server -> Client JSON-RPC request (e.g. approval request). Handle concurrently so
		// policy evaluation or MCP approval bridge never stalls the stdout reader loop.
		rawID := append(json.RawMessage(nil), env.ID...)
		params := append(json.RawMessage(nil), env.Params...)
		method := env.Method
		c.reqWG.Add(1)
		go func() {
			defer c.reqWG.Done()
			var (
				res    any
				rpcErr *RPCError
			)
			if c.onRequest != nil {
				res, rpcErr = c.onRequest(c.reqCtx, rawID, method, params)
			} else {
				rpcErr = &RPCError{Code: -32601, Message: "method not handled: " + method}
			}
			resp := map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(rawID),
			}
			if rpcErr != nil {
				resp["error"] = rpcErr
			} else {
				if res == nil {
					res = map[string]any{}
				}
				resp["result"] = res
			}
			_ = c.writeJSON(resp)
		}()

	case hasID:
		// Server -> Client response matching an outbound Call.
		idKey := strings.TrimSpace(string(env.ID))
		c.pendMu.Lock()
		ch, ok := c.pending[idKey]
		if ok {
			delete(c.pending, idKey)
		}
		c.pendMu.Unlock()
		if ok {
			if env.Error != nil {
				ch <- rpcCallResult{err: env.Error}
			} else {
				ch <- rpcCallResult{result: env.Result}
			}
		}

	default:
		// Unmatched error response with null/missing ID (e.g. response to an unsupported notification) — ignore safely.
	}
}

func hasNonNullID(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "" && trimmed != "null"
}

func readBoundedLine(r *bufio.Reader, limit int) ([]byte, error) {
	var buf bytes.Buffer
	for {
		chunk, isPrefix, err := r.ReadLine()
		if len(chunk) > 0 {
			remaining := limit - buf.Len()
			if remaining > 0 {
				if len(chunk) > remaining {
					buf.Write(chunk[:remaining])
				} else {
					buf.Write(chunk)
				}
			}
		}
		if err != nil {
			return buf.Bytes(), err
		}
		if !isPrefix {
			return buf.Bytes(), nil
		}
	}
}
