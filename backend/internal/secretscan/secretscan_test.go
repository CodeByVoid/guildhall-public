package secretscan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Synthetic secret constructors — never embed raw literal secret tokens in source code.
func syntheticAWSKey() string {
	return "AKIA" + "IOSFODNN7EXAMPLE"
}

// syntheticAWSKeyNonStopword constructs a valid base32 synthetic AWS key without the
// "EXAMPLE" stopword so real gitleaks v8 binary and the built-in scanner both flag it.
func syntheticAWSKeyNonStopword() string {
	return "AKIA" + "Q7M2X6P4L5V6N3B7"
}

func syntheticGitHubPAT() string {
	return "ghp_" + strings.Repeat("a1B2c3D4e5F6", 3)
}

func syntheticPEMHeader() string {
	return "-----BEGIN " + "RSA PRIVATE KEY-----"
}

func syntheticAgeKey() string {
	return "AGE-SECRET-" + "KEY-1" + strings.Repeat("QPZRY9X8GF", 5) + "2TVDW0S3"
}

func syntheticSlackToken() string {
	return "xox" + "b-123456789012-123456789012-AbCdEfGhIjKlMnOpQrStUvWx"
}

func syntheticFeishuWebhook() string {
	return "https://open." + "feishu.cn/open-apis/bot/v2/hook/12345678-90ab-cdef-1234-567890abcdef"
}

func syntheticGenericToken() string {
	return "Sk9xQ2mP8vR4tL7nW3yZ6cH5bJ1fK0dG"
}

func repoRootFromPackage(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	root := filepath.Clean(filepath.Join(wd, "..", "..", ".."))
	if _, err := os.Stat(filepath.Join(root, ".gitleaks.toml")); err != nil {
		t.Fatalf("expected .gitleaks.toml at repo root %q: %v", root, err)
	}
	return root
}

// TestWP509Acceptance_PlantedAWSKeyRefused verifies WP-509 acceptance:
// a planted synthetic AWS-style key in a commit diff is refused with rule name `aws-access-token`,
// the wire reason is `secret_detected`, and the raw secret never appears in errors, thread messages, or audit.
func TestWP509Acceptance_PlantedAWSKeyRefused(t *testing.T) {
	root := repoRootFromPackage(t)
	scanner, err := NewScanner(Options{
		ConfigPath: filepath.Join(root, ".gitleaks.toml"),
		Mode:       EngineBuiltin,
	})
	if err != nil {
		t.Fatalf("NewScanner with repo .gitleaks.toml: %v", err)
	}

	planted := syntheticAWSKey()
	diff := strings.Join([]string{
		"diff --git a/cmd/app/config.go b/cmd/app/config.go",
		"index 1111111..2222222 100644",
		"--- a/cmd/app/config.go",
		"+++ b/cmd/app/config.go",
		"@@ -10,2 +10,3 @@ package main",
		" const region = \"us-east-1\"",
		"+const accessKey = \"" + planted + "\"",
		" const timeout = 30",
	}, "\n")

	err = scanner.VerifyDiff(diff)
	if err == nil {
		t.Fatalf("expected planted AWS key diff to be refused, got nil")
	}
	if !errors.Is(err, ErrSecretDetected) {
		t.Fatalf("expected ErrSecretDetected, got %v", err)
	}

	var rej *RejectionError
	if !errors.As(err, &rej) {
		t.Fatalf("expected *RejectionError, got %T", err)
	}
	if rej.Reason() != WireErrorReason {
		t.Fatalf("reason = %q, want %q", rej.Reason(), WireErrorReason)
	}
	if len(rej.Findings) != 1 {
		t.Fatalf("findings count = %d, want 1 (%+v)", len(rej.Findings), rej.Findings)
	}
	f := rej.Findings[0]
	if f.RuleID != "aws-access-token" {
		t.Fatalf("rule = %q, want aws-access-token", f.RuleID)
	}
	if f.File != "cmd/app/config.go" || f.Line != 11 {
		t.Fatalf("location = %s:%d, want cmd/app/config.go:11", f.File, f.Line)
	}
	if strings.Contains(err.Error(), planted) || strings.Contains(f.MaskedValue, planted) {
		t.Fatalf("raw secret leaked in rejection output: %q / %q", err.Error(), f.MaskedValue)
	}

	msg := FormatThreadBlockMessage(rej.Findings)
	if !strings.Contains(msg, "Commit blocked: possible secret in cmd/app/config.go:11") || !strings.Contains(msg, "aws-access-token") {
		t.Fatalf("unexpected thread block message: %q", msg)
	}
	if strings.Contains(msg, planted) {
		t.Fatalf("raw secret leaked in thread message: %q", msg)
	}

	auditRec := BuildAuditRecord("guildhall", "refs/heads/gh/test/t1", "abc123", rej.Findings)
	if auditRec.Event != AuditEventKind || auditRec.Count != 1 || len(auditRec.RuleIDs) != 1 || auditRec.RuleIDs[0] != "aws-access-token" {
		t.Fatalf("unexpected audit record: %+v", auditRec)
	}

	chk := BuildCheckResult(rej.Findings)
	if chk.Context != PRCheckContext || chk.State != "failure" {
		t.Fatalf("unexpected PR check result: %+v", chk)
	}
}

