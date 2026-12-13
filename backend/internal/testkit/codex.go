package testkit

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// CodexNotification is one JSON-RPC 2.0 notification emitted by FakeCodex during a turn.
type CodexNotification struct {
	Method string
	Params map[string]any
	Delay  time.Duration
}

// CodexTurnScript configures how FakeCodex responds to a `turn/start` RPC.
type CodexTurnScript struct {
	EventDelay    time.Duration
	Notifications []CodexNotification
	WaitForSteer  bool
	OnSteerNotify []CodexNotification
	WaitForStop   bool
	ErrorCode     int    // non-zero returns a JSON-RPC error on turn/start
	ErrorMessage  string // error message when ErrorCode != 0
	FinalStatus   string // "completed" (default), "failed", "interrupted"
	TokensIn      int64
	TokensOut     int64
	CostMicro     int64
}

// CodexRecordedCall stores one inbound JSON-RPC request received by FakeCodex.
type CodexRecordedCall struct {
	Method string
	Params json.RawMessage
}

// CodexProcess is one active stdio JSON-RPC session with FakeCodex.
type CodexProcess struct {
	Stdin  io.WriteCloser
	Stdout io.ReadCloser

	doneCh    chan error
	cancel    context.CancelFunc
	closeOnce sync.Once
	closeErr  error
}

// Close shuts down the fake Codex stdio pipes and waits for the loop to exit. Safe to call multiple times.
func (p *CodexProcess) Close() error {
	p.closeOnce.Do(func() {
		p.cancel()
		_ = p.Stdin.Close()
		_ = p.Stdout.Close()
		p.closeErr = <-p.doneCh
	})
	return p.closeErr
}

// FakeCodex simulates Codex's JSON-RPC 2.0 line-delimited stdio protocol (`initialize`,
// `thread/start`, `thread/resume`, `turn/start`, `turn/steer`, `turn/interrupt`, `shutdown`)
// for adapter tests (Dev Plan §3.10, WP-024, WP-103).
type FakeCodex struct {
	mu            sync.Mutex
	defaultScript CodexTurnScript
	queue         []CodexTurnScript
	calls         []CodexRecordedCall
	idSeq         atomic.Int64
}

// NewFakeCodex creates a FakeCodex initialized with DefaultCodexTurnScript.
func NewFakeCodex() *FakeCodex {
	return &FakeCodex{
		defaultScript: DefaultCodexTurnScript(),
	}
}

// DefaultCodexTurnScript returns a realistic Codex JSON-RPC turn notification sequence.
func DefaultCodexTurnScript() CodexTurnScript {
	return CodexTurnScript{
		EventDelay: 2 * time.Millisecond,
		Notifications: []CodexNotification{
			{Method: "item/reasoning/summaryTextDelta", Params: map[string]any{"itemId": "rsn_1", "delta": "Planning code edit"}},
			{Method: "item/started", Params: map[string]any{"item": map[string]any{"id": "cmd_1", "type": "commandExecution", "command": "go test ./..."}}},
			{Method: "item/commandExecution/outputDelta", Params: map[string]any{"itemId": "cmd_1", "delta": "PASS\n"}},
			{Method: "item/completed", Params: map[string]any{"item": map[string]any{"id": "cmd_1", "type": "commandExecution", "status": "completed", "exitCode": 0}}},
			{Method: "item/agentMessage/delta", Params: map[string]any{"itemId": "msg_1", "delta": "Tests pass via FakeCodex."}},
		},
		FinalStatus: "completed",
		TokensIn:    280,
		TokensOut:   64,
		CostMicro:   920,
	}
}

// SetDefaultScript sets the fallback script for `turn/start`.
func (f *FakeCodex) SetDefaultScript(s CodexTurnScript) {
	f.mu.Lock()
	f.defaultScript = s
	f.mu.Unlock()
}

// EnqueueScript appends FIFO turn scripts consumed by `turn/start`.
func (f *FakeCodex) EnqueueScript(scripts ...CodexTurnScript) {
	f.mu.Lock()
	f.queue = append(f.queue, scripts...)
	f.mu.Unlock()
}

// RecordedCalls returns a snapshot of all JSON-RPC methods received by FakeCodex.
func (f *FakeCodex) RecordedCalls() []CodexRecordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]CodexRecordedCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *FakeCodex) popScript() CodexTurnScript {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queue) > 0 {
		s := f.queue[0]
		f.queue = f.queue[1:]
		return s
	}
	return f.defaultScript
}

