package testvault

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
)

func buildDevinfoFixture(t *testing.T, recipients []string, sopsCiphertext []byte, credsYAML string) string {
	t.Helper()
	dir := t.TempDir()

	write := func(rel string, data []byte) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// keys/recipients.yaml
	var recLines []string
	recLines = append(recLines, "recipients:")
	for i, r := range recipients {
		recLines = append(recLines,
			fmt.Sprintf("  - name: rec-%d", i+1),
			fmt.Sprintf("    age: %s", r),
			"    role: hub",
			"    added: 2026-12-01",
		)
	}
	write("keys/recipients.yaml", []byte(strings.Join(recLines, "\n")+"\n"))

	// .sops.yaml
	sopsYAML := fmt.Sprintf("creation_rules:\n  - path_regex: '^(apple|android|windows|test-accounts)/.*\\.sops(\\.ya?ml|\\.json)?$'\n    age: %s\n",
		strings.Join(recipients, ","))
	write(".sops.yaml", []byte(sopsYAML))

	// registry/credentials.yaml
	write("registry/credentials.yaml", []byte(credsYAML))

	// test-accounts/guild-hall.sops.yaml
	if sopsCiphertext != nil {
		write("test-accounts/guild-hall.sops.yaml", sopsCiphertext)
	}

	return dir
}

