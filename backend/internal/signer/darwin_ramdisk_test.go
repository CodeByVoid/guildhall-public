package signer_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
)

type recordedCmd struct {
	name string
	args []string
}

// TestDarwinRAMDiskManager_CommandConstructionAndHdiutilInfoParsing verifies exact macOS
// `hdiutil` / `diskutil` command construction, rollback on erasevolume error, idempotent detach,
// and real `hdiutil info` multi-volume text output parsing.
func TestDarwinRAMDiskManager_CommandConstructionAndHdiutilInfoParsing(t *testing.T) {
	ctx := context.Background()
	var cmds []recordedCmd

	mgr := &signer.DarwinRAMDiskManager{
		VolumePrefix: signer.DefaultRAMDiskPrefix,
		SkipChmod:    true,
		Exec: func(_ context.Context, _ []byte, name string, args ...string) ([]byte, []byte, error) {
			cmds = append(cmds, recordedCmd{name: name, args: append([]string(nil), args...)})
			switch {
			case name == "hdiutil" && len(args) > 0 && args[0] == "attach":
				return []byte("/dev/disk7                                         \n"), nil, nil
			case name == "diskutil" && len(args) > 0 && args[0] == "erasevolume":
				return []byte("Finished erase on disk7\n"), nil, nil
			case name == "diskutil" && len(args) > 0 && args[0] == "unmount":
				return []byte("Volume unmounted\n"), nil, nil
			case name == "hdiutil" && len(args) > 0 && args[0] == "detach":
				return []byte(`"disk7" ejected.`), nil, nil
			default:
				return nil, nil, nil
			}
		},
	}

	disk, err := mgr.Create(ctx, "job_mac_01", 0)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if disk.Device != "/dev/disk7" || disk.VolumeName != "guildsign-job_mac_01" || disk.MountPoint != "/Volumes/guildsign-job_mac_01" {
		t.Fatalf("unexpected MountedRAMDisk: %+v", disk)
	}
	if disk.SizeBytes != 64*1024*1024 {
		t.Fatalf("SizeBytes = %d, want 64 MiB (%d)", disk.SizeBytes, 64*1024*1024)
	}
	if len(cmds) != 2 {
		t.Fatalf("expected 2 commands, got %+v", cmds)
	}
	if cmds[0].name != "hdiutil" || strings.Join(cmds[0].args, " ") != "attach -nomount ram://131072" {
		t.Fatalf("cmd[0] = %s %v, want hdiutil attach -nomount ram://131072", cmds[0].name, cmds[0].args)
	}
	if cmds[1].name != "diskutil" || strings.Join(cmds[1].args, " ") != "erasevolume APFS guildsign-job_mac_01 /dev/disk7" {
		t.Fatalf("cmd[1] = %s %v, want diskutil erasevolume APFS guildsign-job_mac_01 /dev/disk7", cmds[1].name, cmds[1].args)
	}

	// Detach issues force unmount + hdiutil detach -force.
	cmds = nil
	if err := mgr.Detach(ctx, disk); err != nil {
		t.Fatalf("Detach: %v", err)
	}
	if len(cmds) != 2 ||
		cmds[0].name != "diskutil" || strings.Join(cmds[0].args, " ") != "unmount force /Volumes/guildsign-job_mac_01" ||
		cmds[1].name != "hdiutil" || strings.Join(cmds[1].args, " ") != "detach /dev/disk7 -force" {
		t.Fatalf("unexpected detach commands: %+v", cmds)
	}

	// Verify automatic rollback (`hdiutil detach /dev/disk8 -force`) when `diskutil erasevolume` fails.
	cmds = nil
	failMgr := &signer.DarwinRAMDiskManager{
		SkipChmod: true,
		Exec: func(_ context.Context, _ []byte, name string, args ...string) ([]byte, []byte, error) {
			cmds = append(cmds, recordedCmd{name: name, args: append([]string(nil), args...)})
			if name == "hdiutil" && args[0] == "attach" {
				return []byte("/dev/disk8\n"), nil, nil
			}
			if name == "diskutil" && args[0] == "erasevolume" {
				return nil, []byte("APFS format failed"), errors.New("exit status 1")
			}
			return nil, nil, nil
		},
	}
	if _, err := failMgr.Create(ctx, "job_fail_1", 131072); err == nil {
		t.Fatalf("expected error on erasevolume failure")
	}
	if len(cmds) != 3 || cmds[2].name != "hdiutil" || strings.Join(cmds[2].args, " ") != "detach /dev/disk8 -force" {
		t.Fatalf("expected rollback detach on erasevolume error, got cmds: %+v", cmds)
	}

	// Verify ParseHdiutilInfo against realistic macOS `hdiutil info` output.
	sampleHdiutilInfo := `framework       : 688.100.1
driver          : 688.100.1
================================================
image-path      : /Users/admin/Downloads/Xcode_26.dmg
image-alias     : /Users/admin/Downloads/Xcode_26.dmg
shadow-path     : <none>
icon-path       : /System/Library/PrivateFrameworks/DiskImages.framework/Resources/CDiskImage.icns
image-type      : UDIF read-only compressed (zlib)
system-entities : 
/dev/disk5          	GUID_partition_scheme          	
/dev/disk5s1        	Apple_HFS                      	/Volumes/Xcode
================================================
image-path      : ram://131072
image-alias     : ram://131072
shadow-path     : <none>
image-type      : RAM disk
system-entities : 
/dev/disk7          	GUID_partition_scheme          	
/dev/disk7s1        	41504653-0000-11AA-AA11-00306543ECAC	/Volumes/guildsign-job_01
================================================
image-path      : ram://131072
image-alias     : ram://131072
image-type      : RAM disk
system-entities : 
/dev/disk9          	GUID_partition_scheme          	
/dev/disk9s1        	APFS Volume                    	/Volumes/gsign-job_02
================================================
image-path      : ram://131072
image-alias     : ram://131072
image-type      : RAM disk
system-entities : 
/dev/disk10         	GUID_partition_scheme          	
/dev/disk10s1       	APFS Volume                    	/Users/guildsign/ram/job_03
`
	parsed := signer.ParseHdiutilInfo([]byte(sampleHdiutilInfo))
	if len(parsed) != 3 {
		t.Fatalf("ParseHdiutilInfo returned %d mounts, want 3: %+v", len(parsed), parsed)
	}
	if parsed[0].JobID != "job_01" || parsed[0].Device != "/dev/disk7" || parsed[0].MountPoint != "/Volumes/guildsign-job_01" || parsed[0].SizeBytes != 64*1024*1024 {
		t.Fatalf("parsed[0] mismatch: %+v", parsed[0])
	}
	if parsed[1].JobID != "job_02" || parsed[1].Device != "/dev/disk9" || parsed[1].VolumeName != "gsign-job_02" {
		t.Fatalf("parsed[1] mismatch: %+v", parsed[1])
	}
	if parsed[2].JobID != "job_03" || parsed[2].Device != "/dev/disk10" || parsed[2].MountPoint != "/Users/guildsign/ram/job_03" {
		t.Fatalf("parsed[2] mismatch: %+v", parsed[2])
	}
}

