package signer_test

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
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type staticRoleResolver struct {
	roles map[string][]identity.RoleGrant
}

func (r staticRoleResolver) RolesOf(_ context.Context, memberID string) ([]identity.RoleGrant, error) {
	return append([]identity.RoleGrant(nil), r.roles[memberID]...), nil
}

func generateTestCAAndLeaf(t *testing.T, now time.Time, validDays int) (caCert *x509.Certificate, leafKey *rsa.PrivateKey, leafCert *x509.Certificate, roots *x509.CertPool) {
	t.Helper()

	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate test CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1001),
		Subject:               pkix.Name{CommonName: "Guild Hall Fixture Code Signing CA", Organization: []string{"Guild Hall Test CA"}},
		NotBefore:             now.Add(-24 * time.Hour),
		NotAfter:              now.Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create test CA cert: %v", err)
	}
	caCert, err = x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse test CA cert: %v", err)
	}

	leafKey, err = rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2002),
		Subject:               pkix.Name{CommonName: "Guild Hall Production Signer", Organization: []string{"Guild Hall Ltd"}, Country: []string{"CN"}},
		NotBefore:             now.Add(-1 * time.Hour).Truncate(time.Second),
		NotAfter:              now.Add(time.Duration(validDays) * 24 * time.Hour).Truncate(time.Second),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		BasicConstraintsValid: true,
		IsCA:                  false,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	leafCert, err = x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatalf("parse leaf cert: %v", err)
	}

	roots = x509.NewCertPool()
	roots.AddCert(caCert)
	return caCert, leafKey, leafCert, roots
}

type wp193Harness struct {
	t         *testing.T
	dir       string
	st        *store.Store
	auditLog  *audit.Log
	auditDir  string
	reg       *settings.Registry
	hub       *signer.HubService
	fetcher   *signer.MemoryRepoFetcher
	ageKP     struct{ recip, id string }
	ageProv   *signer.MemoryAgeIdentityProvider
	alerts    *recordingAlertRaiser
	roles     staticRoleResolver
	clock     *fakeClock
	winSvc    *signer.WindowsSigningService
	openedPRs []*signer.WindowsTestCertProposal
	roots     *x509.CertPool
}

