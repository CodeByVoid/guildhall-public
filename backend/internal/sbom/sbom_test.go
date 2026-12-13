package sbom

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestWP510Acceptance_FiveEcosystemsAndVulnerablePRComment verifies WP-510 acceptance:
// produces valid CycloneDX 1.5 JSON SBOM artifacts for all 5 ecosystems (Go, SwiftPM,
// Gradle, NuGet, npm), generates a licence report, and flags a known vulnerable fixture
// dependency in PR comment markdown and CycloneDX vulnerabilities.
func TestWP510Acceptance_FiveEcosystemsAndVulnerablePRComment(t *testing.T) {
	dir := t.TempDir()

	// 1. Go fixture (go.mod) with a known-vulnerable fixture version.
	goModPath := filepath.Join(dir, "go.mod")
	goModContent := `module github.com/example/guildhall-sample

go 1.26.0

require (
	connectrpc.com/connect/v2 v2.1.0
	golang.org/x/crypto v0.18.0
	github.com/mattn/go-sqlite3 v1.14.54 // indirect
)
`
	if err := os.WriteFile(goModPath, []byte(goModContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. SwiftPM fixture (Package.resolved v2/v3).
	swiftPath := filepath.Join(dir, "Package.resolved")
	swiftContent := `{
  "originHash": "abc123",
  "pins": [
    {
      "identity": "connect-swift",
      "kind": "remoteSourceControl",
      "location": "https://github.com/connectrpc/connect-swift.git",
      "state": {
        "revision": "ed56816fe90ab872566f09ed73e28ae078057e3d",
        "version": "1.2.3"
      }
    },
    {
      "identity": "swift-nio",
      "kind": "remoteSourceControl",
      "location": "https://github.com/apple/swift-nio.git",
      "state": {
        "revision": "7934ad32eaff7925ae07ec4eb1b06e7cfaabd0c8",
        "version": "2.106.0"
      }
    }
  ],
  "version": 3
}
`
	if err := os.WriteFile(swiftPath, []byte(swiftContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Gradle fixture (libs.versions.toml).
	gradlePath := filepath.Join(dir, "libs.versions.toml")
	gradleContent := `[versions]
okhttp = "5.5.0"
coroutines = "1.11.0"

[libraries]
okhttp = { module = "com.squareup.okhttp3:okhttp", version.ref = "okhttp" }
kotlinx-coroutines-core = { module = "org.jetbrains.kotlinx:kotlinx-coroutines-core", version.ref = "coroutines" }
`
	if err := os.WriteFile(gradlePath, []byte(gradleContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// 4. NuGet fixture (.csproj).
	csprojPath := filepath.Join(dir, "GuildHall.Win.csproj")
	csprojContent := `<Project Sdk="Microsoft.NET.Sdk">
  <ItemGroup>
    <PackageReference Include="Microsoft.WindowsAppSDK" Version="1.7.250401001" />
    <PackageReference Include="Google.Protobuf" Version="3.30.1" />
    <PackageReference Include="Microsoft.Data.Sqlite">
      <Version>9.0.4</Version>
    </PackageReference>
  </ItemGroup>
</Project>
`
	if err := os.WriteFile(csprojPath, []byte(csprojContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// 5. npm fixture (pnpm-lock.yaml v9) with a known-vulnerable fixture version.
	pnpmPath := filepath.Join(dir, "pnpm-lock.yaml")
	pnpmContent := `lockfileVersion: '9.0'
importers:
  .:
    dependencies:
      '@connectrpc/connect':
        specifier: 2.4.1
        version: 2.4.1
      vite:
        specifier: 5.0.0
        version: 5.0.0
packages:
  '@connectrpc/connect@2.4.1':
    resolution: {integrity: sha512-Ks663P4Zr4+VEkiw5MNW0egdpZ7u6XBN2SIeWilzQr83/wgoxc4N2tILJhFdj7HH4i3XfrTZwvkK9OTiiuk7RA==}
  'vite@5.0.0':
    resolution: {integrity: sha512-hcPkSz6D7MiTU/5VBBhK+kxaYDoOdQ6yJRFJ3kS8Nydp+VZXfg1vrpABKPNod8bXMufsVCmiUJVIKFzCzta4uw==}
`
	if err := os.WriteFile(pnpmPath, []byte(pnpmContent), 0o644); err != nil {
		t.Fatal(err)
	}

	advisories := []Advisory{
		{
			ID:        "GO-2024-9999",
			Ecosystem: EcosystemGo,
			Package:   "golang.org/x/crypto",
			Severity:  SeverityHigh,
			Summary:   "Synthetic fixture advisory for outdated golang.org/x/crypto",
			Ranges:    []VersionConstraint{{Introduced: "0.0.0", Fixed: "0.31.0"}},
			References: []string{
				"https://pkg.go.dev/vuln/GO-2024-9999",
			},
		},
		{
			ID:        "GHSA-xxxx-yyyy-zzzz",
			Ecosystem: EcosystemNPM,
			Package:   "vite",
			Severity:  SeverityCritical,
			Summary:   "Synthetic fixture advisory for vulnerable vite dev server",
			Ranges:    []VersionConstraint{{Introduced: "5.0.0", Fixed: "5.4.10"}},
		},
	}

	fixedTime := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	bundle, err := GenerateReleaseBundle(context.Background(), ReleaseBundleOptions{
		AppName:    "guild-hall",
		AppVersion: "1.4.0",
		Timestamp:  fixedTime,
		Inputs: []EcosystemInput{
			{Ecosystem: EcosystemGo, Files: []string{goModPath}},
			{Ecosystem: EcosystemSwiftPM, Files: []string{swiftPath}},
			{Ecosystem: EcosystemGradle, Files: []string{gradlePath}},
			{Ecosystem: EcosystemNuGet, Files: []string{csprojPath}},
			{Ecosystem: EcosystemNPM, Files: []string{pnpmPath}},
		},
		Advisories: advisories,
	})
	if err != nil {
		t.Fatalf("GenerateReleaseBundle: %v", err)
	}

	// Verify all 5 ecosystems have valid CycloneDX 1.5 JSON SBOM artifacts.
	for _, eco := range AllEcosystems {
		bom, ok := bundle.EcosystemBOMs[eco]
		if !ok {
			t.Fatalf("missing BOM for ecosystem %s", eco)
		}
		if len(bom.Components) == 0 {
			t.Fatalf("ecosystem %s BOM has 0 components", eco)
		}
		raw := bundle.EcosystemJSON[eco]
		if err := ValidateCycloneDX15(raw); err != nil {
			t.Fatalf("ecosystem %s CycloneDX 1.5 validation failed: %v", eco, err)
		}
	}

	// Write release artifacts and assert every expected file exists.
	outDir := filepath.Join(dir, "release-artifacts")
	written, err := bundle.WriteArtifacts(outDir)
	if err != nil {
		t.Fatalf("WriteArtifacts: %v", err)
	}
	if len(written) != 9 { // 5 per-ecosystem + combined + licenses.json + licenses.md + pr-comment.md
		t.Fatalf("written artifact count = %d, want 9 (%v)", len(written), written)
	}
	for _, eco := range AllEcosystems {
		p := filepath.Join(outDir, "sbom-"+string(eco)+".cdx.json")
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read written artifact %s: %v", p, err)
		}
		if err := ValidateCycloneDX15(raw); err != nil {
			t.Fatalf("written artifact %s invalid CycloneDX 1.5: %v", p, err)
		}
	}

	// Verify vulnerabilities were matched and flagged in both CycloneDX and PR comment markdown.
	if len(bundle.Vulnerabilities) != 2 {
		t.Fatalf("vulnerability count = %d, want 2 (%+v)", len(bundle.Vulnerabilities), bundle.Vulnerabilities)
	}
	if len(bundle.CombinedBOM.Vulnerabilities) != 2 {
		t.Fatalf("combined BOM vulnerabilities = %d, want 2", len(bundle.CombinedBOM.Vulnerabilities))
	}
	for _, needle := range []string{
		"SBOM attached",
		"GO-2024-9999",
		"golang.org/x/crypto",
		"v0.18.0",
		"0.31.0",
		"GHSA-xxxx-yyyy-zzzz",
		"vite",
		"CRITICAL",
		"HIGH",
	} {
		if !strings.Contains(bundle.PRComment, needle) {
			t.Fatalf("PR comment missing %q:\n%s", needle, bundle.PRComment)
		}
	}

	// Verify licence report populated and passes policy.
	if !bundle.LicenseReport.PolicyPassing {
		t.Fatalf("expected licence report policy passing, got denied=%d", bundle.LicenseReport.DeniedCount)
	}
	if !strings.Contains(bundle.LicenseMarkdown, "Apache-2.0") || !strings.Contains(bundle.LicenseMarkdown, "MIT") {
		t.Fatalf("unexpected licence markdown:\n%s", bundle.LicenseMarkdown)
	}
}

func TestParseRealRepoManifests(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Clean(filepath.Join(wd, "..", "..", ".."))

	goDeps, err := ParseGoModFile(filepath.Join(root, "backend", "go.mod"))
	if err != nil || len(goDeps) == 0 {
		t.Fatalf("ParseGoModFile repo backend/go.mod: deps=%d err=%v", len(goDeps), err)
	}
	swiftDeps, err := ParsePackageResolvedFile(filepath.Join(root, "apple", "GuildKit", "Package.resolved"))
	if err != nil || len(swiftDeps) == 0 {
		t.Fatalf("ParsePackageResolvedFile repo apple/GuildKit/Package.resolved: deps=%d err=%v", len(swiftDeps), err)
	}
	gradleDeps, err := ParseGradleVersionCatalogFile(filepath.Join(root, "android", "gradle", "libs.versions.toml"))
	if err != nil || len(gradleDeps) == 0 {
		t.Fatalf("ParseGradleVersionCatalogFile repo android/gradle/libs.versions.toml: deps=%d err=%v", len(gradleDeps), err)
	}
	npmDeps, err := ParsePnpmLockFile(filepath.Join(root, "web", "pnpm-lock.yaml"))
	if err != nil || len(npmDeps) == 0 {
		t.Fatalf("ParsePnpmLockFile repo web/pnpm-lock.yaml: deps=%d err=%v", len(npmDeps), err)
	}
}

func TestLicensePolicyDeniedFlagged(t *testing.T) {
	resolver := NewLicenseResolver(map[string]string{
		"copyleft-pkg": "AGPL-3.0-only",
	})
	rep := GenerateLicenseReport([]Dependency{
		{Ecosystem: EcosystemNPM, Name: "copyleft-pkg", Version: "1.0.0", PURL: "pkg:npm/copyleft-pkg@1.0.0"},
	}, resolver)
	if rep.PolicyPassing || rep.DeniedCount != 1 {
		t.Fatalf("expected denied license to fail policy: %+v", rep)
	}
}
