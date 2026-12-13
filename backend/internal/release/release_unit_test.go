package release_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/release"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
)

func TestRefPolicy_ProtectedBranchesAndReleaseTags(t *testing.T) {
	pol := release.DefaultRefPolicy()

	allowed := []string{
		"main",
		"refs/heads/main",
		"release/1.2",
		"release/2027.02",
		"refs/heads/release/2.0",
		"v1.0.0",
		"v2.13.4-rc.1",
		"v1.2.3+build.42",
		"refs/tags/v3.0.0",
	}
	for _, ref := range allowed {
		if !pol.IsAllowedRef(ref) {
			t.Errorf("DefaultRefPolicy().IsAllowedRef(%q) = false, want true", ref)
		}
	}

	refused := []string{
		"",
		"   ",
		"gh/thr_123/feature",
		"refs/heads/gh/thr_123/feature",
		"feat/login",
		"fix/crash",
		"develop",
		"v-experiment",
		"vfoo",
		"refs/tags/main",      // main is a branch, not a release tag
		"refs/heads/v1.0.0",   // explicit branch named like tag is not a protected branch
		"release/",            // empty suffix under release/*
		"refs/heads/release/", // empty suffix
		"refs/tags/gh/v1.0.0", // gh/ prefix always refused
	}
	for _, ref := range refused {
		if pol.IsAllowedRef(ref) {
			t.Errorf("DefaultRefPolicy().IsAllowedRef(%q) = true, want false", ref)
		}
	}

	// Custom guild.yaml patterns work cleanly.
	custom := release.RefPolicy{
		ProtectedBranches: []string{"main", "hotfix/*"},
		ReleaseTags:       []string{"ios-v*"},
	}
	if !custom.IsAllowedRef("hotfix/urgent-fix") || !custom.IsAllowedRef("ios-v1.0.0") {
		t.Fatalf("custom policy rejected expected allowed refs")
	}
	if custom.IsAllowedRef("release/1.0") {
		t.Fatalf("custom policy allowed unconfigured branch release/1.0")
	}
}

