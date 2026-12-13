package sbom

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Severity classifies a vulnerability advisory severity.
type Severity string

const (
	SeverityCritical Severity = "CRITICAL"
	SeverityHigh     Severity = "HIGH"
	SeverityMedium   Severity = "MEDIUM"
	SeverityLow      Severity = "LOW"
	SeverityUnknown  Severity = "UNKNOWN"
)

func severityRank(s Severity) int {
	switch s {
	case SeverityCritical:
		return 0
	case SeverityHigh:
		return 1
	case SeverityMedium:
		return 2
	case SeverityLow:
		return 3
	default:
		return 4
	}
}

// VersionConstraint defines an affected version range (e.g. Introduced="0.0.0", Fixed="1.2.4").
type VersionConstraint struct {
	Introduced   string `json:"introduced,omitempty"`
	Fixed        string `json:"fixed,omitempty"`
	LastAffected string `json:"last_affected,omitempty"`
	Exact        string `json:"exact,omitempty"`
}

// Advisory models an OSV-compatible vulnerability advisory entry.
type Advisory struct {
	ID         string              `json:"id"`
	Aliases    []string            `json:"aliases,omitempty"`
	Ecosystem  Ecosystem           `json:"ecosystem"`
	Package    string              `json:"package"`
	Severity   Severity            `json:"severity"`
	Summary    string              `json:"summary"`
	Ranges     []VersionConstraint `json:"ranges"`
	References []string            `json:"references,omitempty"`
}

// VulnerabilityFinding links an installed Dependency to a matching Advisory.
type VulnerabilityFinding struct {
	Dependency   Dependency `json:"dependency"`
	Advisory     Advisory   `json:"advisory"`
	FixedVersion string     `json:"fixed_version,omitempty"`
}

// AdvisoryMatcher evaluates dependencies against a set of advisories.
type AdvisoryMatcher struct {
	advisories []Advisory
}

// NewAdvisoryMatcher creates a matcher backed by advisories.
func NewAdvisoryMatcher(advisories []Advisory) *AdvisoryMatcher {
	cp := make([]Advisory, len(advisories))
	copy(cp, advisories)
	return &AdvisoryMatcher{advisories: cp}
}

// Match scans deps against all configured advisories and returns sorted findings.
func (m *AdvisoryMatcher) Match(deps []Dependency) []VulnerabilityFinding {
	if m == nil || len(m.advisories) == 0 {
		return nil
	}
	var findings []VulnerabilityFinding
	for _, d := range deps {
		pkgKey := strings.ToLower(d.PackageKey())
		pkgName := strings.ToLower(d.Name)
		for _, adv := range m.advisories {
			if adv.Ecosystem != d.Ecosystem {
				continue
			}
			target := strings.ToLower(adv.Package)
			if target != pkgKey && target != pkgName {
				continue
			}
			matched, fixed := versionMatchesRanges(d.Version, adv.Ranges)
			if matched {
				findings = append(findings, VulnerabilityFinding{
					Dependency:   d,
					Advisory:     adv,
					FixedVersion: fixed,
				})
			}
		}
	}
	sort.Slice(findings, func(i, j int) bool {
		ri, rj := severityRank(findings[i].Advisory.Severity), severityRank(findings[j].Advisory.Severity)
		if ri != rj {
			return ri < rj
		}
		if findings[i].Advisory.ID != findings[j].Advisory.ID {
			return findings[i].Advisory.ID < findings[j].Advisory.ID
		}
		return findings[i].Dependency.PURL < findings[j].Dependency.PURL
	})
	return findings
}

func versionMatchesRanges(ver string, ranges []VersionConstraint) (bool, string) {
	for _, r := range ranges {
		if r.Exact != "" {
			if compareSemver(ver, r.Exact) == 0 {
				return true, r.Fixed
			}
			continue
		}
		if r.Introduced != "" && r.Introduced != "0" {
			if compareSemver(ver, r.Introduced) < 0 {
				continue
			}
		}
		if r.Fixed != "" {
			if compareSemver(ver, r.Fixed) < 0 {
				return true, r.Fixed
			}
			continue
		}
		if r.LastAffected != "" {
			if compareSemver(ver, r.LastAffected) <= 0 {
				return true, ""
			}
			continue
		}
		if r.Introduced != "" {
			return true, ""
		}
	}
	return false, ""
}

// compareSemver compares two semantic version strings (tolerating leading 'v',
// 2-to-4 numeric components, and prerelease suffixes).
func compareSemver(a, b string) int {
	pa, preA := splitSemver(a)
	pb, preB := splitSemver(b)
	maxLen := len(pa)
	if len(pb) > maxLen {
		maxLen = len(pb)
	}
	for i := 0; i < maxLen; i++ {
		var va, vb int
		if i < len(pa) {
			va = pa[i]
		}
		if i < len(pb) {
			vb = pb[i]
		}
		if va < vb {
			return -1
		}
		if va > vb {
			return 1
		}
	}
	// Stable release > prerelease of same core version.
	switch {
	case preA == "" && preB == "":
		return 0
	case preA == "" && preB != "":
		return 1
	case preA != "" && preB == "":
		return -1
	default:
		return strings.Compare(preA, preB)
	}
}