func TestBuiltInRules_AllSecretFamilies(t *testing.T) {
	scanner, err := NewScanner(Options{Mode: EngineBuiltin})
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}

	cases := []struct {
		name     string
		line     string
		wantRule string
	}{
		{"aws-access-token", `aws_key = "` + syntheticAWSKey() + `"`, "aws-access-token"},
		{"github-pat", `token = "` + syntheticGitHubPAT() + `"`, "github-pat"},
		{"private-key", syntheticPEMHeader(), "private-key"},
		{"age-secret-key", `key: ` + syntheticAgeKey(), "age-secret-key"},
		{"slack-access-token", `SLACK_BOT_TOKEN=` + syntheticSlackToken(), "slack-access-token"},
		{"feishu-webhook-token", `WEBHOOK=` + syntheticFeishuWebhook(), "feishu-webhook-token"},
		{"generic-api-key", `api_key = "` + syntheticGenericToken() + `"`, "generic-api-key"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			findings := scanner.ScanText("src/secrets.env", tc.line)
			matched := false
			for _, f := range findings {
				if f.RuleID == tc.wantRule {
					matched = true
				}
			}
			if !matched {
				t.Fatalf("expected rule %q to match, got findings: %+v", tc.wantRule, findings)
			}
		})
	}

	// Low-entropy placeholder must NOT trip generic-api-key.
	clean := scanner.ScanText("src/config.go", `api_key = "aaaaaaaaaaaaaaaaaaaaaaaaaaaa"`)
	if len(clean) != 0 {
		t.Fatalf("expected low-entropy placeholder to be ignored, got %+v", clean)
	}

	// Inline gitleaks:allow and SOPS ENC[...] values must be allowed.
	allowed := scanner.ScanText("src/config.go", strings.Join([]string{
		`k := "` + syntheticAWSKey() + `" // gitleaks:allow`,
		`api_key: ENC[AES256_GCM,data:abc123==,iv:def456==,tag:ghi789==,type:str]`,
	}, "\n"))
	if len(allowed) != 0 {
		t.Fatalf("expected allowlisted lines to pass, got %+v", allowed)
	}
}

