package sbom

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Ecosystem identifies one of the five supported release dependency ecosystems.
type Ecosystem string

const (
	EcosystemGo      Ecosystem = "go"
	EcosystemSwiftPM Ecosystem = "swiftpm"
	EcosystemGradle  Ecosystem = "gradle"
	EcosystemNuGet   Ecosystem = "nuget"
	EcosystemNPM     Ecosystem = "npm"
)

// AllEcosystems lists every ecosystem supported by WP-510 in deterministic order.
var AllEcosystems = []Ecosystem{
	EcosystemGo,
	EcosystemSwiftPM,
	EcosystemGradle,
	EcosystemNuGet,
	EcosystemNPM,
}

// CycloneDX 1.5 specification constants.
const (
	CycloneDXFormat      = "CycloneDX"
	CycloneDXSpecVersion = "1.5"
)

// Dependency is an ecosystem-normalized dependency extracted from a manifest or lockfile.
type Dependency struct {
	Ecosystem  Ecosystem `json:"ecosystem"`
	Group      string    `json:"group,omitempty"`
	Name       string    `json:"name"`
	Version    string    `json:"version"`
	PURL       string    `json:"purl"`
	Direct     bool      `json:"direct"`
	Dev        bool      `json:"dev,omitempty"`
	License    string    `json:"license,omitempty"`
	HashAlg    string    `json:"hash_alg,omitempty"`
	HashValue  string    `json:"hash_value,omitempty"`
	SourceFile string    `json:"source_file,omitempty"`
	Location   string    `json:"location,omitempty"`
}

// PackageKey returns the canonical ecosystem-local package name (e.g. "group:name" for Gradle).
func (d Dependency) PackageKey() string {
	switch d.Ecosystem {
	case EcosystemGradle:
		if d.Group != "" {
			return d.Group + ":" + d.Name
		}
	case EcosystemNPM:
		if d.Group != "" {
			return d.Group + "/" + d.Name
		}
	}
	return d.Name
}

// BOM models a CycloneDX 1.5 JSON document (https://cyclonedx.org/docs/1.5/json/).
type BOM struct {
	BOMFormat       string             `json:"bomFormat"`
	SpecVersion     string             `json:"specVersion"`
	SerialNumber    string             `json:"serialNumber"`
	Version         int                `json:"version"`
	Metadata        BOMMetadata        `json:"metadata"`
	Components      []CDXComponent     `json:"components"`
	Dependencies    []CDXDependencyRef `json:"dependencies,omitempty"`
	Vulnerabilities []CDXVulnerability `json:"vulnerabilities,omitempty"`
}

// BOMMetadata holds CycloneDX 1.5 document metadata.
type BOMMetadata struct {
	Timestamp string        `json:"timestamp"`
	Tools     *CDXTools     `json:"tools,omitempty"`
	Component *CDXComponent `json:"component,omitempty"`
}

// CDXTools follows the CycloneDX 1.5 tools.components object representation.
type CDXTools struct {
	Components []CDXComponent `json:"components"`
}

// CDXComponent models a CycloneDX 1.5 component entry.
type CDXComponent struct {
	BOMRef     string              `json:"bom-ref,omitempty"`
	Type       string              `json:"type"`
	Group      string              `json:"group,omitempty"`
	Name       string              `json:"name"`
	Version    string              `json:"version,omitempty"`
	PURL       string              `json:"purl,omitempty"`
	Hashes     []CDXHash           `json:"hashes,omitempty"`
	Licenses   []CDXLicenseWrapper `json:"licenses,omitempty"`
	Properties []CDXProperty       `json:"properties,omitempty"`
}

// CDXHash represents an integrity digest on a component.
type CDXHash struct {
	Algorithm string `json:"alg"`
	Content   string `json:"content"`
}

// CDXLicenseWrapper wraps a CycloneDX 1.5 license object or expression.
type CDXLicenseWrapper struct {
	License    *CDXLicense `json:"license,omitempty"`
	Expression string      `json:"expression,omitempty"`
}

