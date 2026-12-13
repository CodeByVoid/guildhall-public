package devinfo

import (
	"context"
	"encoding/xml"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

var (
	rePbxprojBundleID = regexp.MustCompile(`(?m)\bPRODUCT_BUNDLE_IDENTIFIER\s*=\s*"?([^";\r\n]+)"?\s*;`)
	rePbxprojTeamID   = regexp.MustCompile(`(?m)\bDEVELOPMENT_TEAM\s*=\s*"?([^";\r\n]+)"?\s*;`)
	reXCConfigBundle  = regexp.MustCompile(`(?m)^\s*PRODUCT_BUNDLE_IDENTIFIER\s*=\s*([^\r\n#]+)`)
	reXCConfigTeam    = regexp.MustCompile(`(?m)^\s*DEVELOPMENT_TEAM\s*=\s*([^\r\n#]+)`)
	reGradleAppID     = regexp.MustCompile(`(?m)\bapplicationId\s*(?:=|\(|\s)\s*(?:set\s*\(\s*)?["']([a-zA-Z0-9._-]+)["']`)
	reMSIXIdentity    = regexp.MustCompile(`<Identity\b[^>]*\bName\s*=\s*"([^"]+)"`)

	appRepoSkipDirs = map[string]bool{
		".git":         true,
		"node_modules": true,
		"build":        true,
		".build":       true,
		".gradle":      true,
		"DerivedData":  true,
		"Pods":         true,
		"vendor":       true,
		"dist":         true,
		"target":       true,
		".dart_tool":   true,
	}

	appRepoForbiddenExactNames = map[string]bool{
		"google-services.json":     true,
		"googleservice-info.plist": true,
		"authkey.p8":               true,
		"signing.properties":       true,
		"keystore.properties":      true,
	}

	appRepoForbiddenExts = map[string]bool{
		".p8":               true,
		".p12":              true,
		".pfx":              true,
		".jks":              true,
		".keystore":         true,
		".mobileprovision":  true,
		".provisionprofile": true,
	}
)

// VerifyAppRepo cross-checks an application repository against the devinfo registry
// (Dev Plan §21.4.1 DV080, §21.11, Master Plan Part 22.11 check 9).
func VerifyAppRepo(ctx context.Context, appRepoDir string, apps map[string]*AppRegistry, expectedAppKey string) []Finding {
	var findings []Finding
	if err := ctx.Err(); err != nil {
		return []Finding{{
			Code:    CodeAppRepoMismatch,
			Rule:    RuleAppRepoMismatch,
			Level:   LevelError,
			Path:    "guild.yaml",
			Message: fmt.Sprintf("verification cancelled: %v", err),
		}}
	}

	guildPath := filepath.Join(appRepoDir, "guild.yaml")
	rawGuild, err := os.ReadFile(guildPath)
	if err != nil {
		return []Finding{{
			Code:    CodeAppRepoMismatch,
			Rule:    RuleAppRepoMismatch,
			Level:   LevelError,
			Path:    "guild.yaml",
			Message: fmt.Sprintf("missing or unreadable app-repo guild.yaml: %v", err),
		}}
	}

	if schemaErrs := ValidateGuildYAML(rawGuild); len(schemaErrs) > 0 {
		for _, se := range schemaErrs {
			findings = append(findings, Finding{
				Code:    CodeAppRepoMismatch,
				Rule:    RuleAppRepoMismatch,
				Level:   LevelError,
				Path:    "guild.yaml",
				Message: fmt.Sprintf("invalid guild.yaml: %s", se),
			})
		}
		return findings
	}

	var guildCfg GuildYAML
	if err := yaml.Unmarshal(rawGuild, &guildCfg); err != nil {
		return []Finding{{
			Code:    CodeAppRepoMismatch,
			Rule:    RuleAppRepoMismatch,
			Level:   LevelError,
			Path:    "guild.yaml",
			Message: fmt.Sprintf("parse guild.yaml: %v", err),
		}}
	}

	appKey := guildCfg.Devinfo.App
	if expectedAppKey != "" && appKey != expectedAppKey {
		findings = append(findings, Finding{
			Code:    CodeAppRepoMismatch,
			Rule:    RuleAppRepoMismatch,
			Level:   LevelError,
			Path:    "guild.yaml",
			Message: fmt.Sprintf("guild.yaml devinfo.app is %q, expected %q", appKey, expectedAppKey),
		})
	}

	appReg, ok := apps[appKey]
	if !ok || appReg == nil {
		findings = append(findings, Finding{
			Code:    CodeAppRepoMismatch,
			Rule:    RuleAppRepoMismatch,
			Level:   LevelError,
			Path:    "guild.yaml",
			Message: fmt.Sprintf("guild.yaml devinfo.app %q does not exist in registry/apps/", appKey),
		})
		return findings
	}

	// Build allowed Apple bundle IDs and capability map from the registry.
	allowedBundleIDs := make(map[string]bool)
	if appReg.Apple != nil {
		for _, bid := range appReg.Apple.BundleIDs {
			allowedBundleIDs[bid] = true
		}
		for _, ext := range appReg.Apple.Extensions {
			allowedBundleIDs[ext.ID] = true
		}
	}

	walkErr := filepath.WalkDir(appRepoDir, func(fullPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if fullPath != appRepoDir && appRepoSkipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}

		relOS, err := filepath.Rel(appRepoDir, fullPath)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)
		baseLow := strings.ToLower(path.Base(rel))
		extLow := strings.ToLower(path.Ext(rel))

		// Forbidden committed identity/secret files in app repo (Master Plan 22.6 & 22.11 check 9).
		if appRepoForbiddenExactNames[baseLow] || appRepoForbiddenExts[extLow] {
			findings = append(findings, Finding{
				Code:    CodeAppRepoMismatch,
				Rule:    RuleAppRepoMismatch,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("forbidden identity/signing file %q committed in app repository; store in guild-devinfo", rel),
			})
			return nil
		}

		switch {
		case baseLow == "project.pbxproj":
			if appReg.Apple != nil {
				data, readErr := os.ReadFile(fullPath)
				if readErr == nil {
					findings = append(findings, checkPbxproj(rel, data, appReg.Apple, allowedBundleIDs)...)
				}
			}
		case extLow == ".xcconfig":
			if appReg.Apple != nil {
				data, readErr := os.ReadFile(fullPath)
				if readErr == nil {
					findings = append(findings, checkXCConfig(rel, data, appReg.Apple, allowedBundleIDs)...)
				}
			}
		case baseLow == "info.plist":
			if appReg.Apple != nil {
				data, readErr := os.ReadFile(fullPath)
				if readErr == nil {
					findings = append(findings, checkInfoPlist(rel, data, allowedBundleIDs)...)
				}
			}
		case extLow == ".entitlements":
			if appReg.Apple != nil {
				data, readErr := os.ReadFile(fullPath)
				if readErr == nil {
					findings = append(findings, checkEntitlementsPlist(rel, data, appReg.Apple)...)
				}
			}
		case baseLow == "build.gradle.kts" || baseLow == "build.gradle" || baseLow == "guild-identity.gradle.kts":
			if appReg.Android != nil {
				data, readErr := os.ReadFile(fullPath)
				if readErr == nil {
					findings = append(findings, checkGradleAppID(rel, data, appReg.Android)...)
				}
			}
		case baseLow == "package.appxmanifest":
			if appReg.Windows != nil {
				data, readErr := os.ReadFile(fullPath)
				if readErr == nil {
					findings = append(findings, checkMSIXManifest(rel, data, appReg.Windows)...)
				}
			}
		}
		return nil
	})
	if walkErr != nil {
		findings = append(findings, Finding{
			Code:    CodeAppRepoMismatch,
			Rule:    RuleAppRepoMismatch,
			Level:   LevelError,
			Path:    appRepoDir,
			Message: fmt.Sprintf("failed walking app repo: %v", walkErr),
		})
	}

	return findings
}