func newWP193Harness(t *testing.T, roots *x509.CertPool) *wp193Harness {
	t.Helper()
	dir := t.TempDir()
	ctx := context.Background()

	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(dir, "guildhall.db"),
		CacheSizeBytes: 8 << 20,
		MmapSizeBytes:  16 << 20,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	clock := &fakeClock{now: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}

	auditDir := filepath.Join(dir, "audit")
	auditLog, err := audit.Open(st, audit.Options{
		Dir:          auditDir,
		SegmentFsync: -1,
		Now:          clock.Now,
	})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })

	// Seed members required by foreign keys (devinfo_pins.pinned_by -> member.id).
	err = st.Tx(ctx, func(w *store.Writer) error {
		for _, m := range []struct{ id, open, name string }{
			{"mem_rm", "ou_rm", "Release Manager"},
			{"mem_admin", "ou_admin", "Hub Admin"},
			{"mem_dev", "ou_dev", "Regular Developer"},
		} {
			if _, err := w.ExecContext(ctx,
				`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, ?, ?, 'en', 'active')`,
				m.id, m.open, m.name,
			); err != nil {
				return err
			}
		}
		_, err := w.ExecContext(ctx,
			`INSERT INTO build_job (id, kind, priority, state, enqueued_at, cmd, timeout_s)
			 VALUES ('job_verify_01', 'devinfo_verify', 'normal', 'Succeeded', ?, 'devinfo verify', 300)`,
			clock.Now().UnixMilli(),
		)
		return err
	})
	if err != nil {
		t.Fatalf("seed sqlite: %v", err)
	}

	roles := staticRoleResolver{
		roles: map[string][]identity.RoleGrant{
			"mem_rm":    {{MemberID: "mem_rm", Role: identity.RoleReleaseManager, Scope: identity.ScopeAll}},
			"mem_admin": {{MemberID: "mem_admin", Role: identity.RoleAdmin, Scope: identity.ScopeAll}},
			"mem_dev":   {{MemberID: "mem_dev", Role: identity.RoleDeveloper, Scope: identity.ScopeAll}},
		},
	}

	reg, err := settings.New(st, settings.Options{
		AuditLog: auditLog,
		Roles:    roles,
		Now:      clock.Now,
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

	fetcher := signer.NewMemoryRepoFetcher()
	alerts := &recordingAlertRaiser{}

	hub, err := signer.NewHubService(signer.HubOptions{
		Store:              st,
		Audit:              auditLog,
		Settings:           reg,
		DevinfoTokenMinter: signer.StaticDevinfoMinter{Token: secrets.NewSecret("ghs_wp193_ro_token")},
		RegistryFetcher:    fetcher,
		Alerts:             alerts,
		Now:                clock.Now,
	})
	if err != nil {
		t.Fatalf("NewHubService: %v", err)
	}

	h := &wp193Harness{
		t:        t,
		dir:      dir,
		st:       st,
		auditLog: auditLog,
		auditDir: auditDir,
		reg:      reg,
		hub:      hub,
		fetcher:  fetcher,
		ageProv:  ageProv,
		alerts:   alerts,
		roles:    roles,
		clock:    clock,
		roots:    roots,
	}
	h.ageKP.recip = kp.Recipient

	winSvc, err := signer.NewWindowsSigningService(signer.WindowsSigningServiceOptions{
		Store:        st,
		Audit:        auditLog,
		Settings:     reg,
		Roles:        roles,
		Hub:          hub,
		Fetcher:      fetcher,
		Identity:     ageProv,
		DefaultRoots: roots,
		ProposalOpener: signer.WindowsProposalOpenerFunc(func(_ context.Context, prop *signer.WindowsTestCertProposal) (signer.WindowsOpenedPR, error) {
			h.openedPRs = append(h.openedPRs, prop)
			return signer.WindowsOpenedPR{
				Number: 40 + len(h.openedPRs),
				URL:    "https://git.example.com/org/guild-devinfo/pull/41",
				Branch: prop.Branch,
			}, nil
		}),
		AgeRecipients:    []string{kp.Recipient},
		PublisherSubject: "CN=Guild Hall Test, O=Guild Hall, C=CN",
		TimestampURL:     "http://timestamp.digicert.com",
		TestCertKeyBits:  2048,
		ProbeDir:         dir,
		Alerts:           alerts,
		Now:              clock.Now,
	})
	if err != nil {
		t.Fatalf("NewWindowsSigningService: %v", err)
	}
	h.winSvc = winSvc
	return h
}

func TestPKCS12RoundTripAndPlaintextDetection(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	caCert, leafKey, leafCert, _ := generateTestCAAndLeaf(t, now, 365)

	pw := []byte("PfxRoundTripSecret_2026!")
	pfx, err := signer.EncodePFX(leafKey, leafCert, []*x509.Certificate{caCert}, pw)
	if err != nil {
		t.Fatalf("EncodePFX: %v", err)
	}

	// Verify devinfo's plaintext secret detector identifies our genuine RFC 7292 PFX bytes!
	findings := devinfo.DetectPlaintextSecrets("windows/certs/raw.pfx", pfx)
	foundPKCS12 := false
	for _, f := range findings {
		if f.Rule == devinfo.RulePlaintextPKCS12 {
			foundPKCS12 = true
			break
		}
	}
	if !foundPKCS12 {
		t.Fatalf("expected devinfo.DetectPlaintextSecrets to flag raw PFX as %s, got %+v", devinfo.RulePlaintextPKCS12, findings)
	}

	// Valid password round-trip.
	dec, err := signer.DecodePFX(pfx, pw)
	if err != nil {
		t.Fatalf("DecodePFX: %v", err)
	}
	if !bytes.Equal(dec.Leaf.Raw, leafCert.Raw) {
		t.Fatalf("decoded leaf cert does not match original")
	}
	if len(dec.CACerts) != 1 || !bytes.Equal(dec.CACerts[0].Raw, caCert.Raw) {
		t.Fatalf("decoded CA chain mismatch: got %d certs", len(dec.CACerts))
	}
	if dec.Thumbprint != signer.CertThumbprintSHA1(leafCert.Raw) {
		t.Fatalf("thumbprint mismatch: got %s", dec.Thumbprint)
	}

	// Wrong password must fail MAC/decryption.
	if _, err := signer.DecodePFX(pfx, []byte("wrong-password-123")); err == nil {
		t.Fatal("DecodePFX succeeded with wrong password; expected MAC/decrypt failure")
	}

	// Corrupted PFX must fail MAC verification.
	corrupted := append([]byte(nil), pfx...)
	corrupted[len(corrupted)-3] ^= 0xFF
	if _, err := signer.DecodePFX(corrupted, pw); err == nil {
		t.Fatal("DecodePFX succeeded on tampered PFX; expected MAC failure")
	}
}

func TestFormatMSIXVersionAndWindowsPublisher(t *testing.T) {
	// Sideloaded mapping: MAJOR.MINOR.PATCH.<build % 65536>
	v, err := signer.FormatMSIXVersion("1.4.2", 42, false)
	if err != nil || v != "1.4.2.42" {
		t.Fatalf("FormatMSIXVersion sideload = (%q, %v), want 1.4.2.42", v, err)
	}
	vWrap, err := signer.FormatMSIXVersion("v2.0.1-rc.1", 65539, false)
	if err != nil || vWrap != "2.0.1.3" {
		t.Fatalf("FormatMSIXVersion wrap = (%q, %v), want 2.0.1.3", vWrap, err)
	}
	// Store mapping: MAJOR.MINOR.<build % 65536>.0
	vStore, err := signer.FormatMSIXVersion("1.4.2", 42, true)
	if err != nil || vStore != "1.4.42.0" {
		t.Fatalf("FormatMSIXVersion store = (%q, %v), want 1.4.42.0", vStore, err)
	}

	// PublisherFor unsigned appends required Windows 11 AllowUnsigned OID.
	unsignedPub := signer.WindowsPublisherFor(signer.WindowsProviderNone, "CN=Acme, O=Acme")
	if !strings.Contains(unsignedPub, signer.WindowsUnsignedPublisherOID) {
		t.Fatalf("unsigned publisher %q missing OID %s", unsignedPub, signer.WindowsUnsignedPublisherOID)
	}
	signedPub := signer.WindowsPublisherFor(signer.WindowsProviderLocalPFX, "CN=Acme, O=Acme")
	if signedPub != "CN=Acme, O=Acme" {
		t.Fatalf("signed publisher = %q, want CN=Acme, O=Acme", signedPub)
	}
}

func TestWP193_FreshHubProviderNone(t *testing.T) {
	ctx := context.Background()
	h := newWP193Harness(t, nil)

	// (a) Fresh hub defaults to provider "none".
	prov, ver, err := h.winSvc.CurrentProvider(ctx)
	if err != nil {
		t.Fatalf("CurrentProvider: %v", err)
	}
	if prov != signer.WindowsProviderNone {
		t.Fatalf("fresh hub provider = %q, want %q", prov, signer.WindowsProviderNone)
	}
	if ver != 1 {
		t.Fatalf("fresh hub seeded version = %d, want 1", ver)
	}

	// TestWindowsSigning via Connect RPC handler returns "Nothing to sign: builds are Unsigned".
	handler := signer.NewWindowsSigningHandler(h.winSvc)
	rmCtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_rm", ClientKind: identity.ClientKindMacOS})

	getResp, err := handler.GetWindowsSigningProvider(rmCtx, &v1.GetWindowsSigningProviderRequest{})
	if err != nil {
		t.Fatalf("GetWindowsSigningProvider: %v", err)
	}
	if getResp.GetProvider().GetProvider() != v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_NONE {
		t.Fatalf("proto provider = %v, want NONE", getResp.GetProvider().GetProvider())
	}
	if getResp.GetProvider().GetLabelKey() != signer.WindowsLabelKeyUnsigned {
		t.Fatalf("label_key = %q, want %q", getResp.GetProvider().GetLabelKey(), signer.WindowsLabelKeyUnsigned)
	}
	if getResp.GetProvider().CertExpiresAt != nil {
		t.Fatalf("expected nil cert_expires_at for provider none, got %v", *getResp.GetProvider().CertExpiresAt)
	}

	testResp, err := handler.TestWindowsSigning(rmCtx, &v1.TestWindowsSigningRequest{})
	if err != nil {
		t.Fatalf("TestWindowsSigning: %v", err)
	}
	if testResp.GetResult().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("TestWindowsSigning state = %v, want PASSED", testResp.GetResult().GetState())
	}
	if testResp.GetResult().GetSummary() != signer.WindowsNoneTestSummary {
		t.Fatalf("TestWindowsSigning summary = %q, want %q", testResp.GetResult().GetSummary(), signer.WindowsNoneTestSummary)
	}

	// ActiveSigner.Sign on fixture MSIX produces Unsigned label + SmartScreen note.
	msixPath := filepath.Join(h.dir, "GuildHall.App.msix")
	if err := os.WriteFile(msixPath, []byte("PK\x03\x04unsigned-msix-payload"), 0o600); err != nil {
		t.Fatalf("write fixture msix: %v", err)
	}
	ws, err := h.winSvc.ActiveSigner(ctx, "", nil, "job_none_01")
	if err != nil {
		t.Fatalf("ActiveSigner: %v", err)
	}
	signRes, err := ws.Sign(ctx, msixPath)
	if err != nil {
		t.Fatalf("NoneWindowsSigner.Sign: %v", err)
	}
	if signRes.Label != signer.WindowsLabelUnsigned || signRes.LabelDisplayEN != "Unsigned" || signRes.LabelDisplayZH != "未签名" {
		t.Fatalf("unexpected unsigned sign result: %+v", signRes)
	}
	if signRes.SmartScreenNoteEN != signer.WindowsSmartScreenNoteEN {
		t.Fatalf("missing SmartScreen note: %+v", signRes)
	}
	if exp, err := ws.Expiry(ctx); err != nil || exp != nil {
		t.Fatalf("NoneWindowsSigner.Expiry = (%v, %v), want (nil, nil)", exp, err)
	}

	// Expiry monitor reports informational state and zero alerts above info.
	expState, err := h.winSvc.CheckExpiryState(ctx)
	if err != nil {
		t.Fatalf("CheckExpiryState: %v", err)
	}
	if !expState.Informational || expState.Level != v1.ExpiryLevel_EXPIRY_LEVEL_INFORMATIONAL || expState.MessageEN != signer.WindowsNoProductionCertEN {
		t.Fatalf("unexpected none expiry state: %+v", expState)
	}
	if len(h.alerts.list()) != 0 {
		t.Fatalf("expected 0 alerts for provider none, got %+v", h.alerts.list())
	}
}