// CDXLicense identifies a single SPDX license ID or name.
type CDXLicense struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

// CDXProperty carries Guild Hall metadata attributes on a component.
type CDXProperty struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// CDXDependencyRef captures the dependency graph edges from ref to dependsOn.
type CDXDependencyRef struct {
	Ref       string   `json:"ref"`
	DependsOn []string `json:"dependsOn,omitempty"`
}

// CDXVulnerability models a CycloneDX 1.5 vulnerability entry attached to affected components.
type CDXVulnerability struct {
	ID          string           `json:"id"`
	Source      *CDXVulnSource   `json:"source,omitempty"`
	Ratings     []CDXVulnRating  `json:"ratings,omitempty"`
	Description string           `json:"description,omitempty"`
	Affects     []CDXVulnAffects `json:"affects,omitempty"`
}

// CDXVulnSource identifies the vulnerability advisory source (e.g. OSV, GHSA, NVD).
type CDXVulnSource struct {
	Name string `json:"name"`
	URL  string `json:"url,omitempty"`
}

// CDXVulnRating holds a severity classification for a vulnerability.
type CDXVulnRating struct {
	Severity string `json:"severity"`
	Method   string `json:"method,omitempty"`
}

// CDXVulnAffects links a vulnerability to a component bom-ref.
type CDXVulnAffects struct {
	Ref string `json:"ref"`
}

// BuildOptions configures CycloneDX 1.5 BOM assembly.
type BuildOptions struct {
	AppName    string
	AppVersion string
	Ecosystem  Ecosystem
	Timestamp  time.Time
	Licenses   *LicenseResolver
	Findings   []VulnerabilityFinding
}