func isXcodeVar(val string) bool {
	return strings.Contains(val, "$(") || strings.Contains(val, "${")
}

func isTestBundleID(val string, allowed map[string]bool) bool {
	low := strings.ToLower(val)
	if !strings.HasSuffix(low, "tests") && !strings.HasSuffix(low, "uitests") {
		return false
	}
	for base := range allowed {
		if strings.HasPrefix(val, base+".") || strings.HasPrefix(val, base) {
			return true
		}
	}
	return false
}

func checkPbxproj(rel string, data []byte, apple *AppApple, allowed map[string]bool) []Finding {
	var findings []Finding
	seen := make(map[string]bool)
	for _, m := range rePbxprojBundleID.FindAllStringSubmatch(string(data), -1) {
		val := strings.TrimSpace(m[1])
		if val == "" || isXcodeVar(val) || seen["bid:"+val] {
			continue
		}
		seen["bid:"+val] = true
		if !allowed[val] && !isTestBundleID(val, allowed) {
			findings = append(findings, Finding{
				Code:    CodeAppRepoMismatch,
				Rule:    RuleAppRepoMismatch,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("Xcode PRODUCT_BUNDLE_IDENTIFIER %q does not match any bundle ID registered for app", val),
			})
		}
	}
	for _, m := range rePbxprojTeamID.FindAllStringSubmatch(string(data), -1) {
		val := strings.TrimSpace(m[1])
		if val == "" || isXcodeVar(val) || seen["team:"+val] {
			continue
		}
		seen["team:"+val] = true
		if val != apple.TeamID {
			findings = append(findings, Finding{
				Code:    CodeAppRepoMismatch,
				Rule:    RuleAppRepoMismatch,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("Xcode DEVELOPMENT_TEAM %q does not match registry apple.team_id %q", val, apple.TeamID),
			})
		}
	}
	return findings
}

