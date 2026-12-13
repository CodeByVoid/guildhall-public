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

// ACPUpdate describes one `session/update` payload emitted by FakeACP during `session/prompt`.
type ACPUpdate struct {
	SessionUpdate string         // e.g. "agent_thought_chunk", "plan", "tool_call", "tool_call_update", "agent_message_chunk"
	Fields        map[string]any // merged into params.update
	Delay         time.Duration
}

// ACPPromptScript configures how FakeACP handles one `session/prompt` request.
type ACPPromptScript struct {
	EventDelay        time.Duration
	Updates           []ACPUpdate
	RequestPermission bool           // if true, sends server->client `session/request_permission` before continuing
	PermissionTool    map[string]any // toolCall metadata for permission request
	StopReason        string         // "end_turn" (default), "cancelled", "max_tokens", "refusal"
	WaitForCancel     bool
	ErrorCode         int
	ErrorMessage      string
}

// ACPRecordedCall records one inbound JSON-RPC message received by FakeACP.
type ACPRecordedCall struct {
	Method string
	Params json.RawMessage
}

// ACPProcess is one active stdio JSON-RPC session with FakeACP.
type ACPProcess struct {
	Stdin  io.WriteCloser
	Stdout io.ReadCloser

	doneCh    chan error
	cancel    context.CancelFunc
	closeOnce sync.Once
	closeErr  error
}

// Close shuts down the fake ACP stdio pipes and waits for clean goroutine exit. Safe to call multiple times.
func (p *ACPProcess) Close() error {
	p.closeOnce.Do(func() {
		p.cancel()
		_ = p.Stdin.Close()
		_ = p.Stdout.Close()
		p.closeErr = <-p.doneCh
	})
	return p.closeErr
}

// FakeACP simulates a generic Agent Client Protocol (ACP) JSON-RPC 2.0 stdio agent (`initialize`,
// `session/new`, `session/load`, `session/prompt`, `session/cancel`, `session/set_mode`) including
// bidirectional `session/request_permission` handling (Dev Plan §3.10, R46, WP-024, WP-303).
type FakeACP struct {
	mu            sync.Mutex
	agentName     string
	defaultScript ACPPromptScript
	queue         []ACPPromptScript
	calls         []ACPRecordedCall
	idSeq         atomic.Int64
}

// NewFakeACP constructs a FakeACP with DefaultACPPromptScript.
func NewFakeACP(agentName string) *FakeACP {
	if agentName == "" {
		agentName = "fake-acp"
	}
	return &FakeACP{
		agentName:     agentName,
		defaultScript: DefaultACPPromptScript(),
	}
}

// DefaultACPPromptScript returns a standard ACP `session/update` flow (thought, plan, tool_call,
// tool_call_update, agent_message_chunk, end_turn).
func DefaultACPPromptScript() ACPPromptScript {
	return ACPPromptScript{
		EventDelay: 2 * time.Millisecond,
		Updates: []ACPUpdate{
			{
				SessionUpdate: "agent_thought_chunk",
				Fields:        map[string]any{"content": map[string]any{"type": "text", "text": "Analyzing request via ACP."}},
			},
			{
				SessionUpdate: "plan",
				Fields: map[string]any{
					"entries": []map[string]any{
						{"content": "Inspect target file", "status": "completed"},
						{"content": "Summarize findings", "status": "in_progress"},
					},
				},
			},
			{
				SessionUpdate: "tool_call",
				Fields: map[string]any{
					"toolCallId": "tc_1",
					"title":      "Read config.yaml",
					"kind":       "read",
					"status":     "in_progress",
				},
			},
			{
				SessionUpdate: "tool_call_update",
				Fields: map[string]any{
					"toolCallId": "tc_1",
					"status":     "completed",
				},
			},
			{
				SessionUpdate: "agent_message_chunk",
				Fields:        map[string]any{"content": map[string]any{"type": "text", "text": "ACP task completed cleanly."}},
			},
		},
		StopReason: "end_turn",
	}
}

// SetDefaultScript overrides the fallback script used by `session/prompt`.
func (f *FakeACP) SetDefaultScript(s ACPPromptScript) {
	f.mu.Lock()
	f.defaultScript = s
	f.mu.Unlock()
}

// EnqueueScript adds FIFO prompt scripts consumed by `session/prompt`.
func (f *FakeACP) EnqueueScript(scripts ...ACPPromptScript) {
	f.mu.Lock()
	f.queue = append(f.queue, scripts...)
	f.mu.Unlock()
}