func TestWP193_SelfSignedTestCertProposalSignAndVerify(t *testing.T) {
	ctx := context.Background()
	h := newWP193Harness(t, nil)

	// (b) Switch to self_signed_test -> plans and opens a proposal/* devinfo PR.
	res, err := h.winSvc.SetProvider(ctx, signer.SetWindowsProviderInput{
		ActorID:  "mem_rm",
		Provider: signer.WindowsProviderSelfSignedTest,
		Reason:   "enable internal test signing",
	})
	if err != nil {
		t.Fatalf("SetProvider(self_signed_test): %v", err)
	}
	if res.Provider.GetProvider() != v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_SELF_SIGNED_TEST {
		t.Fatalf("provider = %v, want SELF_SIGNED_TEST", res.Provider.GetProvider())
	}
	if res.Proposal == nil || res.OpenedPR == nil {
		t.Fatalf("expected planned & opened proposal PR on switch to self_signed_test, got prop=%v pr=%v", res.Proposal, res.OpenedPR)
	}
	if !strings.HasPrefix(res.Proposal.Branch, "proposal/") {
		t.Fatalf("proposal branch = %q, want prefix proposal/", res.Proposal.Branch)
	}
	for _, wantPath := range []string{
		signer.WindowsTestCertPFXSOPSPath,
		signer.WindowsTestCertPropsSOPSPath,
		signer.WindowsTestCertCERPath,
		signer.WindowsTestCertMetaPath,
	} {
		if len(res.Proposal.Files[wantPath]) == 0 {
			t.Fatalf("proposal missing required file %s", wantPath)
		}
	}

	// Verify encrypted files pass devinfo.ParseSOPSFile with zero plaintext secrets!
	for _, encPath := range []string{signer.WindowsTestCertPFXSOPSPath, signer.WindowsTestCertPropsSOPSPath} {
		meta, findings := devinfo.ParseSOPSFile(encPath, res.Proposal.Files[encPath])
		if len(findings) != 0 || meta == nil || len(meta.Recipients) == 0 {
			t.Fatalf("expected %s to be valid SOPS-encrypted file, findings=%+v meta=%+v", encPath, findings, meta)
		}
		if pt := devinfo.DetectPlaintextSecrets(encPath, res.Proposal.Files[encPath]); len(pt) > 0 {
			t.Fatalf("plaintext secret findings in %s: %+v", encPath, pt)
		}
	}
	// Verify public .cer parses cleanly as X.509 code-signing cert (no private key).
	pubCert, err := x509.ParseCertificate(res.Proposal.PublicCER)
	if err != nil {
		t.Fatalf("parse public .cer: %v", err)
	}
	if signer.CertThumbprintSHA1(pubCert.Raw) != res.Proposal.CertInfo.Thumbprint {
		t.Fatalf("public .cer thumbprint mismatch")
	}

	// Simulate merging the PR to main and advancing the hub pin.
	pinSHA := "b1c2d3e4f5a6b1c2d3e4f5a6b1c2d3e4f5a6b1c2"
	h.fetcher.PutCommit(pinSHA, res.Proposal.Files)
	if err := h.hub.SetDevinfoPin(ctx, signer.DevinfoPin{
		TeamID:      signer.DefaultTeamID,
		CommitSHA:   pinSHA,
		PinnedBy:    "mem_admin",
		VerifyJobID: "job_verify_01",
	}); err != nil {
		t.Fatalf("SetDevinfoPin: %v", err)
	}

	// TestWindowsSigning now passes against the pinned test cert!
	testRes, err := h.winSvc.TestSigning(ctx, "mem_rm", nil)
	if err != nil {
		t.Fatalf("TestSigning(self_signed_test): %v", err)
	}
	if !testRes.OK || testRes.Label != signer.WindowsLabelTestSigned {
		t.Fatalf("TestSigning(self_signed_test) = %+v, want OK=true label=test_signed", testRes)
	}

	// Next MSIX verifies against the test cert and is labelled "Test-signed, internal only".
	msixPath := filepath.Join(h.dir, "GuildHall-Test.msix")
	if err := os.WriteFile(msixPath, []byte("PK\x03\x04test-signed-msix-binary-payload"), 0o600); err != nil {
		t.Fatalf("write msix: %v", err)
	}
	ws, err := h.winSvc.ActiveSigner(ctx, "", nil, "job_sst_01")
	if err != nil {
		t.Fatalf("ActiveSigner: %v", err)
	}
	signRes, err := ws.Sign(ctx, msixPath)
	if err != nil {
		t.Fatalf("SelfSignedTestWindowsSigner.Sign: %v", err)
	}
	if !signRes.Verified || signRes.Label != signer.WindowsLabelTestSigned ||
		signRes.LabelDisplayEN != signer.WindowsLabelDisplayTestSignedEN ||
		signRes.LabelDisplayZH != signer.WindowsLabelDisplayTestSignedZH {
		t.Fatalf("unexpected self_signed_test sign result: %+v", signRes)
	}
	if signRes.Thumbprint != res.Proposal.CertInfo.Thumbprint {
		t.Fatalf("signed thumbprint = %s, want %s", signRes.Thumbprint, res.Proposal.CertInfo.Thumbprint)
	}

	// Expiry returns nil (informational state; never alert > info).
	if exp, err := ws.Expiry(ctx); err != nil || exp != nil {
		t.Fatalf("SelfSignedTestWindowsSigner.Expiry = (%v, %v), want (nil, nil)", exp, err)
	}
	expState, err := h.winSvc.CheckExpiryState(ctx)
	if err != nil {
		t.Fatalf("CheckExpiryState: %v", err)
	}
	if !expState.Informational || expState.Level != v1.ExpiryLevel_EXPIRY_LEVEL_INFORMATIONAL {
		t.Fatalf("expected informational expiry state for self_signed_test, got %+v", expState)
	}
	if len(h.alerts.list()) != 0 {
		t.Fatalf("expected zero alerts above info for self_signed_test, got %+v", h.alerts.list())
	}
}

