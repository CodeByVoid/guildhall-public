package testkit

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// ClaudeStreamEvent represents one NDJSON line emitted by `claude --output-format stream-json --verbose`.
type ClaudeStreamEvent struct {
	Type    string         // "system", "assistant", "user", "stream_event", "result"
	Subtype string         // e.g. "init", "success", "error_during_execution", "error_max_turns"
	Payload map[string]any // merged top-level JSON fields
	Delay   time.Duration  // optional per-line delay
}

// MarshalJSON flattens Type, Subtype, and Payload into one Claude stream-json object.
func (e ClaudeStreamEvent) MarshalJSON() ([]byte, error) {
	m := make(map[string]any, len(e.Payload)+2)
	for k, v := range e.Payload {
		m[k] = v
	}
	if e.Type != "" {
		m["type"] = e.Type
	}
	if e.Subtype != "" {
		m["subtype"] = e.Subtype
	}
	return json.Marshal(m)
}

// ClaudeCodeScript configures one simulated Claude Code invocation.
type ClaudeCodeScript struct {
	SessionID   string
	Model       string
	EventDelay  time.Duration
	Events      []ClaudeStreamEvent
	ExitCode    int
	WaitForStop bool
}

// ClaudeCodeRequest captures the parameters passed to FakeClaudeCode.Start.
type ClaudeCodeRequest struct {
	SessionID string
	Prompt    string
	Model     string
	Cwd       string
	Args      []string
}

// ClaudeCodeProcess represents one running simulated Claude Code subprocess exposing Stdout/Stdin pipes.
type ClaudeCodeProcess struct {
	SessionID string
	Stdout    io.ReadCloser
	Stdin     io.WriteCloser

	doneCh     chan error
	stopCh     chan struct{}
	stopOnce   sync.Once
	waitOnce   sync.Once
	waitErr    error
	stdinMu    sync.Mutex
	stdinLines []string
}

// Interrupt cleanly signals the fake Claude Code process to terminate with an interrupted result.
func (p *ClaudeCodeProcess) Interrupt() {
	p.stopOnce.Do(func() { close(p.stopCh) })
}

// Wait blocks until the simulated process exits and returns its exit error (nil for exit code 0).
// Safe to call multiple times.
func (p *ClaudeCodeProcess) Wait() error {
	p.waitOnce.Do(func() {
		p.waitErr = <-p.doneCh
	})
	return p.waitErr
}

// RecordedStdinLines returns all newline-delimited messages written to Stdin.
func (p *ClaudeCodeProcess) RecordedStdinLines() []string {
	p.stdinMu.Lock()
	defer p.stdinMu.Unlock()
	out := make([]string, len(p.stdinLines))
	copy(out, p.stdinLines)
	return out
}

// FakeClaudeCode simulates Claude Code's `--output-format stream-json --verbose` stdout NDJSON protocol
// for adapter tests (Dev Plan §3.10, WP-024, WP-103).
type FakeClaudeCode struct {
	mu            sync.Mutex
	defaultScript ClaudeCodeScript
	queue         []ClaudeCodeScript
	requests      []ClaudeCodeRequest
	seq           atomic.Int64
}

// NewFakeClaudeCode constructs a FakeClaudeCode with a realistic default stream-json replay script.
func NewFakeClaudeCode() *FakeClaudeCode {
	return &FakeClaudeCode{
		defaultScript: DefaultClaudeCodeScript(),
	}
}

// DefaultClaudeCodeScript returns a standard Claude Code stream-json sequence covering system init,
// streaming text delta, tool_use + tool_result, final assistant message, and result usage summary.
func DefaultClaudeCodeScript() ClaudeCodeScript {
	return ClaudeCodeScript{
		Model:      "claude-sonnet-4-6",
		EventDelay: 2 * time.Millisecond,
		Events: []ClaudeStreamEvent{
			{
				Type:    "system",
				Subtype: "init",
				Payload: map[string]any{
					"tools": []string{"Read", "Edit", "Bash"},
				},
			},
			{
				Type: "stream_event",
				Payload: map[string]any{
					"event": map[string]any{
						"type":  "content_block_delta",
						"index": 0,
						"delta": map[string]any{"type": "text_delta", "text": "Inspecting repository..."},
					},
				},
			},
			{
				Type: "assistant",
				Payload: map[string]any{
					"message": map[string]any{
						"id":   "msg_cc_1",
						"role": "assistant",
						"content": []map[string]any{
							{
								"type":  "tool_use",
								"id":    "toolu_01",
								"name":  "Read",
								"input": map[string]any{"file_path": "main.go"},
							},
						},
					},
				},
			},
			{
				Type: "user",
				Payload: map[string]any{
					"message": map[string]any{
						"role": "user",
						"content": []map[string]any{
							{
								"type":        "tool_result",
								"tool_use_id": "toolu_01",
								"content":     "package main",
								"is_error":    false,
							},
						},
					},
				},
			},
			{
				Type: "assistant",
				Payload: map[string]any{
					"message": map[string]any{
						"id":   "msg_cc_2",
						"role": "assistant",
						"content": []map[string]any{
							{"type": "text", "text": "Done inspecting main.go."},
						},
					},
				},
			},
			{
				Type:    "result",
				Subtype: "success",
				Payload: map[string]any{
					"is_error":       false,
					"duration_ms":    120,
					"num_turns":      1,
					"result":         "Done inspecting main.go.",
					"total_cost_usd": 0.0021,
					"usage": map[string]any{
						"input_tokens":  410,
						"output_tokens": 96,
					},
				},
			},
		},
	}
}

