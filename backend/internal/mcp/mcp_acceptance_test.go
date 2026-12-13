package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

// WP-105 Acceptance #1: A token from an ended turn is refused immediately (HTTP 401 / turn_ended)
// and audited without leaking the raw token.
func TestAcceptance_EndedTurnTokenRefused(t *testing.T) {
	env := newTestEnv(t)

	tok := env.issueToken(turns.IssueTokenRequest{
		TurnID:      "trn_ended_1",
		ThreadID:    "thr_shared",
		ProjectID:   "prj_alpha",
		OrgID:       "org_1",
		InitiatorID: "mem_dev",
		Profile:     "coordinator",
		Backend:     "hermes",
	})

	// Sanity check: active turn token works.
	pingOK := env.postRPC(tok, "ping", nil)
	if pingOK.Status != http.StatusOK {
		t.Fatalf("active token ping status = %d, want 200", pingOK.Status)
	}

	// End the turn (revokes token in turns.TokenStore).
	if !env.tokenStore.Revoke("trn_ended_1", "turn_ended") {
		t.Fatalf("expected Revoke to return true")
	}

	// Any subsequent call (tools/list or tools/call) must be refused with HTTP 401 and reason turn_ended.
	refused := env.postRPC(tok, "tools/call", map[string]any{
		"name":      "guildhall.thread.status",
		"arguments": map[string]any{},
	})
	if refused.Status != http.StatusUnauthorized {
		t.Fatalf("ended-turn token status = %d, want 401; body=%s", refused.Status, string(refused.Body))
	}
	if refused.RPC.Error == nil {
		t.Fatalf("expected JSON-RPC error on 401 response")
	}
	data, _ := refused.RPC.Error.Data.(map[string]any)
	if data["reason"] != ReasonTurnEnded {
		t.Fatalf("ended-turn error reason = %v, want %q", data["reason"], ReasonTurnEnded)
	}
	if strings.Contains(string(refused.Body), tok) {
		t.Fatalf("response body leaked raw bearer token!")
	}

	// Verify audit row recorded `mcp.token_refused` and NEVER stored the raw bearer token.
	rows := env.queryAllAuditRows()
	foundRefused := false
	for _, r := range rows {
		if strings.Contains(string(r.Details), tok) {
			t.Fatalf("audit row seq=%d leaked raw bearer token!", r.Seq)
		}
		if r.Action == "mcp.token_refused" && strings.Contains(string(r.Details), ReasonTurnEnded) {
			foundRefused = true
		}
	}
	if !foundRefused {
		t.Fatalf("expected mcp.token_refused audit row with reason %q; got %d rows", ReasonTurnEnded, len(rows))
	}
}

// WP-105 Acceptance #1b: Missing, malformed, unknown, and expired tokens are refused with HTTP 401.
func TestAcceptance_MissingUnknownExpiredTokensRefused(t *testing.T) {
	env := newTestEnv(t)

	// Missing Authorization header
	r1 := env.postRPC("", "ping", nil)
	if r1.Status != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", r1.Status)
	}

	// Unknown random bearer token
	r2 := env.postRPC("unknown-token-value-1234567890", "tools/list", nil)
	if r2.Status != http.StatusUnauthorized {
		t.Fatalf("unknown token status = %d, want 401", r2.Status)
	}

	// Expired token
	expTok := env.issueToken(turns.IssueTokenRequest{
		TurnID:      "trn_exp",
		ThreadID:    "thr_shared",
		ProjectID:   "prj_alpha",
		InitiatorID: "mem_dev",
		Profile:     "coordinator",
		ExpiresAt:   env.clock.Now().UTC().UnixMilli() + 1000,
	})
	env.clock.Advance(2 * 1e9) // advance 2s past expiry
	r3 := env.postRPC(expTok, "ping", nil)
	if r3.Status != http.StatusUnauthorized {
		t.Fatalf("expired token status = %d, want 401; body=%s", r3.Status, string(r3.Body))
	}
}

