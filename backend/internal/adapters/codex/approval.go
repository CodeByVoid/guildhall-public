package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// WorktreeApprovalPolicy implements ApprovalPolicy per Master Plan C5.3:
// auto-approve commands and file changes strictly inside the thread's worktree,
// hard-deny direct `git push` and protected secret/SSH/.git/hooks paths,
// and route red-line or out-of-worktree requests through ApprovalBridge (MCP `guildhall.request_approval`).
type WorktreeApprovalPolicy struct {
	Policy      *policy.CompiledPolicy
	Bridge      ApprovalBridge
	DeniedPaths []string
}

var _ ApprovalPolicy = (*WorktreeApprovalPolicy)(nil)

var (
	directGitPushRe = regexp.MustCompile(`(?i)(^|[;&|(\s])git\s+([^;&|\n]*\s)?push(\s|$|[;&|)])`)
	sshOrSecretsRe  = regexp.MustCompile(`(?i)(^|[\s"'=/])(\.ssh(/|$)|guildhall/secrets(/|$))`)
)

// Evaluate decides whether an inbound Codex approval request should be accepted or declined.
func (p *WorktreeApprovalPolicy) Evaluate(ctx context.Context, mcpToken secrets.Secret, req ApprovalRequest) (ApprovalDecision, error) {
	// 1. Hard-coded guardrails (cannot be approved away).
	if req.Kind == "command" {
		if directGitPushRe.MatchString(req.Command) {
			return ApprovalDecision{
				Allowed: false,
				Reason:  "direct git push is blocked; push through Guild Hall MCP git.push",
			}, nil
		}
		if p.commandTouchesDenied(req.Command) {
			return ApprovalDecision{
				Allowed: false,
				Reason:  "command targets a protected secrets or SSH path",
			}, nil
		}
	}

	// 2. Red-line classification (Master Plan Part 14, C5.3).
	if p.Policy != nil {
		inspect := summarizeApprovalForPolicy(req)
		rl := policy.ClassifyRedLine(p.Policy, inspect, policy.WithProject(req.ProjectID))
		if rl.Matched {
			req.RedLineCategory = string(rl.HighestCategory)
			if len(rl.Matches) > 0 {
				req.RedLineRuleID = rl.Matches[0].RuleID
			}
			return p.delegateOrDeny(ctx, mcpToken, req, "red_line:"+string(rl.HighestCategory))
		}
	}

	// 3. Worktree containment checks.
	switch req.Kind {
	case "file_change":
		if len(req.Paths) == 0 {
			return p.delegateOrDeny(ctx, mcpToken, req, "file change approval missing target paths")
		}
		for _, target := range req.Paths {
			if err := p.checkPathInsideWorktree(req.WorkDir, target); err != nil {
				if errors.Is(err, errDeniedProtectedPath) {
					return ApprovalDecision{Allowed: false, Reason: err.Error()}, nil
				}
				return p.delegateOrDeny(ctx, mcpToken, req, err.Error())
			}
		}
		return ApprovalDecision{Allowed: true, Reason: "within_worktree"}, nil

	case "command":
		if strings.TrimSpace(req.Cwd) != "" {
			if err := p.checkPathInsideWorktree(req.WorkDir, req.Cwd); err != nil {
				if errors.Is(err, errDeniedProtectedPath) {
					return ApprovalDecision{Allowed: false, Reason: err.Error()}, nil
				}
				return p.delegateOrDeny(ctx, mcpToken, req, err.Error())
			}
		}
		for _, target := range req.Paths {
			if err := p.checkPathInsideWorktree(req.WorkDir, target); err != nil {
				if errors.Is(err, errDeniedProtectedPath) {
					return ApprovalDecision{Allowed: false, Reason: err.Error()}, nil
				}
				return p.delegateOrDeny(ctx, mcpToken, req, err.Error())
			}
		}
		return ApprovalDecision{Allowed: true, Reason: "within_worktree_command"}, nil

	default:
		return p.delegateOrDeny(ctx, mcpToken, req, "unrecognized approval request kind")
	}
}

func (p *WorktreeApprovalPolicy) delegateOrDeny(ctx context.Context, mcpToken secrets.Secret, req ApprovalRequest, denyReason string) (ApprovalDecision, error) {
	if p.Bridge == nil {
		return ApprovalDecision{Allowed: false, Reason: denyReason}, nil
	}
	dec, err := p.Bridge.RequestApproval(ctx, mcpToken, req)
	if err != nil {
		return ApprovalDecision{
			Allowed:     false,
			Reason:      denyReason + " (approval bridge failed)",
			RoutedToMCP: true,
		}, err
	}
	dec.RoutedToMCP = true
	if !dec.Allowed && dec.Reason == "" {
		dec.Reason = denyReason
	}
	return dec, nil
}

var errDeniedProtectedPath = errors.New("path targets a protected location")