func splitSemver(raw string) ([]int, string) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	pre := ""
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	nums := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			n = 0
		}
		nums = append(nums, n)
	}
	return nums, pre
}

// EcosystemInput maps an ecosystem to one or more manifest/lockfile paths.
type EcosystemInput struct {
	Ecosystem Ecosystem
	Files     []string
}

// ReleaseBundleOptions configures GenerateReleaseBundle across ecosystems.
type ReleaseBundleOptions struct {
	AppName    string
	AppVersion string
	Inputs     []EcosystemInput
	Advisories []Advisory
	Licenses   *LicenseResolver
	Timestamp  time.Time
}

// ReleaseBundle holds every SBOM, licence, and advisory artifact emitted by a release job.
type ReleaseBundle struct {
	EcosystemBOMs   map[Ecosystem]*BOM     `json:"ecosystem_boms"`
	EcosystemJSON   map[Ecosystem][]byte   `json:"-"`
	CombinedBOM     *BOM                   `json:"combined_bom"`
	CombinedJSON    []byte                 `json:"-"`
	LicenseReport   *LicenseReport         `json:"license_report"`
	LicenseMarkdown string                 `json:"-"`
	Vulnerabilities []VulnerabilityFinding `json:"vulnerabilities"`
	PRComment       string                 `json:"-"`
	CardBadge       string                 `json:"card_badge"`
}

// GenerateReleaseBundle parses all requested ecosystem manifests, generates validated
// CycloneDX 1.5 JSON SBOMs, builds the licence report, matches vulnerabilities, and
// renders the PR comment markdown.
func GenerateReleaseBundle(ctx context.Context, opts ReleaseBundleOptions) (*ReleaseBundle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ts := opts.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	resolver := opts.Licenses
	if resolver == nil {
		resolver = NewLicenseResolver(nil)
	}
	matcher := NewAdvisoryMatcher(opts.Advisories)

	ecoBOMs := make(map[Ecosystem]*BOM, len(opts.Inputs))
	ecoJSON := make(map[Ecosystem][]byte, len(opts.Inputs))
	var allDeps []Dependency

	for _, inp := range opts.Inputs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var ecoDeps []Dependency
		for _, f := range inp.Files {
			parsed, err := ParseManifestFile(inp.Ecosystem, f)
			if err != nil {
				return nil, err
			}
			ecoDeps = append(ecoDeps, parsed...)
		}
		ecoDeps = dedupeDeps(ecoDeps)
		ecoFindings := matcher.Match(ecoDeps)

		bom, err := BuildCycloneDX(ecoDeps, BuildOptions{
			AppName:    opts.AppName,
			AppVersion: opts.AppVersion,
			Ecosystem:  inp.Ecosystem,
			Timestamp:  ts,
			Licenses:   resolver,
			Findings:   ecoFindings,
		})
		if err != nil {
			return nil, fmt.Errorf("sbom: build %s cyclonedx: %w", inp.Ecosystem, err)
		}
		raw, err := bom.MarshalJSONIndent()
		if err != nil {
			return nil, err
		}
		if err := ValidateCycloneDX15(raw); err != nil {
			return nil, fmt.Errorf("sbom: validate %s cyclonedx: %w", inp.Ecosystem, err)
		}
		ecoBOMs[inp.Ecosystem] = bom
		ecoJSON[inp.Ecosystem] = raw
		allDeps = append(allDeps, ecoDeps...)
	}

	allDeps = dedupeDeps(allDeps)
	allFindings := matcher.Match(allDeps)

	combined, err := BuildCycloneDX(allDeps, BuildOptions{
		AppName:    opts.AppName,
		AppVersion: opts.AppVersion,
		Timestamp:  ts,
		Licenses:   resolver,
		Findings:   allFindings,
	})
	if err != nil {
		return nil, fmt.Errorf("sbom: build combined cyclonedx: %w", err)
	}
	combinedJSON, err := combined.MarshalJSONIndent()
	if err != nil {
		return nil, err
	}
	if err := ValidateCycloneDX15(combinedJSON); err != nil {
		return nil, fmt.Errorf("sbom: validate combined cyclonedx: %w", err)
	}

	licReport := GenerateLicenseReport(allDeps, resolver)

	bundle := &ReleaseBundle{
		EcosystemBOMs:   ecoBOMs,
		EcosystemJSON:   ecoJSON,
		CombinedBOM:     combined,
		CombinedJSON:    combinedJSON,
		LicenseReport:   licReport,
		LicenseMarkdown: licReport.RenderMarkdown(),
		Vulnerabilities: allFindings,
		CardBadge:       "SBOM attached",
	}
	bundle.PRComment = RenderPRComment(bundle)
	return bundle, nil
}

