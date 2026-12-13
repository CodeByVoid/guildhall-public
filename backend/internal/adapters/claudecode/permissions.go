package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// ManagedSettings represents the non-secret Guild Hall allow/deny settings written into
// `$GH/providers/<org>/claude/settings.json` (Master Plan C5.2, mode 0600, zero secrets).
type ManagedSettings struct {
	Permissions ManagedPermissions `json:"permissions"`
}

// ManagedPermissions holds Claude Code allow and deny rule patterns.
type ManagedPermissions struct {
	Allow []string `json:"allow"`
	Deny  []string `json:"deny"`
}

// DefaultManagedSettings returns Guild Hall's baseline Claude Code allow/deny rules:
// allow worktree code inspection/editing tools and Guild Hall MCP tools, and deny direct
// `git push` or access to hub secret stores / host SSH keys (Master Plan 3.6, C5.2).
func DefaultManagedSettings(secretsDir string) ManagedSettings {
	deny := []string{
		"Bash(git push*)",
		"Bash(git push *)",
		"Read(~/.ssh/**)",
		"Edit(~/.ssh/**)",
		"Write(~/.ssh/**)",
	}
	if clean := strings.TrimSpace(secretsDir); clean != "" {
		clean = filepath.Clean(clean)
		deny = append(deny,
			fmt.Sprintf("Read(%s/**)", clean),
			fmt.Sprintf("Edit(%s/**)", clean),
			fmt.Sprintf("Write(%s/**)", clean),
		)
	}
	return ManagedSettings{
		Permissions: ManagedPermissions{
			Allow: []string{
				"Read",
				"Edit",
				"Write",
				"MultiEdit",
				"NotebookEdit",
				"Glob",
				"Grep",
				"TodoWrite",
				"mcp__guildhall__*",
			},
			Deny: deny,
		},
	}
}

// EnsureManagedSettings ensures `<configDir>/settings.json` exists with mode 0600 and contains
// Guild Hall's baseline allow/deny rules without overwriting unrelated keys or writing secrets.
func EnsureManagedSettings(configDir, secretsDir string) (string, error) {
	if strings.TrimSpace(configDir) == "" {
		return "", errors.New("claudecode: config dir is required for settings.json")
	}
	settingsPath := filepath.Join(configDir, "settings.json")
	if _, err := os.Stat(settingsPath); err == nil {
		return settingsPath, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("claudecode: stat settings.json: %w", err)
	}
	raw, err := json.MarshalIndent(DefaultManagedSettings(secretsDir), "", "  ")
	if err != nil {
		return "", fmt.Errorf("claudecode: marshal settings.json: %w", err)
	}
	raw = append(raw, '\n')
	if err := writeFileAtomic0600(settingsPath, raw); err != nil {
		return "", fmt.Errorf("claudecode: write settings.json: %w", err)
	}
	return settingsPath, nil
}

// WorktreePermissionPolicy implements PermissionPolicy using Guild Hall worktree allow-rules,
// hard-coded safety denials (direct git push, secrets/SSH access, .git/hooks), red-line
// classification, and optional delegation to ApprovalBridge (MCP `guildhall.request_approval`).
type WorktreePermissionPolicy struct {
	// Policy optionally runs Master Plan Part 14 bilingual red-line classification on tool calls.
	Policy *policy.CompiledPolicy
	// Bridge optionally routes red-line or out-of-worktree tool requests to MCP `guildhall.request_approval`.
	Bridge ApprovalBridge
	// DeniedPaths lists additional absolute directory prefixes executors may never access (e.g. $GH/secrets).
	DeniedPaths []string
}

var _ PermissionPolicy = (*WorktreePermissionPolicy)(nil)

var (
	directGitPushRe = regexp.MustCompile(`(?i)(^|[;&|(\s])git\s+([^;&|\n]*\s)?push(\s|$|[;&|)])`)
	sshOrSecretsRe  = regexp.MustCompile(`(?i)(^|[\s"'=/])(\.ssh(/|$)|guildhall/secrets(/|$))`)
	claudeFileTools = map[string]struct{}{
		"read":         {},
		"edit":         {},
		"write":        {},
		"multiedit":    {},
		"notebookedit": {},
		"glob":         {},
		"grep":         {},
		"ls":           {},
		"write_file":   {},
		"edit_file":    {},
		"create_file":  {},
		"delete_file":  {},
		"patch_file":   {},
	}
	claudeShellTools = map[string]struct{}{
		"bash":        {},
		"shell":       {},
		"sh":          {},
		"terminal":    {},
		"exec":        {},
		"run_command": {},
	}
	claudeSafeMetaTools = map[string]struct{}{
		"todowrite":       {},
		"todoread":        {},
		"askuserquestion": {},
	}
)

