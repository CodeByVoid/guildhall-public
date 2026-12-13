package signer

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
)

var reAppKey = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)

// AllowlistInput supplies the app and team registry entries plus job parameters used to
// compute the exact minimal set of encrypted devinfo paths a signing job may decrypt.
type AllowlistInput struct {
	App             *devinfo.AppRegistry
	Team            *devinfo.TeamRegistry
	Kind            string // package, release, upload, signing_maintenance
	Platform        string // apple, ios, macos, tvos, watchos, visionos, android, google_play, windows, or ""
	ExportMethod    string // optional export method (e.g. developer-id, app-store)
	WindowsProvider string // none, self_signed_test, local_pfx, external
	FileExists      func(relPath string) bool
}

// ValidateDevinfoPath verifies that relPath is a clean relative SOPS secret path inside
// one of the four devinfo secret prefixes (apple/, android/, windows/, test-accounts/).
func ValidateDevinfoPath(relPath string) error {
	if strings.TrimSpace(relPath) == "" {
		return wrapWireError(ErrDevinfoPathNotAllowed, "empty devinfo path", nil)
	}
	if strings.Contains(relPath, "\\") || strings.ContainsRune(relPath, 0) {
		return wrapWireError(ErrDevinfoPathNotAllowed, fmt.Sprintf("invalid characters in devinfo path %q", relPath), nil)
	}
	if strings.HasPrefix(relPath, "/") {
		return wrapWireError(ErrDevinfoPathNotAllowed, fmt.Sprintf("absolute path %q is not allowed", relPath), nil)
	}
	for _, seg := range strings.Split(relPath, "/") {
		if seg == ".." || seg == "." || seg == "" {
			return wrapWireError(ErrDevinfoPathNotAllowed, fmt.Sprintf("path traversal or non-canonical segment in %q", relPath), nil)
		}
	}
	clean := path.Clean(relPath)
	if clean != relPath {
		return wrapWireError(ErrDevinfoPathNotAllowed, fmt.Sprintf("non-canonical devinfo path %q", relPath), nil)
	}
	if !devinfo.IsSecretPrefixPath(clean) {
		return wrapWireError(ErrDevinfoPathNotAllowed, fmt.Sprintf("path %q is outside secret prefixes", clean), nil)
	}
	if !devinfo.IsSOPSFilename(clean) {
		return wrapWireError(ErrDevinfoPathNotAllowed, fmt.Sprintf("path %q is not a SOPS-encrypted secret file", clean), nil)
	}
	return nil
}

// EnsureAllowlisted enforces that every requested path is canonical and strictly present
// in allowlist. Un-allowlisted files are refused with ErrDevinfoPathNotAllowed.
func EnsureAllowlisted(requested []string, allowlist []string) error {
	allowed := make(map[string]struct{}, len(allowlist))
	for _, p := range allowlist {
		allowed[p] = struct{}{}
	}
	for _, req := range requested {
		if err := ValidateDevinfoPath(req); err != nil {
			return err
		}
		if _, ok := allowed[req]; !ok {
			return wrapWireError(ErrDevinfoPathNotAllowed, fmt.Sprintf("file %q is not allowlisted for this signing job", req), nil)
		}
	}
	return nil
}

// LoadAppRegistry parses registry/apps/<appKey>.yaml from snap.
func LoadAppRegistry(snap DevinfoSnapshot, appKey string) (*devinfo.AppRegistry, error) {
	key := strings.TrimSpace(appKey)
	if !reAppKey.MatchString(key) {
		return nil, wrapWireError(ErrDevinfoAppUnknown, fmt.Sprintf("invalid app key %q", appKey), nil)
	}
	relPath := "registry/apps/" + key + ".yaml"
	raw, err := snap.ReadFile(relPath)
	if err != nil {
		return nil, wrapWireError(ErrDevinfoAppUnknown, fmt.Sprintf("app %q not found in devinfo commit %s", key, snap.CommitSHA()), err)
	}
	var app devinfo.AppRegistry
	if err := yaml.Unmarshal(raw, &app); err != nil {
		return nil, wrapWireError(ErrDevinfoAppUnknown, fmt.Sprintf("parse %s failed", relPath), err)
	}
	if app.Key == "" {
		app.Key = key
	}
	if app.Key != key {
		return nil, wrapWireError(ErrDevinfoAppUnknown, fmt.Sprintf("app registry key %q does not match filename %q", app.Key, key), nil)
	}
	return &app, nil
}