func checkXCConfig(rel string, data []byte, apple *AppApple, allowed map[string]bool) []Finding {
	var findings []Finding
	for _, m := range reXCConfigBundle.FindAllStringSubmatch(string(data), -1) {
		val := strings.TrimSpace(strings.Trim(m[1], `"`))
		if val == "" || isXcodeVar(val) {
			continue
		}
		if !allowed[val] && !isTestBundleID(val, allowed) {
			findings = append(findings, Finding{
				Code:    CodeAppRepoMismatch,
				Rule:    RuleAppRepoMismatch,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("xcconfig PRODUCT_BUNDLE_IDENTIFIER %q does not match any bundle ID registered for app", val),
			})
		}
	}
	for _, m := range reXCConfigTeam.FindAllStringSubmatch(string(data), -1) {
		val := strings.TrimSpace(strings.Trim(m[1], `"`))
		if val == "" || isXcodeVar(val) {
			continue
		}
		if val != apple.TeamID {
			findings = append(findings, Finding{
				Code:    CodeAppRepoMismatch,
				Rule:    RuleAppRepoMismatch,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("xcconfig DEVELOPMENT_TEAM %q does not match registry apple.team_id %q", val, apple.TeamID),
			})
		}
	}
	return findings
}

func checkInfoPlist(rel string, data []byte, allowed map[string]bool) []Finding {
	dict, err := parseXMLPlistDict(data)
	if err != nil {
		return nil // non-XML or templated Info.plist
	}
	rawID, ok := dict["CFBundleIdentifier"].(string)
	if !ok {
		return nil
	}
	val := strings.TrimSpace(rawID)
	if val == "" || isXcodeVar(val) {
		return nil
	}
	if !allowed[val] && !isTestBundleID(val, allowed) {
		return []Finding{{
			Code:    CodeAppRepoMismatch,
			Rule:    RuleAppRepoMismatch,
			Level:   LevelError,
			Path:    rel,
			Message: fmt.Sprintf("Info.plist CFBundleIdentifier %q does not match any bundle ID registered for app", val),
		}}
	}
	return nil
}