// Evaluate applies worktree allow-rules, hard denials, red-line checks, and ApprovalBridge routing.
func (p *WorktreePermissionPolicy) Evaluate(ctx context.Context, mcpToken secrets.Secret, req PermissionRequest) (PermissionDecision, error) {
	toolNorm := strings.ToLower(strings.TrimSpace(req.ToolName))
	if toolNorm == "" {
		return PermissionDecision{Allowed: false, Reason: "empty tool name"}, nil
	}

	// 1. Check hard-coded secret/push guardrails first (cannot be approved away).
	if _, isShell := claudeShellTools[toolNorm]; isShell {
		cmd := extractStringInput(req.Input, "command", "cmd")
		if directGitPushRe.MatchString(cmd) {
			return PermissionDecision{
				Allowed: false,
				Reason:  "direct git push is blocked; push through Guild Hall MCP git.push",
			}, nil
		}
		if p.commandTouchesDenied(cmd) {
			return PermissionDecision{
				Allowed: false,
				Reason:  "command targets a protected secrets or SSH path",
			}, nil
		}
	}

	// 2. Check red-line categories (Master Plan Part 14, C5.2).
	if p.Policy != nil {
		inspect := summarizeToolForPolicy(req.ToolName, req.Input)
		rl := policy.ClassifyRedLine(p.Policy, inspect, policy.WithProject(req.ProjectID))
		if rl.Matched {
			req.RedLineCategory = string(rl.HighestCategory)
			if len(rl.Matches) > 0 {
				req.RedLineRuleID = rl.Matches[0].RuleID
			}
			return p.delegateOrDeny(ctx, mcpToken, req, "red_line:"+string(rl.HighestCategory))
		}
	}

	// 3. Guild Hall MCP tools enforce per-turn initiator/co-sender RBAC on the MCP server itself.
	if strings.HasPrefix(toolNorm, "mcp__guildhall__") {
		return PermissionDecision{Allowed: true, Reason: "guildhall_mcp_tool"}, nil
	}
	if _, ok := claudeSafeMetaTools[toolNorm]; ok {
		return PermissionDecision{Allowed: true, Reason: "worktree_meta_tool"}, nil
	}

	// 4. File tools: allow strictly inside req.WorkDir (blocking .git/hooks and denied prefixes).
	if _, isFile := claudeFileTools[toolNorm]; isFile {
		targetPath := extractStringInput(req.Input, "file_path", "path", "notebook_path")
		if targetPath == "" {
			// Glob/Grep with omitted path default to cwd (the thread's worktree).
			if toolNorm == "glob" || toolNorm == "grep" || toolNorm == "ls" {
				return PermissionDecision{Allowed: true, Reason: "worktree_default_cwd"}, nil
			}
			return PermissionDecision{Allowed: false, Reason: "missing target file path"}, nil
		}
		if err := p.checkPathInsideWorktree(req.WorkDir, targetPath); err != nil {
			if errors.Is(err, errDeniedProtectedPath) {
				return PermissionDecision{Allowed: false, Reason: err.Error()}, nil
			}
			return p.delegateOrDeny(ctx, mcpToken, req, err.Error())
		}
		return PermissionDecision{Allowed: true, Reason: "within_worktree"}, nil
	}

	// 5. Shell tools: allow when cwd (if specified) stays within the thread's worktree.
	if _, isShell := claudeShellTools[toolNorm]; isShell {
		cwd := extractStringInput(req.Input, "cwd", "workdir", "working_directory")
		if cwd != "" {
			if err := p.checkPathInsideWorktree(req.WorkDir, cwd); err != nil {
				if errors.Is(err, errDeniedProtectedPath) {
					return PermissionDecision{Allowed: false, Reason: err.Error()}, nil
				}
				return p.delegateOrDeny(ctx, mcpToken, req, err.Error())
			}
		}
		return PermissionDecision{Allowed: true, Reason: "within_worktree_shell"}, nil
	}

	// 6. All other tools: route to MCP approval bridge when configured, otherwise deny.
	return p.delegateOrDeny(ctx, mcpToken, req, "tool not permitted by worktree allow-rules")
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

	resolvedTarget := target
	if !filepath.IsAbs(resolvedTarget) {
		resolvedTarget = filepath.Join(absWork, resolvedTarget)
	}
	absTarget, err := filepath.Abs(resolvedTarget)
	if err != nil {
		return fmt.Errorf("resolve target path: %w", err)
	}
	absTarget = resolvePathWithMissingLeaf(absTarget)

	// Hard deny protected paths (secrets dir, ~/.ssh, .git/hooks).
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
	// Walk upward until an existing ancestor can be symlink-resolved, then rejoin the missing suffix.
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

func extractStringInput(input map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := input[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func summarizeToolForPolicy(tool string, input map[string]any) string {
	var b strings.Builder
	b.WriteString(tool)
	for _, k := range []string{"command", "cmd", "file_path", "path", "url", "query", "description"} {
		if s := extractStringInput(input, k); s != "" {
			b.WriteByte(' ')
			b.WriteString(s)
		}
	}
	return b.String()
}

// MCPHTTPApprovalBridge implements ApprovalBridge by invoking Guild Hall's loopback MCP server
// (`guildhall.request_approval`) over Streamable HTTP authenticated strictly by the opaque
// per-turn bearer token (`Authorization: Bearer <mcpToken>`, ZERO sender identity in payload).
type MCPHTTPApprovalBridge struct {
	MCPURL     string // default http://127.0.0.1:8481/mcp
	HTTPClient *http.Client
}

var _ ApprovalBridge = (*MCPHTTPApprovalBridge)(nil)

// RequestApproval calls `tools/call` for `guildhall.request_approval` on Guild Hall's MCP server.
func (b *MCPHTTPApprovalBridge) RequestApproval(ctx context.Context, mcpToken secrets.Secret, req PermissionRequest) (PermissionDecision, error) {
	url := strings.TrimSpace(b.MCPURL)
	if url == "" {
		url = DefaultMCPURL
	}
	client := b.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}

	// Strictly ZERO sender identity in the tool arguments; MCP resolves actor from bearer token.
	rpcBody := map[string]any{
		"jsonrpc": "2.0",
		"id":      req.RequestID,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "guildhall.request_approval",
			"arguments": map[string]any{
				"turn_id":           req.TurnID,
				"thread_id":         req.ThreadID,
				"tool":              req.ToolName,
				"red_line_category": req.RedLineCategory,
				"summary":           summarizeToolForPolicy(req.ToolName, req.Input),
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

func writeFileAtomic0600(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".gh-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
