package acp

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

// WorktreePermissionPolicy implements PermissionPolicy for ACP `session/request_permission`
// (Master Plan 3.6, C5.4, Part 14):
//   - Hard-denies direct `git push` and access to `$GH/secrets`, `~/.ssh`, or `.git/hooks`.
//   - Evaluates red-line patterns via `*policy.CompiledPolicy` (bilingual Part 14 rules) and routes
//     matches through `ApprovalBridge` (MCP `guildhall.request_approval`) or denies.
//   - Allows Guild Hall MCP tools and file/command operations strictly within the thread's worktree
//     (after symlink resolution); routes out-of-worktree requests to `ApprovalBridge` or denies.
type WorktreePermissionPolicy struct {
	Policy      *policy.CompiledPolicy
	Bridge      ApprovalBridge
	DeniedPaths []string
}

var _ PermissionPolicy = (*WorktreePermissionPolicy)(nil)

var (
	directGitPushRe = regexp.MustCompile(`(?i)(^|[;&|(\s])git\s+([^;&|\n]*\s)?push(\s|$|[;&|)])`)
	sshOrSecretsRe  = regexp.MustCompile(`(?i)(^|[\s"'=/])(\.ssh(/|$)|guildhall/secrets(/|$))`)
)

// Evaluate decides whether an inbound ACP `session/request_permission` call is allowed or rejected.
func (p *WorktreePermissionPolicy) Evaluate(ctx context.Context, mcpToken secrets.Secret, req PermissionRequest) (PermissionDecision, error) {
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	toolNorm := strings.ToLower(strings.TrimSpace(req.ToolName))

	// 1. Hard-coded guardrails that cannot be approved away (Master Plan 3.6).
	if req.Command != "" {
		if directGitPushRe.MatchString(req.Command) {
			return finalizeDecision(req.Options, PermissionDecision{
				Allowed: false,
				Reason:  "direct git push is blocked; push through Guild Hall MCP git.push",
			}), nil
		}
		if p.commandTouchesDenied(req.Command) {
			return finalizeDecision(req.Options, PermissionDecision{
				Allowed: false,
				Reason:  "command targets a protected secrets or SSH path",
			}), nil
		}
	}

	// Hard-deny protected locations regardless of tool kind.
	for _, target := range req.Paths {
		if err := p.checkProtectedPath(req.WorkDir, target); err != nil {
			return finalizeDecision(req.Options, PermissionDecision{
				Allowed: false,
				Reason:  err.Error(),
			}), nil
		}
	}
	if strings.TrimSpace(req.Cwd) != "" {
		if err := p.checkProtectedPath(req.WorkDir, req.Cwd); err != nil {
			return finalizeDecision(req.Options, PermissionDecision{
				Allowed: false,
				Reason:  err.Error(),
			}), nil
		}
	}

	// 2. Red-line classification (Master Plan Part 14, C5.4).
	if p.Policy != nil {
		inspect := summarizePermissionForPolicy(req)
		rl := policy.ClassifyRedLine(p.Policy, inspect, policy.WithProject(req.ProjectID))
		if rl.Matched {
			req.RedLineCategory = string(rl.HighestCategory)
			if len(rl.Matches) > 0 {
				req.RedLineRuleID = rl.Matches[0].RuleID
			}
			dec, err := p.delegateOrDeny(ctx, mcpToken, req, "red_line:"+string(rl.HighestCategory))
			return finalizeDecision(req.Options, dec), err
		}
	}

	// 3. Guild Hall MCP tools enforce per-turn RBAC on the loopback MCP server itself.
	if strings.HasPrefix(toolNorm, "mcp__guildhall__") || strings.HasPrefix(toolNorm, "guildhall.") {
		return finalizeDecision(req.Options, PermissionDecision{
			Allowed: true,
			Reason:  "guildhall_mcp_tool",
		}), nil
	}

	// 4. Safe non-mutating meta operations (think/plan).
	if kind == "think" {
		return finalizeDecision(req.Options, PermissionDecision{
			Allowed: true,
			Reason:  "safe_meta_operation",
		}), nil
	}

	// 5. Worktree containment checks by ACP tool kind.
	switch kind {
	case "read", "search":
		for _, target := range req.Paths {
			if err := p.checkPathInsideWorktree(req.WorkDir, target); err != nil {
				if errors.Is(err, errDeniedProtectedPath) {
					return finalizeDecision(req.Options, PermissionDecision{Allowed: false, Reason: err.Error()}), nil
				}
				dec, derr := p.delegateOrDeny(ctx, mcpToken, req, err.Error())
				return finalizeDecision(req.Options, dec), derr
			}
		}
		return finalizeDecision(req.Options, PermissionDecision{
			Allowed: true,
			Reason:  "within_worktree_" + kind,
		}), nil

	case "edit", "delete", "move":
		if len(req.Paths) == 0 {
			// If the ACP server did not attach explicit file locations on an edit permission
			// request inside a configured worktree, allow only when a worktree is configured and
			// no protected pattern appeared in title/input; otherwise deny/delegate.
			if strings.TrimSpace(req.WorkDir) == "" {
				dec, derr := p.delegateOrDeny(ctx, mcpToken, req, "no thread worktree configured")
				return finalizeDecision(req.Options, dec), derr
			}
			if p.commandTouchesDenied(req.Title) {
				return finalizeDecision(req.Options, PermissionDecision{
					Allowed: false,
					Reason:  "request targets a protected secrets or SSH path",
				}), nil
			}
			return finalizeDecision(req.Options, PermissionDecision{
				Allowed: true,
				Reason:  "within_worktree_" + kind,
			}), nil
		}
		for _, target := range req.Paths {
			if err := p.checkPathInsideWorktree(req.WorkDir, target); err != nil {
				if errors.Is(err, errDeniedProtectedPath) {
					return finalizeDecision(req.Options, PermissionDecision{Allowed: false, Reason: err.Error()}), nil
				}
				dec, derr := p.delegateOrDeny(ctx, mcpToken, req, err.Error())
				return finalizeDecision(req.Options, dec), derr
			}
		}
		return finalizeDecision(req.Options, PermissionDecision{
			Allowed: true,
			Reason:  "within_worktree_" + kind,
		}), nil

	case "execute":
		if strings.TrimSpace(req.Cwd) != "" {
			if err := p.checkPathInsideWorktree(req.WorkDir, req.Cwd); err != nil {
				if errors.Is(err, errDeniedProtectedPath) {
					return finalizeDecision(req.Options, PermissionDecision{Allowed: false, Reason: err.Error()}), nil
				}
				dec, derr := p.delegateOrDeny(ctx, mcpToken, req, err.Error())
				return finalizeDecision(req.Options, dec), derr
			}
		}
		for _, target := range req.Paths {
			if err := p.checkPathInsideWorktree(req.WorkDir, target); err != nil {
				if errors.Is(err, errDeniedProtectedPath) {
					return finalizeDecision(req.Options, PermissionDecision{Allowed: false, Reason: err.Error()}), nil
				}
				dec, derr := p.delegateOrDeny(ctx, mcpToken, req, err.Error())
				return finalizeDecision(req.Options, dec), derr
			}
		}
		return finalizeDecision(req.Options, PermissionDecision{
			Allowed: true,
			Reason:  "within_worktree_execute",
		}), nil

	default:
		// Fetch or unknown/external tool kinds require approval bridge or are denied by default.
		dec, derr := p.delegateOrDeny(ctx, mcpToken, req, "tool kind not permitted by worktree allow-rules")
		return finalizeDecision(req.Options, dec), derr
	}
}