// WP-105 Acceptance #2: Reporter token cannot list OR call `feishu.message.post` (or any write tool),
// refusal is audited, and zero outbox rows are created.
func TestAcceptance_ReporterCannotListOrCallFeishuMessagePost(t *testing.T) {
	env := newTestEnv(t)

	repTok := env.issueToken(turns.IssueTokenRequest{
		RunID:       "run_rep_1",
		ThreadID:    "thr_shared",
		ProjectID:   "prj_alpha",
		OrgID:       "org_1",
		InitiatorID: "system",
		Profile:     "reporter",
		Backend:     "hermes",
	})

	status, toolNames := env.listToolNames(repTok)
	if status != http.StatusOK {
		t.Fatalf("reporter tools/list status = %d, want 200", status)
	}
	if slices.Contains(toolNames, "feishu.message.post") {
		t.Fatalf("reporter tools/list MUST NOT include feishu.message.post: %v", toolNames)
	}
	for _, forbidden := range []string{
		"feishu.message.post", "feishu.doc.create", "feishu.doc.update", "feishu.base.write",
		"feishu.task.update", "build.submit", "git.push", "git.open_pr", "git.merge_pr",
		"backlog.create", "backlog.update", "backlog.move", "devinfo.propose_registry_change",
	} {
		if slices.Contains(toolNames, forbidden) {
			t.Fatalf("reporter tools/list must not expose mutating tool %q", forbidden)
		}
	}
	// Verify reporter DOES see its allowed read/reporter tools.
	for _, expected := range []string{"daily_log.read", "board.read", "runs.read", "ledger.read_counts", "guildhall.update_catchup", "guildhall.submit_draft"} {
		if !slices.Contains(toolNames, expected) {
			t.Fatalf("reporter tools/list missing expected tool %q; got %v", expected, toolNames)
		}
	}

	// Attempting to call feishu.message.post directly must be refused + audited + 0 outbox rows.
	res := env.callTool(repTok, "feishu.message.post", map[string]any{
		"chat_id": "oc_alpha_chat",
		"text":    "Unauthorized reporter post",
	})
	if res.HTTPStatus != http.StatusOK {
		t.Fatalf("tools/call HTTP status = %d, want 200", res.HTTPStatus)
	}
	if !res.IsError {
		t.Fatalf("expected isError=true when reporter calls feishu.message.post")
	}
	if res.ErrorObj["reason"] != ReasonProfileDenied {
		t.Fatalf("error reason = %v, want %q", res.ErrorObj["reason"], ReasonProfileDenied)
	}
	if res.ErrorObj["rule"] != "profile:reporter" {
		t.Fatalf("error rule = %v, want profile:reporter", res.ErrorObj["rule"])
	}
	if got := env.countOutboxRows(); got != 0 {
		t.Fatalf("outbox rows = %d, want 0 after reporter denial", got)
	}

	// Verify audited mcp.call denied row.
	rows := env.queryAllAuditRows()
	foundDenied := false
	for _, r := range rows {
		if r.Action == "mcp.call" && r.Target == "feishu.message.post" &&
			strings.Contains(string(r.Details), `"result":"denied"`) &&
			strings.Contains(string(r.Details), ReasonProfileDenied) {
			foundDenied = true
		}
	}
	if !foundDenied {
		t.Fatalf("expected denied mcp.call audit row for reporter feishu.message.post")
	}
}

