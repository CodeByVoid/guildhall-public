package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	connect "connectrpc.com/connect/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

// Server implements Guild Hall's loopback Streamable HTTP MCP server (`127.0.0.1:8481/mcp`).
type Server struct {
	cfg      Config
	deps     Deps
	clock    Clock
	metrics  Metrics
	filter   *feishu.OutputFilter
	limiter  *tokenLimiter
	inflight chan struct{}
	registry *toolRegistry

	ksMu       sync.RWMutex
	killSwitch KillSwitchState

	devinfoSeq atomic.Uint64

	srvMu   sync.Mutex
	httpSrv *http.Server
	ln      net.Listener
}

// NewServer constructs a configured Guild Hall MCP Server.
// It strictly enforces loopback-only listen addresses and profile-capped concurrency limits.
func NewServer(cfg Config, deps Deps) (*Server, error) {
	normCfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	if deps.Tokens == nil {
		return nil, errInvalidArg("TokenVerifier is required")
	}
	clk := deps.Clock
	if clk == nil {
		clk = realClock{}
	}
	met := deps.Metrics
	if met == nil {
		met = nopMetrics{}
	}
	flt := deps.OutputFilter
	if flt == nil {
		flt = feishu.NewOutputFilter(nil)
	}

	s := &Server{
		cfg:      normCfg,
		deps:     deps,
		clock:    clk,
		metrics:  met,
		filter:   flt,
		limiter:  newTokenLimiter(normCfg.CallsPerMinPerToken, normCfg.FeishuWritesPerMinPerToken, clk),
		inflight: make(chan struct{}, normCfg.InflightMax),
		registry: newToolRegistry(),
	}
	s.registerAllTools()
	return s, nil
}

// Config returns a copy of the normalized server configuration.
func (s *Server) Config() Config { return s.cfg }

// ToolNames returns all registered tool names in sorted order.
func (s *Server) ToolNames() []string { return s.registry.allNames() }

// ToolsForCaller returns the `tools/list` descriptors visible to caller.
func (s *Server) ToolsForCaller(caller CallerKind) []MCPToolDescriptor {
	return s.registry.listForCaller(caller)
}

// SetKillSwitch updates the live P13 kill-switch state (Master Plan C6 [V6]).
// Takes effect immediately (<< 1 s) for all subsequent MCP requests.
func (s *Server) SetKillSwitch(ks KillSwitchState) {
	if ks.UpdatedAt == 0 {
		ks.UpdatedAt = s.clock.Now().UTC().UnixMilli()
	}
	s.ksMu.Lock()
	s.killSwitch = ks
	s.ksMu.Unlock()
}

// KillSwitch returns the current kill-switch state.
func (s *Server) KillSwitch() KillSwitchState {
	s.ksMu.RLock()
	defer s.ksMu.RUnlock()
	return s.killSwitch
}

// Handler returns an http.Handler mounting the MCP Streamable HTTP endpoint at cfg.Path (default `/mcp`).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(s.cfg.Path, s.handleMCP)
	return mux
}

// ListenAndServe binds strictly to the configured loopback address and serves Streamable HTTP MCP.
func (s *Server) ListenAndServe() error {
	if err := ValidateLoopbackAddr(s.cfg.ListenAddr); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("mcp: listen %s: %w", s.cfg.ListenAddr, err)
	}
	return s.Serve(ln)
}

// Serve serves Streamable HTTP MCP on an existing listener after verifying it is loopback-only.
func (s *Server) Serve(ln net.Listener) error {
	if ln == nil {
		return errInvalidArg("listener must not be nil")
	}
	if err := ValidateLoopbackAddr(ln.Addr().String()); err != nil {
		_ = ln.Close()
		return err
	}
	httpSrv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: s.cfg.ReadHeaderTimeout,
	}
	s.srvMu.Lock()
	s.ln = ln
	s.httpSrv = httpSrv
	s.srvMu.Unlock()

	err := httpSrv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Addr returns the bound listener address once Serve/ListenAndServe has started, or "".