// BuildCycloneDX constructs a deterministic CycloneDX 1.5 BOM from normalized dependencies.
func BuildCycloneDX(deps []Dependency, opts BuildOptions) (*BOM, error) {
	appName := strings.TrimSpace(opts.AppName)
	if appName == "" {
		appName = "guildhall"
	}
	appVer := strings.TrimSpace(opts.AppVersion)
	if appVer == "" {
		appVer = "0.0.0-dev"
	}
	ts := opts.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	resolver := opts.Licenses
	if resolver == nil {
		resolver = NewLicenseResolver(nil)
	}

	sorted := make([]Dependency, len(deps))
	copy(sorted, deps)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Ecosystem != sorted[j].Ecosystem {
			return sorted[i].Ecosystem < sorted[j].Ecosystem
		}
		if sorted[i].PURL != sorted[j].PURL {
			return sorted[i].PURL < sorted[j].PURL
		}
		return sorted[i].Version < sorted[j].Version
	})

	rootRef := fmt.Sprintf("pkg:generic/%s@%s", url.PathEscape(appName), url.PathEscape(appVer))
	if opts.Ecosystem != "" {
		rootRef += "?ecosystem=" + string(opts.Ecosystem)
	}

	components := make([]CDXComponent, 0, len(sorted))
	depRefs := make([]string, 0, len(sorted))
	seenRef := make(map[string]struct{}, len(sorted))
	purlToRef := make(map[string]string, len(sorted))

	for _, d := range sorted {
		purl := d.PURL
		if purl == "" {
			purl = BuildPURL(d)
		}
		bomRef := purl
		if _, dup := seenRef[bomRef]; dup {
			continue
		}
		seenRef[bomRef] = struct{}{}
		purlToRef[purl] = bomRef

		lic := strings.TrimSpace(d.License)
		if lic == "" {
			lic = resolver.Resolve(d)
		}

		comp := CDXComponent{
			BOMRef:  bomRef,
			Type:    "library",
			Group:   d.Group,
			Name:    d.Name,
			Version: d.Version,
			PURL:    purl,
			Properties: []CDXProperty{
				{Name: "guildhall:ecosystem", Value: string(d.Ecosystem)},
				{Name: "guildhall:direct", Value: fmt.Sprintf("%t", d.Direct)},
			},
		}
		if d.SourceFile != "" {
			comp.Properties = append(comp.Properties, CDXProperty{Name: "guildhall:source", Value: d.SourceFile})
		}
		if d.HashAlg != "" && d.HashValue != "" {
			comp.Hashes = []CDXHash{{Algorithm: d.HashAlg, Content: d.HashValue}}
		}
		if lic != "" && lic != "UNKNOWN" {
			if strings.Contains(lic, " OR ") || strings.Contains(lic, " AND ") {
				comp.Licenses = []CDXLicenseWrapper{{Expression: lic}}
			} else {
				comp.Licenses = []CDXLicenseWrapper{{License: &CDXLicense{ID: lic}}}
			}
		}
		components = append(components, comp)
		depRefs = append(depRefs, bomRef)
	}

	// Build deterministic RFC 4122 v4-shaped UUID URN derived from app + ecosystem + components.
	serial := deterministicURNUUID(appName, appVer, string(opts.Ecosystem), depRefs)

	// Attach matching vulnerabilities into CycloneDX 1.5 vulnerabilities array.
	var cdxVulns []CDXVulnerability
	if len(opts.Findings) > 0 {
		byID := make(map[string]*CDXVulnerability)
		var ids []string
		for _, f := range opts.Findings {
			ref := purlToRef[f.Dependency.PURL]
			if ref == "" {
				continue
			}
			v, exists := byID[f.Advisory.ID]
			if !exists {
				src := &CDXVulnSource{Name: "OSV"}
				if len(f.Advisory.References) > 0 {
					src.URL = f.Advisory.References[0]
				}
				v = &CDXVulnerability{
					ID:          f.Advisory.ID,
					Source:      src,
					Ratings:     []CDXVulnRating{{Severity: strings.ToLower(string(f.Advisory.Severity)), Method: "other"}},
					Description: f.Advisory.Summary,
				}
				byID[f.Advisory.ID] = v
				ids = append(ids, f.Advisory.ID)
			}
			v.Affects = append(v.Affects, CDXVulnAffects{Ref: ref})
		}
		sort.Strings(ids)
		for _, id := range ids {
			cdxVulns = append(cdxVulns, *byID[id])
		}
	}

	bom := &BOM{
		BOMFormat:    CycloneDXFormat,
		SpecVersion:  CycloneDXSpecVersion,
		SerialNumber: serial,
		Version:      1,
		Metadata: BOMMetadata{
			Timestamp: ts.UTC().Format(time.RFC3339),
			Tools: &CDXTools{
				Components: []CDXComponent{
					{
						Type:    "application",
						Group:   "guildhall",
						Name:    "guildhall-sbom",
						Version: "1.0.0",
					},
				},
			},
			Component: &CDXComponent{
				BOMRef:  rootRef,
				Type:    "application",
				Name:    appName,
				Version: appVer,
			},
		},
		Components: components,
		Dependencies: []CDXDependencyRef{
			{
				Ref:       rootRef,
				DependsOn: depRefs,
			},
		},
		Vulnerabilities: cdxVulns,
	}
	return bom, nil
}

// MarshalJSONIndent encodes bom as formatted CycloneDX 1.5 JSON with trailing newline.
func (b *BOM) MarshalJSONIndent() ([]byte, error) {
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("sbom: marshal cyclonedx json: %w", err)
	}
	return append(raw, '\n'), nil
}

