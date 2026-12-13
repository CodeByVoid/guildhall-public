package buildrun_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	wp120DevinfoCommit    = "d1e2f3a4b5c6d1e2f3a4b5c6d1e2f3a4b5c6d1e2"
	wp120AppleTeamID      = "TEAM123456"
	wp120MatchPassword    = "CANARY_MATCH_PWD_APPLE_987654321"
	wp120AndroidStorePass = "CANARY_ANDROID_JKS_STOREPASS_445566"
	wp120AndroidKeyPass   = "CANARY_ANDROID_JKS_KEYPASS_778899"
	wp120WinPFXPassword   = "CANARY_WIN_PFX_BUILD_PASSWORD_334455"
)

// countingRAMDiskManager wraps signer.EphemeralRAMDiskManager to prove zero RAM disks
// are ever allocated when a pre-Preparing gate rejects a job.
type countingRAMDiskManager struct {
	inner       *signer.EphemeralRAMDiskManager
	mu          sync.Mutex
	createCalls int
	detachCalls int
}

func (c *countingRAMDiskManager) Create(ctx context.Context, jobID string, sectors int64) (signer.MountedRAMDisk, error) {
	c.mu.Lock()
	c.createCalls++
	c.mu.Unlock()
	return c.inner.Create(ctx, jobID, sectors)
}

func (c *countingRAMDiskManager) Detach(ctx context.Context, disk signer.MountedRAMDisk) error {
	c.mu.Lock()
	c.detachCalls++
	c.mu.Unlock()
	return c.inner.Detach(ctx, disk)
}

func (c *countingRAMDiskManager) ListMounted(ctx context.Context) ([]signer.MountedRAMDisk, error) {
	return c.inner.ListMounted(ctx)
}

func (c *countingRAMDiskManager) counts() (creates, detaches int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.createCalls, c.detachCalls
}

// fakeSecurityRunner simulates macOS `security`, `fastlane match`, and `codesign` while
// strictly asserting that zero passwords appear in argv, tracking live search-list state,
// planting a job-scoped provisioning profile on match, and verifying cleanup deletes it.
type fakeSecurityRunner struct {
	mu                     sync.Mutex
	homeDir                string
	searchList             []string
	activeKeychains        map[string]bool
	securityCalls          int
	partitionListCalled    bool
	fastlaneMatchCalled    bool
	fastlaneMatchArgs      []string
	fastlaneMatchSawSecret bool
	codesignCalled         bool
	codesignArgs           []string
	installedProfileUUID   string
	argvLeakedPassword     bool
	deleteCalls            []string
}

func newFakeSecurityRunner(homeDir string) *fakeSecurityRunner {
	return &fakeSecurityRunner{
		homeDir:              homeDir,
		searchList:           []string{"/Users/guildsign/Library/Keychains/login.keychain-db"},
		activeKeychains:      make(map[string]bool),
		installedProfileUUID: "11111111-2222-3333-4444-555555555555",
	}
}

func (f *fakeSecurityRunner) RunSecurity(_ context.Context, stdin []byte, args ...string) ([]byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.securityCalls++

	// Security invariant: passwords must NEVER be passed via argv!
	for _, a := range args {
		if a == "-p" || a == "-k" || strings.Contains(a, wp120MatchPassword) {
			f.argvLeakedPassword = true
		}
	}

	if len(args) == 1 && args[0] == "-i" {
		script := string(stdin)
		for _, line := range strings.Split(script, "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			switch fields[0] {
			case "create-keychain":
				kc := fields[len(fields)-1]
				f.activeKeychains[kc] = true
				_ = os.WriteFile(kc, []byte("fake-keychain-db"), 0o600)
			case "set-key-partition-list":
				f.partitionListCalled = true
			}
		}
		return []byte("security -i ok\n"), nil, nil
	}

	if len(args) >= 3 && args[0] == "list-keychains" {
		if len(args) >= 4 && args[3] == "-s" {
			f.searchList = append([]string(nil), args[4:]...)
			return nil, nil, nil
		}
		var out strings.Builder
		for _, k := range f.searchList {
			out.WriteString(`    "`)
			out.WriteString(k)
			out.WriteString("\"\n")
		}
		return []byte(out.String()), nil, nil
	}

	if len(args) >= 2 && args[0] == "delete-keychain" {
		kc := args[1]
		f.deleteCalls = append(f.deleteCalls, kc)
		delete(f.activeKeychains, kc)
		next := f.searchList[:0]
		for _, k := range f.searchList {
			if k != kc {
				next = append(next, k)
			}
		}
		f.searchList = next
		_ = os.Remove(kc)
		return nil, nil, nil
	}

	return nil, nil, nil
}

func (f *fakeSecurityRunner) RunFastlaneMatch(_ context.Context, env []string, args ...string) ([]byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fastlaneMatchCalled = true
	f.fastlaneMatchArgs = append([]string(nil), args...)

	var sawMatchPW, sawKCPW string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "MATCH_PASSWORD="); ok {
			sawMatchPW = v
		}
		if v, ok := strings.CutPrefix(kv, "MATCH_KEYCHAIN_PASSWORD="); ok {
			sawKCPW = v
		}
	}
	if sawMatchPW == wp120MatchPassword && len(sawKCPW) >= 20 {
		f.fastlaneMatchSawSecret = true
	}

	// Simulate installing a job-only provisioning profile into Xcode's profile directory.
	profDir := filepath.Join(f.homeDir, "Library", "MobileDevice", "Provisioning Profiles")
	if err := os.MkdirAll(profDir, 0o700); err != nil {
		return nil, nil, err
	}
	profPath := filepath.Join(profDir, f.installedProfileUUID+".mobileprovision")
	if err := os.WriteFile(profPath, []byte("fake-provisioning-profile"), 0o600); err != nil {
		return nil, nil, err
	}

	// Deliberately echo MATCH_PASSWORD and MATCH_KEYCHAIN_PASSWORD in match stdout to test scrubbing!
	noisy := fmt.Sprintf("fastlane match installed profile UUID: %s\nDEBUG MATCH_PASSWORD=%s KCPW=%s\n",
		f.installedProfileUUID, sawMatchPW, sawKCPW)
	return []byte(noisy), nil, nil
}

func (f *fakeSecurityRunner) RunCodesign(_ context.Context, _ []string, args ...string) ([]byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.codesignCalled = true
	f.codesignArgs = append([]string(nil), args...)
	return []byte("Authority=Developer ID Application: Guild Hall (" + wp120AppleTeamID + ")\nTeamIdentifier=" + wp120AppleTeamID + "\n"), nil, nil
}