// SetDefaultScript sets the fallback script for future Start calls.
func (f *FakeClaudeCode) SetDefaultScript(s ClaudeCodeScript) {
	f.mu.Lock()
	f.defaultScript = s
	f.mu.Unlock()
}

// EnqueueScript appends one or more FIFO scripts for upcoming Start calls.
func (f *FakeClaudeCode) EnqueueScript(scripts ...ClaudeCodeScript) {
	f.mu.Lock()
	f.queue = append(f.queue, scripts...)
	f.mu.Unlock()
}

// RecordedRequests returns a copy of every Start request received.
func (f *FakeClaudeCode) RecordedRequests() []ClaudeCodeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ClaudeCodeRequest, len(f.requests))
	copy(out, f.requests)
	return out
}

// Start launches an in-memory simulated Claude Code run emitting NDJSON lines on proc.Stdout.
func (f *FakeClaudeCode) Start(ctx context.Context, req ClaudeCodeRequest) (*ClaudeCodeProcess, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	var sc ClaudeCodeScript
	if len(f.queue) > 0 {
		sc = f.queue[0]
		f.queue = f.queue[1:]
	} else {
		sc = f.defaultScript
	}
	f.mu.Unlock()

	sessID := sc.SessionID
	if sessID == "" {
		sessID = req.SessionID
	}
	if sessID == "" {
		sessID = fmt.Sprintf("cc_sess_%d", f.seq.Add(1))
	}
	model := sc.Model
	if model == "" {
		model = req.Model
	}
	if model == "" {
		model = "claude-sonnet-4-6"
	}

	stdoutR, stdoutW := io.Pipe()
	stdinR, stdinW := io.Pipe()

	proc := &ClaudeCodeProcess{
		SessionID: sessID,
		Stdout:    stdoutR,
		Stdin:     stdinW,
		doneCh:    make(chan error, 1),
		stopCh:    make(chan struct{}),
	}

	// Drain stdin lines asynchronously so writers never block.
	var stdinWG sync.WaitGroup
	stdinWG.Add(1)
	go func() {
		defer stdinWG.Done()
		scanner := bufio.NewScanner(stdinR)
		for scanner.Scan() {
			line := scanner.Text()
			proc.stdinMu.Lock()
			proc.stdinLines = append(proc.stdinLines, line)
			proc.stdinMu.Unlock()
		}
	}()

	go func() {
		defer func() {
			_ = stdoutW.Close()
			_ = stdinR.Close()
			stdinWG.Wait()
		}()

		writeEvent := func(ev ClaudeStreamEvent) error {
			m := make(map[string]any, len(ev.Payload)+4)
			for k, v := range ev.Payload {
				m[k] = v
			}
			if ev.Type != "" {
				m["type"] = ev.Type
			}
			if ev.Subtype != "" {
				m["subtype"] = ev.Subtype
			}
			if _, ok := m["session_id"]; !ok {
				m["session_id"] = sessID
			}
			if ev.Type == "system" && ev.Subtype == "init" {
				if _, ok := m["model"]; !ok {
					m["model"] = model
				}
			}
			raw, err := json.Marshal(m)
			if err != nil {
				return err
			}
			raw = append(raw, '\n')
			_, err = stdoutW.Write(raw)
			return err
		}

		for _, ev := range sc.Events {
			delay := ev.Delay
			if delay == 0 {
				delay = sc.EventDelay
			}
			if delay > 0 {
				t := time.NewTimer(delay)
				select {
				case <-t.C:
				case <-proc.stopCh:
					t.Stop()
					_ = writeEvent(ClaudeStreamEvent{
						Type:    "result",
						Subtype: "interrupted",
						Payload: map[string]any{"is_error": true, "result": "interrupted"},
					})
					proc.doneCh <- errors.New("claude_code: interrupted")
					return
				case <-ctx.Done():
					t.Stop()
					proc.doneCh <- ctx.Err()
					return
				}
			}
			if err := writeEvent(ev); err != nil {
				proc.doneCh <- err
				return
			}
		}

		if sc.WaitForStop {
			select {
			case <-proc.stopCh:
				_ = writeEvent(ClaudeStreamEvent{
					Type:    "result",
					Subtype: "interrupted",
					Payload: map[string]any{"is_error": true, "result": "interrupted"},
				})
				proc.doneCh <- errors.New("claude_code: interrupted")
				return
			case <-ctx.Done():
				proc.doneCh <- ctx.Err()
				return
			}
		}

		if sc.ExitCode != 0 {
			proc.doneCh <- fmt.Errorf("claude_code: exit status %d", sc.ExitCode)
			return
		}
		proc.doneCh <- nil
	}()

	return proc, nil
}