// ParseManifestFile dispatches to the appropriate ecosystem parser for path.
func ParseManifestFile(eco Ecosystem, path string) ([]Dependency, error) {
	switch eco {
	case EcosystemGo:
		return ParseGoModFile(path)
	case EcosystemSwiftPM:
		return ParsePackageResolvedFile(path)
	case EcosystemGradle:
		return ParseGradleVersionCatalogFile(path)
	case EcosystemNuGet:
		return ParseCsprojFile(path)
	case EcosystemNPM:
		return ParsePnpmLockFile(path)
	default:
		return nil, fmt.Errorf("sbom: unsupported ecosystem %q", eco)
	}
}

// WriteArtifacts writes all SBOM JSON files, licence report files, and PR comment markdown
// into outDir (release retention class per Master Plan 23.10).
func (b *ReleaseBundle) WriteArtifacts(outDir string) ([]string, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("sbom: create output dir %q: %w", outDir, err)
	}
	var written []string
	writeFile := func(name string, data []byte) error {
		p := filepath.Join(outDir, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			return fmt.Errorf("sbom: write artifact %q: %w", p, err)
		}
		written = append(written, p)
		return nil
	}

	for _, eco := range AllEcosystems {
		raw, ok := b.EcosystemJSON[eco]
		if !ok {
			continue
		}
		if err := writeFile(fmt.Sprintf("sbom-%s.cdx.json", eco), raw); err != nil {
			return nil, err
		}
	}
	if len(b.CombinedJSON) > 0 {
		if err := writeFile("sbom-combined.cdx.json", b.CombinedJSON); err != nil {
			return nil, err
		}
	}
	if b.LicenseReport != nil {
		licJSON, err := json.MarshalIndent(b.LicenseReport, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("sbom: marshal license report: %w", err)
		}
		if err := writeFile("licenses.json", append(licJSON, '\n')); err != nil {
			return nil, err
		}
		if err := writeFile("licenses.md", []byte(b.LicenseMarkdown)); err != nil {
			return nil, err
		}
	}
	if b.PRComment != "" {
		if err := writeFile("pr-comment.md", []byte(b.PRComment)); err != nil {
			return nil, err
		}
	}
	return written, nil
}

// RenderPRComment produces a structured Markdown PR comment summarizing SBOM coverage,
// licence policy status, and any flagged known-vulnerable dependencies (Master Plan 23.10).
func RenderPRComment(b *ReleaseBundle) string {
	var sb strings.Builder
	sb.WriteString("## Guild Hall Release SBOM, Licences & Vulnerability Report\n\n")
	fmt.Fprintf(&sb, "- **Release card status:** `%s` (CycloneDX %s JSON)\n", b.CardBadge, CycloneDXSpecVersion)

	var ecos []string
	for _, eco := range AllEcosystems {
		if bom, ok := b.EcosystemBOMs[eco]; ok {
			ecos = append(ecos, fmt.Sprintf("`%s` (%d)", eco, len(bom.Components)))
		}
	}
	fmt.Fprintf(&sb, "- **Ecosystems scanned:** %s\n", strings.Join(ecos, ", "))
	if b.CombinedBOM != nil {
		fmt.Fprintf(&sb, "- **Total unique components:** %d\n", len(b.CombinedBOM.Components))
	}
	if b.LicenseReport != nil {
		status := "PASS"
		if !b.LicenseReport.PolicyPassing {
			status = fmt.Sprintf("FAIL (%d denied)", b.LicenseReport.DeniedCount)
		}
		fmt.Fprintf(&sb, "- **Licence policy:** %s (warnings: %d, unknown: %d)\n",
			status, b.LicenseReport.WarningCount, b.LicenseReport.UnknownCount)
	}

	sb.WriteString("\n### Known-Vulnerable Dependencies\n\n")
	if len(b.Vulnerabilities) == 0 {
		sb.WriteString("No known vulnerabilities detected across scanned ecosystems.\n")
		return sb.String()
	}

	fmt.Fprintf(&sb, "**%d vulnerable dependency finding(s) flagged:**\n\n", len(b.Vulnerabilities))
	sb.WriteString("| Severity | Advisory | Ecosystem | Package | Installed | Fixed | Summary |\n")
	sb.WriteString("|---|---|---|---|---|---|---|\n")
	for _, f := range b.Vulnerabilities {
		fixed := f.FixedVersion
		if fixed == "" {
			fixed = "n/a"
		}
		fmt.Fprintf(&sb, "| **%s** | `%s` | %s | `%s` | `%s` | `%s` | %s |\n",
			f.Advisory.Severity,
			f.Advisory.ID,
			f.Dependency.Ecosystem,
			f.Dependency.PackageKey(),
			f.Dependency.Version,
			fixed,
			f.Advisory.Summary,
		)
	}
	return sb.String()
}
