package devinfo

import (
	"context"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// Clearly synthetic, non-cryptographic test recipient keys matching ^age1[0-9a-z]{58}$.
const (
	testAgeHub        = "age1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq000001"
	testAgeRMTaylor   = "age1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq000002"
	testAgeBreakGlass = "age1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq000003"
	testAgeExtraRM    = "age1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq000004"
)

var testNow = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

func defaultTestRecipients() []string {
	return []string{testAgeHub, testAgeRMTaylor, testAgeBreakGlass}
}

// makeFakeSOPSYAML builds a syntactically valid SOPS YAML document (no real crypto or secrets).
func makeFakeSOPSYAML(keys []string, recipients []string) []byte {
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s: ENC[AES256_GCM,data:TEST_CIPHERTEXT_NOT_REAL,iv:TESTIV1234567890,tag:TESTTAG12345678901234,type:str]\n", k)
	}
	b.WriteString("sops:\n")
	b.WriteString("  age:\n")
	for _, r := range recipients {
		fmt.Fprintf(&b, "    - recipient: %s\n", r)
		b.WriteString("      enc: |\n")
		b.WriteString("        -----BEGIN AGE ENCRYPTED FILE-----\n")
		b.WriteString("        VEVTVF9GSFhUVVJFX05PVF9BX1JFQUxfQUdFX1NUQU5aQQ==\n")
		b.WriteString("        -----END AGE ENCRYPTED FILE-----\n")
	}
	b.WriteString("  lastmodified: \"2026-12-01T00:00:00Z\"\n")
	b.WriteString("  mac: ENC[AES256_GCM,data:TEST_MAC_NOT_REAL,iv:TESTIV1234567890,tag:TESTTAG12345678901234,type:str]\n")
	b.WriteString("  version: \"3.9.4\"\n")
	return []byte(b.String())
}

// makeFakeSOPSJSON builds a syntactically valid SOPS JSON document (also used for binary .sops files).
func makeFakeSOPSJSON(keys []string, recipients []string) []byte {
	doc := make(map[string]any, len(keys)+1)
	for _, k := range keys {
		doc[k] = "ENC[AES256_GCM,data:TEST_CIPHERTEXT_NOT_REAL,iv:TESTIV1234567890,tag:TESTTAG12345678901234,type:str]"
	}
	ageEntries := make([]map[string]string, 0, len(recipients))
	for _, r := range recipients {
		ageEntries = append(ageEntries, map[string]string{
			"recipient": r,
			"enc":       "-----BEGIN AGE ENCRYPTED FILE-----\nVEVTVF9GSFhUVVJFX05PVF9BX1JFQUxfQUdFX1NUQU5aQQ==\n-----END AGE ENCRYPTED FILE-----\n",
		})
	}
	doc["sops"] = map[string]any{
		"age":          ageEntries,
		"lastmodified": "2026-12-01T00:00:00Z",
		"mac":          "ENC[AES256_GCM,data:TEST_MAC_NOT_REAL,iv:TESTIV1234567890,tag:TESTTAG12345678901234,type:str]",
		"version":      "3.9.4",
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		panic(err)
	}
	return append(raw, '\n')
}

// makeSyntheticPKCS12 constructs a minimal synthetic ASN.1 DER PKCS#12 PFX header
// containing zero real key material, solely to exercise the DV012 PKCS#12 detector.
func makeSyntheticPKCS12(t *testing.T) []byte {
	t.Helper()
	dummyPayload, err := asn1.Marshal([]byte("TEST_FIXTURE_NOT_A_REAL_PKCS12"))
	if err != nil {
		t.Fatalf("marshal dummy payload: %v", err)
	}
	pfx := pkcs12PFX{
		Version: 3,
		AuthSafe: pkcs12ContentInfo{
			ContentType: oidPKCS7Data,
			Content: asn1.RawValue{
				Class:      asn1.ClassContextSpecific,
				Tag:        0,
				IsCompound: true,
				Bytes:      dummyPayload,
			},
		},
	}
	raw, err := asn1.Marshal(pfx)
	if err != nil {
		t.Fatalf("marshal synthetic pkcs12: %v", err)
	}
	return raw
}