func (p *WorktreeApprovalPolicy) checkPathInsideWorktree(workDir, target string) error {
	if strings.TrimSpace(workDir) == "" {
		return errors.New("no thread worktree configured")
	}
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		return fmt.Errorf("resolve worktree: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(absWork); err == nil {
		absWork = resolved
	}

	resolvedTarget := target
	if !filepath.IsAbs(resolvedTarget) {
		resolvedTarget = filepath.Join(absWork, resolvedTarget)
	}
	absTarget, err := filepath.Abs(resolvedTarget)
	if err != nil {
		return fmt.Errorf("resolve target path: %w", err)
	}
	absTarget = resolvePathWithMissingLeaf(absTarget)

	for _, denied := range p.DeniedPaths {
		cleanDenied := strings.TrimSpace(denied)
		if cleanDenied == "" {
			continue
		}
		if absDenied, err := filepath.Abs(cleanDenied); err == nil {
			absDenied = resolvePathWithMissingLeaf(absDenied)
			if isWithinDir(absDenied, absTarget) {
				return fmt.Errorf("%w: %s", errDeniedProtectedPath, filepath.Base(absDenied))
			}
		}
	}
	normSlash := filepath.ToSlash(absTarget)
	if strings.Contains(normSlash, "/.ssh/") || strings.HasSuffix(normSlash, "/.ssh") ||
		strings.Contains(normSlash, "/.git/hooks/") || strings.HasSuffix(normSlash, "/.git/hooks") {
		return fmt.Errorf("%w: protected path", errDeniedProtectedPath)
	}
	if !isWithinDir(absWork, absTarget) {
		return errors.New("path is outside the thread worktree")
	}
	return nil
}

func (p *WorktreeApprovalPolicy) commandTouchesDenied(cmd string) bool {
	if sshOrSecretsRe.MatchString(cmd) {
		return true
	}
	for _, denied := range p.DeniedPaths {
		cleanDenied := strings.TrimSpace(denied)
		if cleanDenied != "" && strings.Contains(cmd, cleanDenied) {
			return true
		}
	}
	return false
}

func resolvePathWithMissingLeaf(absPath string) string {
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		return resolved
	}
	cur := absPath
	var missing []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return absPath
		}
		missing = append(missing, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return resolved
		}
	}
}

func isWithinDir(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func summarizeApprovalForPolicy(req ApprovalRequest) string {
	var parts []string
	if req.Kind != "" {
		parts = append(parts, req.Kind)
	}
	if req.Command != "" {
		parts = append(parts, req.Command)
	}
	if req.Cwd != "" {
		parts = append(parts, req.Cwd)
	}
	if len(req.Paths) > 0 {
		parts = append(parts, strings.Join(req.Paths, " "))
	}
	if req.Reason != "" {
		parts = append(parts, req.Reason)
	}
	return strings.Join(parts, " ")
}

// MCPHTTPApprovalBridge calls Guild Hall's loopback MCP server (`guildhall.request_approval`)
// authenticated strictly with the opaque per-turn bearer token (ZERO sender identity).
type MCPHTTPApprovalBridge struct {
	MCPURL     string // default http://127.0.0.1:8481/mcp
	HTTPClient *http.Client
}

var _ ApprovalBridge = (*MCPHTTPApprovalBridge)(nil)

// RequestApproval posts a JSON-RPC `tools/call` for `guildhall.request_approval`.
func (b *MCPHTTPApprovalBridge) RequestApproval(ctx context.Context, mcpToken secrets.Secret, req ApprovalRequest) (ApprovalDecision, error) {
	url := strings.TrimSpace(b.MCPURL)
	if url == "" {
		url = DefaultMCPURL
	}
	client := b.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	rpcBody := map[string]any{
		"jsonrpc": "2.0",
		"id":      req.RequestID,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "guildhall.request_approval",
			"arguments": map[string]any{
				"turn_id":           req.TurnID,
				"thread_id":         req.ThreadID,
				"kind":              req.Kind,
				"red_line_category": req.RedLineCategory,
				"summary":           summarizeApprovalForPolicy(req),
			},
		},
	}
	raw, err := json.Marshal(rpcBody)
	if err != nil {
		return ApprovalDecision{Allowed: false, Reason: "marshal approval request failed"}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return ApprovalDecision{Allowed: false, Reason: "build approval request failed"}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if !mcpToken.IsEmpty() {
		httpReq.Header.Set("Authorization", "Bearer "+mcpToken.Value())
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return ApprovalDecision{Allowed: false, Reason: "approval bridge unavailable"}, errors.New(secrets.ScrubString(err.Error(), mcpToken))
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ApprovalDecision{
			Allowed: false,
			Reason:  fmt.Sprintf("mcp approval returned HTTP %d", resp.StatusCode),
		}, nil
	}

	var rpcResp struct {
		Result struct {
			Allowed  bool   `json:"allowed"`
			Approved bool   `json:"approved"`
			Status   string `json:"status"`
			Reason   string `json:"reason"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(respBody, &rpcResp); err != nil {
		return ApprovalDecision{Allowed: false, Reason: "invalid mcp approval response"}, err
	}
	if rpcResp.Error != nil {
		return ApprovalDecision{
			Allowed: false,
			Reason:  secrets.ScrubString(rpcResp.Error.Message, mcpToken),
		}, nil
	}
	allowed := rpcResp.Result.Allowed || rpcResp.Result.Approved || strings.EqualFold(rpcResp.Result.Status, "approved")
	reason := rpcResp.Result.Reason
	if reason == "" {
		if allowed {
			reason = "approved via guildhall.request_approval"
		} else {
			reason = "denied via guildhall.request_approval"
		}
	}
	return ApprovalDecision{
		Allowed:     allowed,
		Reason:      reason,
		RoutedToMCP: true,
	}, nil
}
