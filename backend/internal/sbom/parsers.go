package sbom

import (
	"bufio"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// ParseGoModFile reads and parses a Go go.mod manifest into normalized dependencies.
func ParseGoModFile(path string) ([]Dependency, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("sbom: read go.mod %q: %w", path, err)
	}
	return ParseGoMod(raw, filepath.ToSlash(path))
}

// ParseGoMod parses Go module requirements from go.mod bytes.
func ParseGoMod(raw []byte, sourceFile string) ([]Dependency, error) {
	var deps []Dependency
	inRequire := false

	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		indirect := false
		if idx := strings.Index(line, "//"); idx >= 0 {
			comment := strings.ToLower(line[idx+2:])
			if strings.Contains(comment, "indirect") {
				indirect = true
			}
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}
		if inRequire {
			if line == ")" {
				inRequire = false
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				d := makeGoDep(fields[0], fields[1], !indirect, sourceFile)
				deps = append(deps, d)
			}
			continue
		}
		if strings.HasPrefix(line, "require") {
			rest := strings.TrimSpace(strings.TrimPrefix(line, "require"))
			if strings.HasPrefix(rest, "(") {
				inRequire = true
				continue
			}
			fields := strings.Fields(rest)
			if len(fields) >= 2 {
				d := makeGoDep(fields[0], fields[1], !indirect, sourceFile)
				deps = append(deps, d)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("sbom: scan go.mod: %w", err)
	}
	return dedupeDeps(deps), nil
}

func makeGoDep(modPath, ver string, direct bool, sourceFile string) Dependency {
	modPath = strings.Trim(modPath, `"`)
	d := Dependency{
		Ecosystem:  EcosystemGo,
		Name:       modPath,
		Version:    ver,
		Direct:     direct,
		SourceFile: sourceFile,
	}
	d.PURL = BuildPURL(d)
	return d
}

// ParsePackageResolvedFile reads and parses a SwiftPM Package.resolved (v1, v2, or v3).
func ParsePackageResolvedFile(path string) ([]Dependency, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("sbom: read Package.resolved %q: %w", path, err)
	}
	return ParsePackageResolved(raw, filepath.ToSlash(path))
}

type swiftResolvedDoc struct {
	Version int             `json:"version"`
	Pins    []swiftPinV2    `json:"pins"`
	Object  *swiftObjectV1  `json:"object"`
	Origin  json.RawMessage `json:"originHash"`
}

type swiftPinV2 struct {
	Identity string        `json:"identity"`
	Kind     string        `json:"kind"`
	Location string        `json:"location"`
	State    swiftPinState `json:"state"`
}

type swiftObjectV1 struct {
	Pins []swiftPinV1 `json:"pins"`
}

type swiftPinV1 struct {
	Package       string        `json:"package"`
	RepositoryURL string        `json:"repositoryURL"`
	State         swiftPinState `json:"state"`
}

type swiftPinState struct {
	Revision string `json:"revision"`
	Version  string `json:"version"`
	Branch   string `json:"branch"`
}

// ParsePackageResolved parses SwiftPM Package.resolved bytes (supporting schema v1, v2, and v3).
func ParsePackageResolved(raw []byte, sourceFile string) ([]Dependency, error) {
	var doc swiftResolvedDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("sbom: parse Package.resolved: %w", err)
	}
	var deps []Dependency
	addPin := func(identity, location string, st swiftPinState) {
		name := strings.TrimSpace(identity)
		ver := strings.TrimSpace(st.Version)
		if ver == "" {
			if st.Branch != "" {
				ver = st.Branch
			} else if len(st.Revision) >= 12 {
				ver = st.Revision[:12]
			} else {
				ver = st.Revision
			}
		}
		group, repoName := parseSwiftLocation(location)
		if name == "" {
			name = repoName
		}
		d := Dependency{
			Ecosystem:  EcosystemSwiftPM,
			Group:      group,
			Name:       name,
			Version:    ver,
			Direct:     true,
			SourceFile: sourceFile,
			Location:   location,
		}
		if len(st.Revision) == 40 {
			d.HashAlg = "SHA-1"
			d.HashValue = strings.ToLower(st.Revision)
		}
		d.PURL = BuildPURL(d)
		deps = append(deps, d)
	}

	if len(doc.Pins) > 0 {
		for _, p := range doc.Pins {
			addPin(p.Identity, p.Location, p.State)
		}
	} else if doc.Object != nil {
		for _, p := range doc.Object.Pins {
			addPin(p.Package, p.RepositoryURL, p.State)
		}
	}
	return dedupeDeps(deps), nil
}

