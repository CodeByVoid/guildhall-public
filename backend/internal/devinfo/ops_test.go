package devinfo

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestInitRepoAndCodeowners(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "guild-devinfo")
	files, err := InitRepo(InitOptions{
		OutDir:      outDir,
		Org:         "ExampleOrg",
		TeamDomain:  "example.com",
		OwnerMember: "member:taylor",
		Now:         testNow,
	})
	if err != nil {
		t.Fatalf("InitRepo: %v", err)
	}
	if len(files) < len(SchemaNames)+10 {
		t.Fatalf("expected at least %d scaffolded files, got %d", len(SchemaNames)+10, len(files))
	}
	for _, sName := range SchemaNames {
		if _, err := os.Stat(filepath.Join(outDir, "schema", sName)); err != nil {
			t.Fatalf("missing scaffolded schema %s: %v", sName, err)
		}
	}

	// Render personal-handle CODEOWNERS and verify --check passes.
	changed, err := CodeownersRender(outDir, CodeownersOptions{
		ReleaseManagers: []string{"alice", "@bob"},
		Owners:          []string{"@taylor"},
	})
	if err != nil || !changed {
		t.Fatalf("CodeownersRender personal mode: changed=%v err=%v", changed, err)
	}
	if _, err := CodeownersRender(outDir, CodeownersOptions{
		ReleaseManagers: []string{"@alice", "@bob"},
		Owners:          []string{"@taylor"},
		CheckOnly:       true,
	}); err != nil {
		t.Fatalf("CodeownersRender --check failed: %v", err)
	}
	raw, _ := os.ReadFile(filepath.Join(outDir, "CODEOWNERS"))
	if !strings.Contains(string(raw), "@alice @bob") || !strings.Contains(string(raw), "/keys/                @taylor") {
		t.Fatalf("unexpected CODEOWNERS content:\n%s", raw)
	}
}

func TestAppNewAndAppSync(t *testing.T) {
	repoDir := buildGoodDevinfoFixture(t)

	app, rel, err := AppNew(repoDir, "sample-client", AppNewOptions{
		DisplayEN:     "Sample Client",
		DisplayZhHans: "示例客户端",
		Platforms:     []string{"ios", "android", "windows"},
		Owners:        []string{"member:taylor"},
		Marketing:     "2.1.0",
	})
	if err != nil {
		t.Fatalf("AppNew: %v", err)
	}
	if rel != "registry/apps/sample-client.yaml" {
		t.Fatalf("rel = %q", rel)
	}
	if app.Apple == nil || app.Apple.BundleIDs["ios"] != "com.example.sampleclient" || app.Apple.TeamID != "ABCDE12345" {
		t.Fatalf("unexpected apple section: %+v", app.Apple)
	}
	if app.Android == nil || app.Android.ApplicationID != "com.example.sampleclient" {
		t.Fatalf("unexpected android section: %+v", app.Android)
	}
	if app.Windows == nil || app.Windows.IdentityName != "ExampleCorp.SampleClient" {
		t.Fatalf("unexpected windows section: %+v", app.Windows)
	}

	// Duplicate AppNew must fail with ExitPolicyRefused.
	if _, _, err := AppNew(repoDir, "sample-client", AppNewOptions{Owners: []string{"member:taylor"}}); ExitCodeOf(err) != ExitPolicyRefused {
		t.Fatalf("expected ExitPolicyRefused for duplicate app, got %v (code %d)", err, ExitCodeOf(err))
	}

	// AppSync into a fresh app repo + --check verification.
	appRepoDir := t.TempDir()
	writeFixtureFile(t, appRepoDir, "guild.yaml", []byte("schema: 1\ndevinfo:\n  app: sample-client\n"))

	syncRes, err := AppSync(repoDir, appRepoDir, "", false)
	if err != nil {
		t.Fatalf("AppSync: %v", err)
	}
	if len(syncRes.Files) != 2 || len(syncRes.Changed) != 2 {
		t.Fatalf("unexpected syncRes: %+v", syncRes)
	}
	if _, err := AppSync(repoDir, appRepoDir, "", true); err != nil {
		t.Fatalf("AppSync --check after sync failed: %v", err)
	}
	// Mutating generated file causes --check to exit with ExitFindings.
	writeFixtureFile(t, appRepoDir, "android/app/guild-identity.gradle.kts", []byte("// tampered\n"))
	if _, err := AppSync(repoDir, appRepoDir, "", true); ExitCodeOf(err) != ExitFindings {
		t.Fatalf("expected ExitFindings on drifted app sync check, got %v", err)
	}
}

