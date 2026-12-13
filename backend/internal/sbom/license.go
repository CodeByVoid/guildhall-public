package sbom

import (
	"fmt"
	"sort"
	"strings"
)

// LicensePolicyStatus classifies a dependency's SPDX license under Guild Hall policy.
type LicensePolicyStatus string

const (
	LicenseAllowed LicensePolicyStatus = "allowed"
	LicenseWarning LicensePolicyStatus = "warning"
	LicenseDenied  LicensePolicyStatus = "denied"
	LicenseUnknown LicensePolicyStatus = "unknown"
)

// LicenseResolver resolves SPDX license identifiers for dependencies and evaluates policy.
type LicenseResolver struct {
	overrides map[string]string // package key or prefix -> SPDX ID
	denied    map[string]bool
	warned    map[string]bool
}

// NewLicenseResolver constructs a LicenseResolver with Guild Hall defaults and optional overrides.
func NewLicenseResolver(overrides map[string]string) *LicenseResolver {
	m := defaultLicenseCatalog()
	for k, v := range overrides {
		m[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return &LicenseResolver{
		overrides: m,
		denied: map[string]bool{
			"AGPL-3.0-only":     true,
			"AGPL-3.0-or-later": true,
			"GPL-3.0-only":      true,
			"GPL-3.0-or-later":  true,
			"GPL-2.0-only":      true,
			"GPL-2.0-or-later":  true,
			"SSPL-1.0":          true,
		},
		warned: map[string]bool{
			"LGPL-2.1-only": true,
			"LGPL-3.0-only": true,
			"MPL-2.0":       true,
			"EPL-1.0":       true,
			"EPL-2.0":       true,
			"CC-BY-SA-4.0":  true,
			"NOASSERTION":   true,
		},
	}
}

func defaultLicenseCatalog() map[string]string {
	return map[string]string{
		// Go ecosystem
		"connectrpc.com/connect":      "Apache-2.0",
		"github.com/coder/websocket":  "ISC",
		"github.com/mattn/go-sqlite3": "MIT",
		"github.com/oklog/ulid":       "Apache-2.0",
		"go.yaml.in/yaml":             "MIT",
		"golang.org/x/":               "BSD-3-Clause",
		"google.golang.org/protobuf":  "BSD-3-Clause",
		// SwiftPM ecosystem
		"connect-swift":     "Apache-2.0",
		"grdb.swift":        "MIT",
		"swift-atomics":     "Apache-2.0",
		"swift-collections": "Apache-2.0",
		"swift-nio":         "Apache-2.0",
		"swift-protobuf":    "Apache-2.0",
		"swift-system":      "Apache-2.0",
		// Gradle / Android ecosystem
		"com.google.protobuf:":   "BSD-3-Clause",
		"com.connectrpc:":        "Apache-2.0",
		"com.squareup.okhttp3:":  "Apache-2.0",
		"org.jetbrains.kotlinx:": "Apache-2.0",
		"androidx.":              "Apache-2.0",
		"junit:junit":            "EPL-1.0",
		"org.robolectric:":       "MIT",
		// NuGet / Windows ecosystem
		"microsoft.windowsappsdk": "MIT",
		"google.protobuf":         "BSD-3-Clause",
		"grpc.net.client":         "Apache-2.0",
		"microsoft.data.sqlite":   "MIT",
		"newtonsoft.json":         "MIT",
		"xunit":                   "Apache-2.0",
		// npm / Web ecosystem
		"@bufbuild/":   "Apache-2.0",
		"@connectrpc/": "Apache-2.0",
		"@sveltejs/":   "MIT",
		"@types/":      "MIT",
		"svelte":       "MIT",
		"typescript":   "Apache-2.0",
		"vite":         "MIT",
		"vitest":       "MIT",
		"happy-dom":    "MIT",
	}
}

// Resolve returns the best-known SPDX identifier for d, or "UNKNOWN" when unmapped.
func (r *LicenseResolver) Resolve(d Dependency) string {
	if strings.TrimSpace(d.License) != "" {
		return strings.TrimSpace(d.License)
	}
	candidates := []string{
		strings.ToLower(d.PackageKey()),
		strings.ToLower(d.Name),
	}
	for _, key := range candidates {
		if lic, ok := r.overrides[key]; ok {
			return lic
		}
	}
	// Longest prefix match (e.g. "golang.org/x/", "androidx.", "@sveltejs/").
	bestPrefixLen := 0
	bestLic := ""
	for _, key := range candidates {
		for prefix, lic := range r.overrides {
			if strings.HasPrefix(key, prefix) && len(prefix) > bestPrefixLen {
				bestPrefixLen = len(prefix)
				bestLic = lic
			}
		}
	}
	if bestLic != "" {
		return bestLic
	}
	return "UNKNOWN"
}

// Evaluate classifies an SPDX license string according to policy.
func (r *LicenseResolver) Evaluate(spdx string) LicensePolicyStatus {
	s := strings.TrimSpace(spdx)
	if s == "" || strings.EqualFold(s, "UNKNOWN") {
		return LicenseUnknown
	}
	if r.denied[s] {
		return LicenseDenied
	}
	if r.warned[s] {
		return LicenseWarning
	}
	return LicenseAllowed
}

// LicenseEntry represents one row of the release licence report.
type LicenseEntry struct {
	Ecosystem Ecosystem           `json:"ecosystem"`
	Package   string              `json:"package"`
	Version   string              `json:"version"`
	PURL      string              `json:"purl"`
	License   string              `json:"license"`
	Status    LicensePolicyStatus `json:"status"`
}

// LicenseReport summarizes SPDX licenses across all dependencies in a release.
type LicenseReport struct {
	Entries       []LicenseEntry `json:"entries"`
	CountsBySPDX  map[string]int `json:"counts_by_spdx"`
	DeniedCount   int            `json:"denied_count"`
	WarningCount  int            `json:"warning_count"`
	UnknownCount  int            `json:"unknown_count"`
	PolicyPassing bool           `json:"policy_passing"`
}

// GenerateLicenseReport builds a deterministic licence report across deps.
func GenerateLicenseReport(deps []Dependency, resolver *LicenseResolver) *LicenseReport {
	if resolver == nil {
		resolver = NewLicenseResolver(nil)
	}
	rep := &LicenseReport{
		CountsBySPDX: make(map[string]int),
	}
	sorted := dedupeDeps(append([]Dependency(nil), deps...))
	for _, d := range sorted {
		lic := resolver.Resolve(d)
		st := resolver.Evaluate(lic)
		rep.Entries = append(rep.Entries, LicenseEntry{
			Ecosystem: d.Ecosystem,
			Package:   d.PackageKey(),
			Version:   d.Version,
			PURL:      d.PURL,
			License:   lic,
			Status:    st,
		})
		rep.CountsBySPDX[lic]++
		switch st {
		case LicenseDenied:
			rep.DeniedCount++
		case LicenseWarning:
			rep.WarningCount++
		case LicenseUnknown:
			rep.UnknownCount++
		}
	}
	rep.PolicyPassing = rep.DeniedCount == 0
	return rep
}

// RenderMarkdown renders the licence report as a human-readable Markdown release artifact.
func (r *LicenseReport) RenderMarkdown() string {
	var b strings.Builder
	b.WriteString("# Third-Party Licence Report\n\n")
	fmt.Fprintf(&b, "- **Total dependencies:** %d\n", len(r.Entries))
	fmt.Fprintf(&b, "- **Denied licences:** %d\n", r.DeniedCount)
	fmt.Fprintf(&b, "- **Warning licences:** %d\n", r.WarningCount)
	fmt.Fprintf(&b, "- **Unknown licences:** %d\n", r.UnknownCount)
	fmt.Fprintf(&b, "- **Policy passing:** %t\n\n", r.PolicyPassing)

	b.WriteString("## Licence Summary\n\n| SPDX Licence | Count |\n|---|---:|\n")
	keys := make([]string, 0, len(r.CountsBySPDX))
	for k := range r.CountsBySPDX {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "| `%s` | %d |\n", k, r.CountsBySPDX[k])
	}

	b.WriteString("\n## Dependency Inventory\n\n| Ecosystem | Package | Version | Licence | Policy |\n|---|---|---|---|---|\n")
	for _, e := range r.Entries {
		fmt.Fprintf(&b, "| %s | `%s` | `%s` | `%s` | %s |\n", e.Ecosystem, e.Package, e.Version, e.License, e.Status)
	}
	return b.String()
}