type wp120Harness struct {
	t         *testing.T
	dir       string
	workRoot  string
	appleHome string
	st        *store.Store
	auditLog  *audit.Log
	auditDir  string
	reg       *settings.Registry
	fetcher   *signer.MemoryRepoFetcher
	hub       *signer.HubService
	ramDisk   *countingRAMDiskManager
	sessions  *signer.LocalSessionStore
	engine    *signer.Engine
	secRunner *fakeSecurityRunner
	executor  *buildrun.Executor
	ageRecip  string
	winRoots  *x509.CertPool
	winCert   *x509.Certificate
	now       time.Time
}

type staticRoleMap map[string][]identity.RoleGrant

func (m staticRoleMap) RolesOf(_ context.Context, memberID string) ([]identity.RoleGrant, error) {
	return append([]identity.RoleGrant(nil), m[memberID]...), nil
}

func newWP120Harness(t *testing.T) *wp120Harness {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	workRoot := filepath.Join(dir, "gh")
	appleHome := filepath.Join(dir, "applehome")
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(dir, "guildhall.db"),
		CacheSizeBytes: 8 << 20,
		MmapSizeBytes:  16 << 20,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	auditDir := filepath.Join(dir, "audit")
	auditLog, err := audit.Open(st, audit.Options{
		Dir:          auditDir,
		SegmentFsync: -1,
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })

	// Seed member + verify job for devinfo_pins FK.
	err = st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_rm', 'ou_rm', 'RM', 'en', 'active')`,
		); err != nil {
			return err
		}
		_, err := w.ExecContext(ctx,
			`INSERT INTO build_job (id, kind, priority, state, enqueued_at, cmd, timeout_s)
			 VALUES ('job_verify_pin', 'devinfo_verify', 'normal', 'Succeeded', ?, 'devinfo verify', 300)`,
			now.UnixMilli(),
		)
		return err
	})
	if err != nil {
		t.Fatalf("seed sqlite: %v", err)
	}

	roles := staticRoleMap{
		"mem_rm": {{MemberID: "mem_rm", Role: identity.RoleReleaseManager, Scope: identity.ScopeAll}},
	}
	reg, err := settings.New(st, settings.Options{
		AuditLog: auditLog,
		Roles:    roles,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}

	kp, err := signer.GenerateAgeKeyPair()
	if err != nil {
		t.Fatalf("GenerateAgeKeyPair: %v", err)
	}
	t.Cleanup(func() { kp.Identity.Zero() })
	ageProv := signer.NewMemoryAgeIdentityProvider(kp.Identity)
	t.Cleanup(ageProv.Zero)

	// Build CA-signed Windows fixture PFX + test cert + Apple & Android SOPS-encrypted devinfo secrets!
	caCert, leafKey, leafCert, winRoots := generateWP120WinCAAndLeaf(t, now)
	localPFXBytes, err := signer.EncodePFX(leafKey, leafCert, []*x509.Certificate{caCert}, []byte(wp120WinPFXPassword))
	if err != nil {
		t.Fatalf("EncodePFX local_pfx: %v", err)
	}

	testProp, err := signer.GenerateWindowsTestCertProposal(ctx, signer.WindowsTestCertProposalInput{
		PublisherSubject: "CN=Guild Hall Test, O=Guild Hall, C=CN",
		AgeRecipients:    []string{kp.Recipient},
		KeyBits:          2048,
		Now:              now,
	})
	if err != nil {
		t.Fatalf("GenerateWindowsTestCertProposal: %v", err)
	}

	codec := signer.NewSOPSAGECodec()
	matchSOPS, err := codec.EncryptStructuredYAML(ctx, map[string]any{
		"MATCH_PASSWORD": wp120MatchPassword,
	}, []string{kp.Recipient})
	if err != nil {
		t.Fatalf("encrypt match-password: %v", err)
	}
	androidJKS := append([]byte{0xFE, 0xED, 0xFE, 0xED}, []byte("SYNTHETIC_ANDROID_KEYSTORE_BYTES_1234567890")...)
	androidJKSSOPS, err := codec.EncryptBinary(ctx, androidJKS, []string{kp.Recipient})
	if err != nil {
		t.Fatalf("encrypt android jks: %v", err)
	}
	androidPropsSOPS, err := codec.EncryptStructuredYAML(ctx, map[string]any{
		"store_password": wp120AndroidStorePass,
		"key_alias":      "upload",
		"key_password":   wp120AndroidKeyPass,
	}, []string{kp.Recipient})
	if err != nil {
		t.Fatalf("encrypt android props: %v", err)
	}
	winPFXSOPS, err := codec.EncryptBinary(ctx, localPFXBytes, []string{kp.Recipient})
	if err != nil {
		t.Fatalf("encrypt win pfx: %v", err)
	}
	winPropsSOPS, err := codec.EncryptStructuredYAML(ctx, map[string]any{
		"pfx_password": wp120WinPFXPassword,
	}, []string{kp.Recipient})
	if err != nil {
		t.Fatalf("encrypt win props: %v", err)
	}

	teamYAML := []byte("org_name: Guild Hall\nteam_domain: example.com\ntimestamp_url: http://timestamp.digicert.com\napple:\n  teams:\n    - team_id: " + wp120AppleTeamID + "\n      name: Guild Hall\n      account_holder: Owner\n      membership_expires: \"2027-06-01\"\n")
	appYAML := []byte(`key: guild-app
display_name:
  en: Guild App
  zh-Hans: 百工应用
owners:
  - member:mem_rm
apple:
  team_id: ` + wp120AppleTeamID + `
  bundle_ids:
    macos: com.example.guildapp
  match_types:
    - developer_id
    - development
android:
  application_id: com.example.guildapp
  upload_keystore: android/keystores/guild-app-upload.jks.sops
  upload_keystore_props: android/keystores/guild-app-upload.sops.yaml
  play_account: default
windows:
  identity_name: Example.GuildApp
  signing_cert: windows/signing/prod-2026
  distribution: sideload
versioning:
  marketing: "1.2.3"
  build_counter: guild-app
`)
	// A second app with empty windows.signing_cert so self_signed_test automatically resolves guild-hall-test!
	appTestWinYAML := []byte(`key: guild-win-test
display_name:
  en: Guild Win Test
  zh-Hans: 百工测试
owners:
  - member:mem_rm
windows:
  identity_name: Example.GuildWinTest
  distribution: sideload
versioning:
  marketing: "1.2.3"
  build_counter: guild-win-test
`)

	commitFiles := map[string][]byte{
		"registry/team.yaml":                           teamYAML,
		"registry/apps/guild-app.yaml":                 appYAML,
		"registry/apps/guild-win-test.yaml":            appTestWinYAML,
		"apple/match-password.sops.yaml":               matchSOPS,
		"android/keystores/guild-app-upload.jks.sops":  androidJKSSOPS,
		"android/keystores/guild-app-upload.sops.yaml": androidPropsSOPS,
		"windows/signing/prod-2026.pfx.sops":           winPFXSOPS,
		"windows/signing/prod-2026.sops.yaml":          winPropsSOPS,
	}
	for k, v := range testProp.Files {
		commitFiles[k] = v
	}

	fetcher := signer.NewMemoryRepoFetcher()
	fetcher.PutCommit(wp120DevinfoCommit, commitFiles)

	hub, err := signer.NewHubService(signer.HubOptions{
		Store:              st,
		Audit:              auditLog,
		Settings:           reg,
		DevinfoTokenMinter: signer.StaticDevinfoMinter{Token: secrets.NewSecret("ghs_wp120_ro_token")},
		RegistryFetcher:    fetcher,
		Now:                func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewHubService: %v", err)
	}
	if err := hub.SetDevinfoPin(ctx, signer.DevinfoPin{
		TeamID:      signer.DefaultTeamID,
		CommitSHA:   wp120DevinfoCommit,
		PinnedBy:    "mem_rm",
		VerifyJobID: "job_verify_pin",
	}); err != nil {
		t.Fatalf("SetDevinfoPin: %v", err)
	}

	innerRAM, err := signer.NewEphemeralRAMDiskManager(filepath.Join(dir, "ramdisks"))
	if err != nil {
		t.Fatalf("NewEphemeralRAMDiskManager: %v", err)
	}
	ramDisk := &countingRAMDiskManager{inner: innerRAM}

	sessions, err := signer.NewLocalSessionStore(filepath.Join(dir, "signer-state"))
	if err != nil {
		t.Fatalf("NewLocalSessionStore: %v", err)
	}
	kcCleaner := &signer.FakeKeychainCleaner{}

	engine, err := signer.NewEngine(signer.EngineDeps{
		Hub:             hub,
		Fetcher:         fetcher,
		Identity:        ageProv,
		Decryptor:       codec,
		RAMDisk:         ramDisk,
		Keychain:        kcCleaner,
		Sessions:        sessions,
		TicketPublicKey: hub.TicketPublicKey(),
		RequireTicket:   true,
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	secRunner := newFakeSecurityRunner(appleHome)
	devAcctChecker := &buildrun.SQLiteDeveloperAccountChecker{Store: st}

	exec, err := buildrun.NewExecutor(buildrun.ExecutorConfig{
		WorkRoot:         workRoot,
		Caps:             limits.For(limits.Lean, limits.DiskNormal),
		LogBatchInterval: 10 * time.Millisecond,
		DisableCacheCap:  true,
		Signing: &buildrun.SigningConfig{
			Preparer:       engine,
			JobSpecs:       hub,
			BuildNumbers:   hub,
			TicketIssuer:   hub,
			DevAccounts:    devAcctChecker,
			Settings:       reg,
			WindowsRoots:   winRoots,
			SecurityRunner: secRunner,
			AppleHomeDir:   appleHome,
			Sessions:       sessions,
			Audit:          auditLog,
			Now:            func() time.Time { return now },
		},
	})
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}

	return &wp120Harness{
		t:         t,
		dir:       dir,
		workRoot:  workRoot,
		appleHome: appleHome,
		st:        st,
		auditLog:  auditLog,
		auditDir:  auditDir,
		reg:       reg,
		fetcher:   fetcher,
		hub:       hub,
		ramDisk:   ramDisk,
		sessions:  sessions,
		engine:    engine,
		secRunner: secRunner,
		executor:  exec,
		ageRecip:  kp.Recipient,
		winRoots:  winRoots,
		winCert:   leafCert,
		now:       now,
	}
}

func (h *wp120Harness) upsertDeveloperAccount(platform, accountKey, status string) {
	h.t.Helper()
	ctx := context.Background()
	err := h.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT INTO developer_account (id, platform, account_key, fields_json, status, updated_at)
			 VALUES (?, ?, ?, '{}', ?, ?)
			 ON CONFLICT(platform, account_key) DO UPDATE SET status = excluded.status, updated_at = excluded.updated_at`,
			"dva_"+platform+"_"+accountKey, platform, accountKey, status, h.now.UnixMilli(),
		)
		return err
	})
	if err != nil {
		h.t.Fatalf("upsert developer_account: %v", err)
	}
}

func (h *wp120Harness) seedBuildJobRow(jobID, kind, appKey, platform, method string, needsSigning bool) {
	h.t.Helper()
	ctx := context.Background()
	signingJSON, _ := json.Marshal(map[string]any{
		"app_key":  appKey,
		"platform": platform,
		"method":   method,
	})
	ns := 0
	if needsSigning {
		ns = 1
	}
	err := h.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT INTO build_job (id, kind, initiator_id, priority, state, enqueued_at, cmd, timeout_s, route, needs_signing, signing, devinfo_commit)
			 VALUES (?, ?, 'mem_rm', 'normal', 'Preparing', ?, 'build', 600, 'hub', ?, ?, ?)`,
			jobID, kind, h.now.UnixMilli(), ns, string(signingJSON), wp120DevinfoCommit,
		)
		return err
	})
	if err != nil {
		h.t.Fatalf("seed build_job %s: %v", jobID, err)
	}
}

