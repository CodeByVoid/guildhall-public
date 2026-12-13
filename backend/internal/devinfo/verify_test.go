package devinfo

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmbeddedSchemasSelfCheck(t *testing.T) {
	if err := ValidateEmbeddedSchemasSelfCheck(); err != nil {
		t.Fatalf("ValidateEmbeddedSchemasSelfCheck failed: %v", err)
	}
	all, err := AllEmbeddedSchemas()
	if err != nil {
		t.Fatalf("AllEmbeddedSchemas: %v", err)
	}
	if len(all) != len(SchemaNames) {
		t.Fatalf("got %d schemas, want %d", len(all), len(SchemaNames))
	}
}

func TestVerify_GoodFixtureAndAppRepo(t *testing.T) {
	repoDir := buildGoodDevinfoFixture(t)
	appRepoDir := buildGoodAppRepoFixture(t)

	report, err := Verify(context.Background(), VerifyOptions{
		RepoDir:         repoDir,
		AppRepoDir:      appRepoDir,
		WindowsProvider: WindowsProviderNone,
		Strict:          true,
		Now:             testNow,
	})
	if err != nil {
		t.Fatalf("Verify returned error: %v", err)
	}
	if !report.OK {
		t.Fatalf("expected good fixture + app-repo to pass cleanly, got %d errors, %d warnings: %+v",
			report.Summary.Errors, report.Summary.Warnings, report.Findings)
	}
	if len(report.Findings) != 0 {
		t.Fatalf("expected 0 findings on good fixture, got %+v", report.Findings)
	}
}

func TestVerify_GoodMatchBranch(t *testing.T) {
	repoDir := buildGoodDevinfoFixture(t)
	writeFixtureFile(t, repoDir, "match/ABCDE12345/certs/distribution/ABCD1234.p12", makeSyntheticMatchEncrypted())
	writeFixtureFile(t, repoDir, "match/ABCDE12345/profiles/appstore/AppStore_com.example.guildhall.mobileprovision", makeSyntheticMatchEncrypted())

	report, err := Verify(context.Background(), VerifyOptions{
		RepoDir:     repoDir,
		MatchBranch: "match/ABCDE12345",
		Strict:      true,
		Now:         testNow,
	})
	if err != nil {
		t.Fatalf("Verify match branch error: %v", err)
	}
	if !report.OK || len(report.Findings) != 0 {
		t.Fatalf("expected encrypted match branch to pass, got %+v", report.Findings)
	}
}