func TestDeviceAddAndRemove(t *testing.T) {
	repoDir := buildGoodDevinfoFixture(t)

	const udid = "00008130-AABBCCDDEEFF0011"
	added, err := DeviceAdd(repoDir, DeviceAddOptions{
		UDID:  udid,
		Model: "iPad16,3",
		Type:  "ipad",
		Name:  "Lin iPad Pro",
		Owner: "member:lin",
		Now:   testNow,
	})
	if err != nil {
		t.Fatalf("DeviceAdd: %v", err)
	}
	if added.Added != "2026-12-13" {
		t.Fatalf("added date = %q, want 2026-12-13", added.Added)
	}

	// Duplicate active UDID must be refused (exit 7).
	if _, err := DeviceAdd(repoDir, DeviceAddOptions{
		UDID:  udid,
		Model: "iPad16,3",
		Type:  "ipad",
		Name:  "Duplicate",
		Owner: "member:lin",
		Now:   testNow,
	}); ExitCodeOf(err) != ExitPolicyRefused {
		t.Fatalf("expected ExitPolicyRefused on duplicate UDID, got %v", err)
	}

	// Soft-remove sets removed date while preserving history.
	rem, err := DeviceRemove(repoDir, DeviceRemoveOptions{UDID: udid, Now: testNow})
	if err != nil {
		t.Fatalf("DeviceRemove: %v", err)
	}
	if rem.Removed != "2026-12-13" {
		t.Fatalf("removed date = %q, want 2026-12-13", rem.Removed)
	}

	// Repo still passes Verify cleanly!
	rep, err := Verify(context.Background(), VerifyOptions{RepoDir: repoDir, Now: testNow, Strict: true})
	if err != nil || !rep.OK {
		t.Fatalf("Verify after DeviceAdd/Remove failed: err=%v findings=%+v", err, rep.Findings)
	}

	// Verify 100-per-type cap enforcement in DeviceAdd.
	var b strings.Builder
	b.WriteString("membership_year_start: \"2026-07-01\"\ndevices:\n")
	for i := 0; i < 100; i++ {
		b.WriteString("  - udid: 00008130-" + strings.ToUpper(padHex16(i+1)) + "\n")
		b.WriteString("    model: iPhone17,1\n    type: iphone\n    name: Phone\n    owner: member:taylor\n    added: \"2026-08-01\"\n")
	}
	writeFixtureFile(t, repoDir, "registry/devices/apple-devices.yaml", []byte(b.String()))
	if _, err := DeviceAdd(repoDir, DeviceAddOptions{
		UDID:  "00008130-FFFFFFFFFFFFFFFF",
		Model: "iPhone17,1",
		Type:  "iphone",
		Name:  "101st Phone",
		Owner: "member:taylor",
		Now:   testNow,
	}); ExitCodeOf(err) != ExitPolicyRefused {
		t.Fatalf("expected ExitPolicyRefused at 101st device, got %v (code %d)", err, ExitCodeOf(err))
	}
}

func padHex16(n int) string {
	s := strings.ToUpper(strings.TrimPrefix("0000000000000000", ""))
	hex := []byte(s)
	const digits = "0123456789ABCDEF"
	for i := 15; i >= 0 && n > 0; i-- {
		hex[i] = digits[n%16]
		n /= 16
	}
	return string(hex)
}

