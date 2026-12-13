package repoinstr

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func templateDirFromRepo(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	dir := filepath.Clean(filepath.Join(wd, "..", "..", "..", "ops", "templates"))
	if _, err := os.Stat(filepath.Join(dir, AgentsTmplName)); err != nil {
		t.Fatalf("expected %s in %q: %v", AgentsTmplName, dir, err)
	}
	return dir
}

// TestWP511Acceptance_RenderIntoFreshWorktree verifies WP-511 acceptance:
// rendering ops/templates/AGENTS.md.tmpl + CLAUDE.md.tmpl with a worktree's guild.yaml
// creates both AGENTS.md and CLAUDE.md (which includes AGENTS.md) in the fresh worktree.
func TestWP511Acceptance_RenderIntoFreshWorktree(t *testing.T) {
	ctx := context.Background()
	tmplDir := templateDirFromRepo(t)
	wt := t.TempDir()

	guildYAML := `schema: 1
devinfo:
  app: sample-client
build:
  heavy_clean_build: true
  heavy:
    - ios-archive
    - android-bundle
  classes:
    compile: standard
    ui-test: heavy
  pin:
    windows: node:win-builder-01
    release: node:mac-signer-01
signing:
  protected_branches:
    - main
    - release/*
  release_tags:
    - v*
  ios:
    workspace: App.xcworkspace
    scheme: PatientApp
  android:
    project_dir: android
    module: app
    artifact: both
release:
  checklist: example-team
`
	if err := os.WriteFile(filepath.Join(wt, "guild.yaml"), []byte(guildYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := RenderOptions{
		TemplateDir:     tmplDir,
		Description:     "Patient companion mobile application.",
		WorkPackagesRef: DefaultWPPlanRef,
		TestRules: []string{
			"Run `swift test` for shared Swift packages and `./gradlew testDebugUnitTest` for Android.",
		},
	}

	res, err := RenderToWorktree(ctx, wt, opts)
	if err != nil {
		t.Fatalf("RenderToWorktree: %v", err)
	}

	agentsRaw, err := os.ReadFile(filepath.Join(wt, AgentsFileName))
	if err != nil {
		t.Fatalf("read rendered AGENTS.md: %v", err)
	}
	claudeRaw, err := os.ReadFile(filepath.Join(wt, ClaudeFileName))
	if err != nil {
		t.Fatalf("read rendered CLAUDE.md: %v", err)
	}

	agentsText := string(agentsRaw)
	claudeText := string(claudeRaw)

	// CLAUDE.md MUST include AGENTS.md.
	if strings.TrimSpace(claudeText) != "@AGENTS.md" {
		t.Fatalf("CLAUDE.md = %q, want @AGENTS.md", claudeText)
	}

	// AGENTS.md MUST reflect guild.yaml fields, must-not-change rules, ADR link, and placeholders (no hardcoded times).
	for _, want := range []string{
		"sample-client",
		"example-team",
		"node:win-builder-01",
		"node:mac-signer-01",
		"ios-archive",
		"android-bundle",
		"release/*",
		"`ios`, `android`",
		"docs/decisions/INDEX.md",
		"ADR-NNNN",
		"{start}",
		"{end}",
		"{countdown}",
	} {
		if !strings.Contains(agentsText, want) {
			t.Fatalf("rendered AGENTS.md missing %q:\n%s", want, agentsText)
		}
	}
	if strings.Contains(agentsText, "01:00") || strings.Contains(agentsText, "05:00") {
		t.Fatalf("rendered AGENTS.md must not hardcode exclusive-window clock times:\n%s", agentsText)
	}
	if res.AgentsSHA == "" || res.ClaudeSHA == "" {
		t.Fatalf("expected non-empty content hashes")
	}

	// Freshness check MUST pass right after rendering.
	fresh, err := CheckFreshness(ctx, wt, opts)
	if err != nil {
		t.Fatalf("CheckFreshness: %v", err)
	}
	if !fresh.Fresh || len(fresh.Warnings) != 0 {
		t.Fatalf("expected fresh worktree, got %+v", fresh)
	}

	// Simulate guild.yaml being edited later than AGENTS.md -> CheckFreshness must warn.
	future := time.Now().Add(2 * time.Minute)
	if err := os.Chtimes(filepath.Join(wt, "guild.yaml"), future, future); err != nil {
		t.Fatal(err)
	}
	stale, err := CheckFreshness(ctx, wt, opts)
	if err != nil {
		t.Fatalf("CheckFreshness (stale): %v", err)
	}
	if stale.Fresh || !stale.OlderThanGuild {
		t.Fatalf("expected stale OlderThanGuild=true, got %+v", stale)
	}
}

func TestRenderWithoutGuildYAMLUsesSafeDefaults(t *testing.T) {
	ctx := context.Background()
	tmplDir := templateDirFromRepo(t)
	wt := t.TempDir()

	res, err := RenderToWorktree(ctx, wt, RenderOptions{
		RepoName:    "guildhall-docs",
		TemplateDir: tmplDir,
	})
	if err != nil {
		t.Fatalf("RenderToWorktree without guild.yaml: %v", err)
	}
	if res.GuildConfig.Present {
		t.Fatalf("expected GuildConfig.Present=false")
	}
	if !strings.Contains(string(res.AgentsMD), "guildhall-docs") {
		t.Fatalf("missing repo name in AGENTS.md")
	}
	if _, err := RenderWorktree(ctx, wt, RenderOptions{
		TemplateDir:      tmplDir,
		RequireGuildYAML: true,
	}); err == nil {
		t.Fatalf("expected error when RequireGuildYAML=true and guild.yaml is missing")
	}
}