func parseSwiftLocation(loc string) (group, repo string) {
	u, err := url.Parse(strings.TrimSpace(loc))
	if err != nil || u.Host == "" {
		return "", ""
	}
	trimmed := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	parts := strings.Split(trimmed, "/")
	if len(parts) >= 2 {
		return u.Host + "/" + strings.Join(parts[:len(parts)-1], "/"), parts[len(parts)-1]
	}
	if len(parts) == 1 {
		return u.Host, parts[0]
	}
	return u.Host, ""
}

// ParseGradleVersionCatalogFile reads and parses a Gradle libs.versions.toml catalog.
func ParseGradleVersionCatalogFile(path string) ([]Dependency, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("sbom: read libs.versions.toml %q: %w", path, err)
	}
	return ParseGradleVersionCatalog(raw, filepath.ToSlash(path))
}

var (
	reTOMLKVPair = regexp.MustCompile(`([A-Za-z0-9_.-]+)\s*=\s*"([^"]*)"`)
)

// ParseGradleVersionCatalog parses Gradle [versions] and [libraries] tables from TOML bytes.
func ParseGradleVersionCatalog(raw []byte, sourceFile string) ([]Dependency, error) {
	versions := make(map[string]string)
	type libEntry struct {
		group      string
		name       string
		version    string
		versionRef string
	}
	var libs []libEntry

	section := ""
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	for sc.Scan() {
		line := strings.TrimSpace(stripHashComment(sc.Text()))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])

		switch section {
		case "versions":
			versions[key] = strings.Trim(val, `"'`)
		case "libraries":
			if strings.HasPrefix(val, "{") && strings.HasSuffix(val, "}") {
				inner := val[1 : len(val)-1]
				kv := make(map[string]string)
				for _, m := range reTOMLKVPair.FindAllStringSubmatch(inner, -1) {
					kv[m[1]] = m[2]
				}
				entry := libEntry{
					group:      kv["group"],
					name:       kv["name"],
					version:    kv["version"],
					versionRef: kv["version.ref"],
				}
				if mod, ok := kv["module"]; ok {
					if g, n, ok := strings.Cut(mod, ":"); ok {
						entry.group = g
						entry.name = n
					}
				}
				if entry.name != "" {
					libs = append(libs, entry)
				}
			} else {
				// Shorthand: alias = "group:artifact:version"
				coord := strings.Trim(val, `"'`)
				parts := strings.Split(coord, ":")
				if len(parts) >= 2 {
					entry := libEntry{group: parts[0], name: parts[1]}
					if len(parts) >= 3 {
						entry.version = parts[2]
					}
					libs = append(libs, entry)
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("sbom: scan libs.versions.toml: %w", err)
	}

	var deps []Dependency
	for _, lib := range libs {
		ver := lib.version
		if ver == "" && lib.versionRef != "" {
			ver = versions[lib.versionRef]
		}
		if ver == "" {
			// BOM-managed artifact with no explicit version; mark as bom-managed so PURL remains valid.
			ver = "bom-managed"
		}
		d := Dependency{
			Ecosystem:  EcosystemGradle,
			Group:      lib.group,
			Name:       lib.name,
			Version:    ver,
			Direct:     true,
			SourceFile: sourceFile,
		}
		d.PURL = BuildPURL(d)
		deps = append(deps, d)
	}
	return dedupeDeps(deps), nil
}

// ParseCsprojFile reads and parses a NuGet .csproj (MSBuild XML) file.
func ParseCsprojFile(path string) ([]Dependency, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("sbom: read csproj %q: %w", path, err)
	}
	return ParseCsproj(raw, filepath.ToSlash(path))
}

type csprojXML struct {
	ItemGroups []csprojItemGroup `xml:"ItemGroup"`
}

type csprojItemGroup struct {
	PackageReferences []csprojPackageRef `xml:"PackageReference"`
	PackageVersions   []csprojPackageRef `xml:"PackageVersion"`
}

