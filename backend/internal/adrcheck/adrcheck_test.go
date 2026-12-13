package adrcheck

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func repoRootFromPkg(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	return filepath.Clean(filepath.Join(wd, "..", "..", ".."))
}

// TestWP512Acceptance_ProtectedPathRequiresADR verifies WP-512 acceptance:
// a PR/diff touching any must-not-change protected path without an ADR reference fails
// with an actionable error, and passes when citing a valid ADR-NNNN.
func TestWP512Acceptance_ProtectedPathRequiresADR(t *testing.T) {
	decisionsDir := t.TempDir()
	sampleADR := `# 0435. WP-509 to WP-517 Optional Ops Proposals

- Status: accepted
- Date: 2026-12-13
- Work package: WP-512
- Labels touched: [DC] [V6]

## Context
Test fixture ADR.
`
	if err := os.WriteFile(filepath.Join(decisionsDir, "0435-wp509-517-ops-proposals.md"), []byte(sampleADR), 0o644); err != nil {
		t.Fatal(err)
	}

	protectedCases := []struct {
		path     string
		wantRule string
	}{
		{"ops/policies/default.yaml", "ops-policies"},
		{"backend/internal/cleanup/denylist.go", "cleanup-denylist"},
		{"internal/cleanup/denylist.go", "cleanup-denylist"},
		{"backend/internal/profile/caps.go", "profile-caps"},
		{"backend/internal/profile/profile.go", "profile-table"},
		{"backend/internal/locks/locks.go", "branch-locks"},
		{"backend/internal/git/trailers.go", "commit-trailers"},
		{"backend/internal/git/hooks.go", "commit-trailer-hooks"},
	}

	for _, tc := range protectedCases {
		t.Run("reject-without-adr/"+tc.path, func(t *testing.T) {
			rep, err := Evaluate(CheckRequest{
				ChangedFiles: []string{tc.path},
				PRBody:       "Refactor internal behavior without citing any decision record.",
				DecisionsDir: decisionsDir,
				VerifyExists: true,
			})
			if !errors.Is(err, ErrADRRequired) {
				t.Fatalf("Evaluate(%s) err = %v, want ErrADRRequired", tc.path, err)
			}
			if rep.OK || len(rep.ProtectedMatches) != 1 || rep.ProtectedMatches[0].RuleName != tc.wantRule {
				t.Fatalf("unexpected report for %s: %+v", tc.path, rep)
			}
			if !strings.Contains(err.Error(), tc.path) || !strings.Contains(err.Error(), "ADR-NNNN") {
				t.Fatalf("error message not actionable: %q", err.Error())
			}
		})

		t.Run("accept-with-adr/"+tc.path, func(t *testing.T) {
			rep, err := Evaluate(CheckRequest{
				ChangedFiles: []string{tc.path},
				PRBody:       "Updates protected path as decided in ADR-0435.",
				DecisionsDir: decisionsDir,
				VerifyExists: true,
			})
			if err != nil {
				t.Fatalf("Evaluate(%s) with ADR-0435 unexpected error: %v", tc.path, err)
			}
			if !rep.OK || len(rep.CitedADRs) != 1 || rep.CitedADRs[0] != "ADR-0435" {
				t.Fatalf("unexpected passing report: %+v", rep)
			}
		})
	}

	// Nonexistent ADR must fail when VerifyExists is enabled.
	if _, err := Evaluate(CheckRequest{
		ChangedFiles: []string{"ops/policies/default.yaml"},
		PRBody:       "Citing fake ADR-9999",
		DecisionsDir: decisionsDir,
		VerifyExists: true,
	}); !errors.Is(err, ErrADRRequired) {
		t.Fatalf("expected ErrADRRequired for nonexistent ADR-9999, got %v", err)
	}

	// Unprotected path without ADR must pass.
	rep, err := Evaluate(CheckRequest{
		ChangedFiles: []string{"README.md", "backend/internal/sbom/cyclonedx.go"},
		PRBody:       "Normal feature PR",
	})
	if err != nil || !rep.OK {
		t.Fatalf("unprotected path failed unexpectedly: rep=%+v err=%v", rep, err)
	}
}

func TestIndexGenerationMatchesShellScriptByteForByte(t *testing.T) {
	root := repoRootFromPkg(t)
	decisionsDir := filepath.Join(root, "docs", "decisions")

	records, err := ScanDecisionsDir(decisionsDir)
	if err != nil {
		t.Fatalf("ScanDecisionsDir: %v", err)
	}
	if len(records) < 40 {
		t.Fatalf("expected at least 40 ADRs in repo docs/decisions, got %d", len(records))
	}
	goRendered := RenderIndex(records)

	// Copy decisions into a temp dir and run scripts/adr-index.sh against it to confirm byte-for-byte parity.
	tmpDec := t.TempDir()
	entries, err := os.ReadDir(decisionsDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || e.Name() == IndexFileName {
			continue
		}
		data, err := os.ReadFile(filepath.Join(decisionsDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tmpDec, e.Name()), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	indexScript := filepath.Join(root, "scripts", "adr-index.sh")
	if out, err := exec.Command(indexScript, "--dir", tmpDec).CombinedOutput(); err != nil {
		t.Fatalf("scripts/adr-index.sh failed: %v\n%s", err, string(out))
	}
	shRendered, err := os.ReadFile(filepath.Join(tmpDec, IndexFileName))
	if err != nil {
		t.Fatalf("read script-generated INDEX.md: %v", err)
	}
	if string(shRendered) != goRendered {
		t.Fatalf("Go RenderIndex and scripts/adr-index.sh diverged!\n--- Go ---\n%s\n--- Shell ---\n%s",
			goRendered[:min(len(goRendered), 600)], string(shRendered[:min(len(shRendered), 600)]))
	}

	// Verify scripts/adr-check.sh --self-test passes against tmpDec.
	checkScript := filepath.Join(root, "scripts", "adr-check.sh")
	if out, err := exec.Command(checkScript, "--decisions-dir", tmpDec, "--self-test").CombinedOutput(); err != nil {
		t.Fatalf("scripts/adr-check.sh --self-test failed: %v\n%s", err, string(out))
	}
}