type leakyFakeSignTool struct {
	pwPlain   string
	pfxSample string
	called    bool
}

func (f *leakyFakeSignTool) SignAndVerify(_ context.Context, in signer.WindowsSignToolInput) (signer.WindowsSignToolOutput, error) {
	f.called = true
	// Simulate a buggy/noisy signtool echoing secrets in multiple forms so we prove scrubber catches 100%!
	pwB64 := base64.StdEncoding.EncodeToString([]byte(f.pwPlain))
	pwHex := hex.EncodeToString([]byte(f.pwPlain))
	noisy := "signtool.exe sign /fd SHA256 /p " + f.pwPlain + " GUILD_PFX_PW=" + f.pwPlain +
		" raw=" + f.pwPlain + " b64=" + pwB64 + " hex=" + pwHex + " pfx=" + f.pfxSample + " verify /pa OK"
	return signer.WindowsSignToolOutput{
		Thumbprint:   in.ExpectedThumbprint,
		Timestamped:  in.TimestampURL != "",
		TimestampURL: in.TimestampURL,
		Verified:     true,
		RawOutput:    []byte(noisy),
	}, nil
}

func TestWP193_LocalPFXSigningScrubAndCredentialExpiry(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	caCert, leafKey, leafCert, roots := generateTestCAAndLeaf(t, now, 180)
	h := newWP193Harness(t, roots)

	const pfxPassword = "CANARY_WIN_PFX_PASSWORD_2026_XYZ987"
	pfxDER, err := signer.EncodePFX(leafKey, leafCert, []*x509.Certificate{caCert}, []byte(pfxPassword))
	if err != nil {
		t.Fatalf("EncodePFX: %v", err)
	}

	codec := signer.NewSOPSAGECodec()
	pfxSOPS, err := codec.EncryptBinary(ctx, pfxDER, []string{h.ageKP.recip})
	if err != nil {
		t.Fatalf("EncryptBinary PFX: %v", err)
	}
	propsSOPS, err := codec.EncryptStructuredYAML(ctx, map[string]any{
		"pfx_password": pfxPassword,
	}, []string{h.ageKP.recip})
	if err != nil {
		t.Fatalf("EncryptStructuredYAML props: %v", err)
	}

	pinSHA := "c2d3e4f5a6b1c2d3e4f5a6b1c2d3e4f5a6b1c2d3"
	h.fetcher.PutCommit(pinSHA, map[string][]byte{
		"windows/signing/prod-2026.pfx.sops":  pfxSOPS,
		"windows/signing/prod-2026.sops.yaml": propsSOPS,
	})
	if err := h.hub.SetDevinfoPin(ctx, signer.DevinfoPin{
		TeamID:      signer.DefaultTeamID,
		CommitSHA:   pinSHA,
		PinnedBy:    "mem_admin",
		VerifyJobID: "job_verify_01",
	}); err != nil {
		t.Fatalf("SetDevinfoPin: %v", err)
	}

	// (c) Switch provider to local_pfx.
	setRes, err := h.winSvc.SetProvider(ctx, signer.SetWindowsProviderInput{
		ActorID:        "mem_rm",
		Provider:       signer.WindowsProviderLocalPFX,
		PFXDevinfoPath: "windows/signing/prod-2026.pfx.sops",
		TimestampURL:   "http://timestamp.digicert.com",
		Reason:         "switch to CA-issued PFX",
	})
	if err != nil {
		t.Fatalf("SetProvider(local_pfx): %v", err)
	}
	if setRes.Provider.GetProvider() != v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_LOCAL_PFX {
		t.Fatalf("provider = %v, want LOCAL_PFX", setRes.Provider.GetProvider())
	}
	if setRes.Provider.CertExpiresAt == nil || *setRes.Provider.CertExpiresAt != leafCert.NotAfter.UTC().UnixMilli() {
		t.Fatalf("cert_expires_at = %v, want %d", setRes.Provider.CertExpiresAt, leafCert.NotAfter.UTC().UnixMilli())
	}

	// TestWindowsSigning passes with pure-Go CA chain verification + timestamp check.
	testRes, err := h.winSvc.TestSigning(ctx, "mem_rm", nil)
	if err != nil {
		t.Fatalf("TestSigning(local_pfx): %v", err)
	}
	if !testRes.OK || testRes.Label != signer.WindowsLabelSigned {
		t.Fatalf("TestSigning(local_pfx) = %+v, want OK=true label=signed", testRes)
	}

	// Sign a real fixture MSIX with pure-Go CA verification.
	msixPath := filepath.Join(h.dir, "GuildHall-Prod.msix")
	if err := os.WriteFile(msixPath, []byte("PK\x03\x04prod-signed-msix-binary-payload"), 0o600); err != nil {
		t.Fatalf("write prod msix: %v", err)
	}
	ws, err := h.winSvc.ActiveSigner(ctx, "", nil, "job_pfx_01")
	if err != nil {
		t.Fatalf("ActiveSigner: %v", err)
	}
	signRes, err := ws.Sign(ctx, msixPath)
	if err != nil {
		t.Fatalf("LocalPFXWindowsSigner.Sign: %v", err)
	}
	if !signRes.Verified || !signRes.Timestamped || signRes.Label != signer.WindowsLabelSigned {
		t.Fatalf("unexpected local_pfx sign result: %+v", signRes)
	}
	if signRes.Thumbprint != signer.CertThumbprintSHA1(leafCert.Raw) {
		t.Fatalf("thumbprint = %s, want %s", signRes.Thumbprint, signer.CertThumbprintSHA1(leafCert.Raw))
	}

	// Scrubber test: inject a noisy signtool that prints password + base64 + hex + raw PFX bytes.
	scrubber := signer.NewLogScrubber()
	leakyTool := &leakyFakeSignTool{
		pwPlain:   pfxPassword,
		pfxSample: base64.StdEncoding.EncodeToString(pfxDER),
	}
	localLeaky, err := signer.NewWindowsSigner(signer.WindowsSignerConfig{
		Provider:     signer.WindowsProviderLocalPFX,
		TimestampURL: "http://timestamp.digicert.com",
	}, signer.WindowsSignerDeps{
		MaterialLoader: signer.WindowsPFXLoaderFunc(func(_ context.Context, _ string) (*signer.WindowsPFXMaterial, error) {
			cp := append([]byte(nil), pfxDER...)
			return &signer.WindowsPFXMaterial{
				PFXBytes:     cp,
				Password:     secrets.NewSecret(pfxPassword),
				CertPath:     "windows/signing/prod-2026.pfx.sops",
				TimestampURL: "http://timestamp.digicert.com",
				Roots:        roots,
			}, nil
		}),
		SignTool:   leakyTool,
		Scrubber:   scrubber,
		ScrubJobID: "job_pfx_scrub",
		Now:        h.clock.Now,
	})
	if err != nil {
		t.Fatalf("NewWindowsSigner: %v", err)
	}
	scrubRes, err := localLeaky.Sign(ctx, msixPath)
	if err != nil {
		t.Fatalf("leaky local_pfx Sign: %v", err)
	}
	if !leakyTool.called {
		t.Fatal("expected leakyFakeSignTool to be called")
	}
	for _, forbidden := range []string{
		pfxPassword,
		base64.StdEncoding.EncodeToString([]byte(pfxPassword)),
		hex.EncodeToString([]byte(pfxPassword)),
		base64.StdEncoding.EncodeToString(pfxDER),
	} {
		if strings.Contains(scrubRes.Detail, forbidden) {
			t.Fatalf("decrypted PFX/password leaked into SignResult.Detail: found %q in %q", forbidden, scrubRes.Detail)
		}
	}
	if scrubber.RedactionCount() == 0 {
		t.Fatal("expected scrubber RedactionCount > 0 on leaky signtool output")
	}

	// Verify real cert expiry was persisted into SQLite `credential_expiries`!
	var gotKind, gotPath string
	var gotExpires sql.NullInt64
	err = h.st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT kind, path, expires_at FROM credential_expiries WHERE id = ?`,
			signer.WindowsCredentialExpiryID,
		).Scan(&gotKind, &gotPath, &gotExpires)
	})
	if err != nil {
		t.Fatalf("query credential_expiries: %v", err)
	}
	if gotKind != signer.WindowsCredentialExpiryKind || !gotExpires.Valid || gotExpires.Int64 != leafCert.NotAfter.UTC().UnixMilli() {
		t.Fatalf("credential_expiries row = (%q, %q, %v), want (%q, expires_at=%d)",
			gotKind, gotPath, gotExpires, signer.WindowsCredentialExpiryKind, leafCert.NotAfter.UTC().UnixMilli())
	}

	// Verify audit chain is intact and zero secret bytes exist anywhere in audit details.
	var leakedAudit int
	err = h.st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT COUNT(1) FROM audit WHERE details LIKE ?`,
			"%"+pfxPassword+"%",
		).Scan(&leakedAudit)
	})
	if err != nil || leakedAudit != 0 {
		t.Fatalf("expected 0 audit rows containing PFX password, got %d (err=%v)", leakedAudit, err)
	}
	vrep, err := audit.Verify(ctx, h.st)
	if err != nil || !vrep.OK {
		t.Fatalf("audit.Verify failed in local_pfx test: ok=%v err=%v", vrep.OK, err)
	}
}