func (s *Server) Addr() string {
	s.srvMu.Lock()
	defer s.srvMu.Unlock()
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// Shutdown gracefully stops the HTTP server.
func (s *Server) Shutdown(ctx context.Context) error {
	s.srvMu.Lock()
	srv := s.httpSrv
	s.srvMu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Shutdown(ctx)
}

// =========================================================================
// Streamable HTTP JSON-RPC 2.0 transport
// =========================================================================

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string        `json:"jsonrpc"`
	ID      any           `json:"id,omitempty"`
	Result  any           `json:"result,omitempty"`
	Error   *jsonRPCError `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// MCP JSON-RPC error codes.
const (
	rpcParseError     = -32700
	rpcInvalidRequest = -32600
	rpcMethodNotFound = -32601
	rpcInvalidParams  = -32602
	rpcUnauthorized   = -32001
)

type mcpContentItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpToolCallResult struct {
	Content           []mcpContentItem `json:"content"`
	StructuredContent any              `json:"structuredContent,omitempty"`
	IsError           bool             `json:"isError"`
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	// 1. Authenticate Bearer token BEFORE parsing any MCP method or returning tool metadata.
	rawToken, ok := extractBearerToken(r.Header.Get("Authorization"))
	if !ok {
		s.auditTokenRefused(r.Context(), "", "missing_token", "")
		writeAuthError(w, ReasonTokenExpired, "missing or malformed Bearer authorization header")
		return
	}

	binding, err := s.deps.Tokens.VerifyTurnToken(r.Context(), rawToken)
	if err != nil {
		reason, msg := classifyTokenVerifyError(err)
		if !s.cfg.TokenVerifierAuditsRefusal {
			s.auditTokenRefused(r.Context(), "", reason, rawToken)
		}
		if reason == ReasonKillSwitch {
			s.metrics.IncKillSwitchRefusal()
		}
		writeAuthError(w, reason, msg)
		return
	}
	if counter, ok := s.deps.Tokens.(TokenRevoker); ok {
		s.metrics.SetTokensLive(counter.ActiveCount())
	}

	caller, err := ResolveCallerKind(binding)
	if err != nil {
		s.auditTokenRefused(r.Context(), bindingKeyID(binding), "unknown_profile", rawToken)
		writeAuthError(w, ReasonRole, "token carries an unrecognized caller profile")
		return
	}

	// 2. Kill switch (P13, Master Plan C6 [V6]): automation runs in scope are revoked immediately with HTTP 401.
	if caller == CallerAutomation {
		ks := s.KillSwitch()
		if ks.MatchesScope(binding.ProjectID, binding.RunID, binding.TurnID) {
			if revoker, ok := s.deps.Tokens.(TokenRevoker); ok {
				revoker.Revoke(bindingKeyID(binding), ReasonKillSwitch)
				s.metrics.SetTokensLive(revoker.ActiveCount())
			}
			s.metrics.IncKillSwitchRefusal()
			s.auditTokenRefused(r.Context(), bindingKeyID(binding), ReasonKillSwitch, rawToken)
			writeAuthError(w, ReasonKillSwitch, "automation token revoked by kill switch")
			return
		}
	}

	// 3. Enforce HTTP method per MCP Streamable HTTP specification.
	switch r.Method {
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodGet:
		w.Header().Set("Allow", "POST, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	case http.MethodPost:
		// proceed below
	default:
		w.Header().Set("Allow", "POST, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	// 4. Read bounded request body.
	limited := io.LimitReader(r.Body, s.cfg.MaxRequestBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, jsonRPCResponse{
			JSONRPC: "2.0",
			Error:   &jsonRPCError{Code: rpcParseError, Message: "failed to read request body"},
		})
		return
	}
	if int64(len(body)) > s.cfg.MaxRequestBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, jsonRPCResponse{
			JSONRPC: "2.0",
			Error: &jsonRPCError{
				Code:    rpcInvalidRequest,
				Message: "request body exceeds maximum size",
				Data:    map[string]any{"reason": ReasonBodyTooLarge},
			},
		})
		return
	}

	trimmed := bytesTrimSpace(body)
	if len(trimmed) == 0 {
		writeJSON(w, http.StatusBadRequest, jsonRPCResponse{
			JSONRPC: "2.0",
			Error:   &jsonRPCError{Code: rpcInvalidRequest, Message: "empty JSON-RPC payload"},
		})
		return
	}

	// 5. Handle JSON-RPC batch or single request.
	if trimmed[0] == '[' {
		var batch []jsonRPCRequest
		if err := json.Unmarshal(trimmed, &batch); err != nil || len(batch) == 0 {
			writeJSON(w, http.StatusBadRequest, jsonRPCResponse{
				JSONRPC: "2.0",
				Error:   &jsonRPCError{Code: rpcParseError, Message: "invalid JSON-RPC batch"},
			})
			return
		}
		resps := make([]jsonRPCResponse, 0, len(batch))
		for _, req := range batch {
			if resp, send := s.dispatchRPC(r.Context(), binding, caller, rawToken, req); send {
				resps = append(resps, resp)
			}
		}
		if len(resps) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSON(w, http.StatusOK, resps)
		return
	}

	var req jsonRPCRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, jsonRPCResponse{
			JSONRPC: "2.0",
			Error:   &jsonRPCError{Code: rpcParseError, Message: "malformed JSON-RPC request"},
		})
		return
	}
	resp, send := s.dispatchRPC(r.Context(), binding, caller, rawToken, req)
	if !send {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) dispatchRPC(
	ctx context.Context,
	binding turns.TurnTokenBinding,
	caller CallerKind,
	rawToken string,
	req jsonRPCRequest,
) (jsonRPCResponse, bool) {
	isNotification := len(req.ID) == 0 || string(req.ID) == "null"
	var idVal any
	if !isNotification {
		_ = json.Unmarshal(req.ID, &idVal)
	}

	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		if isNotification {
			return jsonRPCResponse{}, false
		}
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      idVal,
			Error:   &jsonRPCError{Code: rpcInvalidRequest, Message: "invalid JSON-RPC 2.0 envelope"},
		}, true
	}

	switch req.Method {
	case "notifications/initialized", "notifications/cancelled":
		return jsonRPCResponse{}, false

	case "initialize":
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      idVal,
			Result: map[string]any{
				"protocolVersion": MCPProtocolVersion,
				"capabilities": map[string]any{
					"tools": map[string]any{
						"listChanged": false,
					},
				},
				"serverInfo": map[string]any{
					"name":    s.cfg.ServerName,
					"version": s.cfg.ServerVersion,
				},
			},
		}, true

	case "ping":
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      idVal,
			Result:  map[string]any{},
		}, true

	case "tools/list":
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      idVal,
			Result: map[string]any{
				"tools": s.registry.listForCaller(caller),
			},
		}, true

	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if len(req.Params) > 0 {
			if err := json.Unmarshal(req.Params, &params); err != nil {
				return jsonRPCResponse{
					JSONRPC: "2.0",
					ID:      idVal,
					Error:   &jsonRPCError{Code: rpcInvalidParams, Message: "invalid tools/call params"},
				}, true
			}
		}
		if strings.TrimSpace(params.Name) == "" {
			return jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      idVal,
				Error:   &jsonRPCError{Code: rpcInvalidParams, Message: "tool name is required"},
			}, true
		}
		if params.Arguments == nil {
			params.Arguments = map[string]any{}
		}
		callRes := s.executeToolCall(ctx, binding, caller, rawToken, params.Name, params.Arguments)
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      idVal,
			Result:  callRes,
		}, true

	default:
		if isNotification {
			return jsonRPCResponse{}, false
		}
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      idVal,
			Error:   &jsonRPCError{Code: rpcMethodNotFound, Message: fmt.Sprintf("method %q not found", req.Method)},
		}, true
	}
}

// =========================================================================
// Tool Call Execution Pipeline (Master Plan Part 20 C6)
//   profile check -> kill switch -> rate limit -> inflight slot ->
//   schema validation -> policy check (initiator + co-senders) ->
//   execute -> large-result blob wrapping -> redacted audit + metrics
// =========================================================================

func (s *Server) executeToolCall(
	ctx context.Context,
	binding turns.TurnTokenBinding,
	caller CallerKind,
	rawToken string,
	toolName string,
	args map[string]any,
) mcpToolCallResult {
	started := s.clock.Now()
	argsHash, argKeys, redactedSummary := sanitizeArgsForAudit(args, rawToken)

	recordOutcome := func(resultLabel string, mErr *Error, extra map[string]any) {
		dur := s.clock.Now().Sub(started)
		if dur < 0 {
			dur = 0
		}
		s.metrics.IncCall(toolName, resultLabel)
		s.metrics.ObserveCallDuration(toolName, dur)
		if resultLabel == "denied" {
			rule := "denied"
			if mErr != nil && mErr.Rule != "" {
				rule = mErr.Rule
			} else if mErr != nil && mErr.Reason != "" {
				rule = mErr.Reason
			}
			s.metrics.IncDenied(toolName, rule)
		}

		details := map[string]any{
			"tool":           toolName,
			"turn_id":        binding.TurnID,
			"run_id":         binding.RunID,
			"thread_id":      binding.ThreadID,
			"project_id":     binding.ProjectID,
			"profile":        string(caller),
			"cosender_count": len(binding.CosenderIDs),
			"args_hash":      argsHash,
			"arg_keys":       argKeys,
			"args_summary":   redactedSummary,
			"result":         resultLabel,
			"duration_ms":    dur.Milliseconds(),
		}
		if mErr != nil {
			details["error_code"] = mErr.Code.String()
			if mErr.Reason != "" {
				details["error_reason"] = mErr.Reason
			}
			if mErr.Rule != "" {
				details["rule"] = mErr.Rule
			}
		}
		for k, v := range extra {
			details[k] = v
		}
		s.auditCall(ctx, binding, toolName, details, rawToken)
	}

	// 1. Lookup tool definition.
	def, ok := s.registry.lookup(toolName)
	if !ok {
		mErr := errNotFound(fmt.Sprintf("unknown MCP tool %q", toolName))
		recordOutcome("error", mErr, nil)
		return toolErrorResult(mErr)
	}

	// 2. Enforce caller profile allow-list (C / D / R / S / X / A).
	if !def.AllowsCaller(caller) {
		mErr := errPermissionDenied(
			ReasonProfileDenied,
			"profile:"+string(caller),
			fmt.Sprintf("caller profile %q is not permitted to invoke tool %q", caller, def.Name),
		)
		recordOutcome("denied", mErr, nil)
		return toolErrorResult(mErr)
	}

	// 3. Enforce kill switch build intake block (`include_build_intake`, Master Plan C6 [V6]).
	if def.Name == "build.submit" {
		ks := s.KillSwitch()
		if ks.On && ks.IncludeBuildIntake && ks.MatchesScope(binding.ProjectID, binding.RunID, binding.TurnID) {
			s.metrics.IncKillSwitchRefusal()
			mErr := errFailedPrecondition(ReasonKillSwitch, "kill_switch", "build submission blocked: kill switch is active for this scope")
			recordOutcome("denied", mErr, nil)
			return toolErrorResult(mErr)
		}
	}

	// 4. Enforce per-token rate limit (120/min all tools; 20/min Feishu writes).
	if allowed, retryMs := s.limiter.Allow(rawToken, def.IsFeishuWrite); !allowed {
		msg := "MCP tool call rate limit exceeded"
		if def.IsFeishuWrite {
			msg = "MCP Feishu write rate limit exceeded"
		}
		mErr := errRateLimit(retryMs, msg)
		recordOutcome("denied", mErr, nil)
		return toolErrorResult(mErr)
	}

	// 5. Acquire profile-bounded global inflight slot (`mcp.inflight_max`: 32/64/96).
	select {
	case s.inflight <- struct{}{}:
		defer func() { <-s.inflight }()
	default:
		mErr := errRateLimit(500, "MCP server inflight concurrency limit reached")
		recordOutcome("denied", mErr, nil)
		return toolErrorResult(mErr)
	}

	// 6. Validate arguments against tool schema & reject identity spoofing keys.
	if err := validateArgsAgainstSchema(def, args); err != nil {
		mErr := FromError(err)
		recordOutcome("error", mErr, nil)
		return toolErrorResult(mErr)
	}

	// 7. Resolve thread metadata (for private thread creator-only isolation [D2]).
	callCtx := ToolCallContext{
		Binding:  binding,
		Caller:   caller,
		ActorIDs: collectBindingActors(binding),
		RawToken: rawToken,
	}
	if s.deps.ThreadInfo != nil && binding.ThreadID != "" {
		if meta, found, err := s.deps.ThreadInfo.GetThreadMeta(ctx, binding.ThreadID); err == nil && found {
			callCtx.ThreadMeta = meta
			callCtx.HasThread = true
		}
	}

	// 8. Evaluate multi-actor permission intersection across initiator + ALL co-senders.
	if mErr := s.checkPolicy(ctx, def, callCtx); mErr != nil {
		recordOutcome("denied", mErr, nil)
		return toolErrorResult(mErr)
	}

	// 9. Execute tool handler.
	res, err := def.Handler(ctx, callCtx, args)
	if err != nil {
		mErr := FromError(err)
		label := "error"
		if mErr.Code == connect.CodePermissionDenied || mErr.Reason == ReasonKillSwitch || mErr.Reason == ReasonRateLimit {
			label = "denied"
		}
		recordOutcome(label, mErr, nil)
		return toolErrorResult(mErr)
	}

	// 10. Wrap results larger than `mcp.max_result_inline` (256 KiB) as a blob reference.
	finalResult, rawJSON, err := s.encodeAndMaybeBlobResult(ctx, res)
	if err != nil {
		mErr := FromError(err)
		recordOutcome("error", mErr, nil)
		return toolErrorResult(mErr)
	}

	extra := map[string]any{}
	if m, ok := finalResult.(map[string]any); ok {
		if intentID, ok := m["intent_id"].(string); ok && intentID != "" {
			extra["intent_id"] = intentID
		}
	}
	recordOutcome("ok", nil, extra)

	return mcpToolCallResult{
		Content:           []mcpContentItem{{Type: "text", Text: string(rawJSON)}},
		StructuredContent: finalResult,
		IsError:           false,
	}
}

// checkPolicy enforces initiator + co-sender permission intersection via both the live
// PolicyChecker (`policy.Engine`) and any pre-narrowed `binding.AllowedPermissions` set.
func (s *Server) checkPolicy(ctx context.Context, def *ToolDef, call ToolCallContext) *Error {
	if def.RequiredPermission == "" {
		// Reporter-only internal tools (`update_catchup`, `submit_draft`) already passed caller profile check.
		// Still ensure private threads are never touched by reporter runs.
		if call.HasThread && call.ThreadMeta.Visibility == "private" && call.Caller == CallerReporter {
			return errPermissionDenied(ReasonPrivateThread, "hard:private_thread", "reporter tools cannot access private threads")
		}
		return nil
	}

	// Pure system/reporter run without human member actors.
	if len(call.ActorIDs) == 0 {
		if call.Caller == CallerReporter {
			return nil
		}
		return errPermissionDenied(ReasonRole, "actor:missing", "tool call requires an authenticated member actor")
	}

	action := def.RequiredPermission
	target := policy.Target{
		Kind:      "thread",
		ID:        call.Binding.ThreadID,
		ProjectID: call.Binding.ProjectID,
		OrgID:     call.Binding.OrgID,
		ThreadID:  call.Binding.ThreadID,
		RepoID:    call.Binding.RepositoryID,
		Ref:       call.Binding.Branch,
	}
	if call.Binding.ProjectID != "" {
		target.Scope = "project:" + call.Binding.ProjectID
	}
	if call.HasThread {
		target.ThreadVisibility = call.ThreadMeta.Visibility
		target.ThreadCreatorID = call.ThreadMeta.CreatorID
		if target.ProjectID == "" {
			target.ProjectID = call.ThreadMeta.ProjectID
			if target.ProjectID != "" {
				target.Scope = "project:" + target.ProjectID
			}
		}
		if call.ThreadMeta.Visibility == "private" && action == "thread.ask_shared" {
			action = "thread.private"
		}
	}

	// Enforce live policy engine across ALL actors (initiator + co-senders).
	// policy.Engine.Evaluate computes pickMoreRestrictive across every actor in ActorIDs.
	var evaluatedReadOnly bool
	if s.deps.Policy != nil {
		dec := s.deps.Policy.Evaluate(ctx, policy.Request{
			ActorIDs:  call.ActorIDs,
			Action:    action,
			Target:    target,
			DataClass: def.DataClass,
			IsAgent:   true,
		})
		if dec.Effect == policy.EffectReadOnly && def.AllowReadOnly {
			evaluatedReadOnly = true
		} else if !dec.Allowed {
			reason := dec.Reason
			if reason == "" {
				reason = ReasonRole
			}
			rule := dec.Rule
			if rule == "" {
				rule = "policy:" + action
			}
			msg := dec.Message
			if msg == "" {
				msg = fmt.Sprintf("permission denied for tool %q (%s); ask a project lead if needed", def.Name, rule)
			}
			return &Error{
				Code:    mapPolicyCode(dec.Code),
				Reason:  reason,
				Rule:    rule,
				Message: scrubText(msg, call.RawToken),
			}
		}
	}

	// Also enforce pre-narrowed token binding intersection (from turns.TokenStore.Issue / NarrowCosender)
	// so permissions narrowed at steer time can never widen mid-turn.
	if call.Binding.AllowedPermissions != nil && !evaluatedReadOnly {
		canon := policy.CanonicalAction(action)
		if !call.Binding.AllowsPermission(canon) && !call.Binding.AllowsPermission(action) {
			return errPermissionDenied(
				ReasonRole,
				"token_intersection:"+canon,
				fmt.Sprintf("turn actor permission intersection does not allow %q for tool %q; a co-sender lacks the required role", canon, def.Name),
			)
		}
	}

	return nil
}

// planAndWaitOutbox plans a durable outbox side-effect intent and waits up to `mcp.outbox_wait`
// (default 30s, Master Plan C6) for Confirmed/Failed/Uncertain before returning `{intent_id, state}`.
func (s *Server) planAndWaitOutbox(ctx context.Context, req outbox.PlanRequest) (map[string]any, error) {
	if s.deps.Outbox == nil {
		return nil, errPortUnavailable(string(req.Kind))
	}
	se, err := s.deps.Outbox.Plan(ctx, req)
	if err != nil && !errors.Is(err, outbox.ErrDuplicateIdemKey) {
		return nil, FromError(err)
	}

	if s.cfg.DisableOutboxWait || se.State == outbox.StateConfirmed || se.State == outbox.StateFailed || se.State == outbox.StateUncertain {
		return formatOutboxResult(se), nil
	}

	waitCtx, cancel := context.WithTimeout(ctx, s.cfg.OutboxWait)
	defer cancel()

	ticker := time.NewTicker(s.cfg.OutboxPollInterval)
	defer ticker.Stop()

	for {
		cur, gerr := s.deps.Outbox.Get(waitCtx, se.ID)
		if gerr == nil {
			se = cur
			if se.State == outbox.StateConfirmed || se.State == outbox.StateFailed || se.State == outbox.StateUncertain || se.State == outbox.StateDiscarded {
				return formatOutboxResult(se), nil
			}
		}
		select {
		case <-waitCtx.Done():
			return formatOutboxResult(se), nil
		case <-ticker.C:
		}
	}
}

func formatOutboxResult(se outbox.SideEffect) map[string]any {
	out := map[string]any{
		"intent_id": se.ID,
		"kind":      string(se.Kind),
		"target":    se.Target,
		"state":     string(se.State),
	}
	if se.Result != "" {
		out["result"] = scrubText(se.Result)
	}
	return out
}

// encodeAndMaybeBlobResult serializes result to JSON; when larger than `mcp.max_result_inline`
// (default 256 KiB, Master Plan C6), stores it as a blob and returns `{blob, size, preview}`.
func (s *Server) encodeAndMaybeBlobResult(ctx context.Context, res any) (any, []byte, error) {
	if res == nil {
		res = map[string]any{"ok": true}
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return nil, nil, fmt.Errorf("mcp: encode tool result: %w", err)
	}
	if len(raw) <= s.cfg.MaxResultInlineBytes {
		return res, raw, nil
	}

	previewLen := 1024
	if len(raw) < previewLen {
		previewLen = len(raw)
	}
	preview := string(raw[:previewLen])

	var digest string
	var size int64
	if s.deps.Blobs != nil {
		digest, size, err = s.deps.Blobs.PutResult(ctx, raw)
		if err != nil {
			return nil, nil, fmt.Errorf("mcp: store large result blob: %w", err)
		}
	} else {
		sum := sha256.Sum256(raw)
		digest = hex.EncodeToString(sum[:])
		size = int64(len(raw))
	}
	wrapped := map[string]any{
		"blob":    digest,
		"size":    size,
		"preview": preview,
	}
	wrappedJSON, err := json.Marshal(wrapped)
	if err != nil {
		return nil, nil, err
	}
	return wrapped, wrappedJSON, nil
}

func (s *Server) auditCall(ctx context.Context, binding turns.TurnTokenBinding, tool string, details map[string]any, rawToken string) {
	if s.deps.Audit == nil {
		return
	}
	actor := strings.TrimSpace(binding.InitiatorID)
	if actor == "" {
		actor = "system"
	}
	_ = s.deps.Audit.Append(ctx, audit.Entry{
		Actor:      actor,
		OnBehalfOf: strings.TrimSpace(binding.InitiatorID),
		Action:     "mcp.call",
		Target:     tool,
		Details:    scrubAuditDetails(details, rawToken),
	})
}

func (s *Server) auditExtra(ctx context.Context, binding turns.TurnTokenBinding, action, target string, details map[string]any, rawToken string) {
	if s.deps.Audit == nil {
		return
	}
	actor := strings.TrimSpace(binding.InitiatorID)
	if actor == "" {
		actor = "system"
	}
	_ = s.deps.Audit.Append(ctx, audit.Entry{
		Actor:      actor,
		OnBehalfOf: strings.TrimSpace(binding.InitiatorID),
		Action:     action,
		Target:     target,
		Details:    scrubAuditDetails(details, rawToken),
	})
}

func (s *Server) auditTokenRefused(ctx context.Context, turnID, reason, rawToken string) {
	if s.deps.Audit == nil {
		return
	}
	details := map[string]any{
		"turn_id": turnID,
		"reason":  reason,
	}
	if rawToken != "" {
		details["token_hash"] = tokenHashHex(rawToken)
	}
	_ = s.deps.Audit.Append(ctx, audit.Entry{
		Actor:   "system",
		Action:  "mcp.token_refused",
		Target:  turnID,
		Details: scrubAuditDetails(details, rawToken),
	})
}

func toolErrorResult(mErr *Error) mcpToolCallResult {
	errObj := map[string]any{
		"code":    mErr.Code.String(),
		"message": mErr.Message,
	}
	if mErr.Reason != "" {
		errObj["reason"] = mErr.Reason
	}
	if mErr.Rule != "" {
		errObj["rule"] = mErr.Rule
	}
	if len(mErr.Details) > 0 {
		errObj["details"] = mErr.Details
	}
	structured := map[string]any{"error": errObj}
	raw, _ := json.Marshal(structured)
	return mcpToolCallResult{
		Content:           []mcpContentItem{{Type: "text", Text: string(raw)}},
		StructuredContent: structured,
		IsError:           true,
	}
}

func writeAuthError(w http.ResponseWriter, reason, message string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="guildhall-mcp"`)
	writeJSON(w, http.StatusUnauthorized, jsonRPCResponse{
		JSONRPC: "2.0",
		Error: &jsonRPCError{
			Code:    rpcUnauthorized,
			Message: message,
			Data: map[string]any{
				"code":   connect.CodeUnauthenticated.String(),
				"reason": reason,
			},
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func extractBearerToken(header string) (string, bool) {
	header = strings.TrimSpace(header)
	if len(header) < len("Bearer ")+1 {
		return "", false
	}
	if !strings.EqualFold(header[:7], "Bearer ") {
		return "", false
	}
	tok := strings.TrimSpace(header[7:])
	if tok == "" {
		return "", false
	}
	return tok, true
}

func collectBindingActors(b turns.TurnTokenBinding) []string {
	out := make([]string, 0, 1+len(b.CosenderIDs)+len(b.ActorIDs))
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || id == "system" {
			return
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	add(b.InitiatorID)
	for _, c := range b.CosenderIDs {
		add(c)
	}
	for _, a := range b.ActorIDs {
		add(a)
	}
	return out
}

func bindingKeyID(b turns.TurnTokenBinding) string {
	if s := strings.TrimSpace(b.TurnID); s != "" {
		return s
	}
	return strings.TrimSpace(b.RunID)
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func (s *Server) registerAllTools() {
	s.registerFeishuTools()
	s.registerGuildHallTools()
	s.registerBuildTools()
	s.registerGitTools()
	s.registerBacklogAndReporterTools()
	s.registerDevinfoTools()
}
