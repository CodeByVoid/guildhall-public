package git_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/CodeByVoid/guildhall/backend/internal/git"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

func TestGuildYAMLFullAndDefaults(t *testing.T) {
	fullYAML := `
schema: 1
devinfo:
  app: guild-hall
build:
  classes:
    ui-test: heavy
    compile: light
  heavy_clean_build: true
  heavy:
    - GuildHallMobile
    - ":app"
  pin:
    windows: "node:Build PC"
    ui-test: "node:Mac Studio"
signing:
  protected_branches: [main, "release/*"]
  release_tags: ["v*", "release-*"]
  ios:
    workspace: apple/GuildHall.xcworkspace
    scheme: GuildHallMobile
    configuration: Release
  macos:
    workspace: apple/GuildHall.xcworkspace
    scheme: GuildHallMac
    configuration: Release
    notarize: true
  tvos:
    workspace: apple/GuildHall.xcworkspace
    scheme: GuildHallTV
    configuration: Release
  android:
    project_dir: android
    module: app
  windows:
    project: windows/src/GuildHall.App/GuildHall.App.csproj
    package: msix
release:
  checklist: strict
`
	cfg, err := git.ParseGuildYAML([]byte(fullYAML))
	if err != nil {
		t.Fatalf("ParseGuildYAML full: %v", err)
	}
	if !cfg.Present || !cfg.SigningConfigured() {
		t.Fatalf("expected Present=true and SigningConfigured=true")
	}
	if cfg.Devinfo.App != "guild-hall" {
		t.Fatalf("Devinfo.App = %q, want guild-hall", cfg.Devinfo.App)
	}
	if !cfg.Build.HeavyCleanBuild {
		t.Fatalf("expected HeavyCleanBuild=true")
	}
	if !cfg.IsHeavyTarget("GuildHallMobile") || !cfg.IsHeavyTarget(":app") || cfg.IsHeavyTarget("other") {
		t.Fatalf("unexpected IsHeavyTarget results: %v", cfg.Build.Heavy)
	}
	if rc, ok := cfg.ClassOverrideForKind("ui-test"); !ok || rc != "heavy" {
		t.Fatalf("ClassOverrideForKind(ui-test) = (%q, %v), want (heavy, true)", rc, ok)
	}
	if node, ok := cfg.PinForKind("windows"); !ok || node != "Build PC" {
		t.Fatalf("PinForKind(windows) = (%q, %v), want (Build PC, true)", node, ok)
	}
	if cfg.Signing.Android == nil || cfg.Signing.Android.Artifact != "both" {
		t.Fatalf("expected android artifact default 'both', got %+v", cfg.Signing.Android)
	}
	if !cfg.PlatformSigningConfigured("ios") || !cfg.PlatformSigningConfigured("macos") ||
		!cfg.PlatformSigningConfigured("tvos") || !cfg.PlatformSigningConfigured("android") ||
		!cfg.PlatformSigningConfigured("windows") {
		t.Fatalf("expected all 5 platforms configured")
	}
	if cfg.Release.Checklist != "strict" {
		t.Fatalf("Release.Checklist = %q, want strict", cfg.Release.Checklist)
	}
	if !cfg.IsProtectedRef("refs/heads/main") || !cfg.IsProtectedRef("refs/heads/release/2.1") ||
		!cfg.IsProtectedRef("refs/tags/v1.0.0") || !cfg.IsProtectedRef("refs/tags/release-2026") {
		t.Fatalf("expected protected refs to match")
	}
	if cfg.IsProtectedRef("refs/heads/gh/app/feat-1") || cfg.IsProtectedRef("refs/tags/beta-1") {
		t.Fatalf("unexpected protected ref match")
	}

	// Test R25 boolean shorthand `build.heavy: true` + single string `release_tags: "v*"`.
	boolHeavyYAML := `
schema: 1
devinfo:
  app: my-app
build:
  heavy: true
signing:
  release_tags: "v*"
`
	cfg2, err := git.ParseGuildYAML([]byte(boolHeavyYAML))
	if err != nil {
		t.Fatalf("ParseGuildYAML bool heavy: %v", err)
	}
	if !cfg2.Build.HeavyCleanBuild {
		t.Fatalf("expected build.heavy: true to set HeavyCleanBuild=true")
	}
	if !cfg2.IsProtectedRef("refs/tags/v2.0.0") {
		t.Fatalf("expected single-string release_tags 'v*' to match")
	}
	if cfg2.Release.Checklist != "default" {
		t.Fatalf("expected default checklist, got %q", cfg2.Release.Checklist)
	}

	// Absent guild.yaml returns clean defaults (Present=false, SigningConfigured=false).
	emptyDir := t.TempDir()
	defCfg, err := git.ReadGuildYAML(emptyDir)
	if err != nil {
		t.Fatalf("ReadGuildYAML absent: %v", err)
	}
	if defCfg.Present || defCfg.SigningConfigured() {
		t.Fatalf("absent guild.yaml should have Present=false, SigningConfigured=false")
	}
	if err := defCfg.RequireSigning(""); !errors.Is(err, git.ErrSigningNotConfigured) || git.Reason(err) != git.ReasonSigningNotConfigured {
		t.Fatalf("expected ErrSigningNotConfigured, got %v", err)
	}
	if !defCfg.IsProtectedRef("refs/tags/v0.1.0") {
		t.Fatalf("expected default release_tags 'v*' even when guild.yaml absent")
	}

	// Reading guild.yaml directly from bare mirror commit via Service.ReadGuildYAML & Service.IsProtected.
	ctx := context.Background()
	env := newTestEnv(t, limits.For(limits.Lean, limits.DiskSmall), nil)
	remoteWithYAML, _ := initBareRemote(t, map[string]string{
		"guild.yaml": fullYAML,
	})
	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_yaml",
		ProjectID:    "prj_yaml",
		ProjectSlug:  "yamlproj",
		RemoteURL:    remoteWithYAML,
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}
	fromMirror, err := env.svc.ReadGuildYAML(ctx, repo.ID, "")
	if err != nil {
		t.Fatalf("Service.ReadGuildYAML: %v", err)
	}
	if !fromMirror.Present || fromMirror.Devinfo.App != "guild-hall" {
		t.Fatalf("unexpected mirror guild.yaml: %+v", fromMirror)
	}
	prot, err := env.svc.IsProtected(ctx, repo.ID, "refs/heads/release/1.0")
	if err != nil || !prot {
		t.Fatalf("Service.IsProtected = (%v, %v), want (true, nil)", prot, err)
	}

	// Absent guild.yaml inside bare mirror returns clean defaults.
	remoteNoYAML, _ := initBareRemote(t, nil)
	repoNo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_noyaml",
		ProjectID:    "prj_noyaml",
		ProjectSlug:  "noyaml",
		RemoteURL:    remoteNoYAML,
	})
	if err != nil {
		t.Fatalf("EnsureMirror noyaml: %v", err)
	}
	noCfg, err := env.svc.ReadGuildYAML(ctx, repoNo.ID, "")
	if err != nil {
		t.Fatalf("Service.ReadGuildYAML absent: %v", err)
	}
	if noCfg.Present {
		t.Fatalf("expected Present=false for repo without guild.yaml")
	}

	// Reading present guild.yaml from worktree directory via ReadGuildYAML(dir).
	if err := os.WriteFile(filepath.Join(emptyDir, "guild.yaml"), []byte(boolHeavyYAML), 0o644); err != nil {
		t.Fatalf("write guild.yaml: %v", err)
	}
	diskCfg, err := git.ReadGuildYAML(emptyDir)
	if err != nil || !diskCfg.Present || diskCfg.Devinfo.App != "my-app" {
		t.Fatalf("ReadGuildYAML disk = (%+v, %v)", diskCfg, err)
	}
}