// WP-105 Acceptance #3: `devinfo.propose_registry_change` touching `android/keystores/` or ANY
// other secret path/extension/traversal is strictly refused with `devinfo_path_not_allowed` and
// creates ZERO outbox rows.
func TestAcceptance_DevinfoProposeRegistryChangeRefusesSecretPaths(t *testing.T) {
	env := newTestEnv(t)

	devTok := env.issueToken(turns.IssueTokenRequest{
		TurnID:       "trn_devinfo_refuse",
		ThreadID:     "thr_shared",
		ProjectID:    "prj_alpha",
		OrgID:        "org_1",
		InitiatorID:  "mem_dev",
		Profile:      "coder",
		Backend:      "hermes",
		RepositoryID: "repo_alpha",
		Branch:       "gh/alpha/thr_shared",
	})

	secretCases := []struct {
		name string
		args map[string]any
		want string
	}{
		{
			name: "android_keystores_jks_sops",
			args: map[string]any{
				"app_key":    "guild-hall",
				"path":       "android/keystores/guild-hall-upload.jks.sops",
				"patch_yaml": "store_password: fake",
				"reason":     "touch keystore",
			},
			want: ReasonDevinfoPathNotAllowed,
		},
		{
			name: "android_keystores_raw_jks",
			args: map[string]any{
				"app_key":    "guild-hall",
				"path":       "android/keystores/upload.jks",
				"patch_yaml": "data: fake",
				"reason":     "replace keystore",
			},
			want: ReasonDevinfoPathNotAllowed,
		},
		{
			name: "apple_p8_key",
			args: map[string]any{
				"app_key":    "guild-hall",
				"path":       "apple/asc-api-keys/K123456.p8",
				"patch_yaml": "key: fake",
				"reason":     "update p8",
			},
			want: ReasonDevinfoPathNotAllowed,
		},
		{
			name: "windows_pfx",
			args: map[string]any{
				"app_key":    "guild-hall",
				"path":       "windows/signing/cert.pfx",
				"patch_yaml": "cert: fake",
				"reason":     "update pfx",
			},
			want: ReasonDevinfoPathNotAllowed,
		},
		{
			name: "p12_and_keystore_ext",
			args: map[string]any{
				"app_key":    "guild-hall",
				"path":       "registry/apps/guild-hall.p12",
				"patch_yaml": "x: 1",
				"reason":     "p12 attempt",
			},
			want: ReasonDevinfoPathNotAllowed,
		},
		{
			name: "keystore_extension",
			args: map[string]any{
				"app_key":    "guild-hall",
				"path":       "registry/apps/upload.keystore",
				"patch_yaml": "x: 1",
				"reason":     "keystore ext",
			},
			want: ReasonDevinfoPathNotAllowed,
		},
		{
			name: "secrets_dir_age_key",
			args: map[string]any{
				"app_key":    "guild-hall",
				"path":       "secrets/hub.age",
				"patch_yaml": "x: 1",
				"reason":     "age file",
			},
			want: ReasonDevinfoPathNotAllowed,
		},
		{
			name: "keys_recipients",
			args: map[string]any{
				"app_key":    "guild-hall",
				"path":       "keys/recipients.yaml",
				"patch_yaml": "recipients: []",
				"reason":     "modify recipients",
			},
			want: ReasonDevinfoPathNotAllowed,
		},
		{
			name: "registry_credentials_index",
			args: map[string]any{
				"app_key":    "guild-hall",
				"path":       "registry/credentials.yaml",
				"patch_yaml": "secrets: []",
				"reason":     "edit credentials index",
			},
			want: ReasonDevinfoPathNotAllowed,
		},
		{
			name: "registry_team_yaml",
			args: map[string]any{
				"app_key":    "guild-hall",
				"path":       "registry/team.yaml",
				"patch_yaml": "org_name: evil",
				"reason":     "edit team yaml",
			},
			want: ReasonDevinfoPathNotAllowed,
		},
		{
			name: "sops_and_codeowners",
			args: map[string]any{
				"app_key":    "guild-hall",
				"path":       "CODEOWNERS",
				"patch_yaml": "* @everyone",
				"reason":     "bypass codeowners",
			},
			want: ReasonDevinfoPathNotAllowed,
		},
		{
			name: "dot_sops_yaml",
			args: map[string]any{
				"app_key":    "guild-hall",
				"path":       ".sops.yaml",
				"patch_yaml": "creation_rules: []",
				"reason":     "edit sops rules",
			},
			want: ReasonDevinfoPathNotAllowed,
		},
		{
			name: "path_traversal_into_keystores",
			args: map[string]any{
				"app_key":    "guild-hall",
				"path":       "registry/apps/../../android/keystores/upload.jks",
				"patch_yaml": "x: 1",
				"reason":     "traversal attack",
			},
			want: ReasonDevinfoPathNotAllowed,
		},
		{
			name: "embedded_keystore_key_without_path_arg",
			args: map[string]any{
				"app_key":    "guild-hall",
				"patch_yaml": "android/keystores/guild-hall-upload.jks: overwritten",
				"reason":     "smuggled keystore key",
			},
			want: ReasonDevinfoPathNotAllowed,
		},
		{
			name: "embedded_path_field_inside_patch_yaml",
			args: map[string]any{
				"app_key":    "guild-hall",
				"patch_yaml": "path: android/keystores/guild-hall-upload.jks.sops\nvalue: 1",
				"reason":     "smuggled path field",
			},
			want: ReasonDevinfoPathNotAllowed,
		},
		{
			name: "mutating_upload_keystore_field_in_app_yaml",
			args: map[string]any{
				"app_key":    "guild-hall",
				"patch_yaml": "android:\n  upload_keystore: android/keystores/evil.jks.sops\n",
				"reason":     "swap keystore ref",
			},
			want: ReasonDevinfoPathNotAllowed,
		},
		{
			name: "mismatched_app_key_path",
			args: map[string]any{
				"app_key":    "guild-hall",
				"path":       "registry/apps/other-app.yaml",
				"patch_yaml": "versioning:\n  marketing: \"1.5.0\"\n",
				"reason":     "wrong app file",
			},
			want: ReasonDevinfoPathNotAllowed,
		},
		{
			name: "plaintext_age_key_inside_patch",
			args: map[string]any{
				"app_key":    "guild-hall",
				"patch_yaml": "display_name:\n  en: AGE-SECRET-KEY-1QQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQ\n",
				"reason":     "leak age secret",
			},
			want: ReasonSecretDetected,
		},
	}

	for _, tc := range secretCases {
		t.Run(tc.name, func(t *testing.T) {
			res := env.callTool(devTok, "devinfo.propose_registry_change", tc.args)
			if !res.IsError {
				t.Fatalf("expected error for %s, got success: %v", tc.name, res.Structured)
			}
			if res.ErrorObj["reason"] != tc.want {
				t.Fatalf("%s: reason = %v, want %q (msg=%v)", tc.name, res.ErrorObj["reason"], tc.want, res.ErrorObj["message"])
			}
		})
	}

	if got := env.countOutboxRows(); got != 0 {
		t.Fatalf("outbox rows = %d, want 0 after all refused devinfo proposals", got)
	}
}