func checkEntitlementsPlist(rel string, data []byte, apple *AppApple) []Finding {
	dict, err := parseXMLPlistDict(data)
	if err != nil {
		return []Finding{{
			Code:    CodeAppRepoMismatch,
			Rule:    RuleAppRepoMismatch,
			Level:   LevelError,
			Path:    rel,
			Message: fmt.Sprintf("failed to parse entitlements plist: %v", err),
		}}
	}
	caps := apple.Capabilities
	var findings []Finding

	keys := make([]string, 0, len(dict))
	for k := range dict {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		val := dict[k]
		switch k {
		case "aps-environment":
			if !slices.Contains(caps, "push") {
				findings = append(findings, Finding{
					Code:    CodeAppRepoMismatch,
					Rule:    RuleAppRepoMismatch,
					Level:   LevelError,
					Path:    rel,
					Message: `entitlement "aps-environment" requires capability "push" in registry`,
				})
			}
		case "keychain-access-groups":
			if !slices.Contains(caps, "keychain-sharing") {
				findings = append(findings, Finding{
					Code:    CodeAppRepoMismatch,
					Rule:    RuleAppRepoMismatch,
					Level:   LevelError,
					Path:    rel,
					Message: `entitlement "keychain-access-groups" requires capability "keychain-sharing" in registry`,
				})
			}
		case "com.apple.developer.applesignin":
			if !slices.Contains(caps, "sign-in-with-apple") {
				findings = append(findings, Finding{
					Code:    CodeAppRepoMismatch,
					Rule:    RuleAppRepoMismatch,
					Level:   LevelError,
					Path:    rel,
					Message: `entitlement "com.apple.developer.applesignin" requires capability "sign-in-with-apple" in registry`,
				})
			}
		case "com.apple.developer.in-app-payments":
			if !slices.Contains(caps, "in-app-purchase") {
				findings = append(findings, Finding{
					Code:    CodeAppRepoMismatch,
					Rule:    RuleAppRepoMismatch,
					Level:   LevelError,
					Path:    rel,
					Message: `entitlement "com.apple.developer.in-app-payments" requires capability "in-app-purchase" in registry`,
				})
			}
		case "com.apple.developer.healthkit":
			if !slices.Contains(caps, "healthkit") {
				findings = append(findings, Finding{
					Code:    CodeAppRepoMismatch,
					Rule:    RuleAppRepoMismatch,
					Level:   LevelError,
					Path:    rel,
					Message: `entitlement "com.apple.developer.healthkit" requires capability "healthkit" in registry`,
				})
			}
		case "com.apple.security.application-groups":
			groups, _ := val.([]string)
			for _, g := range groups {
				if isXcodeVar(g) {
					continue
				}
				want := "app-groups:" + g
				if !slices.Contains(caps, want) {
					findings = append(findings, Finding{
						Code:    CodeAppRepoMismatch,
						Rule:    RuleAppRepoMismatch,
						Level:   LevelError,
						Path:    rel,
						Message: fmt.Sprintf("entitlement app group %q is not declared in registry apple.capabilities (expected %q)", g, want),
					})
				}
			}
		case "com.apple.developer.associated-domains":
			domains, _ := val.([]string)
			for _, dom := range domains {
				if isXcodeVar(dom) {
					continue
				}
				want := "associated-domains:" + dom
				if !slices.Contains(caps, want) {
					findings = append(findings, Finding{
						Code:    CodeAppRepoMismatch,
						Rule:    RuleAppRepoMismatch,
						Level:   LevelError,
						Path:    rel,
						Message: fmt.Sprintf("entitlement associated-domain %q is not declared in registry apple.capabilities (expected %q)", dom, want),
					})
				}
			}
		case "com.apple.developer.icloud-container-identifiers":
			containers, _ := val.([]string)
			for _, c := range containers {
				if isXcodeVar(c) {
					continue
				}
				want := "icloud:" + c
				if !slices.Contains(caps, want) {
					findings = append(findings, Finding{
						Code:    CodeAppRepoMismatch,
						Rule:    RuleAppRepoMismatch,
						Level:   LevelError,
						Path:    rel,
						Message: fmt.Sprintf("entitlement iCloud container %q is not declared in registry apple.capabilities (expected %q)", c, want),
					})
				}
			}
		case "com.apple.developer.networking.networkextension":
			exts, _ := val.([]string)
			for _, ne := range exts {
				want := "network-extensions:" + ne
				if !slices.Contains(caps, want) {
					findings = append(findings, Finding{
						Code:    CodeAppRepoMismatch,
						Rule:    RuleAppRepoMismatch,
						Level:   LevelError,
						Path:    rel,
						Message: fmt.Sprintf("entitlement network-extension %q is not declared in registry apple.capabilities (expected %q)", ne, want),
					})
				}
			}
		}
	}

	return findings
}