// RecordedCalls returns a copy of every inbound JSON-RPC call received by FakeACP.
func (f *FakeACP) RecordedCalls() []ACPRecordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ACPRecordedCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *FakeACP) popScript() ACPPromptScript {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queue) > 0 {
		s := f.queue[0]
		f.queue = f.queue[1:]
		return s
	}
	return f.defaultScript
}

func (f *FakeACP) recordCall(method string, params json.RawMessage) {
	cp := append(json.RawMessage(nil), params...)
	f.mu.Lock()
	f.calls = append(f.calls, ACPRecordedCall{Method: method, Params: cp})
	f.mu.Unlock()
}

type acpWireMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

// Start spawns an in-memory ACP JSON-RPC stdio server attached to proc.Stdin / proc.Stdout.
func (f *FakeACP) Start(ctx context.Context) *ACPProcess {
	runCtx, cancel := context.WithCancel(ctx)
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()

	proc := &ACPProcess{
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

		var sessMu sync.Mutex
		sessionCancels := make(map[string]chan struct{})
		pendingPerms := make(map[string]chan json.RawMessage)
		var promptWG sync.WaitGroup

		cancelAll := func() {
			sessMu.Lock()
			for k, ch := range sessionCancels {
				select {
				case <-ch:
				default:
					close(ch)
				}
				delete(sessionCancels, k)
			}
			sessMu.Unlock()
		}

		go func() {
			<-runCtx.Done()
			cancelAll()
			_ = stdinR.Close()
		}()

		scanner := bufio.NewScanner(stdinR)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			line := scanner.Bytes()
			if len(line) == 0 {
				continue
			}
			var msg acpWireMsg
			if err := json.Unmarshal(line, &msg); err != nil {
				continue
			}

			// Handle client response to our server->client `session/request_permission` call.
			if msg.Method == "" && len(msg.ID) > 0 {
				idKey := string(msg.ID)
				sessMu.Lock()
				ch, ok := pendingPerms[idKey]
				if ok {
					delete(pendingPerms, idKey)
				}
				sessMu.Unlock()
				if ok {
					ch <- msg.Result
				}
				continue
			}

			f.recordCall(msg.Method, msg.Params)

			switch msg.Method {
			case "initialize":
				_ = writeJSON(jsonRPCResponse{
					JSONRPC: "2.0",
					ID:      msg.ID,
					Result: map[string]any{
						"protocolVersion": 1,
						"agentInfo":       map[string]any{"name": f.agentName, "version": "1.0.0"},
						"agentCapabilities": map[string]any{
							"loadSession": true,
							"promptCapabilities": map[string]any{
								"image": false,
							},
						},
					},
				})

			case "session/new", "session/load":
				var p struct {
					SessionID string `json:"sessionId"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				sid := p.SessionID
				if sid == "" {
					sid = fmt.Sprintf("acp_sess_%d", f.idSeq.Add(1))
				}
				_ = writeJSON(jsonRPCResponse{
					JSONRPC: "2.0",
					ID:      msg.ID,
					Result: map[string]any{
						"sessionId": sid,
						"modes":     map[string]any{"currentModeId": "code"},
					},
				})

			case "session/set_mode":
				var p struct {
					SessionID string `json:"sessionId"`
					ModeID    string `json:"modeId"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				_ = writeJSON(jsonRPCNotification{
					JSONRPC: "2.0",
					Method:  "session/update",
					Params: map[string]any{
						"sessionId": p.SessionID,
						"update": map[string]any{
							"sessionUpdate": "current_mode_update",
							"currentModeId": p.ModeID,
						},
					},
				})
				_ = writeJSON(jsonRPCResponse{
					JSONRPC: "2.0",
					ID:      msg.ID,
					Result:  map[string]any{},
				})

			case "session/cancel":
				var p struct {
					SessionID string `json:"sessionId"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				sessMu.Lock()
				if ch, ok := sessionCancels[p.SessionID]; ok {
					select {
					case <-ch:
					default:
						close(ch)
					}
					delete(sessionCancels, p.SessionID)
				}
				sessMu.Unlock()

			case "session/prompt":
				var p struct {
					SessionID string `json:"sessionId"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				sc := f.popScript()
				if sc.ErrorCode != 0 {
					_ = writeJSON(jsonRPCResponse{
						JSONRPC: "2.0",
						ID:      msg.ID,
						Error:   &jsonRPCError{Code: sc.ErrorCode, Message: sc.ErrorMessage},
					})
					continue
				}
				cancelCh := make(chan struct{})
				sessMu.Lock()
				sessionCancels[p.SessionID] = cancelCh
				sessMu.Unlock()

				reqID := append(json.RawMessage(nil), msg.ID...)
				promptWG.Add(1)
				go func(sessionID string, id json.RawMessage, cCh chan struct{}, script ACPPromptScript) {
					defer promptWG.Done()
					defer func() {
						sessMu.Lock()
						if sessionCancels[sessionID] == cCh {
							delete(sessionCancels, sessionID)
						}
						sessMu.Unlock()
					}()

					if script.RequestPermission {
						permID := json.RawMessage(fmt.Sprintf(`"perm_%d"`, f.idSeq.Add(1)))
						respCh := make(chan json.RawMessage, 1)
						sessMu.Lock()
						pendingPerms[string(permID)] = respCh
						sessMu.Unlock()

						toolCall := script.PermissionTool
						if len(toolCall) == 0 {
							toolCall = map[string]any{"toolCallId": "tc_perm", "title": "Edit file", "kind": "edit"}
						}
						_ = writeJSON(map[string]any{
							"jsonrpc": "2.0",
							"id":      permID,
							"method":  "session/request_permission",
							"params": map[string]any{
								"sessionId": sessionID,
								"toolCall":  toolCall,
								"options": []map[string]any{
									{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"},
									{"optionId": "reject_once", "name": "Reject", "kind": "reject_once"},
								},
							},
						})

						select {
						case rawResp := <-respCh:
							var parsed struct {
								Outcome struct {
									Outcome  string `json:"outcome"`
									OptionID string `json:"optionId"`
								} `json:"outcome"`
							}
							_ = json.Unmarshal(rawResp, &parsed)
							if parsed.Outcome.Outcome == "cancelled" || parsed.Outcome.OptionID == "reject_once" {
								_ = writeJSON(jsonRPCResponse{
									JSONRPC: "2.0",
									ID:      id,
									Result:  map[string]any{"stopReason": "refusal"},
								})
								return
							}
						case <-cCh:
							_ = writeJSON(jsonRPCResponse{
								JSONRPC: "2.0",
								ID:      id,
								Result:  map[string]any{"stopReason": "cancelled"},
							})
							return
						case <-runCtx.Done():
							return
						}
					}

					for _, upd := range script.Updates {
						delay := upd.Delay
						if delay == 0 {
							delay = script.EventDelay
						}
						if delay > 0 {
							t := time.NewTimer(delay)
							select {
							case <-t.C:
							case <-cCh:
								t.Stop()
								_ = writeJSON(jsonRPCResponse{
									JSONRPC: "2.0",
									ID:      id,
									Result:  map[string]any{"stopReason": "cancelled"},
								})
								return
							case <-runCtx.Done():
								t.Stop()
								return
							}
						}
						uMap := make(map[string]any, len(upd.Fields)+1)
						for k, v := range upd.Fields {
							uMap[k] = v
						}
						uMap["sessionUpdate"] = upd.SessionUpdate
						_ = writeJSON(jsonRPCNotification{
							JSONRPC: "2.0",
							Method:  "session/update",
							Params: map[string]any{
								"sessionId": sessionID,
								"update":    uMap,
							},
						})
					}

					if script.WaitForCancel {
						select {
						case <-cCh:
							_ = writeJSON(jsonRPCResponse{
								JSONRPC: "2.0",
								ID:      id,
								Result:  map[string]any{"stopReason": "cancelled"},
							})
							return
						case <-runCtx.Done():
							return
						}
					}

					stopReason := script.StopReason
					if stopReason == "" {
						stopReason = "end_turn"
					}
					_ = writeJSON(jsonRPCResponse{
						JSONRPC: "2.0",
						ID:      id,
						Result:  map[string]any{"stopReason": stopReason},
					})
				}(p.SessionID, reqID, cancelCh, sc)

			default:
				if len(msg.ID) > 0 {
					_ = writeJSON(jsonRPCResponse{
						JSONRPC: "2.0",
						ID:      msg.ID,
						Error:   &jsonRPCError{Code: -32601, Message: "method not found: " + msg.Method},
					})
				}
			}
		}

		cancelAll()
		promptWG.Wait()
		proc.doneCh <- nil
	}()

	return proc
}