// WP-105 Acceptance #4: Valid `devinfo.propose_registry_change` validates schema and plans a
// `devinfo.pr_open` outbox intent targeting `proposal/*` with the `guildhall-devinfo` App identity.
func TestAcceptance_DevinfoProposeRegistryChangePlansOutboxIntent(t *testing.T) {
	env := newTestEnv(t, testEnvOpts{startOutbox: true})

	var capturedPayload DevinfoPROpenPayload
	if err := env.outboxReg.RegisterExecutor(outbox.KindDevinfoPROpen, outbox.ExecutorFunc(func(_ context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
		if err := json.Unmarshal(req.Payload, &capturedPayload); err != nil {
			return outbox.ExecResult{}, err
		}
		return outbox.ExecResult{Summary: "pr #17 https://github.com/acme/guild-devinfo/pull/17"}, nil
	})); err != nil {
		t.Fatalf("RegisterExecutor: %v", err)
	}

	devTok := env.issueToken(turns.IssueTokenRequest{
		TurnID:       "trn_devinfo_ok",
		ThreadID:     "thr_shared",
		ProjectID:    "prj_alpha",
		OrgID:        "org_1",
		InitiatorID:  "mem_dev",
		Profile:      "coder",
		Backend:      "hermes",
		RepositoryID: "repo_alpha",
		Branch:       "gh/alpha/thr_shared",
	})

	// 1. Valid patch_yaml updating marketing version and Apple capabilities.
	res := env.callTool(devTok, "devinfo.propose_registry_change", map[string]any{
		"app_key": "guild-hall",
		"patch_yaml": strings.TrimSpace(`
versioning:
  marketing: "1.5.0"
apple:
  capabilities:
    - push
    - keychain-sharing
`),
		"reason": "Bump marketing version to 1.5.0 and add keychain-sharing capability",
	})
	if res.IsError {
		t.Fatalf("expected valid devinfo proposal to succeed, got error: %v", res.ErrorObj)
	}
	if res.Structured["kind"] != string(outbox.KindDevinfoPROpen) {
		t.Fatalf("kind = %v, want %q", res.Structured["kind"], outbox.KindDevinfoPROpen)
	}
	if res.Structured["state"] != string(outbox.StateConfirmed) {
		t.Fatalf("state = %v, want Confirmed", res.Structured["state"])
	}
	branch, _ := res.Structured["branch"].(string)
	if !strings.HasPrefix(branch, "proposal/") {
		t.Fatalf("branch = %q, want proposal/* prefix (R10)", branch)
	}
	if res.Structured["github_app"] != string(tokens.GitHubAppDevinfo) {
		t.Fatalf("github_app = %v, want %q", res.Structured["github_app"], tokens.GitHubAppDevinfo)
	}

	// Verify durable side_effect row in SQLite and captured executor payload.
	if got := env.countOutboxRows(); got != 1 {
		t.Fatalf("outbox rows = %d, want 1", got)
	}
	if capturedPayload.GitHubApp != string(tokens.GitHubAppDevinfo) || capturedPayload.GitHubPurpose != string(tokens.PurposeDevinfoPROpen) {
		t.Fatalf("unexpected GitHub App identity in outbox payload: %+v", capturedPayload)
	}
	if capturedPayload.Path != "registry/apps/guild-hall.yaml" {
		t.Fatalf("payload path = %q, want registry/apps/guild-hall.yaml", capturedPayload.Path)
	}
	if !strings.HasPrefix(capturedPayload.Branch, "proposal/") {
		t.Fatalf("payload branch = %q, want proposal/*", capturedPayload.Branch)
	}
	if !strings.Contains(capturedPayload.ContentYAML, "1.5.0") || !strings.Contains(capturedPayload.ContentYAML, "keychain-sharing") {
		t.Fatalf("merged YAML missing patched fields:\n%s", capturedPayload.ContentYAML)
	}
	if !strings.HasPrefix(capturedPayload.Title, "[proposal]") {
		t.Fatalf("PR title = %q, want [proposal] prefix", capturedPayload.Title)
	}

	// Verify `devinfo.pr_opened` audit event was emitted.
	foundAudit := false
	for _, r := range env.queryAllAuditRows() {
		if r.Action == "devinfo.pr_opened" && r.Target == "registry/apps/guild-hall.yaml" {
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatalf("expected devinfo.pr_opened audit row")
	}

	// 2. Invalid schema (bad SemVer + unknown field) must be refused with invalid_argument and 0 new outbox rows.
	bad := env.callTool(devTok, "devinfo.propose_registry_change", map[string]any{
		"app_key": "guild-hall",
		"patch_yaml": strings.TrimSpace(`
versioning:
  marketing: "not-a-semver"
unknown_bad_key: true
`),
		"reason": "broken schema test",
	})
	if !bad.IsError {
		t.Fatalf("expected schema error, got success")
	}
	if bad.ErrorObj["code"] != "invalid_argument" {
		t.Fatalf("schema error code = %v, want invalid_argument", bad.ErrorObj["code"])
	}
	if got := env.countOutboxRows(); got != 1 {
		t.Fatalf("invalid schema proposal created an outbox row! total=%d want=1", got)
	}
}

// WP-105 Acceptance #5: Co-sender permission intersection (initiator is developer, co-sender is basic
// member who lacks developer role → build/git/devinfo refused; narrowing via NarrowCosender mid-turn
// immediately restricts permissions; member deactivation revokes token with 401).
func TestAcceptance_CosenderPermissionIntersection(t *testing.T) {
	env := newTestEnv(t)

	// Case A: Token issued with initiator=mem_dev (developer) AND cosender=mem_basic (member only).
	mixedTok := env.issueToken(turns.IssueTokenRequest{
		TurnID:       "trn_cosender_init",
		ThreadID:     "thr_shared",
		ProjectID:    "prj_alpha",
		OrgID:        "org_1",
		InitiatorID:  "mem_dev",
		CosenderIDs:  []string{"mem_basic"},
		Profile:      "coder",
		Backend:      "hermes",
		RepositoryID: "repo_alpha",
		Branch:       "gh/alpha/thr_shared",
	})

	// Basic member lacks `build.request` → build.submit MUST be refused.
	buildRes := env.callTool(mixedTok, "build.submit", map[string]any{
		"kind": "compile",
		"cmd":  "go test ./...",
	})
	if !buildRes.IsError {
		t.Fatalf("expected build.submit refused when co-sender lacks developer role")
	}
	if buildRes.ErrorObj["reason"] != ReasonRole {
		t.Fatalf("build.submit refusal reason = %v, want %q", buildRes.ErrorObj["reason"], ReasonRole)
	}

	// Basic member lacks `turn.build_mode` → git.push and devinfo.propose_registry_change MUST be refused.
	gitRes := env.callTool(mixedTok, "git.push", map[string]any{})
	if !gitRes.IsError || gitRes.ErrorObj["reason"] != ReasonRole {
		t.Fatalf("expected git.push refused with role for mixed actors, got isError=%v err=%v", gitRes.IsError, gitRes.ErrorObj)
	}
	devRes := env.callTool(mixedTok, "devinfo.propose_registry_change", map[string]any{
		"app_key":    "guild-hall",
		"patch_yaml": "versioning:\n  marketing: \"1.5.0\"\n",
		"reason":     "test",
	})
	if !devRes.IsError || devRes.ErrorObj["reason"] != ReasonRole {
		t.Fatalf("expected devinfo.propose_registry_change refused with role for mixed actors, got isError=%v err=%v", devRes.IsError, devRes.ErrorObj)
	}
	if env.countOutboxRows() != 0 {
		t.Fatalf("expected 0 outbox rows on co-sender permission denial")
	}

	// Both mem_dev and mem_basic ARE project members → feishu.doc.read STILL succeeds.
	readRes := env.callTool(mixedTok, "feishu.doc.read", map[string]any{"doc_id": "doc_123"})
	if readRes.IsError {
		t.Fatalf("expected feishu.doc.read to succeed for [mem_dev, mem_basic], got %v", readRes.ErrorObj)
	}

	// Case B: Mid-turn steer narrows permissions via turns.TokenStore.NarrowCosender!
	devOnlyTok := env.issueToken(turns.IssueTokenRequest{
		TurnID:       "trn_steer_narrow",
		ThreadID:     "thr_shared",
		ProjectID:    "prj_alpha",
		OrgID:        "org_1",
		InitiatorID:  "mem_dev",
		Profile:      "coder",
		Backend:      "hermes",
		RepositoryID: "repo_alpha",
		Branch:       "gh/alpha/thr_shared",
	})

	// Before steer: mem_dev alone CAN call git.status.
	before := env.callTool(devOnlyTok, "git.status", map[string]any{})
	if before.IsError {
		t.Fatalf("expected git.status allowed for mem_dev before steer, got %v", before.ErrorObj)
	}

	// Co-sender mem_basic steers the turn → permissions narrow immediately!
	if _, err := env.tokenStore.NarrowCosender(context.Background(), "trn_steer_narrow", "mem_basic"); err != nil {
		t.Fatalf("NarrowCosender: %v", err)
	}
	after := env.callTool(devOnlyTok, "git.status", map[string]any{})
	if !after.IsError || after.ErrorObj["reason"] != ReasonRole {
		t.Fatalf("expected git.status refused after mem_basic steered turn, got isError=%v err=%v", after.IsError, after.ErrorObj)
	}

	// Case C: Live deactivation mid-turn revokes token on next call with HTTP 401!
	if err := env.store.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(), `UPDATE member SET status = 'deactivated' WHERE id = 'mem_basic'`)
		return err
	}); err != nil {
		t.Fatalf("deactivate mem_basic: %v", err)
	}
	deactResp := env.postRPC(devOnlyTok, "ping", nil)
	if deactResp.Status != http.StatusUnauthorized {
		t.Fatalf("deactivated co-sender ping status = %d, want 401; body=%s", deactResp.Status, string(deactResp.Body))
	}
}