type csprojPackageRef struct {
	Include         string `xml:"Include,attr"`
	Update          string `xml:"Update,attr"`
	VersionAttr     string `xml:"Version,attr"`
	VersionOverride string `xml:"VersionOverride,attr"`
	VersionElem     string `xml:"Version"`
}

// ParseCsproj parses NuGet PackageReference and PackageVersion elements from MSBuild XML bytes.
func ParseCsproj(raw []byte, sourceFile string) ([]Dependency, error) {
	var proj csprojXML
	if err := xml.Unmarshal(raw, &proj); err != nil {
		return nil, fmt.Errorf("sbom: parse csproj xml: %w", err)
	}
	var deps []Dependency
	consume := func(refs []csprojPackageRef) {
		for _, r := range refs {
			name := strings.TrimSpace(r.Include)
			if name == "" {
				name = strings.TrimSpace(r.Update)
			}
			if name == "" {
				continue
			}
			ver := strings.TrimSpace(r.VersionOverride)
			if ver == "" {
				ver = strings.TrimSpace(r.VersionAttr)
			}
			if ver == "" {
				ver = strings.TrimSpace(r.VersionElem)
			}
			if ver == "" {
				ver = "unspecified"
			}
			d := Dependency{
				Ecosystem:  EcosystemNuGet,
				Name:       name,
				Version:    ver,
				Direct:     true,
				SourceFile: sourceFile,
			}
			d.PURL = BuildPURL(d)
			deps = append(deps, d)
		}
	}
	for _, ig := range proj.ItemGroups {
		consume(ig.PackageReferences)
		consume(ig.PackageVersions)
	}
	return dedupeDeps(deps), nil
}

// ParsePnpmLockFile reads and parses a pnpm-lock.yaml file (v6 or v9).
func ParsePnpmLockFile(path string) ([]Dependency, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("sbom: read pnpm-lock.yaml %q: %w", path, err)
	}
	return ParsePnpmLock(raw, filepath.ToSlash(path))
}

type pnpmLockDoc struct {
	LockfileVersion any                           `yaml:"lockfileVersion"`
	Importers       map[string]pnpmImporter       `yaml:"importers"`
	Packages        map[string]pnpmPackageEntry   `yaml:"packages"`
	Dependencies    map[string]pnpmImporterDepVal `yaml:"dependencies"`
	DevDependencies map[string]pnpmImporterDepVal `yaml:"devDependencies"`
}

type pnpmImporter struct {
	Dependencies    map[string]pnpmImporterDepVal `yaml:"dependencies"`
	DevDependencies map[string]pnpmImporterDepVal `yaml:"devDependencies"`
}

type pnpmImporterDepVal struct {
	Specifier string `yaml:"specifier"`
	Version   string `yaml:"version"`
}

type pnpmPackageEntry struct {
	Resolution struct {
		Integrity string `yaml:"integrity"`
	} `yaml:"resolution"`
	Dev bool `yaml:"dev"`
}

// ParsePnpmLock parses npm dependencies from pnpm-lock.yaml bytes (v6 and v9 formats).
func ParsePnpmLock(raw []byte, sourceFile string) ([]Dependency, error) {
	var doc pnpmLockDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("sbom: parse pnpm-lock.yaml: %w", err)
	}

	directSet := make(map[string]bool)
	devDirectSet := make(map[string]bool)
	for _, imp := range doc.Importers {
		for name := range imp.Dependencies {
			directSet[name] = true
		}
		for name := range imp.DevDependencies {
			directSet[name] = true
			devDirectSet[name] = true
		}
	}
	for name := range doc.Dependencies {
		directSet[name] = true
	}
	for name := range doc.DevDependencies {
		directSet[name] = true
		devDirectSet[name] = true
	}

	var deps []Dependency
	if len(doc.Packages) > 0 {
		for rawKey, meta := range doc.Packages {
			scope, pkgName, ver, ok := parsePnpmPackageKey(rawKey)
			if !ok {
				continue
			}
			fullName := pkgName
			if scope != "" {
				fullName = scope + "/" + pkgName
			}
			alg, digestHex := parseSubresourceIntegrity(meta.Resolution.Integrity)
			d := Dependency{
				Ecosystem:  EcosystemNPM,
				Group:      scope,
				Name:       pkgName,
				Version:    ver,
				Direct:     directSet[fullName],
				Dev:        meta.Dev || devDirectSet[fullName],
				HashAlg:    alg,
				HashValue:  digestHex,
				SourceFile: sourceFile,
			}
			d.PURL = BuildPURL(d)
			deps = append(deps, d)
		}
	} else {
		// Fallback if only importers/dependencies are populated.
		addFromMap := func(m map[string]pnpmImporterDepVal, isDev bool) {
			for fullName, val := range m {
				ver := stripPeerSuffix(val.Version)
				if ver == "" {
					ver = strings.TrimLeft(val.Specifier, "^~")
				}
				scope, pkgName := splitNPMName(fullName)
				d := Dependency{
					Ecosystem:  EcosystemNPM,
					Group:      scope,
					Name:       pkgName,
					Version:    ver,
					Direct:     true,
					Dev:        isDev,
					SourceFile: sourceFile,
				}
				d.PURL = BuildPURL(d)
				deps = append(deps, d)
			}
		}
		for _, imp := range doc.Importers {
			addFromMap(imp.Dependencies, false)
			addFromMap(imp.DevDependencies, true)
		}
		addFromMap(doc.Dependencies, false)
		addFromMap(doc.DevDependencies, true)
	}
	return dedupeDeps(deps), nil
}