func (p *WorktreePermissionPolicy) delegateOrDeny(ctx context.Context, mcpToken secrets.Secret, req PermissionRequest, denyReason string) (PermissionDecision, error) {
	if p.Bridge == nil {
		return PermissionDecision{Allowed: false, Reason: denyReason}, nil
	}
	dec, err := p.Bridge.RequestApproval(ctx, mcpToken, req)
	if err != nil {
		return PermissionDecision{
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

func (p *WorktreePermissionPolicy) checkProtectedPath(workDir, target string) error {
	absTarget, err := resolveAbsoluteTarget(workDir, target)
	if err != nil {
		return nil
	}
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
	return nil
}

func (p *WorktreePermissionPolicy) checkPathInsideWorktree(workDir, target string) error {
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

	absTarget, err := resolveAbsoluteTarget(absWork, target)
	if err != nil {
		return err
	}
	if err := p.checkProtectedPath(absWork, absTarget); err != nil {
		return err
	}
	if !isWithinDir(absWork, absTarget) {
		return errors.New("path is outside the thread worktree")
	}
	return nil
}

func resolveAbsoluteTarget(workDir, target string) (string, error) {
	resolvedTarget := strings.TrimSpace(target)
	if resolvedTarget == "" {
		return "", errors.New("empty path")
	}
	if !filepath.IsAbs(resolvedTarget) {
		base := strings.TrimSpace(workDir)
		if base == "" {
			var err error
			base, err = filepath.Abs(".")
			if err != nil {
				return "", err
			}
		}
		resolvedTarget = filepath.Join(base, resolvedTarget)
	}
	absTarget, err := filepath.Abs(resolvedTarget)
	if err != nil {
		return "", fmt.Errorf("resolve target path: %w", err)
	}
	return resolvePathWithMissingLeaf(absTarget), nil
}

func (p *WorktreePermissionPolicy) commandTouchesDenied(cmd string) bool {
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

func summarizePermissionForPolicy(req PermissionRequest) string {
	var parts []string
	if req.Kind != "" {
		parts = append(parts, req.Kind)
	}
	if req.ToolName != "" {
		parts = append(parts, req.ToolName)
	}
	if req.Title != "" {
		parts = append(parts, req.Title)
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
	return strings.Join(parts, " ")
}

// finalizeDecision picks the matching ACP optionId for Allow/Reject from the server's offered options.
func finalizeDecision(options []PermissionOption, dec PermissionDecision) PermissionDecision {
	if dec.Cancelled {
		return dec
	}
	if dec.OptionID != "" {
		return dec
	}
	if dec.Allowed {
		for _, opt := range options {
			if opt.Kind == "allow_once" && opt.OptionID != "" {
				dec.OptionID = opt.OptionID
				return dec
			}
		}
		for _, opt := range options {
			if opt.Kind == "allow_always" && opt.OptionID != "" {
				dec.OptionID = opt.OptionID
				return dec
			}
		}
		dec.OptionID = "allow_once"
		return dec
	}
	for _, opt := range options {
		if opt.Kind == "reject_once" && opt.OptionID != "" {
			dec.OptionID = opt.OptionID
			return dec
		}
	}
	for _, opt := range options {
		if opt.Kind == "reject_always" && opt.OptionID != "" {
			dec.OptionID = opt.OptionID
			return dec
		}
	}
	dec.OptionID = "reject_once"
	return dec
}

// buildPermissionRPCResult builds the ACP `session/request_permission` JSON-RPC result payload.
func buildPermissionRPCResult(dec PermissionDecision) map[string]any {
	if dec.Cancelled {
		return map[string]any{
			"outcome": map[string]any{
				"outcome": "cancelled",
			},
		}
	}
	optID := dec.OptionID
	if optID == "" {
		if dec.Allowed {
			optID = "allow_once"
		} else {
			optID = "reject_once"
		}
	}
	return map[string]any{
		"outcome": map[string]any{
			"outcome":  "selected",
			"optionId": optID,
		},
	}
}

// MCPHTTPApprovalBridge calls Guild Hall's loopback MCP server (`guildhall.request_approval`)
// authenticated strictly with the opaque per-turn bearer token (ZERO sender identity).
type MCPHTTPApprovalBridge struct {
	MCPURL     string // default http://127.0.0.1:8481/mcp
	HTTPClient *http.Client
}

var _ ApprovalBridge = (*MCPHTTPApprovalBridge)(nil)

// RequestApproval posts a JSON-RPC `tools/call` for `guildhall.request_approval`.
func (b *MCPHTTPApprovalBridge) RequestApproval(ctx context.Context, mcpToken secrets.Secret, req PermissionRequest) (PermissionDecision, error) {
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
				"tool":              firstNonEmpty(req.ToolName, req.Title),
				"red_line_category": req.RedLineCategory,
				"summary":           summarizePermissionForPolicy(req),
			},
		},
	}
	raw, err := json.Marshal(rpcBody)
	if err != nil {
		return PermissionDecision{Allowed: false, Reason: "marshal approval request failed"}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return PermissionDecision{Allowed: false, Reason: "build approval request failed"}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if !mcpToken.IsEmpty() {
		httpReq.Header.Set("Authorization", "Bearer "+mcpToken.Value())
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return PermissionDecision{Allowed: false, Reason: "approval bridge unavailable"}, errors.New(secrets.ScrubString(err.Error(), mcpToken))
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return PermissionDecision{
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
		return PermissionDecision{Allowed: false, Reason: "invalid mcp approval response"}, err
	}
	if rpcResp.Error != nil {
		return PermissionDecision{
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
	return PermissionDecision{
		Allowed:     allowed,
		Reason:      reason,
		RoutedToMCP: true,
	}, nil
}