func checkGradleAppID(rel string, data []byte, android *AppAndroid) []Finding {
	var findings []Finding
	seen := make(map[string]bool)
	for _, m := range reGradleAppID.FindAllStringSubmatch(string(data), -1) {
		val := strings.TrimSpace(m[1])
		if val == "" || seen[val] {
			continue
		}
		seen[val] = true
		if val != android.ApplicationID {
			findings = append(findings, Finding{
				Code:    CodeAppRepoMismatch,
				Rule:    RuleAppRepoMismatch,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("Gradle applicationId %q does not match registry android.application_id %q", val, android.ApplicationID),
			})
		}
	}
	return findings
}

func checkMSIXManifest(rel string, data []byte, win *AppWindows) []Finding {
	var findings []Finding
	for _, m := range reMSIXIdentity.FindAllStringSubmatch(string(data), -1) {
		val := strings.TrimSpace(m[1])
		if val != "" && val != win.IdentityName {
			findings = append(findings, Finding{
				Code:    CodeAppRepoMismatch,
				Rule:    RuleAppRepoMismatch,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("MSIX Identity Name %q does not match registry windows.identity_name %q", val, win.IdentityName),
			})
		}
	}
	return findings
}

// parseXMLPlistDict parses the top-level <dict> of a standard Apple XML plist
// (Info.plist or *.entitlements) into map[string]any (string, bool, []string).
func parseXMLPlistDict(data []byte) (map[string]any, error) {
	dec := xml.NewDecoder(strings.NewReader(string(data)))
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "dict" {
			return decodePlistDict(dec)
		}
	}
}

func decodePlistDict(dec *xml.Decoder) (map[string]any, error) {
	out := make(map[string]any)
	var curKey string
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			if t.Name.Local == "dict" {
				return out, nil
			}
		case xml.StartElement:
			switch t.Name.Local {
			case "key":
				var k string
				if err := dec.DecodeElement(&k, &t); err != nil {
					return nil, err
				}
				curKey = k
			case "string":
				var s string
				if err := dec.DecodeElement(&s, &t); err != nil {
					return nil, err
				}
				if curKey != "" {
					out[curKey] = s
					curKey = ""
				}
			case "true":
				if err := dec.Skip(); err != nil {
					return nil, err
				}
				if curKey != "" {
					out[curKey] = true
					curKey = ""
				}
			case "false":
				if err := dec.Skip(); err != nil {
					return nil, err
				}
				if curKey != "" {
					out[curKey] = false
					curKey = ""
				}
			case "array":
				arr, err := decodePlistStringArray(dec)
				if err != nil {
					return nil, err
				}
				if curKey != "" {
					out[curKey] = arr
					curKey = ""
				}
			default:
				if err := dec.Skip(); err != nil {
					return nil, err
				}
				curKey = ""
			}
		}
	}
}

func decodePlistStringArray(dec *xml.Decoder) ([]string, error) {
	var out []string
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			if t.Name.Local == "array" {
				return out, nil
			}
		case xml.StartElement:
			if t.Name.Local == "string" {
				var s string
				if err := dec.DecodeElement(&s, &t); err != nil {
					return nil, err
				}
				out = append(out, s)
			} else {
				if err := dec.Skip(); err != nil {
					return nil, err
				}
			}
		}
	}
}