// makeSyntheticMatchEncrypted returns base64-encoded OpenSSL Salted__ dummy bytes (no real crypto/secrets).
func makeSyntheticMatchEncrypted() []byte {
	payload := append([]byte("Salted__12345678"), []byte("TEST_MATCH_ENCRYPTED_DUMMY_PAYLOAD")...)
	return []byte(base64.StdEncoding.EncodeToString(payload) + "\n")
}

func writeFixtureFile(t *testing.T, root, rel string, data []byte) {
	t.Helper()
	dst := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

// buildGoodDevinfoFixture creates a complete, valid guild-devinfo fixture repository
// inside a temp directory that passes `Verify` cleanly with 0 errors and 0 warnings.
func buildGoodDevinfoFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	recs := defaultTestRecipients()

	// Embedded schemas
	schemas, err := AllEmbeddedSchemas()
	if err != nil {
		t.Fatalf("AllEmbeddedSchemas: %v", err)
	}
	for name, b := range schemas {
		writeFixtureFile(t, dir, "schema/"+name, b)
	}

	writeFixtureFile(t, dir, "README.md", []byte("# Example guild-devinfo fixture\n"))
	writeFixtureFile(t, dir, "STANDARD.md", []byte("# STANDARD.md\n"))
	writeFixtureFile(t, dir, ".gitattributes", []byte("*.sops binary\n*.sops.yaml diff=sopsdiffer\n"))

	writeFixtureFile(t, dir, "keys/recipients.yaml", []byte(fmt.Sprintf(`recipients:
  - name: hub
    age: %s
    role: hub
    added: "2026-01-10"
  - name: rm-taylor
    age: %s
    role: release_manager
    member: member:taylor
    added: "2026-01-10"
  - name: break-glass
    age: %s
    role: break_glass
    holder: owner
    added: "2026-01-10"
`, testAgeHub, testAgeRMTaylor, testAgeBreakGlass)))

	writeFixtureFile(t, dir, ".sops.yaml", []byte(fmt.Sprintf(`creation_rules:
  - path_regex: '^(apple|android|windows|test-accounts)/.*\.sops(\.ya?ml|\.json)?$'
    age: >-
      %s,
      %s,
      %s
`, testAgeHub, testAgeRMTaylor, testAgeBreakGlass)))

	writeFixtureFile(t, dir, "registry/team.yaml", []byte(`org_name: Example Corp
team_domain: example.com
apple:
  teams:
    - team_id: ABCDE12345
      name: Example Corp
      account_holder: member:taylor
      membership_expires: "2027-06-30"
      asc_key_id: AB12CD34EF
google:
  play_developer_id: "1234567890123456789"
  owner: member:taylor
microsoft:
  seller_id: "987654321"
  owner: member:taylor
contacts:
  - member: member:taylor
    role: release_manager
timestamp_url: https://timestamp.digicert.com
`))

	writeFixtureFile(t, dir, "registry/environments.yaml", []byte(`environments:
  dev:
    api_base_url: https://api-dev.example.com
    push_environment: development
    store_track: none
  staging:
    api_base_url: https://api-staging.example.com
    push_environment: production
    firebase_project_id: example-staging
    store_track:
      apple: testflight-internal
      android: internal
  prod:
    api_base_url: https://api.example.com
    push_environment: production
    firebase_project_id: example-prod
    store_track:
      apple: app-store
      android: production
`))

	writeFixtureFile(t, dir, "registry/devices/apple-devices.yaml", []byte(`membership_year_start: "2026-07-01"
devices:
  - udid: 00008130-001234567890ABCD
    model: iPhone17,1
    type: iphone
    name: Taylor iPhone 16 Pro
    owner: member:taylor
    added: "2026-08-15"
`))

	writeFixtureFile(t, dir, "registry/apps/guild-hall.yaml", []byte(`key: guild-hall
display_name:
  en: Guild Hall
  zh-Hans: 百工坊
owners:
  - member:taylor
apple:
  team_id: ABCDE12345
  bundle_ids:
    ios: com.example.guildhall
    macos: com.example.guildhall.mac
    tvos: com.example.guildhall.tv
  extensions:
    - id: com.example.guildhall.notification
      type: notification-service
      platforms: [ios]
  capabilities:
    - push
    - app-groups:group.com.example.guildhall
    - keychain-sharing
  asc_app_id: "1234567890"
  match_types: [development, appstore, developer_id]
  export_methods: [app-store-connect, debugging]
  apns_key: apple/apns/CD34EF56GH.p8.sops
  macos_distribution: [app-store, developer-id]
android:
  application_id: com.example.guildhall
  upload_keystore: android/keystores/guild-hall-upload.jks.sops
  upload_keystore_props: android/keystores/guild-hall-upload.sops.yaml
  play_app_signing: enrolled
  play_account: example-play
  play_track_staging: internal
  play_track_prod: production
  firebase:
    staging: android/firebase/guild-hall-staging-google-services.sops.json
windows:
  identity_name: Example.GuildHall
  distribution: sideload
versioning:
  marketing: "1.4.0"
  build_counter: guild-hall
environments: [dev, staging, prod]
test_accounts: test-accounts/guild-hall.sops.yaml
public_fields:
  - key
  - display_name
  - apple.bundle_ids
  - apple.extensions
  - apple.capabilities
  - android.application_id
  - windows.identity_name
  - environments
`))

	writeFixtureFile(t, dir, "registry/credentials.yaml", []byte(`secrets:
  - id: apple/match-password
    kind: match-password
    path: apple/match-password.sops.yaml
    owner: member:taylor
    created: "2026-01-10"
    expires: never
    rotate_every: 365d
    used_by: ["*"]
    last_rotated: "2026-10-01"
  - id: apple/asc-api-keys/ab12cd34ef
    kind: asc-api-key
    path: apple/asc-api-keys/AB12CD34EF.p8.sops
    owner: member:taylor
    created: "2026-01-10"
    expires: never
    rotate_every: 180d
    used_by: ["*"]
    last_rotated: "2026-10-01"
  - id: apple/apns/cd34ef56gh
    kind: apns-key
    path: apple/apns/CD34EF56GH.p8.sops
    owner: member:taylor
    created: "2026-01-10"
    expires: never
    rotate_every: never
    used_by: [guild-hall]
    last_rotated: "2026-01-10"
  - id: apple/certs/abcde12345-dist
    kind: apple-cert
    path: match/ABCDE12345
    owner: member:taylor
    created: "2026-01-10"
    expires: "2027-06-01"
    rotate_every: 365d
    used_by: [guild-hall]
    last_rotated: "2026-01-10"
  - id: android/keystores/guild-hall-upload
    kind: android-upload-keystore
    path: android/keystores/guild-hall-upload.jks.sops
    owner: member:taylor
    created: "2026-01-10"
    expires: never
    rotate_every: never
    used_by: [guild-hall]
    last_rotated: "2026-01-10"
  - id: android/keystores/guild-hall-upload-props
    kind: android-keystore-props
    path: android/keystores/guild-hall-upload.sops.yaml
    owner: member:taylor
    created: "2026-01-10"
    expires: never
    rotate_every: never
    used_by: [guild-hall]
    last_rotated: "2026-01-10"
  - id: android/firebase/guild-hall-staging
    kind: firebase-config
    path: android/firebase/guild-hall-staging-google-services.sops.json
    owner: member:taylor
    created: "2026-01-10"
    expires: never
    rotate_every: never
    used_by: [guild-hall]
    last_rotated: "2026-01-10"
  - id: test-accounts/guild-hall
    kind: test-accounts
    path: test-accounts/guild-hall.sops.yaml
    owner: member:taylor
    created: "2026-01-10"
    expires: "2027-08-01"
    rotate_every: 180d
    used_by: [guild-hall]
    last_rotated: "2026-08-01"
`))

	// Plain metadata & reference copies allowed under secret prefixes
	writeFixtureFile(t, dir, "apple/asc-api-keys/AB12CD34EF.meta.yaml", []byte(`issuer_id: 11111111-2222-3333-4444-555555555555
key_id: AB12CD34EF
role: ci-app-manager
`))
	writeFixtureFile(t, dir, "apple/export-options/guild-hall-app-store.plist", []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>method</key><string>app-store-connect</string></dict></plist>
`))
	writeFixtureFile(t, dir, "apple/entitlements/guild-hall.ios.entitlements", []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>aps-environment</key><string>production</string></dict></plist>
`))

	// Encrypted SOPS secret files matching credentials.yaml
	writeFixtureFile(t, dir, "apple/match-password.sops.yaml", makeFakeSOPSYAML([]string{"MATCH_PASSWORD"}, recs))
	writeFixtureFile(t, dir, "apple/asc-api-keys/AB12CD34EF.p8.sops", makeFakeSOPSJSON([]string{"data"}, recs))
	writeFixtureFile(t, dir, "apple/apns/CD34EF56GH.p8.sops", makeFakeSOPSJSON([]string{"data"}, recs))
	writeFixtureFile(t, dir, "android/keystores/guild-hall-upload.jks.sops", makeFakeSOPSJSON([]string{"data"}, recs))
	writeFixtureFile(t, dir, "android/keystores/guild-hall-upload.sops.yaml", makeFakeSOPSYAML([]string{"store_password", "key_alias", "key_password"}, recs))
	writeFixtureFile(t, dir, "android/firebase/guild-hall-staging-google-services.sops.json", makeFakeSOPSJSON([]string{"project_info", "client"}, recs))
	writeFixtureFile(t, dir, "test-accounts/guild-hall.sops.yaml", makeFakeSOPSYAML([]string{"review_email", "review_password"}, recs))

	return dir
}