// parsePnpmPackageKey handles pnpm v9 ('@scope/pkg@1.2.3', 'vite@8.4.2')
// and v6 ('/@scope/pkg@1.2.3(...)' or '/pkg@1.2.3').
func parsePnpmPackageKey(raw string) (scope, name, version string, ok bool) {
	k := strings.TrimSpace(raw)
	k = strings.TrimPrefix(k, "/")
	k = stripPeerSuffix(k)
	if k == "" {
		return "", "", "", false
	}
	// Find the '@' separating package name from version (skip leading '@' on scoped packages).
	searchStart := 0
	if strings.HasPrefix(k, "@") {
		searchStart = 1
	}
	at := strings.IndexByte(k[searchStart:], '@')
	if at <= 0 {
		return "", "", "", false
	}
	at += searchStart
	fullName := k[:at]
	ver := k[at+1:]
	if ver == "" {
		return "", "", "", false
	}
	scope, name = splitNPMName(fullName)
	return scope, name, ver, name != ""
}

func splitNPMName(full string) (scope, name string) {
	if strings.HasPrefix(full, "@") {
		if s, n, ok := strings.Cut(full, "/"); ok {
			return s, n
		}
	}
	return "", full
}

func stripPeerSuffix(ver string) string {
	if idx := strings.IndexByte(ver, '('); idx > 0 {
		return ver[:idx]
	}
	return ver
}

func parseSubresourceIntegrity(sri string) (alg, hexDigest string) {
	s := strings.TrimSpace(sri)
	if s == "" {
		return "", ""
	}
	prefix, b64, ok := strings.Cut(s, "-")
	if !ok {
		return "", ""
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", ""
	}
	switch strings.ToLower(prefix) {
	case "sha512":
		return "SHA-512", hex.EncodeToString(raw)
	case "sha384":
		return "SHA-384", hex.EncodeToString(raw)
	case "sha256":
		return "SHA-256", hex.EncodeToString(raw)
	case "sha1":
		return "SHA-1", hex.EncodeToString(raw)
	default:
		return "", ""
	}
}

func stripHashComment(line string) string {
	inDouble := false
	inSingle := false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '#':
			if !inDouble && !inSingle {
				return line[:i]
			}
		}
	}
	return line
}

func dedupeDeps(in []Dependency) []Dependency {
	sort.Slice(in, func(i, j int) bool {
		if in[i].Ecosystem != in[j].Ecosystem {
			return in[i].Ecosystem < in[j].Ecosystem
		}
		if in[i].PURL != in[j].PURL {
			return in[i].PURL < in[j].PURL
		}
		if in[i].Direct != in[j].Direct {
			return in[i].Direct
		}
		return in[i].SourceFile < in[j].SourceFile
	})
	var out []Dependency
	for _, d := range in {
		if len(out) > 0 && out[len(out)-1].PURL == d.PURL {
			if d.Direct {
				out[len(out)-1].Direct = true
			}
			continue
		}
		out = append(out, d)
	}
	return out
}