// TestVerify_TwelveBrokenFixtures verifies all 12 broken fixture repositories from WP-027,
// asserting that each fails with its own distinct diagnostic code, rule slug, and clear message.
func TestVerify_TwelveBrokenFixtures(t *testing.T) {
	type brokenCase struct {
		name            string
		mutate          func(t *testing.T, repoDir, appRepoDir string)
		useAppRepo      bool
		wantCode        string
		wantRule        string
		wantMsgContains string
	}

	cases := []brokenCase{
		{
			name: "01_invalid_registry_yaml_schema",
			mutate: func(t *testing.T, repoDir, _ string) {
				writeFixtureFile(t, repoDir, "registry/team.yaml", []byte(`org_name: ""
team_domain: INVALID_DOMAIN
apple:
  teams: []
contacts: []
timestamp_url: http://insecure.example.com
unknown_extra: true
`))
			},
			wantCode:        CodeSchema,
			wantRule:        RuleSchema,
			wantMsgContains: "timestamp_url",
		},
		{
			name: "02_plaintext_pem_p8_key",
			mutate: func(t *testing.T, repoDir, _ string) {
				// Synthetic clearly-unusable dummy PEM test fixture (AGENTS.md §5).
				dummyPEM := "-----BEGIN PRIVATE KEY-----\nTEST_FIXTURE_NOT_A_REAL_KEY\n-----END PRIVATE KEY-----\n"
				writeFixtureFile(t, repoDir, "apple/asc-api-keys/TESTKEY999.p8", []byte(dummyPEM))
			},
			wantCode:        CodePlaintextKey,
			wantRule:        RulePlaintextPEM,
			wantMsgContains: "plaintext PEM",
		},
		{
			name: "03_unencrypted_jks_keystore",
			mutate: func(t *testing.T, repoDir, _ string) {
				// Synthetic JKS magic header 0xFE 0xED 0xFE 0xED + dummy padding bytes.
				dummyJKS := append([]byte{0xFE, 0xED, 0xFE, 0xED, 0x00, 0x00, 0x00, 0x02}, []byte("TEST_FIXTURE_NOT_A_REAL_JKS")...)
				writeFixtureFile(t, repoDir, "android/keystores/leaked.jks", dummyJKS)
			},
			wantCode:        CodePlaintextKey,
			wantRule:        RulePlaintextJKS,
			wantMsgContains: "Java KeyStore",
		},
		{
			name: "04_unencrypted_pkcs12_p12_pfx",
			mutate: func(t *testing.T, repoDir, _ string) {
				writeFixtureFile(t, repoDir, "windows/signing/leaked.pfx", makeSyntheticPKCS12(t))
			},
			wantCode:        CodePlaintextKey,
			wantRule:        RulePlaintextPKCS12,
			wantMsgContains: "PKCS#12",
		},
		{
			name: "05_plaintext_age_secret_key_leak",
			mutate: func(t *testing.T, repoDir, _ string) {
				// Synthetic dummy age secret key string (never a real key).
				dummyAgeSecret := "# backup note\nAGE-SECRET-KEY-1TESTFIXTURENOTAREALKEY0000000000000000000000000000000000\n"
				writeFixtureFile(t, repoDir, "keys/DO_NOT_COMMIT.txt", []byte(dummyAgeSecret))
			},
			wantCode:        CodePlaintextKey,
			wantRule:        RulePlaintextAgeKey,
			wantMsgContains: "AGE-SECRET-KEY-1",
		},
		{
			name: "06_orphan_encrypted_file_missing_from_credentials",
			mutate: func(t *testing.T, repoDir, _ string) {
				writeFixtureFile(t, repoDir, "apple/apns/ORPHAN9999.p8.sops", makeFakeSOPSJSON([]string{"data"}, defaultTestRecipients()))
			},
			wantCode:        CodeIndexMissing,
			wantRule:        RuleIndexMissing,
			wantMsgContains: "has no entry in registry/credentials.yaml",
		},
		{
			name: "07_dangling_credentials_entry_missing_file",
			mutate: func(t *testing.T, repoDir, _ string) {
				credsPath := filepath.Join(repoDir, "registry", "credentials.yaml")
				raw, err := os.ReadFile(credsPath)
				if err != nil {
					t.Fatal(err)
				}
				extra := `  - id: test-accounts/ghost-app
    kind: test-accounts
    path: test-accounts/ghost-app.sops.yaml
    owner: member:taylor
    created: "2026-01-10"
    expires: never
    rotate_every: never
    used_by: [guild-hall]
    last_rotated: "2026-01-10"
`
				writeFixtureFile(t, repoDir, "registry/credentials.yaml", append(raw, []byte(extra)...))
			},
			wantCode:        CodeIndexOrphan,
			wantRule:        RuleIndexOrphan,
			wantMsgContains: "missing file",
		},
		{
			name: "08_sops_recipients_mismatch",
			mutate: func(t *testing.T, repoDir, _ string) {
				// Encrypt match-password to only 2 of the 3 active recipients in .sops.yaml.
				writeFixtureFile(t, repoDir, "apple/match-password.sops.yaml", makeFakeSOPSYAML([]string{"MATCH_PASSWORD"}, []string{testAgeHub, testAgeRMTaylor}))
			},
			wantCode:        CodeRecipientsMismatch,
			wantRule:        RuleRecipientsMismatch,
			wantMsgContains: "do not match .sops.yaml creation rule",
		},
		{
			name: "09_expired_credential_in_credentials_yaml",
			mutate: func(t *testing.T, repoDir, _ string) {
				credsPath := filepath.Join(repoDir, "registry", "credentials.yaml")
				raw, err := os.ReadFile(credsPath)
				if err != nil {
					t.Fatal(err)
				}
				replaced := strings.Replace(string(raw), `expires: "2027-08-01"`, `expires: "2026-06-01"`, 1)
				writeFixtureFile(t, repoDir, "registry/credentials.yaml", []byte(replaced))
			},
			wantCode:        CodeExpired,
			wantRule:        RuleExpired,
			wantMsgContains: "expired on 2026-06-01",
		},
		{
			name: "10_duplicate_bundle_id_and_application_id",
			mutate: func(t *testing.T, repoDir, _ string) {
				writeFixtureFile(t, repoDir, "registry/apps/second-app.yaml", []byte(`key: second-app
display_name:
  en: Second App
  zh-Hans: 第二应用
owners:
  - member:taylor
apple:
  team_id: ABCDE12345
  bundle_ids:
    ios: com.example.guildhall
  match_types: [development, appstore]
android:
  application_id: com.example.guildhall
  upload_keystore: android/keystores/guild-hall-upload.jks.sops
versioning:
  marketing: "1.0.0"
  build_counter: second-app
environments: [dev, prod]
`))
			},
			wantCode:        CodeDuplicateID,
			wantRule:        RuleDuplicateID,
			wantMsgContains: "duplicate",
		},
		{
			name: "11_invalid_app_key_regex_and_filename_mismatch",
			mutate: func(t *testing.T, repoDir, _ string) {
				writeFixtureFile(t, repoDir, "registry/apps/Bad_Key.yaml", []byte(`key: Bad_Key
display_name:
  en: Bad Key
  zh-Hans: 错误标识
owners:
  - member:taylor
windows:
  identity_name: Example.BadKey
  distribution: sideload
versioning:
  marketing: "1.0.0"
  build_counter: guild-hall
environments: [dev]
`))
			},
			wantCode:        CodeBadKey,
			wantRule:        RuleBadKey,
			wantMsgContains: "does not match required",
		},
		{
			name:       "12_app_repo_crosscheck_mismatch",
			useAppRepo: true,
			mutate: func(t *testing.T, _, appRepoDir string) {
				// Tamper with Xcode bundle ID, entitlements, and Gradle applicationId.
				writeFixtureFile(t, appRepoDir, "apple/GuildHall.xcodeproj/project.pbxproj", []byte(`{
	buildSettings = {
		DEVELOPMENT_TEAM = ABCDE12345;
		PRODUCT_BUNDLE_IDENTIFIER = com.rogue.hijacked;
	};
}`))
				writeFixtureFile(t, appRepoDir, "apple/GuildHall/GuildHall.entitlements", []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>com.apple.developer.healthkit</key><true/>
</dict></plist>
`))
				writeFixtureFile(t, appRepoDir, "android/app/build.gradle.kts", []byte(`android {
    defaultConfig {
        applicationId = "com.rogue.android"
    }
}
`))
			},
			wantCode:        CodeAppRepoMismatch,
			wantRule:        RuleAppRepoMismatch,
			wantMsgContains: "does not match",
		},
	}

	seenRules := make(map[string]string, len(cases))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := buildGoodDevinfoFixture(t)
			appRepoDir := ""
			if tc.useAppRepo {
				appRepoDir = buildGoodAppRepoFixture(t)
			}
			tc.mutate(t, repoDir, appRepoDir)

			report, err := Verify(context.Background(), VerifyOptions{
				RepoDir:    repoDir,
				AppRepoDir: appRepoDir,
				Now:        testNow,
			})
			if err != nil {
				t.Fatalf("Verify returned unexpected error: %v", err)
			}
			if report.OK {
				t.Fatalf("expected broken fixture %s to fail Verify, but OK=true", tc.name)
			}

			found := false
			for _, f := range report.Findings {
				if f.Code == tc.wantCode && f.Rule == tc.wantRule && strings.Contains(f.Message, tc.wantMsgContains) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected finding (code=%s, rule=%s, msg~=%q), got findings: %+v",
					tc.wantCode, tc.wantRule, tc.wantMsgContains, report.Findings)
			}
			if prev, dup := seenRules[tc.wantRule]; dup {
				t.Fatalf("broken fixture %s shares rule %q with %s; each of the 12 fixtures must have a distinct rule", tc.name, tc.wantRule, prev)
			}
			seenRules[tc.wantRule] = tc.name
		})
	}
}

func TestVerify_AdditionalRules(t *testing.T) {
	t.Run("DV010_unencrypted_file_in_secret_prefix", func(t *testing.T) {
		repoDir := buildGoodDevinfoFixture(t)
		writeFixtureFile(t, repoDir, "apple/unencrypted-notes.txt", []byte("not encrypted"))

		rep, err := Verify(context.Background(), VerifyOptions{RepoDir: repoDir, Now: testNow})
		if err != nil {
			t.Fatal(err)
		}
		assertHasFinding(t, rep, CodeNotEncrypted, RuleNotEncrypted)
	})

	t.Run("DV030_sops_yaml_out_of_sync_with_recipients_yaml", func(t *testing.T) {
		repoDir := buildGoodDevinfoFixture(t)
		writeFixtureFile(t, repoDir, ".sops.yaml", []byte(fmt.Sprintf(`creation_rules:
  - path_regex: '^(apple|android|windows|test-accounts)/.*\.sops(\.ya?ml|\.json)?$'
    age: "%s,%s"
`, testAgeHub, testAgeRMTaylor)))

		rep, err := Verify(context.Background(), VerifyOptions{RepoDir: repoDir, Now: testNow})
		if err != nil {
			t.Fatal(err)
		}
		assertHasFinding(t, rep, CodeRecipientsMismatch, RuleRecipientsMismatch)
	})

	t.Run("DV011_sops_plaintext_leaf", func(t *testing.T) {
		repoDir := buildGoodDevinfoFixture(t)
		raw := string(makeFakeSOPSYAML([]string{"MATCH_PASSWORD"}, defaultTestRecipients()))
		tampered := strings.Replace(raw, "ENC[AES256_GCM,data:TEST_CIPHERTEXT_NOT_REAL,iv:TESTIV1234567890,tag:TESTTAG12345678901234,type:str]", "unencrypted-password-value", 1)
		writeFixtureFile(t, repoDir, "apple/match-password.sops.yaml", []byte(tampered))

		report, err := Verify(context.Background(), VerifyOptions{RepoDir: repoDir, Now: testNow})
		if err != nil {
			t.Fatal(err)
		}
		assertHasFinding(t, report, CodePlaintextValue, RulePlaintextValue)
		// Never leak plaintext values in finding messages!
		for _, f := range report.Findings {
			if strings.Contains(f.Message, "unencrypted-password-value") {
				t.Fatalf("finding message leaked plaintext secret value: %s", f.Message)
			}
		}
	})

	t.Run("DV013_match_plaintext", func(t *testing.T) {
		repoDir := buildGoodDevinfoFixture(t)
		writeFixtureFile(t, repoDir, "match/ABCDE12345/profiles/appstore/plain.mobileprovision", []byte("<?xml version=\"1.0\"?><plist></plist>"))

		report, err := Verify(context.Background(), VerifyOptions{
			RepoDir:     repoDir,
			MatchBranch: "match/ABCDE12345",
			Now:         testNow,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertHasFinding(t, report, CodeMatchPlaintext, RuleMatchPlaintext)
	})

	t.Run("DV041_expiring_warning_and_strict", func(t *testing.T) {
		repoDir := buildGoodDevinfoFixture(t)
		credsPath := filepath.Join(repoDir, "registry", "credentials.yaml")
		raw, _ := os.ReadFile(credsPath)
		// 10 days from testNow (2026-12-13) -> 2026-12-23
		writeFixtureFile(t, repoDir, "registry/credentials.yaml", []byte(strings.Replace(string(raw), `expires: "2027-08-01"`, `expires: "2026-12-23"`, 1)))

		// Non-strict: OK=true with 1 warning
		rep, err := Verify(context.Background(), VerifyOptions{RepoDir: repoDir, Now: testNow, WarnDays: 30})
		if err != nil {
			t.Fatal(err)
		}
		if !rep.OK || rep.Summary.Warnings == 0 {
			t.Fatalf("expected non-strict OK=true with warning, got OK=%v summary=%+v", rep.OK, rep.Summary)
		}
		assertHasFinding(t, rep, CodeExpiring, RuleExpiring)

		// Strict: OK=false
		repStrict, err := Verify(context.Background(), VerifyOptions{RepoDir: repoDir, Now: testNow, WarnDays: 30, Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		if repStrict.OK {
			t.Fatalf("expected strict Verify to fail on expiring warning")
		}
	})

	t.Run("V6_windows_self_signed_test_and_local_pfx", func(t *testing.T) {
		repoDir := buildGoodDevinfoFixture(t)
		// Add an expired self-signed test cert: under V6 rule, it MUST remain informational and NOT fail Verify!
		writeFixtureFile(t, repoDir, "windows/signing/self-signed-test-2026.pfx.sops", makeFakeSOPSJSON([]string{"data"}, defaultTestRecipients()))
		credsPath := filepath.Join(repoDir, "registry", "credentials.yaml")
		raw, _ := os.ReadFile(credsPath)
		extra := `  - id: windows/signing/self-signed-test-2026
    kind: windows-test-pfx
    path: windows/signing/self-signed-test-2026.pfx.sops
    owner: member:taylor
    created: "2025-12-01"
    expires: "2026-12-01"
    rotate_every: 365d
    used_by: [guild-hall]
    last_rotated: "2025-12-01"
`
		writeFixtureFile(t, repoDir, "registry/credentials.yaml", append(raw, []byte(extra)...))

		rep, err := Verify(context.Background(), VerifyOptions{
			RepoDir:         repoDir,
			WindowsProvider: WindowsProviderSelfSignedTest,
			Strict:          true,
			Now:             testNow,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !rep.OK {
			t.Fatalf("expected V6 self_signed_test with expired test cert to pass Verify as info only, got %+v", rep.Findings)
		}
		if rep.Summary.Info == 0 {
			t.Fatalf("expected informational finding for self_signed_test cert")
		}

		// Switching to local_pfx when app has no signing_cert MUST fail with DV061.
		repPFX, err := Verify(context.Background(), VerifyOptions{
			RepoDir:         repoDir,
			WindowsProvider: WindowsProviderLocalPFX,
			Now:             testNow,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertHasFinding(t, repPFX, CodeWindowsCertMissing, RuleWindowsCertMissing)
	})

	t.Run("DV051_filename_key_mismatch", func(t *testing.T) {
		repoDir := buildGoodDevinfoFixture(t)
		writeFixtureFile(t, repoDir, "registry/apps/wrong-file.yaml", []byte(`key: actual-key
display_name:
  en: Actual
  zh-Hans: 实际
owners: [member:taylor]
windows:
  identity_name: Example.Actual
  distribution: sideload
versioning:
  marketing: "1.0.0"
  build_counter: actual-key
environments: [dev]
`))
		rep, err := Verify(context.Background(), VerifyOptions{RepoDir: repoDir, Now: testNow})
		if err != nil {
			t.Fatal(err)
		}
		assertHasFinding(t, rep, CodeBadKey, RuleBadKey)
	})

	t.Run("DV060_missing_ref", func(t *testing.T) {
		repoDir := buildGoodDevinfoFixture(t)
		appPath := filepath.Join(repoDir, "registry", "apps", "guild-hall.yaml")
		raw, _ := os.ReadFile(appPath)
		writeFixtureFile(t, repoDir, "registry/apps/guild-hall.yaml", []byte(strings.Replace(string(raw), "team_id: ABCDE12345", "team_id: ZZZZZ99999", 1)))
		rep, err := Verify(context.Background(), VerifyOptions{RepoDir: repoDir, Now: testNow})
		if err != nil {
			t.Fatal(err)
		}
		assertHasFinding(t, rep, CodeMissingRef, RuleMissingRef)
	})

	t.Run("DV070_device_cap_101", func(t *testing.T) {
		repoDir := buildGoodDevinfoFixture(t)
		var b strings.Builder
		b.WriteString("membership_year_start: \"2026-07-01\"\ndevices:\n")
		for i := 0; i < 101; i++ {
			fmt.Fprintf(&b, "  - udid: 00008130-%016X\n    model: iPhone17,1\n    type: iphone\n    name: Device %d\n    owner: member:taylor\n    added: \"2026-08-01\"\n", i+1, i+1)
		}
		writeFixtureFile(t, repoDir, "registry/devices/apple-devices.yaml", []byte(b.String()))
		rep, err := Verify(context.Background(), VerifyOptions{RepoDir: repoDir, Now: testNow})
		if err != nil {
			t.Fatal(err)
		}
		assertHasFinding(t, rep, CodeDevice, RuleDevice)
	})

	t.Run("DV080_app_repo_guild_yaml_mismatch_and_forbidden_file", func(t *testing.T) {
		repoDir := buildGoodDevinfoFixture(t)
		appRepoDir := buildGoodAppRepoFixture(t)
		writeFixtureFile(t, appRepoDir, "android/app/google-services.json", []byte(`{"project_info":{}}`))

		rep, err := Verify(context.Background(), VerifyOptions{
			RepoDir:    repoDir,
			AppRepoDir: appRepoDir,
			AppKey:     "other-app",
			Now:        testNow,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertHasFinding(t, rep, CodeAppRepoMismatch, RuleAppRepoMismatch)
		foundForbidden := false
		foundKeyMismatch := false
		for _, f := range rep.Findings {
			if strings.Contains(f.Message, "forbidden identity/signing file") {
				foundForbidden = true
			}
			if strings.Contains(f.Message, `expected "other-app"`) {
				foundKeyMismatch = true
			}
		}
		if !foundForbidden || !foundKeyMismatch {
			t.Fatalf("expected both forbidden file and key mismatch findings, got %+v", rep.Findings)
		}
	})

	t.Run("DV080_app_repo_info_plist_and_msix_mismatch", func(t *testing.T) {
		repoDir := buildGoodDevinfoFixture(t)
		appRepoDir := buildGoodAppRepoFixture(t)
		writeFixtureFile(t, appRepoDir, "apple/GuildHall/Info.plist", []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>com.rogue.plist</string>
</dict></plist>
`))
		writeFixtureFile(t, appRepoDir, "windows/Package.appxmanifest", []byte(`<Package><Identity Name="Rogue.App" /></Package>`))

		rep, err := Verify(context.Background(), VerifyOptions{
			RepoDir:    repoDir,
			AppRepoDir: appRepoDir,
			Now:        testNow,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertHasFinding(t, rep, CodeAppRepoMismatch, RuleAppRepoMismatch)
		var sawPlist, sawMSIX bool
		for _, f := range rep.Findings {
			if strings.Contains(f.Message, "com.rogue.plist") {
				sawPlist = true
			}
			if strings.Contains(f.Message, "Rogue.App") {
				sawMSIX = true
			}
		}
		if !sawPlist || !sawMSIX {
			t.Fatalf("expected both Info.plist and MSIX mismatch findings, got %+v", rep.Findings)
		}
	})

	t.Run("ScanRange_catches_deleted_secret_in_git_history", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Fatalf("git not available in PATH: %v", err)
		}
		repoDir := buildGoodDevinfoFixture(t)
		runGit := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = repoDir
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=Test",
				"GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=Test",
				"GIT_COMMITTER_EMAIL=test@example.com",
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, out)
			}
		}
		runGit("init", "-b", "main")
		runGit("add", ".")
		runGit("commit", "-m", "base clean commit")
		// Commit 2: accidentally add synthetic dummy PEM key
		dummyPEM := "-----BEGIN PRIVATE KEY-----\nTEST_HISTORY_LEAK_NOT_REAL\n-----END PRIVATE KEY-----\n"
		writeFixtureFile(t, repoDir, "tmp-leak.p8", []byte(dummyPEM))
		runGit("add", "tmp-leak.p8")
		runGit("commit", "-m", "accidental leak")
		// Commit 3: delete the leaked file (working tree looks clean again!)
		runGit("rm", "tmp-leak.p8")
		runGit("commit", "-m", "remove leak")

		// Working tree alone passes, but --scan-range HEAD~2..HEAD catches the deleted leak!
		rep, err := Verify(context.Background(), VerifyOptions{
			RepoDir:   repoDir,
			ScanRange: "HEAD~2..HEAD",
			Now:       testNow,
		})
		if err != nil {
			t.Fatalf("Verify with ScanRange failed: %v", err)
		}
		assertHasFinding(t, rep, CodePlaintextKey, RulePlaintextPEM)
	})
}

func assertHasFinding(t *testing.T, report *VerifyReport, code, rule string) {
	t.Helper()
	if report == nil {
		t.Fatalf("report is nil")
	}
	for _, f := range report.Findings {
		if f.Code == code && f.Rule == rule {
			return
		}
	}
	t.Fatalf("expected finding (code=%s, rule=%s), got %+v", code, rule, report.Findings)
}