// buildGoodAppRepoFixture creates a matching application repository fixture for guild-hall.
func buildGoodAppRepoFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	writeFixtureFile(t, dir, "guild.yaml", []byte(`schema: 1
devinfo:
  app: guild-hall
build:
  classes:
    ui-test: heavy
  heavy_clean_build: false
  pin:
    windows: "node:Build PC"
signing:
  protected_branches: [main, "release/*"]
  release_tags: ["v*"]
  ios:
    workspace: apple/GuildHall.xcworkspace
    scheme: GuildHallMobile
    configuration: Release
  android:
    project_dir: android
    module: app
    artifact: both
release:
  checklist: default
`))

	writeFixtureFile(t, dir, "Config/GuildIdentity.xcconfig", []byte(`DEVELOPMENT_TEAM = ABCDE12345
PRODUCT_BUNDLE_IDENTIFIER = com.example.guildhall
`))

	writeFixtureFile(t, dir, "apple/GuildHall.xcodeproj/project.pbxproj", []byte(`// !$*UTF8*$!
{
	buildSettings = {
		DEVELOPMENT_TEAM = ABCDE12345;
		PRODUCT_BUNDLE_IDENTIFIER = com.example.guildhall;
	};
	macBuildSettings = {
		DEVELOPMENT_TEAM = ABCDE12345;
		PRODUCT_BUNDLE_IDENTIFIER = "com.example.guildhall.mac";
	};
	extBuildSettings = {
		DEVELOPMENT_TEAM = ABCDE12345;
		PRODUCT_BUNDLE_IDENTIFIER = com.example.guildhall.notification;
	};
	testBuildSettings = {
		DEVELOPMENT_TEAM = ABCDE12345;
		PRODUCT_BUNDLE_IDENTIFIER = com.example.guildhall.Tests;
	};
}
`))

	writeFixtureFile(t, dir, "apple/GuildHall/Info.plist", []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0">
<dict>
	<key>CFBundleIdentifier</key>
	<string>com.example.guildhall</string>
	<key>CFBundleDisplayName</key>
	<string>Guild Hall</string>
</dict>
</plist>
`))

	writeFixtureFile(t, dir, "apple/GuildHall/GuildHall.entitlements", []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0">
<dict>
	<key>aps-environment</key>
	<string>production</string>
	<key>com.apple.security.application-groups</key>
	<array>
		<string>group.com.example.guildhall</string>
	</array>
	<key>keychain-access-groups</key>
	<array>
		<string>$(AppIdentifierPrefix)com.example.guildhall</string>
	</array>
</dict>
</plist>
`))

	writeFixtureFile(t, dir, "android/app/guild-identity.gradle.kts", []byte(`android {
    defaultConfig {
        applicationId = "com.example.guildhall"
    }
}
`))

	writeFixtureFile(t, dir, "android/app/build.gradle.kts", []byte(`android {
    defaultConfig {
        applicationId = "com.example.guildhall"
    }
}
`))

	writeFixtureFile(t, dir, "windows/Package.appxmanifest", []byte(`<?xml version="1.0" encoding="utf-8"?>
<Package>
  <Identity Name="Example.GuildHall" Publisher="CN=Example Ltd" Version="1.4.0.0" />
</Package>
`))

	return dir
}