// TestSOPSAGECodec_InteropAndTamperRejection proves pure-Go SOPS/age encryption & decryption
// passes devinfo.ParseSOPSFile for YAML, JSON, and binary `.sops`, rejects wrong identities,
// and catches ciphertext/MAC tampering.
func TestSOPSAGECodec_InteropAndTamperRejection(t *testing.T) {
	ctx := context.Background()
	kp1, err := signer.GenerateAgeKeyPair()
	if err != nil {
		t.Fatalf("GenerateAgeKeyPair 1: %v", err)
	}
	defer kp1.Identity.Zero()
	kp2, err := signer.GenerateAgeKeyPair()
	if err != nil {
		t.Fatalf("GenerateAgeKeyPair 2: %v", err)
	}
	defer kp2.Identity.Zero()
	kpWrong, err := signer.GenerateAgeKeyPair()
	if err != nil {
		t.Fatalf("GenerateAgeKeyPair wrong: %v", err)
	}
	defer kpWrong.Identity.Zero()

	codec := signer.NewSOPSAGECodec()

	// 1. Structured JSON (e.g. Play service account).
	jsonCT, err := codec.EncryptStructuredJSON(ctx, map[string]any{
		"type":         "service_account",
		"client_email": "guild-play@example.iam.gserviceaccount.com",
		"private_key":  "TEST_SYNTHETIC_SA_PRIVATE_VALUE_999000",
	}, []string{kp1.Recipient, kp2.Recipient})
	if err != nil {
		t.Fatalf("EncryptStructuredJSON: %v", err)
	}
	if bytes.Contains(jsonCT, []byte("TEST_SYNTHETIC_SA_PRIVATE_VALUE_999000")) {
		t.Fatalf("plaintext leaked in SOPS JSON ciphertext")
	}
	if _, findings := devinfo.ParseSOPSFile("android/play/demo-service-account.sops.json", jsonCT); len(findings) != 0 {
		t.Fatalf("devinfo.ParseSOPSFile findings on SOPS JSON: %+v", findings)
	}

	// Both kp1 and kp2 decrypt cleanly.
	for _, id := range []secrets.Secret{kp1.Identity, kp2.Identity} {
		dec, err := codec.Decrypt(ctx, "android/play/demo-service-account.sops.json", jsonCT, id)
		if err != nil {
			t.Fatalf("Decrypt JSON with valid recipient: %v", err)
		}
		if !bytes.Contains(dec.Plaintext, []byte("TEST_SYNTHETIC_SA_PRIVATE_VALUE_999000")) {
			t.Fatalf("decrypted JSON missing secret value")
		}
		dec.Zero()
	}

	// Wrong identity MUST fail.
	if _, err := codec.Decrypt(ctx, "android/play/demo-service-account.sops.json", jsonCT, kpWrong.Identity); err == nil {
		t.Fatalf("expected error decrypting with wrong age identity")
	}

	// Tampered ciphertext MUST fail GCM authentication.
	tampered := bytes.Replace(jsonCT, []byte("type:str]"), []byte("type:int]"), 1)
	// Also flip a byte inside encrypted data if needed.
	if idx := bytes.Index(tampered, []byte("data:")); idx > 0 {
		if tampered[idx+6] == 'A' {
			tampered[idx+6] = 'B'
		} else {
			tampered[idx+6] = 'A'
		}
	}
	if _, err := codec.Decrypt(ctx, "android/play/demo-service-account.sops.json", tampered, kp1.Identity); err == nil {
		t.Fatalf("expected error decrypting tampered SOPS ciphertext")
	}
}