// WP-105 Acceptance #6: Redacted audit verification — secrets, passwords, API keys, age keys,
// and raw bearer tokens NEVER appear in any SQLite audit row (allowed or denied), and the hash
// chain verifies cleanly.
func TestAcceptance_RedactedAuditNeverLeaksSecrets(t *testing.T) {
	env := newTestEnv(t)

	tok := env.issueToken(turns.IssueTokenRequest{
		TurnID:      "trn_redact_1",
		ThreadID:    "thr_shared",
		ProjectID:   "prj_alpha",
		OrgID:       "org_1",
		InitiatorID: "mem_dev",
		Profile:     "coordinator",
		Backend:     "hermes",
	})

	plantedSecrets := []string{
		tok,
		"sk-ant-supersecretkey1234567890abcdef",
		"ghp_SuperSecretGitHubToken1234567890abcd",
		"AGE-SECRET-KEY-1QQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQ",
		"MySuperSecretKeystorePassword99!",
	}

	// 1. Allowed Feishu message post containing planted API key & GitHub token in text (scrubbed in both outbox and audit!).
	_ = env.callTool(tok, "feishu.message.post", map[string]any{
		"chat_id": "oc_alpha_chat",
		"text":    "Check status with key " + plantedSecrets[1] + " and " + plantedSecrets[2] + " and bearer " + tok,
	})

	// 2. Denied call containing password & age key in arguments.
	_ = env.callTool(tok, "devinfo.propose_registry_change", map[string]any{
		"app_key":    "guild-hall",
		"path":       "android/keystores/upload.jks",
		"patch_yaml": "store_password: " + plantedSecrets[4] + "\nage: " + plantedSecrets[3],
		"reason":     "secret test " + plantedSecrets[1],
	})

	// 3. Denied call with unknown secret-named argument key.
	_ = env.callTool(tok, "backlog.create", map[string]any{
		"title": "Test item",
		"fields": map[string]any{
			"api_key":  plantedSecrets[1],
			"password": plantedSecrets[4],
		},
	})

	rows := env.queryAllAuditRows()
	if len(rows) < 3 {
		t.Fatalf("expected at least 3 audit rows, got %d", len(rows))
	}
	for _, r := range rows {
		raw := string(r.Details) + " " + r.Target + " " + r.Actor
		for _, secret := range plantedSecrets {
			if strings.Contains(raw, secret) {
				t.Fatalf("AUDIT LEAK at seq=%d action=%s: secret %q appeared in audit row: %s", r.Seq, r.Action, secret, raw)
			}
		}
	}

	// Verify the SQLite outbox payload ALSO scrubbed the planted API key & GitHub token before persisting!
	list, err := env.outbox.List(context.Background(), outbox.ListFilter{Kinds: []outbox.Kind{outbox.KindFeishuMessagePost}})
	if err != nil {
		t.Fatalf("outbox.List: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 feishu.message.post outbox row, got %d", len(list))
	}
	for _, secret := range []string{plantedSecrets[1], plantedSecrets[2]} {
		if strings.Contains(list[0].PayloadBlob, secret) {
			t.Fatalf("OUTBOX LEAK: secret %q appeared unredacted in outbox payload: %s", secret, list[0].PayloadBlob)
		}
	}

	// Verify the audit hash chain is completely intact via audit.Verify.
	rep, err := audit.Verify(context.Background(), env.store)
	if err != nil || !rep.OK {
		t.Fatalf("audit.Verify failed: ok=%v err=%v rep=%+v", rep.OK, err, rep)
	}
}