// fakeSOPSRunner simulates `sops --encrypt` and `sops updatekeys -y` hermetically
// without needing the external `sops` binary installed.
type fakeSOPSRunner struct {
	calls [][]string
}

func (f *fakeSOPSRunner) Run(_ context.Context, dir string, stdin []byte, name string, args ...string) ([]byte, []byte, error) {
	call := append([]string{name}, args...)
	f.calls = append(f.calls, call)
	if name != "sops" {
		return nil, []byte("unexpected binary " + name), fmt.Errorf("unexpected binary %s", name)
	}

	// Read .sops.yaml recipients from dir so output mirrors real sops behavior!
	rawCfg, err := os.ReadFile(filepath.Join(dir, ".sops.yaml"))
	if err != nil {
		return nil, []byte(err.Error()), err
	}
	var cfg SOPSConfig
	if err := yaml.Unmarshal(rawCfg, &cfg); err != nil || len(cfg.CreationRules) == 0 {
		return nil, []byte("invalid .sops.yaml"), fmt.Errorf("invalid .sops.yaml")
	}
	recs := ParseAgeRecipientCSV(cfg.CreationRules[0].Age)

	// Mode 1: sops --config ... --encrypt ... --filename-override <relPath> /dev/stdin
	for i, a := range args {
		if a == "--encrypt" {
			var relPath, outType string
			for j := 0; j+1 < len(args); j++ {
				if args[j] == "--filename-override" {
					relPath = args[j+1]
				}
				if args[j] == "--output-type" {
					outType = args[j+1]
				}
			}
			_ = i
			_ = relPath
			if outType == "yaml" {
				// Preserve top-level YAML keys from stdin if YAML, else wrap under "data".
				keys := []string{"data"}
				if m, err := parseYAMLMap(stdin); err == nil && len(m) > 0 {
					keys = make([]string, 0, len(m))
					for k := range m {
						keys = append(keys, k)
					}
				}
				return makeFakeSOPSYAML(keys, recs), nil, nil
			}
			return makeFakeSOPSJSON([]string{"data"}, recs), nil, nil
		}
		if a == "updatekeys" {
			target := args[len(args)-1]
			full := filepath.Join(dir, filepath.FromSlash(target))
			low := strings.ToLower(target)
			var updated []byte
			if strings.HasSuffix(low, ".sops.yaml") || strings.HasSuffix(low, ".sops.yml") {
				// Preserve existing payload keys while updating sops.age recipients.
				keys := []string{"secret_key"}
				if raw, rErr := os.ReadFile(full); rErr == nil {
					if m, pErr := parseYAMLMap(raw); pErr == nil {
						keys = keys[:0]
						for k := range m {
							if k != "sops" {
								keys = append(keys, k)
							}
						}
					}
				}
				updated = makeFakeSOPSYAML(keys, recs)
			} else {
				updated = makeFakeSOPSJSON([]string{"data"}, recs)
			}
			if err := os.WriteFile(full, updated, 0o644); err != nil {
				return nil, []byte(err.Error()), err
			}
			return []byte("updated " + target + "\n"), nil, nil
		}
	}
	return nil, []byte("unsupported fake sops invocation"), fmt.Errorf("unsupported fake sops invocation: %v", args)
}