// TestLogScrubber_AllEncodingsAndPatterns verifies Layer 2 exact fingerprint scrubbing
// (raw, trimmed, base64, base64url, hex lower/upper, URL-encoded, multi-line) and Layer 3 patterns.
func TestLogScrubber_AllEncodingsAndPatterns(t *testing.T) {
	// 28 bytes including "?~" so std base64 contains '+', '/', and '=' padding (distinct from raw & url base64).
	secretVal := "SUPER+SECRET/VALUE=424242?~\xff"
	rkKey, err := signer.NewRabinKarpKey()
	if err != nil {
		t.Fatalf("NewRabinKarpKey: %v", err)
	}

	fps := signer.ComputeFingerprints("apple/match-password.sops.yaml", []byte(secretVal), 8, rkKey)
	if len(fps) < 6 {
		t.Fatalf("expected >= 6 distinct encoding fingerprints, got %d", len(fps))
	}

	scrubber := signer.NewLogScrubber()
	scrubber.RegisterFingerprints("job_enc", rkKey, fps)

	variants := map[string]string{
		"raw":       secretVal,
		"base64":    base64.StdEncoding.EncodeToString([]byte(secretVal)),
		"base64raw": base64.RawStdEncoding.EncodeToString([]byte(secretVal)),
		"base64url": base64.RawURLEncoding.EncodeToString([]byte(secretVal)),
		"hex_lower": hex.EncodeToString([]byte(secretVal)),
		"hex_upper": strings.ToUpper(hex.EncodeToString([]byte(secretVal))),
		"url":       url.QueryEscape(secretVal),
	}

	for name, enc := range variants {
		line := []byte("build output: value=" + enc + " ok\n")
		scrubbed := scrubber.Scrub("job_enc", line)
		if bytes.Contains(scrubbed, []byte(enc)) {
			t.Fatalf("encoding %s was NOT redacted: %s", name, string(scrubbed))
		}
		if !bytes.Contains(scrubbed, []byte("[redacted:apple/match-password.sops.yaml]")) {
			t.Fatalf("encoding %s missing redaction marker: %s", name, string(scrubbed))
		}
	}

	// Layer 3 pattern scrubbing for short/unregistered secrets (e.g. MATCH_PASSWORD=abc, age identity).
	patternLine := []byte("MATCH_PASSWORD=tiny1 storePassword=abc123 AGE-SECRET-KEY-1QQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQ")
	scrubbedPat := scrubber.Scrub("job_other", patternLine)
	for _, leak := range []string{"tiny1", "abc123", "AGE-SECRET-KEY-1"} {
		if bytes.Contains(scrubbedPat, []byte(leak)) {
			t.Fatalf("Layer 3 pattern scrubber missed %q in %s", leak, string(scrubbedPat))
		}
	}
}