func (f *FakeCodex) recordCall(method string, params json.RawMessage) {
	cp := append(json.RawMessage(nil), params...)
	f.mu.Lock()
	f.calls = append(f.calls, CodexRecordedCall{Method: method, Params: cp})
	f.mu.Unlock()
}

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type jsonRPCNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type activeCodexTurn struct {
	turnID  string
	steerCh chan string
	stopCh  chan struct{}
	once    sync.Once
}

func (t *activeCodexTurn) stop() {
	t.once.Do(func() { close(t.stopCh) })
}

// Start spawns an in-memory Codex JSON-RPC line-protocol server attached to proc.Stdin / proc.Stdout.
func (f *FakeCodex) Start(ctx context.Context) *CodexProcess {
	runCtx, cancel := context.WithCancel(ctx)
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()

	proc := &CodexProcess{
		Stdin:  stdinW,
		Stdout: stdoutR,
		doneCh: make(chan error, 1),
		cancel: cancel,
	}

	go func() {
		defer func() {
			_ = stdoutW.Close()
			_ = stdinR.Close()
		}()

		var writeMu sync.Mutex
		writeJSON := func(v any) error {
			raw, err := json.Marshal(v)
			if err != nil {
				return err
			}
			raw = append(raw, '\n')
			writeMu.Lock()
			_, err = stdoutW.Write(raw)
			writeMu.Unlock()
			return err
		}

		var turnsMu sync.Mutex
		activeTurns := make(map[string]*activeCodexTurn)
		var turnWG sync.WaitGroup

		stopAllTurns := func() {
			turnsMu.Lock()
			for _, t := range activeTurns {
				t.stop()
			}
			turnsMu.Unlock()
		}

		go func() {
			<-runCtx.Done()
			stopAllTurns()
			_ = stdinR.Close()
		}()

		scanner := bufio.NewScanner(stdinR)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			line := scanner.Bytes()
			if len(line) == 0 {
				continue
			}
			var req jsonRPCRequest
			if err := json.Unmarshal(line, &req); err != nil {
				_ = writeJSON(jsonRPCResponse{
					JSONRPC: "2.0",
					ID:      json.RawMessage("null"),
					Error:   &jsonRPCError{Code: -32700, Message: "parse error"},
				})
				continue
			}
			f.recordCall(req.Method, req.Params)

			switch req.Method {
			case "initialize":
				_ = writeJSON(jsonRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result: map[string]any{
						"serverInfo":   map[string]any{"name": "fake-codex", "version": "0.1.0"},
						"capabilities": map[string]any{"steer": true, "resume": true},
					},
				})

			case "thread/start", "thread/resume":
				var p struct {
					ThreadID string `json:"threadId"`
				}
				_ = json.Unmarshal(req.Params, &p)
				tid := p.ThreadID
				if tid == "" {
					tid = fmt.Sprintf("cdx_thr_%d", f.idSeq.Add(1))
				}
				_ = writeJSON(jsonRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  map[string]any{"thread": map[string]any{"id": tid}},
				})

			case "turn/start":
				sc := f.popScript()
				if sc.ErrorCode != 0 {
					_ = writeJSON(jsonRPCResponse{
						JSONRPC: "2.0",
						ID:      req.ID,
						Error:   &jsonRPCError{Code: sc.ErrorCode, Message: sc.ErrorMessage},
					})
					continue
				}
				var p struct {
					ThreadID string `json:"threadId"`
					TurnID   string `json:"turnId"`
				}
				_ = json.Unmarshal(req.Params, &p)
				turnID := p.TurnID
				if turnID == "" {
					turnID = fmt.Sprintf("cdx_trn_%d", f.idSeq.Add(1))
				}
				at := &activeCodexTurn{
					turnID:  turnID,
					steerCh: make(chan string, 4),
					stopCh:  make(chan struct{}),
				}
				turnsMu.Lock()
				activeTurns[turnID] = at
				turnsMu.Unlock()

				_ = writeJSON(jsonRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  map[string]any{"turn": map[string]any{"id": turnID, "status": "inProgress"}},
				})

				turnWG.Add(1)
				go func(threadID string, trn *activeCodexTurn, script CodexTurnScript) {
					defer turnWG.Done()
					defer func() {
						turnsMu.Lock()
						delete(activeTurns, trn.turnID)
						turnsMu.Unlock()
					}()

					emit := func(n CodexNotification) bool {
						delay := n.Delay
						if delay == 0 {
							delay = script.EventDelay
						}
						if delay > 0 {
							t := time.NewTimer(delay)
							select {
							case <-t.C:
							case <-trn.stopCh:
								t.Stop()
								return false
							case <-runCtx.Done():
								t.Stop()
								return false
							}
						}
						params := make(map[string]any, len(n.Params)+2)
						for k, v := range n.Params {
							params[k] = v
						}
						if _, ok := params["turnId"]; !ok {
							params["turnId"] = trn.turnID
						}
						if threadID != "" {
							if _, ok := params["threadId"]; !ok {
								params["threadId"] = threadID
							}
						}
						return writeJSON(jsonRPCNotification{
							JSONRPC: "2.0",
							Method:  n.Method,
							Params:  params,
						}) == nil
					}

					_ = writeJSON(jsonRPCNotification{
						JSONRPC: "2.0",
						Method:  "turn/started",
						Params:  map[string]any{"threadId": threadID, "turnId": trn.turnID},
					})

					for _, n := range script.Notifications {
						if !emit(n) {
							_ = writeJSON(jsonRPCNotification{
								JSONRPC: "2.0",
								Method:  "turn/completed",
								Params: map[string]any{
									"threadId": threadID,
									"turn":     map[string]any{"id": trn.turnID, "status": "interrupted"},
								},
							})
							return
						}
					}

					if script.WaitForSteer {
						select {
						case txt := <-trn.steerCh:
							ns := script.OnSteerNotify
							if len(ns) == 0 {
								ns = []CodexNotification{
									{Method: "item/agentMessage/delta", Params: map[string]any{"itemId": "msg_steer", "delta": "Steered: " + txt}},
								}
							}
							for _, n := range ns {
								if !emit(n) {
									return
								}
							}
						case <-trn.stopCh:
							_ = writeJSON(jsonRPCNotification{
								JSONRPC: "2.0",
								Method:  "turn/completed",
								Params: map[string]any{
									"threadId": threadID,
									"turn":     map[string]any{"id": trn.turnID, "status": "interrupted"},
								},
							})
							return
						case <-runCtx.Done():
							return
						}
					} else if script.WaitForStop {
						select {
						case <-trn.stopCh:
							_ = writeJSON(jsonRPCNotification{
								JSONRPC: "2.0",
								Method:  "turn/completed",
								Params: map[string]any{
									"threadId": threadID,
									"turn":     map[string]any{"id": trn.turnID, "status": "interrupted"},
								},
							})
							return
						case <-runCtx.Done():
							return
						}
					}

					if script.TokensIn > 0 || script.TokensOut > 0 {
						_ = writeJSON(jsonRPCNotification{
							JSONRPC: "2.0",
							Method:  "thread/tokenUsage/updated",
							Params: map[string]any{
								"threadId":  threadID,
								"turnId":    trn.turnID,
								"tokensIn":  script.TokensIn,
								"tokensOut": script.TokensOut,
								"costMicro": script.CostMicro,
							},
						})
					}
					status := script.FinalStatus
					if status == "" {
						status = "completed"
					}
					_ = writeJSON(jsonRPCNotification{
						JSONRPC: "2.0",
						Method:  "turn/completed",
						Params: map[string]any{
							"threadId": threadID,
							"turn":     map[string]any{"id": trn.turnID, "status": status},
						},
					})
				}(p.ThreadID, at, sc)

			case "turn/steer":
				var p struct {
					TurnID string `json:"turnId"`
					Text   string `json:"text"`
				}
				_ = json.Unmarshal(req.Params, &p)
				turnsMu.Lock()
				trn, ok := activeTurns[p.TurnID]
				turnsMu.Unlock()
				if !ok {
					_ = writeJSON(jsonRPCResponse{
						JSONRPC: "2.0",
						ID:      req.ID,
						Error:   &jsonRPCError{Code: -32004, Message: "turn not found"},
					})
					continue
				}
				select {
				case trn.steerCh <- p.Text:
				default:
				}
				_ = writeJSON(jsonRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  map[string]any{"accepted": true},
				})

			case "turn/interrupt":
				var p struct {
					TurnID string `json:"turnId"`
				}
				_ = json.Unmarshal(req.Params, &p)
				turnsMu.Lock()
				trn, ok := activeTurns[p.TurnID]
				turnsMu.Unlock()
				if ok {
					trn.stop()
				}
				_ = writeJSON(jsonRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  map[string]any{"interrupted": ok},
				})

			case "shutdown":
				_ = writeJSON(jsonRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  map[string]any{"ok": true},
				})
				stopAllTurns()
				turnWG.Wait()
				proc.doneCh <- nil
				return

			default:
				_ = writeJSON(jsonRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Error:   &jsonRPCError{Code: -32601, Message: "method not found: " + req.Method},
				})
			}
		}

		stopAllTurns()
		turnWG.Wait()
		proc.doneCh <- nil
	}()

	return proc
}