func TestSecretAddAndRotate_Hermetic(t *testing.T) {
	repoDir := buildGoodDevinfoFixture(t)
	runner := &fakeSOPSRunner{}

	// Add a new secret via stdin + yaml-key.
	entry, err := SecretAdd(context.Background(), SecretAddOptions{
		RepoDir:     repoDir,
		Path:        "apple/apns/NEWKEY1234.p8.sops",
		Kind:        "apns-key",
		InputBytes:  []byte("DUMMY_TEST_INPUT_BYTES"),
		Owner:       "member:taylor",
		Expires:     "2027-12-01",
		RotateEvery: "180d",
		UsedBy:      []string{"guild-hall"},
		Now:         testNow,
		Runner:      runner,
	})
	if err != nil {
		t.Fatalf("SecretAdd: %v", err)
	}
	if entry.ID != "apple/apns/newkey1234" || entry.Path != "apple/apns/NEWKEY1234.p8.sops" {
		t.Fatalf("unexpected entry: %+v", entry)
	}
	if len(runner.calls) != 1 || runner.calls[0][0] != "sops" {
		t.Fatalf("expected 1 sops call, got %+v", runner.calls)
	}
	// Verify plaintext was never placed in argv!
	for _, arg := range runner.calls[0] {
		if strings.Contains(arg, "DUMMY_TEST_INPUT_BYTES") {
			t.Fatalf("secret input leaked into argv: %v", runner.calls[0])
		}
	}

	// Resulting repo MUST pass Verify cleanly.
	rep, err := Verify(context.Background(), VerifyOptions{RepoDir: repoDir, Now: testNow, Strict: true})
	if err != nil || !rep.OK {
		t.Fatalf("Verify after SecretAdd failed: err=%v findings=%+v", err, rep.Findings)
	}

	// Duplicate SecretAdd must fail with ExitPolicyRefused.
	if _, err := SecretAdd(context.Background(), SecretAddOptions{
		RepoDir:     repoDir,
		Path:        "apple/apns/NEWKEY1234.p8.sops",
		Kind:        "apns-key",
		InputBytes:  []byte("DUMMY_2"),
		Owner:       "member:taylor",
		Expires:     "never",
		RotateEvery: "never",
		UsedBy:      []string{"guild-hall"},
		Now:         testNow,
		Runner:      runner,
	}); ExitCodeOf(err) != ExitPolicyRefused {
		t.Fatalf("expected ExitPolicyRefused on duplicate SecretAdd, got %v", err)
	}

	// Rotate the secret with a new expiry and later clock.
	later := testNow.AddDate(0, 1, 0)
	rotated, err := SecretRotate(context.Background(), SecretRotateOptions{
		RepoDir:    repoDir,
		Target:     entry.ID,
		InputBytes: []byte("DUMMY_ROTATED_BYTES"),
		Expires:    "2028-01-15",
		Now:        later,
		Runner:     runner,
	})
	if err != nil {
		t.Fatalf("SecretRotate: %v", err)
	}
	if rotated.LastRotated != "2027-01-13" || rotated.Expires != "2028-01-15" {
		t.Fatalf("unexpected rotated entry: %+v", rotated)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("expected 2 total sops calls, got %d", len(runner.calls))
	}

	rep2, err := Verify(context.Background(), VerifyOptions{RepoDir: repoDir, Now: later, Strict: true})
	if err != nil || !rep2.OK {
		t.Fatalf("Verify after SecretRotate failed: err=%v findings=%+v", err, rep2.Findings)
	}

	// Also verify SecretAdd from an on-disk --file path.
	inputPath := filepath.Join(t.TempDir(), "dummy-firebase.json")
	if err := os.WriteFile(inputPath, []byte(`{"project_info":{"project_id":"demo"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fbEntry, err := SecretAdd(context.Background(), SecretAddOptions{
		RepoDir:     repoDir,
		ID:          "android/firebase/guild-hall-prod",
		Kind:        "firebase-config",
		InputFile:   inputPath,
		Owner:       "member:taylor",
		Expires:     "never",
		RotateEvery: "never",
		UsedBy:      []string{"guild-hall"},
		Now:         later,
		Runner:      runner,
	})
	if err != nil {
		t.Fatalf("SecretAdd from --file: %v", err)
	}
	if fbEntry.Path != "android/firebase/guild-hall-prod.sops.json" {
		t.Fatalf("derived path = %q, want android/firebase/guild-hall-prod.sops.json", fbEntry.Path)
	}
}

func TestRecipientsListUpdateAndUpdateKeys(t *testing.T) {
	repoDir := buildGoodDevinfoFixture(t)
	runner := &fakeSOPSRunner{}

	// 1. RecipientsList --files inspects SOPS metadata without decryption.
	list, err := RecipientsList(repoDir, true)
	if err != nil {
		t.Fatalf("RecipientsList: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("expected 3 recipients, got %d", len(list))
	}
	if len(list[0].Files) != 7 {
		t.Fatalf("expected hub recipient to decrypt 7 SOPS files, got %d: %v", len(list[0].Files), list[0].Files)
	}

	// 2. RecipientsUpdate: add a new release manager and remove rm-taylor.
	res, err := RecipientsUpdate(context.Background(), RecipientsUpdateOptions{
		RepoDir: repoDir,
		Add: []RecipientEntry{{
			Name:   "rm-lin",
			Age:    testAgeExtraRM,
			Role:   "release_manager",
			Member: "member:lin",
		}},
		Remove: []string{"rm-taylor"},
		Now:    testNow,
		Runner: runner,
	})
	if err != nil {
		t.Fatalf("RecipientsUpdate: %v", err)
	}
	if !slices.Equal(res.Added, []string{"rm-lin"}) || !slices.Equal(res.Removed, []string{"rm-taylor"}) {
		t.Fatalf("unexpected update result: %+v", res)
	}
	// Rotation list MUST list all 7 files rm-taylor could previously decrypt!
	if len(res.RotationList["rm-taylor"]) != 7 {
		t.Fatalf("expected 7 files in rotation list for rm-taylor, got %d: %v", len(res.RotationList["rm-taylor"]), res.RotationList["rm-taylor"])
	}
	if len(runner.calls) != 7 {
		t.Fatalf("expected 7 sops updatekeys calls, got %d", len(runner.calls))
	}

	// Repo MUST pass Verify cleanly with updated recipients!
	rep, err := Verify(context.Background(), VerifyOptions{RepoDir: repoDir, Now: testNow, Strict: true})
	if err != nil || !rep.OK {
		t.Fatalf("Verify after RecipientsUpdate failed: err=%v findings=%+v", err, rep.Findings)
	}
}

func TestExpiriesClassificationAndV6WindowsInfo(t *testing.T) {
	repoDir := buildGoodDevinfoFixture(t)
	writeFixtureFile(t, repoDir, "registry/credentials.yaml", []byte(`secrets:
  - id: test/expired
    kind: test-accounts
    path: test-accounts/guild-hall.sops.yaml
    owner: member:taylor
    created: "2025-01-01"
    expires: "2026-12-10"
    rotate_every: 180d
    used_by: [guild-hall]
    last_rotated: "2025-01-01"
  - id: test/in-5d
    kind: apple-cert
    path: match/ABCDE12345
    owner: member:taylor
    created: "2026-01-01"
    expires: "2026-12-18"
    rotate_every: 365d
    used_by: [guild-hall]
    last_rotated: "2026-01-01"
  - id: test/in-12d
    kind: apple-cert
    path: match/ABCDE12345
    owner: member:taylor
    created: "2026-01-01"
    expires: "2026-12-25"
    rotate_every: 365d
    used_by: [guild-hall]
    last_rotated: "2026-01-01"
  - id: test/in-25d
    kind: apple-cert
    path: match/ABCDE12345
    owner: member:taylor
    created: "2026-01-01"
    expires: "2027-01-07"
    rotate_every: 365d
    used_by: [guild-hall]
    last_rotated: "2026-01-01"
  - id: test/in-50d
    kind: apple-cert
    path: match/ABCDE12345
    owner: member:taylor
    created: "2026-01-01"
    expires: "2027-02-01"
    rotate_every: 365d
    used_by: [guild-hall]
    last_rotated: "2026-01-01"
  - id: test/in-120d
    kind: apple-cert
    path: match/ABCDE12345
    owner: member:taylor
    created: "2026-01-01"
    expires: "2027-04-12"
    rotate_every: 365d
    used_by: [guild-hall]
    last_rotated: "2026-01-01"
  - id: test/never
    kind: match-password
    path: apple/match-password.sops.yaml
    owner: member:taylor
    created: "2026-01-01"
    expires: never
    rotate_every: 365d
    used_by: ["*"]
    last_rotated: "2026-01-01"
`))

	rep, err := Expiries(repoDir, ExpiriesOptions{
		Now:             testNow,
		WindowsProvider: WindowsProviderNone,
	})
	if err != nil {
		t.Fatalf("Expiries: %v", err)
	}
	gotStatus := make(map[string]string, len(rep.Items))
	for _, it := range rep.Items {
		gotStatus[it.ID] = it.Status
	}
	want := map[string]string{
		"test/expired":               ExpiryStatusExpired,
		"test/in-5d":                 ExpiryStatus7d,
		"test/in-12d":                ExpiryStatus14d,
		"test/in-25d":                ExpiryStatus30d,
		"test/in-50d":                ExpiryStatus60d,
		"test/in-120d":               ExpiryStatusOK,
		"test/never":                 ExpiryStatusNever,
		"windows/signing/production": ExpiryStatusNoProductionCert,
	}
	for id, w := range want {
		if gotStatus[id] != w {
			t.Errorf("status[%s] = %q, want %q", id, gotStatus[id], w)
		}
	}

	// FailWithinDays triggers ExitExpiringWithin (10).
	if _, err := Expiries(repoDir, ExpiriesOptions{Now: testNow, FailWithinDays: 14}); ExitCodeOf(err) != ExitExpiringWithin {
		t.Fatalf("expected ExitExpiringWithin (10), got %v (code %d)", err, ExitCodeOf(err))
	}
}

func TestCheckLocalSecretPolicy(t *testing.T) {
	if err := CheckLocalSecretPolicy(func(string) string { return "" }, "taylor"); err != nil {
		t.Fatalf("expected normal user without hub env to pass, got %v", err)
	}
	if err := CheckLocalSecretPolicy(func(k string) string {
		if k == "GUILDHALL_TURN_TOKEN" {
			return "tok_123"
		}
		return ""
	}, "taylor"); ExitCodeOf(err) != ExitPolicyRefused {
		t.Fatalf("expected ExitPolicyRefused when GUILDHALL_TURN_TOKEN is set, got %v", err)
	}
	if err := CheckLocalSecretPolicy(func(string) string { return "" }, "guildhall"); ExitCodeOf(err) != ExitPolicyRefused {
		t.Fatalf("expected ExitPolicyRefused for user guildhall, got %v", err)
	}
	if err := CheckLocalSecretPolicy(func(string) string { return "" }, "guildsign"); ExitCodeOf(err) != ExitPolicyRefused {
		t.Fatalf("expected ExitPolicyRefused for user guildsign, got %v", err)
	}
}