func TestStagedGitCommitAndPreCommitHook(t *testing.T) {
	ctx := context.Background()
	repoRoot := repoRootFromPackage(t)
	hookSrc := filepath.Join(repoRoot, "ops", "git-hooks", "pre-commit-secretscan")
	configPath := filepath.Join(repoRoot, ".gitleaks.toml")

	tmpRepo := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = tmpRepo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test Agent",
			"GIT_AUTHOR_EMAIL=agent@guildhall.invalid",
			"GIT_COMMITTER_NAME=Guild Hall Hub",
			"GIT_COMMITTER_EMAIL=hub@guildhall.invalid",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return string(out)
	}

	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(tmpRepo, "README.md"), []byte("# clean\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "init")

	// Stage a file with a planted synthetic AWS key (non-stopword so both built-in and real gitleaks flag it).
	planted := syntheticAWSKeyNonStopword()
	secretFile := filepath.Join(tmpRepo, "config.yaml")
	if err := os.WriteFile(secretFile, []byte("aws_access_key_id: "+planted+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "config.yaml")

	// 1. Verify Scanner.VerifyStaged refuses it in builtin mode.
	scanner, err := NewScanner(Options{ConfigPath: configPath, Mode: EngineBuiltin})
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}
	if err := scanner.VerifyStaged(ctx, tmpRepo); !errors.Is(err, ErrSecretDetected) {
		t.Fatalf("VerifyStaged builtin = %v, want ErrSecretDetected", err)
	}

	// 2. Verify ops/git-hooks/pre-commit-secretscan refuses staged secret (both fallback and binary if present).
	for _, forceFallback := range []string{"1", "0"} {
		cmd := exec.CommandContext(ctx, hookSrc)
		cmd.Dir = tmpRepo
		cmd.Env = append(os.Environ(),
			"GUILDHALL_GITLEAKS_CONFIG="+configPath,
			"GUILDHALL_SECRETSCAN_FORCE_FALLBACK="+forceFallback,
		)
		out, hookErr := cmd.CombinedOutput()
		if hookErr == nil {
			t.Fatalf("pre-commit-secretscan (fallback=%s) unexpectedly allowed planted AWS key", forceFallback)
		}
		outStr := string(out)
		if !strings.Contains(outStr, "aws-access-token") {
			t.Fatalf("pre-commit-secretscan (fallback=%s) missing rule name aws-access-token in output: %q", forceFallback, outStr)
		}
		if strings.Contains(outStr, planted) {
			t.Fatalf("pre-commit-secretscan (fallback=%s) leaked raw secret in output: %q", forceFallback, outStr)
		}
	}

	// 3. Replace with clean content and confirm hook + scanner succeed.
	if err := os.WriteFile(secretFile, []byte("region: cn-hangzhou\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "config.yaml")
	if err := scanner.VerifyStaged(ctx, tmpRepo); err != nil {
		t.Fatalf("VerifyStaged on clean diff failed: %v", err)
	}
	cmd := exec.CommandContext(ctx, hookSrc)
	cmd.Dir = tmpRepo
	cmd.Env = append(os.Environ(), "GUILDHALL_GITLEAKS_CONFIG="+configPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("pre-commit-secretscan failed on clean diff: %v\n%s", err, string(out))
	}
}

type fakeCommandRunner struct {
	lookPathErr error
	stdout      []byte
	stderr      []byte
	exitCode    int
	runErr      error
	lastName    string
	lastArgs    []string
}

func (f *fakeCommandRunner) LookPath(file string) (string, error) {
	if f.lookPathErr != nil {
		return "", f.lookPathErr
	}
	return "/usr/local/bin/" + file, nil
}

func (f *fakeCommandRunner) Run(_ context.Context, _ string, _ []byte, name string, args ...string) ([]byte, []byte, int, error) {
	f.lastName = name
	f.lastArgs = append([]string(nil), args...)
	return f.stdout, f.stderr, f.exitCode, f.runErr
}

func TestGitleaksBinaryAdapter(t *testing.T) {
	planted := syntheticAWSKey()
	jsonReport := fmt.Sprintf(`[{"RuleID":"aws-access-token","Description":"AWS Access Key","File":"app.go","StartLine":42,"Secret":%q,"Entropy":3.85}]`, planted)

	fake := &fakeCommandRunner{
		stdout:   []byte(jsonReport),
		exitCode: 1,
	}
	scanner, err := NewScanner(Options{
		Mode:   EngineBinary,
		Runner: fake,
	})
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}

	err = scanner.VerifyStaged(context.Background(), t.TempDir())
	if !errors.Is(err, ErrSecretDetected) {
		t.Fatalf("expected ErrSecretDetected from binary adapter, got %v", err)
	}
	var rej *RejectionError
	if !errors.As(err, &rej) || len(rej.Findings) != 1 {
		t.Fatalf("expected 1 finding, got %v", err)
	}
	if rej.Findings[0].RuleID != "aws-access-token" || rej.Findings[0].Engine != string(EngineBinary) {
		t.Fatalf("unexpected binary finding: %+v", rej.Findings[0])
	}
	if strings.Contains(rej.Findings[0].MaskedValue, planted) {
		t.Fatalf("binary adapter failed to mask raw secret: %+v", rej.Findings[0])
	}
}