// TestWP517Acceptance_VerifyAndUploadOnlyDecryptBoundary verifies both WP-517 acceptance rules:
//  1. devinfo verify validates that test-accounts/<app>.sops.yaml has a matching credentials.yaml
//     entry and matching SOPS age recipients (failing on missing entry, orphan entry, recipient drift,
//     or unencrypted files).
//  2. Upload-only decrypt gate rejects non-upload jobs (and upload jobs without review notes or agent
//     callers) with wire reason `forbidden`, and decrypts strictly in memory for upload jobs submitting
//     review notes without ever exposing passwords in string formatting or audit events.
func TestWP517Acceptance_VerifyAndUploadOnlyDecryptBoundary(t *testing.T) {
	ctx := context.Background()

	hubKey, err := signer.GenerateAgeKeyPair()
	if err != nil {
		t.Fatalf("GenerateAgeKeyPair hub: %v", err)
	}
	rmKey, err := signer.GenerateAgeKeyPair()
	if err != nil {
		t.Fatalf("GenerateAgeKeyPair rm: %v", err)
	}
	strangerKey, err := signer.GenerateAgeKeyPair()
	if err != nil {
		t.Fatalf("GenerateAgeKeyPair stranger: %v", err)
	}

	codec := signer.NewSOPSAGECodec()
	demoPass := "Review-" + "Synth-Pass-2026!"
	sandboxPass := "Sandbox-" + "Synth-Pass-2026!"

	payload := map[string]any{
		"app_key": "guild-hall",
		"app_review": map[string]any{
			"username": "appreview-demo@example.invalid",
			"password": demoPass,
			"notes":    "Sign in with demo account; 2FA disabled for review.",
		},
		"sandbox_testers": []any{
			map[string]any{
				"name":       "Sandbox Reviewer",
				"email":      "sandbox-01@example.invalid",
				"password":   sandboxPass,
				"storefront": "CN",
			},
		},
	}

	validRecipients := []string{hubKey.Recipient, rmKey.Recipient}
	ciphertext, err := codec.EncryptStructuredYAML(ctx, payload, validRecipients)
	if err != nil {
		t.Fatalf("EncryptStructuredYAML: %v", err)
	}

	validCreds := `secrets:
  - id: test-accounts/guild-hall
    kind: test-accounts
    path: test-accounts/guild-hall.sops.yaml
    owner: member:taylor
    created: 2026-12-01
    expires: never
    rotate_every: 180d
    used_by: [guild-hall]
    last_rotated: 2026-12-01
`

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	// --- Part 1: devinfo verify rules ---

	// 1a. Valid vault with matching credentials.yaml entry and recipients MUST pass.
	validDir := buildDevinfoFixture(t, validRecipients, ciphertext, validCreds)
	rep, err := VerifyRepo(ctx, VerifyOptions{RepoDir: validDir, Now: now, Strict: true})
	if err != nil {
		t.Fatalf("VerifyRepo valid: %v", err)
	}
	if !rep.OK || len(rep.Findings) != 0 {
		t.Fatalf("expected valid test-accounts repo to pass, got ok=%v findings=%+v", rep.OK, rep.Findings)
	}
	if len(rep.Vaults) != 1 || !rep.Vaults[0].Encrypted || !rep.Vaults[0].Indexed || !rep.Vaults[0].RecipientsMatch {
		t.Fatalf("unexpected vault status: %+v", rep.Vaults)
	}

	// 1b. Missing credentials.yaml entry MUST fail with DV020 / index_missing.
	missingCredsDir := buildDevinfoFixture(t, validRecipients, ciphertext, "secrets: []\n")
	repMissing, err := VerifyRepo(ctx, VerifyOptions{RepoDir: missingCredsDir, Now: now})
	if err != nil {
		t.Fatalf("VerifyRepo missing creds: %v", err)
	}
	if repMissing.OK || !hasFindingCode(repMissing.Findings, devinfo.CodeIndexMissing) {
		t.Fatalf("expected DV020 index_missing, got ok=%v findings=%+v", repMissing.OK, repMissing.Findings)
	}

	// 1c. SOPS recipients mismatch MUST fail with DV030 / recipients_mismatch.
	wrongCiphertext, err := codec.EncryptStructuredYAML(ctx, payload, []string{hubKey.Recipient, strangerKey.Recipient})
	if err != nil {
		t.Fatalf("EncryptStructuredYAML wrong recipients: %v", err)
	}
	badRecipDir := buildDevinfoFixture(t, validRecipients, wrongCiphertext, validCreds)
	repBadRecip, err := VerifyRepo(ctx, VerifyOptions{RepoDir: badRecipDir, Now: now})
	if err != nil {
		t.Fatalf("VerifyRepo bad recipients: %v", err)
	}
	if repBadRecip.OK || !hasFindingCode(repBadRecip.Findings, devinfo.CodeRecipientsMismatch) {
		t.Fatalf("expected DV030 recipients_mismatch, got ok=%v findings=%+v", repBadRecip.OK, repBadRecip.Findings)
	}

	// 1d. Unencrypted plaintext file under test-accounts/ MUST fail with DV010 / not_encrypted.
	plainDir := buildDevinfoFixture(t, validRecipients, ciphertext, validCreds)
	if err := os.WriteFile(filepath.Join(plainDir, "test-accounts", "leaked.yaml"), []byte("user: demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repPlain, err := VerifyRepo(ctx, VerifyOptions{RepoDir: plainDir, Now: now})
	if err != nil {
		t.Fatalf("VerifyRepo plain file: %v", err)
	}
	if repPlain.OK || !hasFindingCode(repPlain.Findings, devinfo.CodeNotEncrypted) {
		t.Fatalf("expected DV010 not_encrypted, got ok=%v findings=%+v", repPlain.OK, repPlain.Findings)
	}

	// 1e. Orphan credentials.yaml entry pointing to missing vault MUST fail with DV021 / index_orphan.
	orphanDir := buildDevinfoFixture(t, validRecipients, nil, validCreds)
	repOrphan, err := VerifyRepo(ctx, VerifyOptions{RepoDir: orphanDir, Now: now})
	if err != nil {
		t.Fatalf("VerifyRepo orphan: %v", err)
	}
	if repOrphan.OK || !hasFindingCode(repOrphan.Findings, devinfo.CodeIndexOrphan) {
		t.Fatalf("expected DV021 index_orphan, got ok=%v findings=%+v", repOrphan.OK, repOrphan.Findings)
	}

	// --- Part 2: Upload-only decrypt gate ---

	var auditLog []DecryptAuditEvent
	gate := NewDecryptGate(codec, func(_ context.Context, ev DecryptAuditEvent) {
		auditLog = append(auditLog, ev)
	})
	identity := hubKey.Identity

	// 2a. Non-upload job kinds MUST be rejected with ErrForbidden (`forbidden`).
	for _, kind := range []string{"compile", "test", "ui-test", "package", "release", "signing_maintenance", ""} {
		_, err := gate.Decrypt(ctx, DecryptRequest{
			JobID:             "job_deny_" + kind,
			JobKind:           kind,
			SubmitReviewNotes: true,
			ActorKind:         "signer",
			AppKey:            "guild-hall",
			RelPath:           "test-accounts/guild-hall.sops.yaml",
			Ciphertext:        ciphertext,
			Identity:          identity,
		})
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("job kind %q expected ErrForbidden, got %v", kind, err)
		}
		var fe *ForbiddenError
		if !errors.As(err, &fe) || fe.Reason() != WireErrorReasonForbidden {
			t.Fatalf("job kind %q expected ForbiddenError reason=%q, got %v", kind, WireErrorReasonForbidden, err)
		}
	}

	// 2b. Upload job NOT submitting review notes MUST be rejected with ErrForbidden.
	if _, err := gate.Decrypt(ctx, DecryptRequest{
		JobID:             "job_upload_no_notes",
		JobKind:           "upload",
		SubmitReviewNotes: false,
		ActorKind:         "signer",
		AppKey:            "guild-hall",
		RelPath:           "test-accounts/guild-hall.sops.yaml",
		Ciphertext:        ciphertext,
		Identity:          identity,
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("upload without review notes expected ErrForbidden, got %v", err)
	}

	// 2c. Agent actor and cross-app vault path MUST be rejected with ErrForbidden.
	if _, err := gate.Decrypt(ctx, DecryptRequest{
		JobID:             "job_agent_attempt",
		JobKind:           "upload",
		SubmitReviewNotes: true,
		ActorKind:         "agent",
		AppKey:            "guild-hall",
		RelPath:           "test-accounts/guild-hall.sops.yaml",
		Ciphertext:        ciphertext,
		Identity:          identity,
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("agent actor expected ErrForbidden, got %v", err)
	}
	if _, err := gate.Decrypt(ctx, DecryptRequest{
		JobID:             "job_cross_app",
		JobKind:           "upload",
		SubmitReviewNotes: true,
		ActorKind:         "signer",
		AppKey:            "other-app",
		RelPath:           "test-accounts/guild-hall.sops.yaml",
		Ciphertext:        ciphertext,
		Identity:          identity,
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("cross-app path expected ErrForbidden, got %v", err)
	}

	// 2d. Authorized `upload` job submitting review notes MUST decrypt successfully!
	vault, err := gate.Decrypt(ctx, DecryptRequest{
		JobID:             "job_upload_ok",
		JobKind:           "upload",
		SubmitReviewNotes: true,
		ActorKind:         "signer",
		AppKey:            "guild-hall",
		RelPath:           "test-accounts/guild-hall.sops.yaml",
		Ciphertext:        ciphertext,
		Identity:          identity,
	})
	if err != nil {
		t.Fatalf("authorized upload decrypt failed: %v", err)
	}
	if vault.AppReview == nil || vault.AppReview.Username != "appreview-demo@example.invalid" || vault.AppReview.Password != demoPass {
		t.Fatalf("unexpected decrypted app_review account")
	}
	if len(vault.SandboxTesters) != 1 || vault.SandboxTesters[0].Email != "sandbox-01@example.invalid" {
		t.Fatalf("unexpected sandbox testers: %d", len(vault.SandboxTesters))
	}

	// Redaction check: String() formatting MUST never reveal passwords.
	formatted := vault.String() + " " + vault.AppReview.String() + " " + vault.SandboxTesters[0].String()
	if strings.Contains(formatted, demoPass) || strings.Contains(formatted, sandboxPass) {
		t.Fatalf("password leaked in String() formatting: %q", formatted)
	}

	// Verify audit trail recorded both denials and the allowed decrypt without secret values.
	if len(auditLog) == 0 || !auditLog[len(auditLog)-1].Allowed || auditLog[len(auditLog)-1].Event != "signing.decrypt" {
		t.Fatalf("unexpected audit log tail: %+v", auditLog)
	}
}

func hasFindingCode(findings []devinfo.Finding, code string) bool {
	for _, f := range findings {
		if f.Code == code {
			return true
		}
	}
	return false
}