func generateWP120WinCAAndLeaf(t *testing.T, now time.Time) (*x509.Certificate, *rsa.PrivateKey, *x509.Certificate, *x509.CertPool) {
	t.Helper()
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(9001),
		Subject:               pkix.Name{CommonName: "WP120 Test CA"},
		NotBefore:             now.Add(-24 * time.Hour),
		NotAfter:              now.Add(5 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("ca cert: %v", err)
	}
	caCert, _ := x509.ParseCertificate(caDER)

	leafKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(9002),
		Subject:               pkix.Name{CommonName: "Guild Hall Prod", Organization: []string{"Guild Hall"}, Country: []string{"CN"}},
		NotBefore:             now.Add(-1 * time.Hour),
		NotAfter:              now.Add(180 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		BasicConstraintsValid: true,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("leaf cert: %v", err)
	}
	leafCert, _ := x509.ParseCertificate(leafDER)

	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	return caCert, leafKey, leafCert, roots
}

// TestWP120_AppleMacOSPackageSignedScrubbedAndCleaned proves WP-120 Acceptance (a):
//   - macOS `package` job produces a signed `.app` (`codesign -dv` verified)
//   - `signed_with` populated + `GUILDHALL_BUILD_NUMBER` monotonically incremented
//   - temp keychain created via stdin (zero passwords in argv), `set-key-partition-list` called,
//     `fastlane match --readonly --git_branch match/<TEAM>` run, job profile installed & removed
//   - afterwards temp keychain deleted, search list restored, RAM disk detached
//   - planted decrypted secret values (raw, base64, hex lower/upper, URL-encoded) are 100% scrubbed!
//   - `signing_events` SQLite rows written (paths only) and `audit.Verify` passes
//   - deferred teardown STILL cleans temp keychain & RAM disk on build failure and cancellation!
func TestWP120_AppleMacOSPackageSignedScrubbedAndCleaned(t *testing.T) {
	ctx := context.Background()
	h := newWP120Harness(t)
	h.upsertDeveloperAccount("apple", wp120AppleTeamID, "confirmed")

	workDir := filepath.Join(h.dir, "macos-repo")
	if err := os.MkdirAll(workDir, 0o750); err != nil {
		t.Fatalf("mkdir workDir: %v", err)
	}

	// Fake macOS build script that produces GuildApp.app, checks GUILDHALL_BUILD_NUMBER &
	// GUILDHALL_APPLE_KEYCHAIN, and deliberately prints planted decrypted secret variants!
	buildScript := filepath.Join(workDir, "build-macos.sh")
	b64Secret := base64.StdEncoding.EncodeToString([]byte(wp120MatchPassword))
	hexLow := hex.EncodeToString([]byte(wp120MatchPassword))
	hexUp := strings.ToUpper(hexLow)
	urlEsc := url.QueryEscape(wp120MatchPassword)

	scriptBody := fmt.Sprintf(`#!/bin/sh
set -eu
echo "build_number=$GUILDHALL_BUILD_NUMBER"
echo "keychain=$GUILDHALL_APPLE_KEYCHAIN"
test -n "$GUILDHALL_BUILD_NUMBER"
test -f "$GUILDHALL_APPLE_KEYCHAIN"
mkdir -p "$PWD/out/GuildApp.app/Contents"
echo "signed-app-build-$GUILDHALL_BUILD_NUMBER" > "$PWD/out/GuildApp.app/Contents/Info.plist"
# Deliberately plant decrypted secret values in multiple encodings across stdout & stderr,
# including a secret split across separate writes/chunks:
echo "LEAK_RAW=%s"
echo "LEAK_B64=%s"
echo "LEAK_HEX_LOW=%s" >&2
echo "LEAK_HEX_UP=%s"
echo "LEAK_URL=%s" >&2
printf "LEAK_SPLIT=%%s" "%s"
sleep 0.05
printf "%%s\n" "%s"
`, wp120MatchPassword, b64Secret, hexLow, hexUp, urlEsc, wp120MatchPassword[:12], wp120MatchPassword[12:])
	if err := os.WriteFile(buildScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write build script: %v", err)
	}

	runMacJob := func(jobID string) (buildq.FinishReport, string, buildrun.JobSigningSummary) {
		h.seedBuildJobRow(jobID, "package", "guild-app", "macos", "developer-id", true)
		var (
			logMu   sync.Mutex
			logBuf  bytes.Buffer
			summary buildrun.JobSigningSummary
		)
		rep := h.executor.Execute(ctx, &buildq.ClaimedJob{
			JobID:        jobID,
			Kind:         buildq.KindPackage,
			NeedsSigning: true,
			Tool:         "/bin/sh",
			Args:         []string{buildScript},
			Cmd:          "/bin/sh " + buildScript,
			WorkDir:      workDir,
			TimeoutS:     60,
		}, buildrun.ExecutionHooks{
			OnLogChunk: func(_ context.Context, chunk buildq.LogChunk) error {
				logMu.Lock()
				defer logMu.Unlock()
				logBuf.Write(chunk.Data)
				return nil
			},
			OnSigningEvent: func(_ context.Context, s buildrun.JobSigningSummary) {
				summary = s
			},
			Signing: &buildrun.JobSigningHints{
				AppKey:       "guild-app",
				Platform:     "macos",
				TeamID:       wp120AppleTeamID,
				ExportMethod: "developer-id",
				ArtifactPath: "out/GuildApp.app",
			},
		})
		return rep, logBuf.String(), summary
	}

	// Job 1 -> build number 1.
	rep1, logs1, sum1 := runMacJob("job_apple_pkg_01")
	if rep1.State != buildq.StateSucceeded || rep1.ExitCode != 0 {
		t.Fatalf("macOS package job 1 failed: %+v\nlogs:\n%s", rep1, logs1)
	}
	if sum1.BuildNumber != 1 || !strings.Contains(logs1, "build_number=1") {
		t.Fatalf("expected GUILDHALL_BUILD_NUMBER=1, summary=%+v logs=%s", sum1, logs1)
	}
	if rep1.SignedWith == nil || rep1.SignedWith.AppKey != "guild-app" || rep1.SignedWith.Method != "developer-id" || rep1.SignedWith.DevinfoCommit != wp120DevinfoCommit {
		t.Fatalf("unexpected SignedWith: %+v", rep1.SignedWith)
	}
	wantSummaryPrefix := "Signed with: guild-app · developer-id · devinfo " + wp120DevinfoCommit[:7]
	if rep1.SigningSummary != wantSummaryPrefix {
		t.Fatalf("SigningSummary = %q, want %q", rep1.SigningSummary, wantSummaryPrefix)
	}

	// Verify Apple security / fastlane / codesign invariants!
	h.secRunner.mu.Lock()
	if h.secRunner.argvLeakedPassword {
		h.secRunner.mu.Unlock()
		t.Fatal("password leaked into security argv!")
	}
	if !h.secRunner.partitionListCalled || !h.secRunner.fastlaneMatchCalled || !h.secRunner.fastlaneMatchSawSecret || !h.secRunner.codesignCalled {
		h.secRunner.mu.Unlock()
		t.Fatalf("missing Apple signing steps: partition=%v match=%v sawSecret=%v codesign=%v",
			h.secRunner.partitionListCalled, h.secRunner.fastlaneMatchCalled, h.secRunner.fastlaneMatchSawSecret, h.secRunner.codesignCalled)
	}
	matchJoined := strings.Join(h.secRunner.fastlaneMatchArgs, " ")
	if !strings.Contains(matchJoined, "--readonly true") || !strings.Contains(matchJoined, "--git_branch match/"+wp120AppleTeamID) {
		h.secRunner.mu.Unlock()
		t.Fatalf("fastlane match args missing readonly/git_branch: %q", matchJoined)
	}
	// Temp keychain MUST be deleted and absent from search list!
	if len(h.secRunner.activeKeychains) != 0 {
		h.secRunner.mu.Unlock()
		t.Fatalf("temp keychain still active after job: %+v", h.secRunner.activeKeychains)
	}
	for _, kc := range h.secRunner.searchList {
		if strings.Contains(kc, "guild-job-") {
			h.secRunner.mu.Unlock()
			t.Fatalf("temp keychain still in security search list: %v", h.secRunner.searchList)
		}
	}
	profPath := filepath.Join(h.appleHome, "Library", "MobileDevice", "Provisioning Profiles", h.secRunner.installedProfileUUID+".mobileprovision")
	h.secRunner.mu.Unlock()

	if _, err := os.Stat(profPath); !os.IsNotExist(err) {
		t.Fatalf("job provisioning profile %s was not removed on teardown (err=%v)", profPath, err)
	}

	// RAM disk MUST be detached!
	mounted, err := h.ramDisk.ListMounted(ctx)
	if err != nil || len(mounted) != 0 {
		t.Fatalf("expected 0 mounted RAM disks after job, got %+v (err=%v)", mounted, err)
	}
	if !sum1.TempKeychainUsed || !sum1.TempKeychainCleaned || !sum1.RAMDiskUsed || !sum1.RAMDiskCleaned {
		t.Fatalf("unexpected cleanup flags in summary: %+v", sum1)
	}

	// Zero planted secret variants may remain in job logs!
	for _, leak := range []string{wp120MatchPassword, b64Secret, hexLow, hexUp, urlEsc} {
		if strings.Contains(logs1, leak) {
			t.Fatalf("decrypted secret variant %q leaked into macOS job logs:\n%s", leak, logs1)
		}
	}
	if !strings.Contains(logs1, "[redacted:") {
		t.Fatalf("expected [redacted:...] markers in scrubbed job logs:\n%s", logs1)
	}

	// Job 2 -> monotonic build number 2 in build_counters + build_job.build_number!
	rep2, logs2, sum2 := runMacJob("job_apple_pkg_02")
	if rep2.State != buildq.StateSucceeded || sum2.BuildNumber != 2 || !strings.Contains(logs2, "build_number=2") {
		t.Fatalf("expected monotonic build_number=2 on job 2, rep=%+v sum=%+v", rep2, sum2)
	}
	var dbBuildNum sql.NullInt64
	if err := h.st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT build_number FROM build_job WHERE id = 'job_apple_pkg_02'`).Scan(&dbBuildNum)
	}); err != nil || !dbBuildNum.Valid || dbBuildNum.Int64 != 2 {
		t.Fatalf("build_job.build_number = (%v, %v), want 2", dbBuildNum, err)
	}

	// Verify signing_events rows written (decrypt + cleanup, paths only) and audit.Verify passes!
	events, err := h.hub.ListSigningEvents(ctx, 50)
	if err != nil || len(events) < 4 {
		t.Fatalf("expected >= 4 signing_events (decrypt+cleanup x2), got %d (err=%v)", len(events), err)
	}
	for _, ev := range events {
		joined := strings.Join(ev.Files, ",")
		if strings.Contains(joined, wp120MatchPassword) {
			t.Fatalf("secret value leaked into signing_events: %+v", ev)
		}
	}

	// Also prove deferred teardown cleans temp keychain & RAM disk when build fails!
	failScript := filepath.Join(workDir, "fail-macos.sh")
	if err := os.WriteFile(failScript, []byte("#!/bin/sh\necho failing\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("write fail script: %v", err)
	}
	h.seedBuildJobRow("job_apple_fail_03", "package", "guild-app", "macos", "developer-id", true)
	failRep := h.executor.Execute(ctx, &buildq.ClaimedJob{
		JobID:        "job_apple_fail_03",
		Kind:         buildq.KindPackage,
		NeedsSigning: true,
		Tool:         "/bin/sh",
		Args:         []string{failScript},
		Cmd:          "/bin/sh " + failScript,
		WorkDir:      workDir,
		TimeoutS:     30,
	}, buildrun.ExecutionHooks{
		Signing: &buildrun.JobSigningHints{
			AppKey:       "guild-app",
			Platform:     "macos",
			TeamID:       wp120AppleTeamID,
			ExportMethod: "developer-id",
		},
	})
	if failRep.State != buildq.StateFailed {
		t.Fatalf("expected failing build to end Failed, got %+v", failRep)
	}
	h.secRunner.mu.Lock()
	leftoverKC := len(h.secRunner.activeKeychains)
	h.secRunner.mu.Unlock()
	if leftoverKC != 0 {
		t.Fatalf("temp keychain leaked after failed build: %d active", leftoverKC)
	}
	if mounted, _ := h.ramDisk.ListMounted(ctx); len(mounted) != 0 {
		t.Fatalf("RAM disk leaked after failed build: %+v", mounted)
	}

	// Also prove deferred teardown cleans temp keychain, search list, profile & RAM disk when cancelled mid-flight!
	cancelScript := filepath.Join(workDir, "cancel-macos.sh")
	if err := os.WriteFile(cancelScript, []byte("#!/bin/sh\necho started\nsleep 30\n"), 0o755); err != nil {
		t.Fatalf("write cancel script: %v", err)
	}
	h.seedBuildJobRow("job_apple_cancel_04", "package", "guild-app", "macos", "developer-id", true)
	cancelCh := make(chan struct{})
	cancelRep := h.executor.Execute(ctx, &buildq.ClaimedJob{
		JobID:        "job_apple_cancel_04",
		Kind:         buildq.KindPackage,
		NeedsSigning: true,
		Tool:         "/bin/sh",
		Args:         []string{cancelScript},
		Cmd:          "/bin/sh " + cancelScript,
		WorkDir:      workDir,
		TimeoutS:     30,
	}, buildrun.ExecutionHooks{
		OnRunning: func(_ context.Context) error {
			go func() {
				time.Sleep(100 * time.Millisecond)
				close(cancelCh)
			}()
			return nil
		},
		CancelCh: cancelCh,
		Signing: &buildrun.JobSigningHints{
			AppKey:       "guild-app",
			Platform:     "macos",
			TeamID:       wp120AppleTeamID,
			ExportMethod: "developer-id",
		},
	})
	if cancelRep.State != buildq.StateCancelled {
		t.Fatalf("expected cancelled build to end Cancelled, got %+v", cancelRep)
	}
	h.secRunner.mu.Lock()
	cancelLeftoverKC := len(h.secRunner.activeKeychains)
	cancelSearchList := append([]string(nil), h.secRunner.searchList...)
	h.secRunner.mu.Unlock()
	if cancelLeftoverKC != 0 {
		t.Fatalf("temp keychain leaked after cancelled build: %d active", cancelLeftoverKC)
	}
	for _, kc := range cancelSearchList {
		if strings.Contains(kc, "guild-job-") {
			t.Fatalf("temp keychain still in search list after cancel: %v", cancelSearchList)
		}
	}
	if mounted, _ := h.ramDisk.ListMounted(ctx); len(mounted) != 0 {
		t.Fatalf("RAM disk leaked after cancelled build: %+v", mounted)
	}

	vrep, err := audit.Verify(ctx, h.st)
	if err != nil || !vrep.OK {
		t.Fatalf("audit.Verify failed: ok=%v err=%v", vrep.OK, err)
	}
}

// TestWP120_AppleUnconfirmedAccountFailsFastWithZeroRAMDisksAndKeychains proves WP-120 Acceptance (b):
//   - Apple developer_account in state `configured` (and `unconfigured`, `failed`)
//   - Fails in < 5 s with `developer_account_unconfirmed`, `signing.fail.accountUnconfirmed`
//   - Creates ZERO RAM disks and ZERO temp keychains!
func TestWP120_AppleUnconfirmedAccountFailsFastWithZeroRAMDisksAndKeychains(t *testing.T) {
	ctx := context.Background()
	h := newWP120Harness(t)

	workDir := filepath.Join(h.dir, "macos-unconfirmed")
	if err := os.MkdirAll(workDir, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	for _, state := range []string{"configured", "unconfigured", "failed"} {
		t.Run("status_"+state, func(t *testing.T) {
			if state != "unconfigured" {
				h.upsertDeveloperAccount("apple", wp120AppleTeamID, state)
			} else {
				_ = h.st.Tx(ctx, func(w *store.Writer) error {
					_, err := w.ExecContext(ctx, `DELETE FROM developer_account WHERE platform = 'apple'`)
					return err
				})
			}

			jobID := "job_unconf_" + state
			h.seedBuildJobRow(jobID, "package", "guild-app", "macos", "developer-id", true)

			var (
				logBuf  bytes.Buffer
				summary buildrun.JobSigningSummary
			)
			start := time.Now()
			rep := h.executor.Execute(ctx, &buildq.ClaimedJob{
				JobID:        jobID,
				Kind:         buildq.KindPackage,
				NeedsSigning: true,
				Tool:         "/bin/sh",
				Args:         []string{"-c", "echo should-never-run"},
				Cmd:          "/bin/sh -c 'echo should-never-run'",
				WorkDir:      workDir,
				TimeoutS:     60,
			}, buildrun.ExecutionHooks{
				OnLogChunk: func(_ context.Context, chunk buildq.LogChunk) error {
					logBuf.Write(chunk.Data)
					return nil
				},
				OnSigningEvent: func(_ context.Context, s buildrun.JobSigningSummary) {
					summary = s
				},
				Signing: &buildrun.JobSigningHints{
					AppKey:       "guild-app",
					Platform:     "macos",
					TeamID:       wp120AppleTeamID,
					ExportMethod: "developer-id",
				},
			})
			elapsed := time.Since(start)

			if elapsed >= 5*time.Second {
				t.Fatalf("unconfirmed gate took %s, want < 5s", elapsed)
			}
			if rep.State != buildq.StateFailed || rep.EndReason != buildq.EndReasonDeveloperAccountUnconfirmed || rep.ExitCode != buildrun.ExitCodeSigningPrecondition {
				t.Fatalf("unexpected report: %+v", rep)
			}
			wantEN := buildrun.FormatAccountUnconfirmedEN("apple")
			if !strings.Contains(rep.Summary, buildrun.MsgKeyAccountUnconfirmed) || !strings.Contains(rep.Summary, wantEN) {
				t.Fatalf("summary %q missing key %q or message %q", rep.Summary, buildrun.MsgKeyAccountUnconfirmed, wantEN)
			}
			if !strings.Contains(logBuf.String(), buildrun.MsgKeyAccountUnconfirmed) {
				t.Fatalf("stderr log %q missing key %q", logBuf.String(), buildrun.MsgKeyAccountUnconfirmed)
			}
			if !summary.AccountGateFailed || summary.RAMDiskUsed || summary.TempKeychainUsed {
				t.Fatalf("unexpected signing summary: %+v", summary)
			}
		})
	}

	// Assert ZERO RAM disks and ZERO keychains were ever created across all three runs!
	creates, _ := h.ramDisk.counts()
	if creates != 0 {
		t.Fatalf("expected 0 RAM disks created on unconfirmed account gate, got %d", creates)
	}
	h.secRunner.mu.Lock()
	secCalls := h.secRunner.securityCalls
	h.secRunner.mu.Unlock()
	if secCalls != 0 {
		t.Fatalf("expected 0 security/keychain calls on unconfirmed account gate, got %d", secCalls)
	}
	if evs, _ := h.hub.ListSigningEvents(ctx, 50); len(evs) != 0 {
		t.Fatalf("expected 0 signing_events on unconfirmed gate, got %d", len(evs))
	}
	// Verify ZH message helper as well.
	if gotZH := buildrun.FormatAccountUnconfirmedZH("apple"); gotZH != "请先在管理 › 开发者信息与签名中确认 Apple 开发者账号。" {
		t.Fatalf("unexpected ZH message: %q", gotZH)
	}
}

// TestWP120_AndroidPackageRAMDiskSigningPropertiesAndScrub proves WP-120 Acceptance (c):
//   - Android `package` writes `signing.properties` (mode 0600) strictly on RAM disk (never in worktree)
//   - Passes GUILDHALL_ANDROID_SIGNING_PROPERTIES only to the Gradle signing step
//   - Not blocked when Google Play account is unconfirmed (R23 APK outside Play), while Play upload IS blocked
//   - Scrubs decrypted keystore passwords (raw, base64, hex) 100% from job logs
func TestWP120_AndroidPackageRAMDiskSigningPropertiesAndScrub(t *testing.T) {
	ctx := context.Background()
	h := newWP120Harness(t)

	workDir := filepath.Join(h.dir, "android-repo")
	if err := os.MkdirAll(workDir, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	// Fake `./gradlew` inside workDir.
	gradlew := filepath.Join(workDir, "gradlew")
	storeB64 := base64.StdEncoding.EncodeToString([]byte(wp120AndroidStorePass))
	keyHex := hex.EncodeToString([]byte(wp120AndroidKeyPass))

	gradleScript := fmt.Sprintf(`#!/bin/sh
set -eu
props="$GUILDHALL_ANDROID_SIGNING_PROPERTIES"
test -n "$props"
test -f "$props"
test "$GUILD_SIGNING_PROPERTIES" = "$props"
echo "props_path=$props"
echo "version_code=$GUILD_VERSION_CODE"
echo "build_num=$GUILDHALL_BUILD_NUMBER"
# Verify signing.properties is NOT inside the git worktree and has mode 0600!
case "$props" in
  "$PWD"/*) echo "ERROR: signing.properties inside worktree!" >&2; exit 2 ;;
esac
perms="$(ls -l "$props" | awk '{print $1}')"
echo "props_perms=$perms"
case "$perms" in
  -rw-------*) ;;
  *) echo "ERROR: unexpected signing.properties perms: $perms" >&2; exit 3 ;;
esac
# Echo decrypted signing.properties + encoded passwords to prove 100%% log scrubbing!
cat "$props"
echo "LEAK_STORE_B64=%s"
echo "LEAK_KEY_HEX=%s" >&2
`, storeB64, keyHex)
	if err := os.WriteFile(gradlew, []byte(gradleScript), 0o755); err != nil {
		t.Fatalf("write fake gradlew: %v", err)
	}

	h.seedBuildJobRow("job_android_pkg_01", "package", "guild-app", "android", "play-upload", true)
	var (
		logMu   sync.Mutex
		logBuf  bytes.Buffer
		summary buildrun.JobSigningSummary
	)
	rep := h.executor.Execute(ctx, &buildq.ClaimedJob{
		JobID:        "job_android_pkg_01",
		Kind:         buildq.KindPackage,
		NeedsSigning: true,
		Tool:         "./gradlew",
		Args:         []string{":app:assembleRelease"},
		Cmd:          "./gradlew :app:assembleRelease",
		WorkDir:      workDir,
		TimeoutS:     60,
	}, buildrun.ExecutionHooks{
		OnLogChunk: func(_ context.Context, chunk buildq.LogChunk) error {
			logMu.Lock()
			defer logMu.Unlock()
			logBuf.Write(chunk.Data)
			return nil
		},
		OnSigningEvent: func(_ context.Context, s buildrun.JobSigningSummary) {
			summary = s
		},
		Signing: &buildrun.JobSigningHints{
			AppKey:           "guild-app",
			Platform:         "android",
			ExportMethod:     "play-upload",
			MarketingVersion: "2.3.4",
		},
	})
	logs := logBuf.String()
	if rep.State != buildq.StateSucceeded || rep.ExitCode != 0 {
		t.Fatalf("Android package job failed: %+v\nlogs:\n%s", rep, logs)
	}
	if !summary.AndroidPropsOnRAMDisk || !summary.RAMDiskUsed || !summary.RAMDiskCleaned {
		t.Fatalf("unexpected Android signing summary: %+v", summary)
	}
	if _, err := os.Stat(filepath.Join(workDir, "signing.properties")); !os.IsNotExist(err) {
		t.Fatal("signing.properties was written inside worktree!")
	}
	for _, secretVal := range []string{wp120AndroidStorePass, wp120AndroidKeyPass, storeB64, keyHex} {
		if strings.Contains(logs, secretVal) {
			t.Fatalf("Android keystore secret %q leaked into job logs:\n%s", secretVal, logs)
		}
	}
	if !strings.Contains(logs, "[redacted:") {
		t.Fatalf("expected [redacted:...] markers in Android logs:\n%s", logs)
	}
	if mounted, _ := h.ramDisk.ListMounted(ctx); len(mounted) != 0 {
		t.Fatalf("Android RAM disk still mounted after job: %+v", mounted)
	}

	// Non-Gradle tool without ForceSigningStep does NOT receive GUILDHALL_ANDROID_SIGNING_PROPERTIES.
	h.seedBuildJobRow("job_android_nonstep_02", "package", "guild-app", "android", "play-upload", true)
	nonStepRep := h.executor.Execute(ctx, &buildq.ClaimedJob{
		JobID:        "job_android_nonstep_02",
		Kind:         buildq.KindPackage,
		NeedsSigning: true,
		Tool:         "/bin/sh",
		Args:         []string{"-c", `test -z "${GUILDHALL_ANDROID_SIGNING_PROPERTIES:-}"`},
		Cmd:          `/bin/sh -c 'test -z "${GUILDHALL_ANDROID_SIGNING_PROPERTIES:-}"'`,
		WorkDir:      workDir,
		TimeoutS:     30,
	}, buildrun.ExecutionHooks{
		Signing: &buildrun.JobSigningHints{
			AppKey:   "guild-app",
			Platform: "android",
		},
	})
	if nonStepRep.State != buildq.StateSucceeded {
		t.Fatalf("expected non-signing step to NOT receive GUILDHALL_ANDROID_SIGNING_PROPERTIES: %+v", nonStepRep)
	}

	// Play upload job with unconfirmed Google Play account IS blocked with 0 new RAM disks!
	createsBefore, _ := h.ramDisk.counts()
	h.seedBuildJobRow("job_play_upload_03", "upload", "guild-app", "android", "play-upload", true)
	playRep := h.executor.Execute(ctx, &buildq.ClaimedJob{
		JobID:        "job_play_upload_03",
		Kind:         buildq.KindUpload,
		NeedsSigning: true,
		Tool:         "/bin/sh",
		Args:         []string{"-c", "echo never"},
		Cmd:          "/bin/sh -c 'echo never'",
		WorkDir:      workDir,
		TimeoutS:     30,
	}, buildrun.ExecutionHooks{
		Signing: &buildrun.JobSigningHints{
			AppKey:   "guild-app",
			Platform: "android",
			Channel:  "play-internal",
		},
	})
	createsAfter, _ := h.ramDisk.counts()
	if playRep.State != buildq.StateFailed || playRep.EndReason != buildq.EndReasonDeveloperAccountUnconfirmed {
		t.Fatalf("expected Play upload to fail with developer_account_unconfirmed, got %+v", playRep)
	}
	if createsAfter != createsBefore {
		t.Fatalf("expected 0 new RAM disks for blocked Play upload, got %d", createsAfter-createsBefore)
	}
}

// TestWP120_WindowsBuildProvidersEndToEnd proves Windows builds inside buildrun.Executor across
// all v6 provider modes: `none` (unsigned, never blocked, 0 RAM disks), `self_signed_test`,
// `local_pfx` (CA-verified + password scrubbed), and `external` (refused).
func TestWP120_WindowsBuildProvidersEndToEnd(t *testing.T) {
	ctx := context.Background()
	h := newWP120Harness(t)

	workDir := filepath.Join(h.dir, "win-repo")
	if err := os.MkdirAll(workDir, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	winScript := filepath.Join(workDir, "build-win.sh")
	if err := os.WriteFile(winScript, []byte(`#!/bin/sh
set -eu
echo "build_number=$GUILDHALL_BUILD_NUMBER"
echo "msix_version=$GUILDHALL_MSIX_VERSION"
echo "publisher=$GUILDHALL_WINDOWS_PUBLISHER"
mkdir -p "$PWD/out"
echo "PK\x03\x04msix-build-$GUILDHALL_BUILD_NUMBER" > "$PWD/out/GuildApp.msix"
`), 0o755); err != nil {
		t.Fatalf("write win script: %v", err)
	}

	// 1. Fresh hub provider is "none": Windows release succeeds unsigned with 0 confirmed accounts and 0 RAM disks!
	var noneLogs bytes.Buffer
	var noneSum buildrun.JobSigningSummary
	noneRep := h.executor.Execute(ctx, &buildq.ClaimedJob{
		JobID:        "job_win_none_01",
		Kind:         buildq.KindRelease,
		NeedsSigning: true,
		Tool:         "/bin/sh",
		Args:         []string{winScript},
		Cmd:          "/bin/sh " + winScript,
		WorkDir:      workDir,
		TimeoutS:     60,
	}, buildrun.ExecutionHooks{
		OnLogChunk: func(_ context.Context, chunk buildq.LogChunk) error {
			noneLogs.Write(chunk.Data)
			return nil
		},
		OnSigningEvent: func(_ context.Context, s buildrun.JobSigningSummary) {
			noneSum = s
		},
		Signing: &buildrun.JobSigningHints{
			AppKey:           "guild-app",
			Platform:         "windows",
			MarketingVersion: "1.2.3",
			ArtifactPath:     "out/GuildApp.msix",
		},
	})
	if noneRep.State != buildq.StateSucceeded {
		t.Fatalf("Windows none release failed: %+v\nlogs:\n%s", noneRep, noneLogs.String())
	}
	if noneRep.SignedWith == nil || noneRep.SignedWith.Label != signer.WindowsLabelUnsigned || !strings.Contains(noneRep.SigningSummary, "Unsigned") {
		t.Fatalf("expected Unsigned SignedWith, got signedWith=%+v summary=%q", noneRep.SignedWith, noneRep.SigningSummary)
	}
	if !strings.Contains(noneLogs.String(), "msix_version=1.2.3.1") || !strings.Contains(noneLogs.String(), signer.WindowsUnsignedPublisherOID) {
		t.Fatalf("missing MSIX 4-part version or unsigned publisher OID in logs:\n%s", noneLogs.String())
	}
	if creates, _ := h.ramDisk.counts(); creates != 0 || noneSum.RAMDiskUsed {
		t.Fatalf("expected 0 RAM disks for Windows provider none, creates=%d sum=%+v", creates, noneSum)
	}

	// 2. Switch hub setting `signing.windows.provider` to `self_signed_test`.
	if _, err := h.reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyWindowsSigningProvider,
		ValueJSON: `"self_signed_test"`,
		ActorID:   "mem_rm",
		Confirm:   true,
	}); err != nil {
		t.Fatalf("set self_signed_test: %v", err)
	}
	h.seedBuildJobRow("job_win_sst_02", "release", "guild-win-test", "windows", "self_signed_test", true)
	sstRep := h.executor.Execute(ctx, &buildq.ClaimedJob{
		JobID:        "job_win_sst_02",
		Kind:         buildq.KindRelease,
		NeedsSigning: true,
		Tool:         "/bin/sh",
		Args:         []string{winScript},
		Cmd:          "/bin/sh " + winScript,
		WorkDir:      workDir,
		TimeoutS:     60,
	}, buildrun.ExecutionHooks{
		Signing: &buildrun.JobSigningHints{
			AppKey:           "guild-win-test",
			Platform:         "windows",
			MarketingVersion: "1.2.3",
			ArtifactPath:     "out/GuildApp.msix",
		},
	})
	if sstRep.State != buildq.StateSucceeded {
		t.Fatalf("Windows self_signed_test release failed: %+v", sstRep)
	}
	if sstRep.SignedWith == nil || sstRep.SignedWith.Label != signer.WindowsLabelTestSigned || !strings.Contains(sstRep.SigningSummary, signer.WindowsLabelDisplayTestSignedEN) {
		t.Fatalf("expected Test-signed SignedWith, got signedWith=%+v summary=%q", sstRep.SignedWith, sstRep.SigningSummary)
	}

	// 3. Switch hub setting `signing.windows.provider` to `local_pfx`.
	if _, err := h.reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyWindowsSigningProvider,
		ValueJSON: `"local_pfx"`,
		ActorID:   "mem_rm",
		Confirm:   true,
	}); err != nil {
		t.Fatalf("set local_pfx: %v", err)
	}
	h.seedBuildJobRow("job_win_pfx_03", "release", "guild-app", "windows", "local_pfx", true)
	var pfxLogs bytes.Buffer
	pfxRep := h.executor.Execute(ctx, &buildq.ClaimedJob{
		JobID:        "job_win_pfx_03",
		Kind:         buildq.KindRelease,
		NeedsSigning: true,
		Tool:         "/bin/sh",
		Args:         []string{winScript},
		Cmd:          "/bin/sh " + winScript,
		WorkDir:      workDir,
		TimeoutS:     60,
	}, buildrun.ExecutionHooks{
		OnLogChunk: func(_ context.Context, chunk buildq.LogChunk) error {
			pfxLogs.Write(chunk.Data)
			return nil
		},
		Signing: &buildrun.JobSigningHints{
			AppKey:           "guild-app",
			Platform:         "windows",
			MarketingVersion: "1.2.3",
			TimestampURL:     "http://timestamp.digicert.com",
			ArtifactPath:     "out/GuildApp.msix",
		},
	})
	if pfxRep.State != buildq.StateSucceeded {
		t.Fatalf("Windows local_pfx release failed: %+v\nlogs:\n%s", pfxRep, pfxLogs.String())
	}
	if pfxRep.SignedWith == nil || pfxRep.SignedWith.Label != signer.WindowsLabelSigned {
		t.Fatalf("expected Signed label for local_pfx, got %+v", pfxRep.SignedWith)
	}
	if strings.Contains(pfxLogs.String(), wp120WinPFXPassword) {
		t.Fatalf("Windows PFX password leaked into job logs!")
	}
	if mounted, _ := h.ramDisk.ListMounted(ctx); len(mounted) != 0 {
		t.Fatalf("Windows RAM disk still mounted after local_pfx job: %+v", mounted)
	}

	// 4. External provider fails fast with provider_not_implemented and 0 new RAM disks.
	createsBeforeExt, _ := h.ramDisk.counts()
	extRep := h.executor.Execute(ctx, &buildq.ClaimedJob{
		JobID:        "job_win_ext_04",
		Kind:         buildq.KindRelease,
		NeedsSigning: true,
		Tool:         "/bin/sh",
		Args:         []string{winScript},
		Cmd:          "/bin/sh " + winScript,
		WorkDir:      workDir,
		TimeoutS:     30,
	}, buildrun.ExecutionHooks{
		Signing: &buildrun.JobSigningHints{
			AppKey:          "guild-app",
			Platform:        "windows",
			WindowsProvider: signer.WindowsProviderExternal,
		},
	})
	createsAfterExt, _ := h.ramDisk.counts()
	if extRep.State != buildq.StateFailed || extRep.EndReason != signer.ReasonProviderNotImplemented {
		t.Fatalf("expected external Windows build to fail with provider_not_implemented, got %+v", extRep)
	}
	if createsAfterExt != createsBeforeExt {
		t.Fatalf("expected 0 new RAM disks for external provider, got %d", createsAfterExt-createsBeforeExt)
	}
}