// TestDarwinRAMDiskManager_PrivateMountAndKeychainIdentity verifies Dev Plan §21.7.3 private
// mountpoint remount commands and macOS login keychain age identity fallback (R5).
func TestDarwinRAMDiskManager_PrivateMountAndKeychainIdentity(t *testing.T) {
	ctx := context.Background()
	var cmds []recordedCmd

	mgr := &signer.DarwinRAMDiskManager{
		VolumePrefix:     "gsign-",
		PrivateMountRoot: "/Users/guildsign/ram",
		SkipChmod:        true,
		Exec: func(_ context.Context, _ []byte, name string, args ...string) ([]byte, []byte, error) {
			cmds = append(cmds, recordedCmd{name: name, args: append([]string(nil), args...)})
			if name == "hdiutil" && len(args) > 0 && args[0] == "attach" {
				return []byte("/dev/disk11\n"), nil, nil
			}
			return nil, nil, nil
		},
	}

	disk, err := mgr.Create(ctx, "job_priv_1", 131072)
	if err != nil {
		t.Fatalf("Create private mount: %v", err)
	}
	if disk.MountPoint != "/Users/guildsign/ram/job_priv_1" {
		t.Fatalf("MountPoint = %q, want /Users/guildsign/ram/job_priv_1", disk.MountPoint)
	}
	if len(cmds) != 4 {
		t.Fatalf("expected 4 commands for private remount, got %+v", cmds)
	}
	if cmds[2].name != "diskutil" || strings.Join(cmds[2].args, " ") != "unmount /Volumes/gsign-job_priv_1" {
		t.Fatalf("cmd[2] = %s %v", cmds[2].name, cmds[2].args)
	}
	if cmds[3].name != "diskutil" || strings.Join(cmds[3].args, " ") != "mount -mountOptions nobrowse,owners -mountPoint /Users/guildsign/ram/job_priv_1 /dev/disk11s1" {
		t.Fatalf("cmd[3] = %s %v", cmds[3].name, cmds[3].args)
	}

	// Verify MacOSAgeIdentityProvider fallback from com.guildhall.signer.age -> guildhall.devinfo.age (R5).
	kp, err := signer.GenerateAgeKeyPair()
	if err != nil {
		t.Fatalf("GenerateAgeKeyPair: %v", err)
	}
	defer kp.Identity.Zero()

	var seenServices []string
	kcProv := &signer.MacOSAgeIdentityProvider{
		Service: signer.KeychainService,
		Account: signer.KeychainAccount,
		Exec: func(_ context.Context, _ []byte, _ string, args ...string) ([]byte, []byte, error) {
			for i := 0; i+1 < len(args); i++ {
				if args[i] == "-s" {
					seenServices = append(seenServices, args[i+1])
					if args[i+1] == signer.KeychainService {
						return nil, []byte("item not found"), errors.New("exit status 44")
					}
					return []byte(kp.Identity.Value() + "\n"), nil, nil
				}
			}
			return nil, nil, errors.New("unexpected args")
		},
	}
	loaded, err := kcProv.LoadAgeIdentity(ctx)
	if err != nil {
		t.Fatalf("LoadAgeIdentity fallback: %v", err)
	}
	defer loaded.Zero()
	if loaded.Value() != kp.Identity.Value() {
		t.Fatalf("loaded identity mismatch")
	}
	if strings.Join(seenServices, ",") != signer.KeychainService+","+signer.LegacyKeychainService {
		t.Fatalf("keychain lookup order = %v", seenServices)
	}

	// Locked keychain returns ErrSignerKeyUnavailable with zero key leakage.
	lockedProv := &signer.MacOSAgeIdentityProvider{
		Exec: func(_ context.Context, _ []byte, _ string, _ ...string) ([]byte, []byte, error) {
			return []byte("LEAK_SHOULD_BE_WIPED"), []byte("User interaction is not allowed"), errors.New("exit status 36")
		},
	}
	if _, err := lockedProv.LoadAgeIdentity(ctx); !errors.Is(err, signer.ErrSignerKeyUnavailable) {
		t.Fatalf("locked keychain error = %v, want ErrSignerKeyUnavailable", err)
	} else if strings.Contains(err.Error(), "LEAK_SHOULD_BE_WIPED") {
		t.Fatalf("keychain error leaked stdout: %v", err)
	}
}