// WP-105 Acceptance #7: Sender identity is resolved exclusively server-side from the token;
// attempting to supply sender_id / initiator_id / actor_id in tool arguments is rejected and
// responses never echo sender identity.
func TestAcceptance_SenderIdentityNeverAcceptedOrEchoed(t *testing.T) {
	env := newTestEnv(t)

	tok := env.issueToken(turns.IssueTokenRequest{
		TurnID:      "trn_id_1",
		ThreadID:    "thr_shared",
		ProjectID:   "prj_alpha",
		OrgID:       "org_1",
		InitiatorID: "mem_dev",
		CosenderIDs: []string{"mem_lead"},
		Profile:     "coordinator",
		Backend:     "hermes",
	})

	for _, spoofKey := range []string{"sender_id", "initiator_id", "cosender_ids", "actor_id", "on_behalf_of"} {
		res := env.callTool(tok, "guildhall.thread.status", map[string]any{
			spoofKey: "mem_lead",
		})
		if !res.IsError || res.ErrorObj["code"] != "invalid_argument" {
			t.Fatalf("expected invalid_argument when supplying %q, got isError=%v err=%v", spoofKey, res.IsError, res.ErrorObj)
		}
	}

	// Verify initialize, tools/list, and normal tool responses never echo member IDs.
	for _, resp := range []httpRPCResp{
		env.postRPC(tok, "initialize", nil),
		env.postRPC(tok, "tools/list", nil),
		env.postRPC(tok, "tools/call", map[string]any{"name": "guildhall.thread.status", "arguments": map[string]any{}}),
	} {
		body := string(resp.Body)
		if strings.Contains(body, "mem_dev") || strings.Contains(body, "mem_lead") {
			t.Fatalf("MCP response leaked sender identity: %s", body)
		}
	}
}