// LoadTeamRegistry parses registry/team.yaml from snap if present.
func LoadTeamRegistry(snap DevinfoSnapshot) (*devinfo.TeamRegistry, error) {
	if !snap.Exists("registry/team.yaml") {
		return nil, nil
	}
	raw, err := snap.ReadFile("registry/team.yaml")
	if err != nil {
		return nil, fmt.Errorf("signer: read registry/team.yaml: %w", err)
	}
	var team devinfo.TeamRegistry
	if err := yaml.Unmarshal(raw, &team); err != nil {
		return nil, fmt.Errorf("signer: parse registry/team.yaml: %w", err)
	}
	return &team, nil
}

// DeriveAllowlist computes the deterministic, sorted, deduplicated set of devinfo encrypted
// file paths required by (app, kind, platform, windowsProvider) per Dev Plan §21.7 & Master Plan Part 22.8.
func DeriveAllowlist(in AllowlistInput) ([]string, error) {
	if in.App == nil {
		return nil, wrapWireError(ErrDevinfoAppUnknown, "app registry entry is required", nil)
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if !IsSigningJobKind(kind) {
		return nil, wrapWireError(ErrSigningNotAllowed, fmt.Sprintf("job kind %q does not permit signing decryption", in.Kind), nil)
	}

	exists := in.FileExists
	if exists == nil {
		exists = func(string) bool { return true }
	}

	platforms := resolveTargetPlatforms(in.App, in.Platform)
	if len(platforms) == 0 {
		return nil, wrapWireError(ErrSigningNotAllowed, fmt.Sprintf("app %q has no signing configuration for platform %q", in.App.Key, in.Platform), nil)
	}

	var files []string
	addIfValid := func(p string) error {
		p = strings.TrimSpace(p)
		if p == "" {
			return nil
		}
		if err := ValidateDevinfoPath(p); err != nil {
			return err
		}
		files = append(files, p)
		return nil
	}

	for _, plat := range platforms {
		switch plat {
		case "apple":
			if in.App.Apple == nil {
				return nil, wrapWireError(ErrSigningNotAllowed, fmt.Sprintf("app %q has no apple section", in.App.Key), nil)
			}
			ascPath := resolveAppleASCKeyPath(in.Team, in.App.Apple.TeamID, exists)
			matchPwdPath := "apple/match-password.sops.yaml"

			switch kind {
			case "package":
				if exists(matchPwdPath) {
					if err := addIfValid(matchPwdPath); err != nil {
						return nil, err
					}
				}
			case "release":
				if exists(matchPwdPath) {
					if err := addIfValid(matchPwdPath); err != nil {
						return nil, err
					}
				}
				if ascPath != "" && exists(ascPath) {
					if err := addIfValid(ascPath); err != nil {
						return nil, err
					}
				}
			case "upload":
				if ascPath != "" && exists(ascPath) {
					if err := addIfValid(ascPath); err != nil {
						return nil, err
					}
				}
			case "signing_maintenance":
				if exists(matchPwdPath) {
					if err := addIfValid(matchPwdPath); err != nil {
						return nil, err
					}
				}
				if ascPath != "" && exists(ascPath) {
					if err := addIfValid(ascPath); err != nil {
						return nil, err
					}
				}
			}

		case "android":
			if in.App.Android == nil {
				return nil, wrapWireError(ErrSigningNotAllowed, fmt.Sprintf("app %q has no android section", in.App.Key), nil)
			}
			switch kind {
			case "package", "release":
				if err := addIfValid(in.App.Android.UploadKeystore); err != nil {
					return nil, err
				}
				if in.App.Android.UploadKeystoreProps != "" {
					if err := addIfValid(in.App.Android.UploadKeystoreProps); err != nil {
						return nil, err
					}
				} else if companion := inferAndroidPropsCompanion(in.App.Android.UploadKeystore); companion != "" && exists(companion) {
					if err := addIfValid(companion); err != nil {
						return nil, err
					}
				}
			case "upload":
				if in.App.Android.PlayAccount != "" {
					playPath := fmt.Sprintf("android/play/%s-service-account.sops.json", in.App.Android.PlayAccount)
					if exists(playPath) {
						if err := addIfValid(playPath); err != nil {
							return nil, err
						}
					}
				}
			case "signing_maintenance":
				if err := addIfValid(in.App.Android.UploadKeystore); err != nil {
					return nil, err
				}
				if in.App.Android.UploadKeystoreProps != "" {
					if err := addIfValid(in.App.Android.UploadKeystoreProps); err != nil {
						return nil, err
					}
				}
			}

		case "windows":
			if in.App.Windows == nil {
				return nil, wrapWireError(ErrSigningNotAllowed, fmt.Sprintf("app %q has no windows section", in.App.Key), nil)
			}
			winProv := strings.ToLower(strings.TrimSpace(in.WindowsProvider))
			if winProv == "" {
				winProv = devinfo.WindowsProviderNone
			}
			switch winProv {
			case devinfo.WindowsProviderNone:
				// R45: provider `none` decrypts nothing and labels artifact "Unsigned".
			case devinfo.WindowsProviderExternal:
				return nil, wrapWireError(ErrProviderNotImpl, "Windows signing provider external is not implemented in v6", nil)
			case devinfo.WindowsProviderSelfSignedTest:
				certBase := strings.TrimSpace(in.App.Windows.SigningCert)
				if certBase == "" {
					certBase = WindowsTestCertBasePath
				}
				pfx := resolveWindowsPFXPath(certBase, exists)
				props := resolveWindowsPropsPath(certBase, exists)
				if pfx != "" && exists(pfx) {
					if err := addIfValid(pfx); err != nil {
						return nil, err
					}
				}
				if props != "" && exists(props) {
					if err := addIfValid(props); err != nil {
						return nil, err
					}
				}
			case devinfo.WindowsProviderLocalPFX:
				// Hardware token on trusted Windows node: no PFX moves (Dev Plan §21.7.6).
				if strings.HasPrefix(in.App.Windows.SigningMode, "token-on-node:") {
					continue
				}
				if kind == "upload" && in.App.Windows.PartnerCenter != "" {
					if err := addIfValid(in.App.Windows.PartnerCenter); err != nil {
						return nil, err
					}
					continue
				}
				if in.App.Windows.SigningCert != "" {
					pfx := resolveWindowsPFXPath(in.App.Windows.SigningCert, exists)
					props := resolveWindowsPropsPath(in.App.Windows.SigningCert, exists)
					if pfx != "" {
						if err := addIfValid(pfx); err != nil {
							return nil, err
						}
					}
					if props != "" && exists(props) {
						if err := addIfValid(props); err != nil {
							return nil, err
						}
					}
				}
			default:
				return nil, wrapWireError(ErrInvalidArgument, fmt.Sprintf("unknown Windows signing provider %q", winProv), nil)
			}
		}
	}

	sort.Strings(files)
	files = slices.Compact(files)
	return files, nil
}

func resolveTargetPlatforms(app *devinfo.AppRegistry, rawPlatform string) []string {
	p := strings.ToLower(strings.TrimSpace(rawPlatform))
	switch p {
	case "apple", "ios", "macos", "tvos", "watchos", "visionos":
		return []string{"apple"}
	case "android", "google_play":
		return []string{"android"}
	case "windows":
		return []string{"windows"}
	case "":
		var out []string
		if app.Apple != nil {
			out = append(out, "apple")
		}
		if app.Android != nil {
			out = append(out, "android")
		}
		if app.Windows != nil {
			out = append(out, "windows")
		}
		return out
	default:
		return nil
	}
}

func resolveAppleASCKeyPath(team *devinfo.TeamRegistry, teamID string, exists func(string) bool) string {
	if team != nil {
		for _, entry := range team.Apple.Teams {
			if entry.TeamID == teamID && strings.TrimSpace(entry.ASCKeyID) != "" {
				p := fmt.Sprintf("apple/asc-api-keys/%s.p8.sops", strings.TrimSpace(entry.ASCKeyID))
				if exists(p) {
					return p
				}
				alt := fmt.Sprintf("apple/asc-api-keys/%s.sops", strings.TrimSpace(entry.ASCKeyID))
				if exists(alt) {
					return alt
				}
				return p
			}
		}
	}
	return ""
}

func inferAndroidPropsCompanion(keystorePath string) string {
	switch {
	case strings.HasSuffix(keystorePath, ".jks.sops"):
		return strings.TrimSuffix(keystorePath, ".jks.sops") + ".sops.yaml"
	case strings.HasSuffix(keystorePath, ".sops"):
		return strings.TrimSuffix(keystorePath, ".sops") + "-props.sops.yaml"
	default:
		return ""
	}
}

func resolveWindowsPFXPath(certBase string, exists func(string) bool) string {
	base := strings.TrimSpace(certBase)
	if devinfo.IsSOPSFilename(base) {
		return base
	}
	candidates := []string{
		base + ".pfx.sops",
		base + ".sops",
	}
	for _, c := range candidates {
		if exists(c) {
			return c
		}
	}
	return candidates[0]
}

func resolveWindowsPropsPath(certBase string, exists func(string) bool) string {
	base := strings.TrimSpace(certBase)
	base = strings.TrimSuffix(base, ".pfx.sops")
	base = strings.TrimSuffix(base, ".sops")
	candidates := []string{
		base + ".sops.yaml",
		base + "-props.sops.yaml",
	}
	for _, c := range candidates {
		if exists(c) {
			return c
		}
	}
	return ""
}