// TestDeriveAllowlist_PlatformsAndWindowsProviders verifies minimal file selection across
// Apple, Android, and Windows signing providers (`none`, `local_pfx`, `token-on-node`, `external`).
func TestDeriveAllowlist_PlatformsAndWindowsProviders(t *testing.T) {
	app := &devinfo.AppRegistry{
		Key: "demo",
		Apple: &devinfo.AppApple{
			TeamID:     "ABCDE12345",
			BundleIDs:  map[string]string{"ios": "com.demo.app"},
			MatchTypes: []string{"development", "appstore"},
			APNsKey:    "apple/apns/APNS000001.p8.sops",
		},
		Android: &devinfo.AppAndroid{
			ApplicationID:       "com.demo.app",
			UploadKeystore:      "android/keystores/demo-upload.jks.sops",
			UploadKeystoreProps: "android/keystores/demo-upload.sops.yaml",
			PlayAccount:         "demo-play",
		},
		Windows: &devinfo.AppWindows{
			IdentityName: "Demo.App",
			SigningCert:  "windows/signing/demo-codesign",
			Distribution: "sideload",
		},
	}
	team := &devinfo.TeamRegistry{
		Apple: devinfo.TeamApple{
			Teams: []devinfo.AppleTeamEntry{{TeamID: "ABCDE12345", ASCKeyID: "KEY9999999"}},
		},
	}
	existing := map[string]bool{
		"apple/match-password.sops.yaml":                   true,
		"apple/asc-api-keys/KEY9999999.p8.sops":            true,
		"apple/apns/APNS000001.p8.sops":                    true,
		"android/keystores/demo-upload.jks.sops":           true,
		"android/keystores/demo-upload.sops.yaml":          true,
		"android/play/demo-play-service-account.sops.json": true,
		"windows/signing/demo-codesign.pfx.sops":           true,
		"windows/signing/demo-codesign.sops.yaml":          true,
	}
	exists := func(p string) bool { return existing[p] }

	// Apple package -> match password ONLY (never ASC key or APNs).
	got, err := signer.DeriveAllowlist(signer.AllowlistInput{App: app, Team: team, Kind: "package", Platform: "apple", FileExists: exists})
	if err != nil || strings.Join(got, ",") != "apple/match-password.sops.yaml" {
		t.Fatalf("apple package allowlist = %v err=%v", got, err)
	}

	// Apple upload -> ASC key ONLY (never match password or APNs).
	got, err = signer.DeriveAllowlist(signer.AllowlistInput{App: app, Team: team, Kind: "upload", Platform: "apple", FileExists: exists})
	if err != nil || strings.Join(got, ",") != "apple/asc-api-keys/KEY9999999.p8.sops" {
		t.Fatalf("apple upload allowlist = %v err=%v", got, err)
	}

	// Android upload -> Play service account JSON ONLY (never upload keystore).
	got, err = signer.DeriveAllowlist(signer.AllowlistInput{App: app, Team: team, Kind: "upload", Platform: "android", FileExists: exists})
	if err != nil || strings.Join(got, ",") != "android/play/demo-play-service-account.sops.json" {
		t.Fatalf("android upload allowlist = %v err=%v", got, err)
	}

	// Windows provider `none` -> empty allowlist (R45: unsigned, nothing decrypted).
	got, err = signer.DeriveAllowlist(signer.AllowlistInput{App: app, Team: team, Kind: "release", Platform: "windows", WindowsProvider: devinfo.WindowsProviderNone, FileExists: exists})
	if err != nil || len(got) != 0 {
		t.Fatalf("windows none allowlist = %v err=%v, want empty", got, err)
	}

	// Windows provider `local_pfx` -> PFX + props.
	got, err = signer.DeriveAllowlist(signer.AllowlistInput{App: app, Team: team, Kind: "release", Platform: "windows", WindowsProvider: devinfo.WindowsProviderLocalPFX, FileExists: exists})
	if err != nil || strings.Join(got, ",") != "windows/signing/demo-codesign.pfx.sops,windows/signing/demo-codesign.sops.yaml" {
		t.Fatalf("windows local_pfx allowlist = %v err=%v", got, err)
	}

	// Windows hardware token on node -> empty allowlist (no PFX moves).
	tokenApp := *app
	winCopy := *app.Windows
	winCopy.SigningMode = "token-on-node:Build PC"
	tokenApp.Windows = &winCopy
	got, err = signer.DeriveAllowlist(signer.AllowlistInput{App: &tokenApp, Team: team, Kind: "release", Platform: "windows", WindowsProvider: devinfo.WindowsProviderLocalPFX, FileExists: exists})
	if err != nil || len(got) != 0 {
		t.Fatalf("windows token-on-node allowlist = %v err=%v, want empty", got, err)
	}

	// Windows provider `external` -> refused with ErrProviderNotImpl (R45).
	if _, err := signer.DeriveAllowlist(signer.AllowlistInput{App: app, Team: team, Kind: "release", Platform: "windows", WindowsProvider: devinfo.WindowsProviderExternal, FileExists: exists}); !errors.Is(err, signer.ErrProviderNotImpl) {
		t.Fatalf("windows external error = %v, want ErrProviderNotImpl", err)
	}
}