func TestDownloadCatalog_HTTPPathsSecurityPersistenceAndWindowsLabels(t *testing.T) {
	dir := t.TempDir()
	cat, err := release.NewDownloadCatalog(dir, "/downloads", nil, nil)
	if err != nil {
		t.Fatalf("NewDownloadCatalog: %v", err)
	}

	msixData := []byte("signed-msix-payload-windows-test")
	sumBytes := sha256.Sum256(msixData)
	sumHex := hex.EncodeToString(sumBytes[:])

	// Checksum mismatch MUST fail cleanly.
	if _, err := cat.Publish(t.Context(), release.PublishDownloadInput{
		AppKey:          "guild-hall",
		Version:         "v1.0.0",
		BuildNumber:     10,
		Platform:        "windows",
		Filename:        "GuildHall-1.0.0.msix",
		Data:            msixData,
		ExpectedSHA256:  strings.Repeat("0", 64),
		WindowsProvider: signer.WindowsProviderNone,
	}); err == nil {
		t.Fatalf("expected checksum mismatch error on Publish")
	}

	// Publish Windows `none` and `self_signed_test` artifacts.
	artNone, err := cat.Publish(t.Context(), release.PublishDownloadInput{
		AppKey:          "guild-hall",
		Version:         "v1.0.0",
		BuildNumber:     10,
		Platform:        "windows",
		Filename:        "GuildHall-unsigned.msix",
		Data:            msixData,
		ExpectedSHA256:  sumHex,
		WindowsProvider: signer.WindowsProviderNone,
	})
	if err != nil {
		t.Fatalf("Publish windows none: %v", err)
	}
	if artNone.SigningLabel != "unsigned" || artNone.SmartScreenNoteEN == "" || artNone.SmartScreenNoteZH == "" {
		t.Fatalf("windows none artifact missing label or SmartScreen notes: %+v", artNone)
	}

	artTest, err := cat.Publish(t.Context(), release.PublishDownloadInput{
		AppKey:          "guild-hall",
		Version:         "v1.0.0",
		BuildNumber:     11,
		Platform:        "windows",
		Filename:        "GuildHall-testsigned.msix",
		Data:            msixData,
		WindowsProvider: signer.WindowsProviderSelfSignedTest,
	})
	if err != nil {
		t.Fatalf("Publish windows self_signed_test: %v", err)
	}
	if artTest.SigningLabel != "test_signed" || artTest.SigningLabelEN != "Test-signed, internal only" || artTest.SigningLabelZH != "测试签名，仅限内部" {
		t.Fatalf("windows self_signed_test artifact label = %+v", artTest)
	}

	// Re-open DownloadCatalog from disk (simulating hub restart) and verify persistence.
	cat2, err := release.NewDownloadCatalog(dir, "/downloads", nil, nil)
	if err != nil {
		t.Fatalf("re-open NewDownloadCatalog: %v", err)
	}
	h := cat2.Handler()

	// POST -> 405 Method Not Allowed.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/downloads/", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /downloads/ status = %d, want 405", rec.Code)
	}

	// Path traversal -> 400 Bad Request.
	for _, bad := range []string{"/downloads/../secret", "/downloads/guild-hall/..%2f/foo", "/downloads/guild-hall/v1.0.0/.."} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, bad, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %s status = %d, want 400", bad, rec.Code)
		}
	}

	// HTML index includes SmartScreen note & signing label.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/downloads/guild-hall/v1.0.0/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET HTML index status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Unsigned") || !strings.Contains(body, signer.WindowsSmartScreenNoteEN) || !strings.Contains(body, "Test-signed, internal only") {
		t.Fatalf("HTML index missing V6 Windows labels/SmartScreen notes:\n%s", body)
	}

	// JSON listing.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/downloads/guild-hall/v1.0.0/?format=json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET JSON index status = %d, want 200", rec.Code)
	}
	var jsonOut struct {
		Artifacts []release.DownloadArtifact `json:"artifacts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &jsonOut); err != nil {
		t.Fatalf("decode JSON index: %v", err)
	}
	if len(jsonOut.Artifacts) != 2 {
		t.Fatalf("JSON artifacts count = %d, want 2", len(jsonOut.Artifacts))
	}

	// HEAD artifact sets checksum & signing headers with empty body.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, artNone.DownloadURL, nil))
	if rec.Code != http.StatusOK || rec.Header().Get("X-Checksum-SHA256") != sumHex || rec.Body.Len() != 0 {
		t.Fatalf("HEAD artifact code=%d sha=%q bodyLen=%d", rec.Code, rec.Header().Get("X-Checksum-SHA256"), rec.Body.Len())
	}

	// GET .sha256 checksum file.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, artNone.ChecksumURL, nil))
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), sumHex+"  GuildHall-unsigned.msix") {
		t.Fatalf("GET .sha256 code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestValidateUploadPayloadNoSecrets(t *testing.T) {
	safe := []byte(`{"job_id":"job_1","asc_key_path":"apple/asc/key.p8.sops","service_account_path":"android/play.json.sops"}`)
	if err := release.ValidateUploadPayloadNoSecrets(safe); err != nil {
		t.Fatalf("safe payload rejected: %v", err)
	}

	secretSamples := []string{
		`{"key":"-----BEGIN PRIVATE KEY-----\nMIGH..."}`,
		`{"age":"AGE-SECRET-KEY-1QQQQQQQQQQQQ"}`,
		`{"play":{"type":"service_account","private_key":"secret"}}`,
		`{"env":"MATCH_PASSWORD=supersecret"}`,
		`{"props":"storePassword=secret123"}`,
		`{"props":"keyPassword=secret456"}`,
	}
	for _, bad := range secretSamples {
		if err := release.ValidateUploadPayloadNoSecrets([]byte(bad)); err == nil {
			t.Errorf("ValidateUploadPayloadNoSecrets(%s) = nil, want error", bad)
		}
	}
}

func TestPlanStoreUpload_RefusesHeldJobAndRunsNotarizationAndRoleGuards(t *testing.T) {
	env := newWP121Env(t, envOpts{})
	if err := env.outbox.Start(env.ctx); err != nil {
		t.Fatalf("outbox.Start: %v", err)
	}
	defer env.outbox.Stop()

	buildNum := int64(40)
	sub, err := env.svc.SubmitReleaseJob(env.ctx, release.SubmitReleaseInput{
		IdempotencyKey: "unit-notarize-held-1",
		Kind:           buildq.KindRelease,
		ProjectID:      "prj_1",
		ThreadID:       "thr_rel1",
		InitiatorID:    "mem_lead",
		AppRepoDir:     env.appRepoDir,
		Ref:            "v1.4.0",
		Platform:       "macos",
		Channel:        "notarize",
		AppKey:         "guild-hall",
		Version:        "1.4.0",
		BuildNumber:    &buildNum,
	})
	if err != nil {
		t.Fatalf("SubmitReleaseJob: %v", err)
	}

	// Attempting to plan store upload while job is still Held MUST be refused with signoff_required!
	_, err = env.svc.PlanStoreUpload(env.ctx, release.PlanUploadInput{
		JobID:        sub.Job.ID,
		ThreadID:     "thr_rel1",
		InitiatorID:  "mem_lead",
		AppKey:       "guild-hall",
		Platform:     "macos",
		Channel:      "notarize",
		BundleID:     "com.guildhall.app.mac",
		Version:      "1.4.0",
		BuildNumber:  40,
		ArtifactPath: "/tmp/GuildHall-1.4.0.dmg",
		Staple:       true,
	})
	if err == nil || release.ReasonOf(err) != "signoff_required" {
		t.Fatalf("PlanStoreUpload on Held job err = %v (reason=%q), want signoff_required", err, release.ReasonOf(err))
	}

	// Release manager signs off via Feishu ApprovalHandler callback!
	if err := env.svc.OnApprovalResolved(env.ctx, feishu.ApprovalResolution{
		Kind:             feishu.ApprovalKindRelease,
		ApprovalID:       sub.SignOffRequest.GetRequestId(),
		JobID:            sub.Job.ID,
		Decision:         feishu.ApprovalDecisionApproved,
		ApproverMemberID: "mem_rm1",
		InstanceCode:     "inst_unit_1",
	}); err != nil {
		t.Fatalf("OnApprovalResolved(approved): %v", err)
	}

	// Now plan macOS notarization and verify xcrun notarytool executor + read-only checker run cleanly!
	planRes, err := env.svc.PlanStoreUpload(env.ctx, release.PlanUploadInput{
		JobID:        sub.Job.ID,
		ThreadID:     "thr_rel1",
		InitiatorID:  "mem_rm1",
		AppKey:       "guild-hall",
		Platform:     "macos",
		Channel:      "notarize",
		BundleID:     "com.guildhall.app.mac",
		Version:      "1.4.0",
		BuildNumber:  40,
		ArtifactPath: "/tmp/GuildHall-1.4.0.dmg",
		ASCKeyPath:   "apple/asc/ci-upload.p8.sops",
		Staple:       true,
	})
	if err != nil {
		t.Fatalf("PlanStoreUpload(notarize): %v", err)
	}
	if planRes.SideEffect == nil || planRes.SideEffect.Kind != outbox.KindNotarizeMacOS {
		t.Fatalf("expected notarize.macos side_effect, got %+v", planRes.SideEffect)
	}
	waitForSideEffectState(t, env.ctx, env.outbox, planRes.SideEffect.ID, outbox.StateConfirmed)

	env.notary.mu.Lock()
	notaryCalls := len(env.notary.calls)
	env.notary.mu.Unlock()
	if notaryCalls != 1 {
		t.Fatalf("notary calls = %d, want 1", notaryCalls)
	}

	// Non-release_manager MUST be refused from calling CheckUploadSideEffect.
	if _, err := env.svc.CheckUploadSideEffect(env.ctx, "mem_lead", planRes.SideEffect.ID); err == nil || release.ReasonOf(err) != "release_manager_required" {
		t.Fatalf("lead CheckUploadSideEffect err = %v (reason=%q), want release_manager_required", err, release.ReasonOf(err))
	}
	chk, err := env.svc.CheckUploadSideEffect(env.ctx, "mem_rm1", planRes.SideEffect.ID)
	if err != nil || !chk.Found {
		t.Fatalf("release_manager CheckUploadSideEffect = (%+v, %v), want Found=true", chk, err)
	}
}

func TestSignOffDeclineCancelsHeldJobAndMCPCheckerMatchesPolicy(t *testing.T) {
	env := newWP121Env(t, envOpts{})

	buildNum := int64(200)
	sub, err := env.svc.SubmitReleaseJob(env.ctx, release.SubmitReleaseInput{
		IdempotencyKey: "unit-decline-1",
		Kind:           buildq.KindRelease,
		ProjectID:      "prj_1",
		ThreadID:       "thr_rel1",
		InitiatorID:    "mem_lead",
		AppRepoDir:     env.appRepoDir,
		Ref:            "release/2.0",
		Platform:       "apple",
		Channel:        "testflight",
		AppKey:         "guild-hall",
		Version:        "2.0.0",
		BuildNumber:    &buildNum,
	})
	if err != nil {
		t.Fatalf("SubmitReleaseJob: %v", err)
	}

	// Verify LookupSignOffThread & ProcessSignOff (relay.SignOffProcessor contract).
	thrID, prjID, jobID, found, err := env.svc.LookupSignOffThread(env.ctx, sub.SignOffRequest.GetRequestId())
	if err != nil || !found || thrID != "thr_rel1" || prjID != "prj_1" || jobID != sub.Job.ID {
		t.Fatalf("LookupSignOffThread = (%q, %q, %q, %v, %v)", thrID, prjID, jobID, found, err)
	}

	declined, err := env.svc.ProcessSignOff(env.ctx, policy.Actor{MemberID: "mem_rm1"}, &v1.SignOffReleaseRequest{
		RequestId:      sub.SignOffRequest.GetRequestId(),
		Decision:       v1.SignOffDecision_SIGN_OFF_DECISION_DECLINE,
		Note:           "missing changelog",
		IdempotencyKey: "decline-idem-1",
	})
	if err != nil {
		t.Fatalf("ProcessSignOff(DECLINE): %v", err)
	}
	if declined.GetState() != v1.SignOffState_SIGN_OFF_STATE_DECLINED {
		t.Fatalf("declined state = %v, want DECLINED", declined.GetState())
	}
	jobAfter, err := env.buildq.GetJob(env.ctx, sub.Job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if jobAfter.State != buildq.StateCancelled {
		t.Fatalf("declined job state = %s, want cancelled", jobAfter.State)
	}

	// Verify MCPBuildSigningChecker reflects ref policy, dev accounts, and settings.
	mcpChk := env.svc.MCPBuildSigningChecker()
	okMain, _ := mcpChk.IsProtectedOrReleaseRef(env.ctx, "", "main")
	okFeat, _ := mcpChk.IsProtectedOrReleaseRef(env.ctx, "", "gh/feat/bad")
	if !okMain || okFeat {
		t.Fatalf("MCP IsProtectedOrReleaseRef(main=%v, gh/feat/bad=%v), want (true, false)", okMain, okFeat)
	}
	playOn, _ := mcpChk.PlayInternalEnabled(env.ctx)
	winProv, _ := mcpChk.WindowsSigningProvider(env.ctx)
	appleConfirmed, _ := mcpChk.DeveloperAccountConfirmed(env.ctx, "apple")
	if playOn || winProv != signer.WindowsProviderNone || !appleConfirmed {
		t.Fatalf("MCP checker state: playOn=%v winProv=%q appleConfirmed=%v", playOn, winProv, appleConfirmed)
	}
}

func TestExpiryRenewalClearsAlertAndFormatWeeklyLinesBilingual(t *testing.T) {
	start := time.Date(2027, 2, 1, 6, 0, 0, 0, time.UTC)
	env := newWP121Env(t, envOpts{startTime: start})

	exp6d := start.Add(6 * 24 * time.Hour).Format(time.RFC3339)
	mustWriteFile(t, filepath.Join(env.devinfoDir, "registry", "credentials.yaml"), fmt.Sprintf(`secrets:
  - id: cert_renew_test
    kind: apple_distribution_cert
    path: apple/certs/renew.p12.sops
    owner: mem_rm1
    created: "2026-02-07"
    expires: %q
    rotate_every: 365d
    used_by: [guild-hall]
    last_rotated: "2026-02-07"
`, exp6d))

	// 6 days before expiry -> T-7 warning alert!
	res1, err := env.svc.RunExpiryMonitor(env.ctx)
	if err != nil {
		t.Fatalf("RunExpiryMonitor (6d): %v", err)
	}
	if res1.WarningCriticalCount != 1 {
		t.Fatalf("WarningCriticalCount = %d, want 1", res1.WarningCriticalCount)
	}

	// Verify bilingual weekly report formatting (EN + zh-Hans).
	sum, err := env.svc.ExpiringWithin30Days(env.ctx)
	if err != nil {
		t.Fatalf("ExpiringWithin30Days: %v", err)
	}
	linesEN := sum.FormatWeeklyLines(feishu.LocaleEN)
	linesZH := sum.FormatWeeklyLines(feishu.LocaleZhHans)
	if len(linesEN) < 2 || !strings.Contains(strings.Join(linesEN, "\n"), "No production certificate configured") {
		t.Fatalf("FormatWeeklyLines(EN) = %v", linesEN)
	}
	if len(linesZH) < 2 || !strings.Contains(strings.Join(linesZH, "\n"), "未配置正式证书") {
		t.Fatalf("FormatWeeklyLines(zh-Hans) = %v", linesZH)
	}

	// Renew certificate to +365 days (> 30 days away) -> notified_levels resets & alert clears!
	expRenewed := start.Add(365 * 24 * time.Hour).Format(time.RFC3339)
	mustWriteFile(t, filepath.Join(env.devinfoDir, "registry", "credentials.yaml"), fmt.Sprintf(`secrets:
  - id: cert_renew_test
    kind: apple_distribution_cert
    path: apple/certs/renew.p12.sops
    owner: mem_rm1
    created: "2027-02-01"
    expires: %q
    rotate_every: 365d
    used_by: [guild-hall]
    last_rotated: "2027-02-01"
`, expRenewed))

	res2, err := env.svc.RunExpiryMonitor(env.ctx)
	if err != nil {
		t.Fatalf("RunExpiryMonitor (renewed): %v", err)
	}
	if res2.WarningCriticalCount != 0 || res2.ExpiringWithin30d != 0 {
		t.Fatalf("after renewal: WarningCriticalCount=%d ExpiringWithin30d=%d, want 0/0",
			res2.WarningCriticalCount, res2.ExpiringWithin30d)
	}
	openAlerts, err := env.alerts.ListAlerts(env.ctx, "mem_owner", alerts.ListFilter{
		Kinds:      []string{alerts.KindSigningExpiry},
		Severities: []string{alerts.SeverityWarning, alerts.SeverityCritical},
	})
	if err != nil {
		t.Fatalf("ListAlerts after renewal: %v", err)
	}
	if len(openAlerts.Alerts) != 0 {
		t.Fatalf("expected renewed credential alert to be cleared, still open: %+v", openAlerts.Alerts)
	}

	// Verify LocalDirDevinfoSource handles missing registry files gracefully and parses real YAML.
	tmpDev := t.TempDir()
	src := &release.LocalDirDevinfoSource{Dir: tmpDev, CommitSHA: "abc123"}
	if sha, err := src.PinnedCommit(env.ctx); err != nil || sha != "abc123" {
		t.Fatalf("PinnedCommit = (%q, %v)", sha, err)
	}
	if creds, err := src.ReadCredentialsRegistry(env.ctx); err != nil || creds == nil {
		t.Fatalf("empty ReadCredentialsRegistry = (%+v, %v)", creds, err)
	}
	if apps, err := src.ReadAppRegistries(env.ctx); err != nil || len(apps) != 0 {
		t.Fatalf("empty ReadAppRegistries = (%+v, %v)", apps, err)
	}
	if err := os.MkdirAll(filepath.Join(tmpDev, "registry", "apps"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpDev, "registry", "apps", "demo.yaml"), []byte("key: demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if apps, err := src.ReadAppRegistries(env.ctx); err != nil || apps["demo"] == nil {
		t.Fatalf("populated ReadAppRegistries = (%+v, %v)", apps, err)
	}

	// Verify secret zeroing wipes all decrypted secret fields cleanly.
	cred := &release.EphemeralCredential{
		ASCKeyID:        "KEY123",
		ASCIssuerID:     "ISS123",
		ASCPrivateKey:   secrets.NewSecret("-----BEGIN PRIVATE KEY-----\nTOPSECRETASCVALUE123456\n-----END PRIVATE KEY-----"),
		PlayServiceJSON: secrets.NewSecret(`{"private_key":"TOPSECRETPLAYVALUE987654"}`),
		MatchPassword:   secrets.NewSecret("TOPSECRETMATCHPW"),
	}
	cred.Zero()
	if !cred.ASCPrivateKey.IsEmpty() || !cred.PlayServiceJSON.IsEmpty() || !cred.MatchPassword.IsEmpty() {
		t.Fatalf("EphemeralCredential.Zero did not wipe secret fields")
	}

	// Verify Windows `external` provider is cleanly refused with `provider_not_implemented` (R45).
	_, err = env.svc.PlanStoreUpload(env.ctx, release.PlanUploadInput{
		AppKey:           "guild-hall",
		Platform:         "windows",
		Version:          "1.0.0",
		BuildNumber:      1,
		ArtifactData:     []byte("msix"),
		WindowsProvider:  signer.WindowsProviderExternal,
		SkipSignOffCheck: true,
	})
	if err == nil || release.ReasonOf(err) != "provider_not_implemented" {
		t.Fatalf("PlanStoreUpload(windows external) err = %v (reason=%q), want provider_not_implemented", err, release.ReasonOf(err))
	}
}