func TestGuildYAMLStrictValidationRejectsBadConfigs(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
		{name: "empty", yaml: "   \n"},
		{name: "wrong_schema", yaml: "schema: 2\ndevinfo:\n  app: guild-hall\n"},
		{name: "missing_schema", yaml: "devinfo:\n  app: guild-hall\n"},
		{name: "missing_app", yaml: "schema: 1\n"},
		{name: "invalid_app_uppercase", yaml: "schema: 1\ndevinfo:\n  app: GuildHall\n"},
		{name: "invalid_app_too_short", yaml: "schema: 1\ndevinfo:\n  app: ab\n"},
		{name: "unknown_top_field", yaml: "schema: 1\ndevinfo:\n  app: guild-hall\nextra: 123\n"},
		{name: "unknown_job_kind_class", yaml: "schema: 1\ndevinfo:\n  app: guild-hall\nbuild:\n  classes:\n    bogus: heavy\n"},
		{name: "invalid_resource_class", yaml: "schema: 1\ndevinfo:\n  app: guild-hall\nbuild:\n  classes:\n    compile: mega\n"},
		{name: "unknown_job_kind_pin", yaml: "schema: 1\ndevinfo:\n  app: guild-hall\nbuild:\n  pin:\n    bogus: node:PC\n"},
		{name: "pin_missing_node_prefix", yaml: "schema: 1\ndevinfo:\n  app: guild-hall\nbuild:\n  pin:\n    windows: BuildPC\n"},
		{name: "pin_empty_node_name", yaml: "schema: 1\ndevinfo:\n  app: guild-hall\nbuild:\n  pin:\n    windows: 'node:   '\n"},
		{name: "conflicting_heavy_flags", yaml: "schema: 1\ndevinfo:\n  app: guild-hall\nbuild:\n  heavy_clean_build: false\n  heavy: true\n"},
		{name: "bad_heavy_type", yaml: "schema: 1\ndevinfo:\n  app: guild-hall\nbuild:\n  heavy: 42\n"},
		{name: "bad_protected_glob", yaml: "schema: 1\ndevinfo:\n  app: guild-hall\nsigning:\n  protected_branches: ['release/[unclosed']\n"},
		{name: "invalid_android_artifact", yaml: "schema: 1\ndevinfo:\n  app: guild-hall\nsigning:\n  android:\n    project_dir: android\n    module: app\n    artifact: dmg\n"},
		{name: "missing_ios_scheme", yaml: "schema: 1\ndevinfo:\n  app: guild-hall\nsigning:\n  ios:\n    workspace: App.xcworkspace\n"},
		{name: "invalid_windows_package", yaml: "schema: 1\ndevinfo:\n  app: guild-hall\nsigning:\n  windows:\n    project: App.csproj\n    package: deb\n"},
		{name: "multi_document", yaml: "schema: 1\ndevinfo:\n  app: guild-hall\n---\nschema: 1\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := git.ParseGuildYAML([]byte(tc.yaml))
			if !errors.Is(err, git.ErrInvalidGuildYAML) {
				t.Fatalf("expected ErrInvalidGuildYAML for %s, got %v", tc.name, err)
			}
		})
	}
}