func TestWP193_ExternalRefusedRoleGateAndAuditChain(t *testing.T) {
	ctx := context.Background()
	h := newWP193Harness(t, nil)

	// Mount Connect RPC handler on httptest to test real HTTP wire transport + error details.
	handler := signer.NewWindowsSigningHandler(h.winSvc)
	srv := connect.NewServer()
	guildhallv1connect.RegisterSigningServiceHandler(srv, handler)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv)
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		memberID := r.Header.Get("X-Test-Member")
		if memberID != "" {
			ck := identity.ClientKindMacOS
			if r.Header.Get("X-Test-Client") == "h5" {
				ck = identity.ClientKindH5
			}
			r = r.WithContext(identity.WithSession(r.Context(), identity.Session{
				MemberID:   memberID,
				ClientKind: ck,
			}))
		}
		mux.ServeHTTP(w, r)
	}))
	defer httpSrv.Close()

	// Exercise real HTTP Connect client on GetWindowsSigningProvider.
	rmHTTP := &http.Client{Transport: headerInjectTransport{base: httpSrv.Client().Transport, member: "mem_rm"}}
	connectClient := guildhallv1connect.NewSigningServiceClient(connect.NewClient(connecthttp.NewTransport(rmHTTP, httpSrv.URL)))
	wireGet, err := connectClient.GetWindowsSigningProvider(ctx, &v1.GetWindowsSigningProviderRequest{})
	if err != nil {
		t.Fatalf("HTTP Connect GetWindowsSigningProvider: %v", err)
	}
	if wireGet.GetProvider().GetProvider() != v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_NONE {
		t.Fatalf("HTTP Connect provider = %v, want NONE", wireGet.GetProvider().GetProvider())
	}

	// (d) Selecting external is refused with provider_not_implemented!
	rmCtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_rm", ClientKind: identity.ClientKindMacOS})
	_, err = handler.SetWindowsSigningProvider(rmCtx, &v1.SetWindowsSigningProviderRequest{
		Provider: v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_EXTERNAL,
		Reason:   "attempt external in v6",
	})
	if err == nil {
		t.Fatal("expected external provider selection to be refused")
	}
	if reason := signer.ReasonFromConnectError(err); reason != signer.ReasonProviderNotImplemented {
		t.Fatalf("external error reason = %q, want %q (err=%v)", reason, signer.ReasonProviderNotImplemented, err)
	}

	// Unknown provider kind in factory returns error (never silent fallback to none).
	if _, err := signer.NewWindowsSigner(signer.WindowsSignerConfig{Provider: "cloud_magic"}, signer.WindowsSignerDeps{}); !errors.Is(err, signer.ErrInvalidArgument) {
		t.Fatalf("NewWindowsSigner(unknown) err = %v, want ErrInvalidArgument", err)
	}
	// ExternalWindowsSigner methods refuse cleanly.
	extSigner, err := signer.NewWindowsSigner(signer.WindowsSignerConfig{Provider: signer.WindowsProviderExternal}, signer.WindowsSignerDeps{})
	if err != nil {
		t.Fatalf("NewWindowsSigner(external): %v", err)
	}
	if extSigner.Kind() != signer.WindowsProviderExternal {
		t.Fatalf("extSigner.Kind = %q, want external", extSigner.Kind())
	}
	if _, err := extSigner.Sign(ctx, "/tmp/x.msix"); !errors.Is(err, signer.ErrProviderNotImpl) {
		t.Fatalf("extSigner.Sign err = %v, want ErrProviderNotImpl", err)
	}
	if _, err := extSigner.Expiry(ctx); !errors.Is(err, signer.ErrProviderNotImpl) {
		t.Fatalf("extSigner.Expiry err = %v, want ErrProviderNotImpl", err)
	}
	if tr := extSigner.Test(ctx); tr.OK || len(tr.Checks) == 0 || tr.Checks[0].Key != "not_implemented" {
		t.Fatalf("extSigner.Test = %+v, want OK=false with not_implemented check", tr)
	}

	// Developer role cannot change Windows signing provider; mobile/H5 client gets desktop_required.
	devCtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_dev", ClientKind: identity.ClientKindMacOS})
	if _, err := handler.SetWindowsSigningProvider(devCtx, &v1.SetWindowsSigningProviderRequest{
		Provider: v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_SELF_SIGNED_TEST,
	}); err == nil {
		t.Fatal("expected developer to be denied SetWindowsSigningProvider")
	}
	h5Ctx := identity.WithSession(ctx, identity.Session{MemberID: "mem_rm", ClientKind: identity.ClientKindH5})
	if _, err := handler.SetWindowsSigningProvider(h5Ctx, &v1.SetWindowsSigningProviderRequest{
		Provider: v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_SELF_SIGNED_TEST,
	}); signer.ReasonFromConnectError(err) != "desktop_required" {
		t.Fatalf("H5 SetWindowsSigningProvider reason = %q, want desktop_required (err=%v)", signer.ReasonFromConnectError(err), err)
	}

	// (e) Provider switches by release_manager and admin write `signing.windows_provider_changed` with old & new values.
	if _, err := handler.SetWindowsSigningProvider(rmCtx, &v1.SetWindowsSigningProviderRequest{
		Provider: v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_SELF_SIGNED_TEST,
		Reason:   "switch 1",
	}); err != nil {
		t.Fatalf("switch none -> self_signed_test: %v", err)
	}
	adminCtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_admin", ClientKind: identity.ClientKindWindows})
	if _, err := handler.SetWindowsSigningProvider(adminCtx, &v1.SetWindowsSigningProviderRequest{
		Provider: v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_NONE,
		Reason:   "switch 2",
	}); err != nil {
		t.Fatalf("switch self_signed_test -> none: %v", err)
	}

	// Verify both `signing.windows_provider_changed` audit rows have old & new values AND audit hash chain verifies!
	var changeDetails []string
	err = h.st.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx,
			`SELECT details FROM audit WHERE action = ? ORDER BY seq ASC`,
			signer.AuditActionWindowsProviderChanged,
		)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var d string
			if serr := rows.Scan(&d); serr != nil {
				return serr
			}
			changeDetails = append(changeDetails, d)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	if len(changeDetails) != 2 {
		t.Fatalf("expected 2 signing.windows_provider_changed audit rows, got %d: %v", len(changeDetails), changeDetails)
	}
	if !strings.Contains(changeDetails[0], `"old":"none"`) || !strings.Contains(changeDetails[0], `"new":"self_signed_test"`) {
		t.Fatalf("first audit row missing old/new: %s", changeDetails[0])
	}
	if !strings.Contains(changeDetails[1], `"old":"self_signed_test"`) || !strings.Contains(changeDetails[1], `"new":"none"`) {
		t.Fatalf("second audit row missing old/new: %s", changeDetails[1])
	}

	// Verify hash-chained audit integrity across DB + segments.
	vrep, err := audit.Verify(ctx, h.st)
	if err != nil || !vrep.OK {
		t.Fatalf("audit.Verify failed: ok=%v err=%v rep=%+v", vrep.OK, err, vrep)
	}
}

type headerInjectTransport struct {
	base   http.RoundTripper
	member string
	client string
}

func (t headerInjectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	cloned := req.Clone(req.Context())
	if t.member != "" {
		cloned.Header.Set("X-Test-Member", t.member)
	}
	if t.client != "" {
		cloned.Header.Set("X-Test-Client", t.client)
	}
	return base.RoundTrip(cloned)
}