var (
	reURNUUID = regexp.MustCompile(`^urn:uuid:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	rePURL    = regexp.MustCompile(`^pkg:[a-z][a-z0-9.+_-]*/.+$`)
)

// ValidateCycloneDX15 validates that raw is a structurally valid CycloneDX 1.5 JSON SBOM.
func ValidateCycloneDX15(raw []byte) error {
	var bom BOM
	if err := json.Unmarshal(raw, &bom); err != nil {
		return fmt.Errorf("sbom: invalid json: %w", err)
	}
	if bom.BOMFormat != CycloneDXFormat {
		return fmt.Errorf("sbom: bomFormat = %q, want %q", bom.BOMFormat, CycloneDXFormat)
	}
	if bom.SpecVersion != CycloneDXSpecVersion {
		return fmt.Errorf("sbom: specVersion = %q, want %q", bom.SpecVersion, CycloneDXSpecVersion)
	}
	if !reURNUUID.MatchString(bom.SerialNumber) {
		return fmt.Errorf("sbom: serialNumber %q is not a valid urn:uuid", bom.SerialNumber)
	}
	if bom.Version < 1 {
		return fmt.Errorf("sbom: version must be >= 1, got %d", bom.Version)
	}
	if _, err := time.Parse(time.RFC3339, bom.Metadata.Timestamp); err != nil {
		return fmt.Errorf("sbom: invalid metadata.timestamp %q: %w", bom.Metadata.Timestamp, err)
	}
	if bom.Metadata.Component == nil || strings.TrimSpace(bom.Metadata.Component.Name) == "" {
		return fmt.Errorf("sbom: metadata.component.name is required")
	}
	seenRefs := make(map[string]struct{}, len(bom.Components))
	for i, c := range bom.Components {
		if strings.TrimSpace(c.Name) == "" {
			return fmt.Errorf("sbom: components[%d].name is empty", i)
		}
		if strings.TrimSpace(c.Type) == "" {
			return fmt.Errorf("sbom: components[%d].type is empty", i)
		}
		if c.PURL != "" && !rePURL.MatchString(c.PURL) {
			return fmt.Errorf("sbom: components[%d].purl %q is invalid", i, c.PURL)
		}
		if c.BOMRef != "" {
			if _, dup := seenRefs[c.BOMRef]; dup {
				return fmt.Errorf("sbom: duplicate component bom-ref %q", c.BOMRef)
			}
			seenRefs[c.BOMRef] = struct{}{}
		}
	}
	return nil
}

// BuildPURL builds a canonical Package URL (purl-spec) for d.
func BuildPURL(d Dependency) string {
	ver := url.PathEscape(d.Version)
	switch d.Ecosystem {
	case EcosystemGo:
		return fmt.Sprintf("pkg:golang/%s@%s", d.Name, ver)
	case EcosystemSwiftPM:
		pathPart := strings.TrimSpace(d.Group)
		if pathPart != "" {
			return fmt.Sprintf("pkg:swift/%s/%s@%s", pathPart, url.PathEscape(d.Name), ver)
		}
		return fmt.Sprintf("pkg:swift/%s@%s", url.PathEscape(d.Name), ver)
	case EcosystemGradle:
		if d.Group != "" {
			return fmt.Sprintf("pkg:maven/%s/%s@%s", url.PathEscape(d.Group), url.PathEscape(d.Name), ver)
		}
		return fmt.Sprintf("pkg:maven/%s@%s", url.PathEscape(d.Name), ver)
	case EcosystemNuGet:
		return fmt.Sprintf("pkg:nuget/%s@%s", url.PathEscape(d.Name), ver)
	case EcosystemNPM:
		if d.Group != "" {
			return fmt.Sprintf("pkg:npm/%s/%s@%s", url.PathEscape(d.Group), url.PathEscape(d.Name), ver)
		}
		return fmt.Sprintf("pkg:npm/%s@%s", url.PathEscape(d.Name), ver)
	default:
		return fmt.Sprintf("pkg:generic/%s@%s", url.PathEscape(d.Name), ver)
	}
}

func deterministicURNUUID(appName, appVer, eco string, refs []string) string {
	h := sha256.New()
	_, _ = h.Write([]byte("guildhall:sbom:v1:" + appName + ":" + appVer + ":" + eco))
	for _, r := range refs {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(r))
	}
	sum := h.Sum(nil)
	// Set RFC 4122 version 4 and variant bits for spec compliance.
	sum[6] = (sum[6] & 0x0f) | 0x40
	sum[8] = (sum[8] & 0x3f) | 0x80
	hx := hex.EncodeToString(sum[:16])
	return fmt.Sprintf("urn:uuid:%s-%s-%s-%s-%s", hx[0:8], hx[8:12], hx[12:16], hx[16:20], hx[20:32])
}
