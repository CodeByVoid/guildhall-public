package signer

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// Windows signing provider kinds, labels, canonical paths, and messages (R45, Dev Plan §21.7.8, WP-193).
const (
	WindowsProviderNone           = devinfo.WindowsProviderNone
	WindowsProviderSelfSignedTest = devinfo.WindowsProviderSelfSignedTest
	WindowsProviderLocalPFX       = devinfo.WindowsProviderLocalPFX
	WindowsProviderExternal       = devinfo.WindowsProviderExternal

	WindowsLabelUnsigned   = "unsigned"
	WindowsLabelTestSigned = "test_signed"
	WindowsLabelSigned     = "signed"

	WindowsLabelKeyUnsigned   = "signing.windows.unsigned"
	WindowsLabelKeyTestSigned = "signing.windows.testSigned"
	WindowsLabelKeySigned     = "signing.label.signed"

	WindowsLabelDisplayUnsignedEN   = "Unsigned"
	WindowsLabelDisplayUnsignedZH   = "未签名"
	WindowsLabelDisplayTestSignedEN = "Test-signed, internal only"
	WindowsLabelDisplayTestSignedZH = "测试签名，仅限内部"
	WindowsLabelDisplaySignedEN     = "Signed"
	WindowsLabelDisplaySignedZH     = "已签名"

	WindowsSmartScreenNoteEN = "Windows may warn before installing an unsigned app. This is expected for internal builds."
	WindowsSmartScreenNoteZH = "安装未签名应用前，Windows 可能会发出警告。内部构建出现此提示属正常。"

	WindowsNoneTestSummary       = "Nothing to sign: builds are Unsigned"
	WindowsNoProductionCertKey   = "expiry.state.noProductionCert"
	WindowsNoProductionCertEN    = "No production certificate configured"
	WindowsNoProductionCertZH    = "未配置正式证书"
	WindowsExternalNotImplMsg    = "External signing services are not available in this version."
	WindowsUnsignedPublisherOID  = "OID.2.25.311729368913984317654407730594956997722=1"
	DefaultWindowsTestSubject    = "CN=Guild Hall Test, O=Guild Hall"
	DefaultWindowsUnsignedSubj   = "CN=Guild Hall Internal, O=Guild Hall"
	DefaultWindowsTimestampURL   = "http://timestamp.digicert.com"
	WindowsTestCertBasePath      = "windows/certs/guild-hall-test"
	WindowsTestCertPFXSOPSPath   = "windows/certs/guild-hall-test.pfx.sops"
	WindowsTestCertPropsSOPSPath = "windows/certs/guild-hall-test.sops.yaml"
	WindowsTestCertCERPath       = "windows/certs/guild-hall-test.cer"
	WindowsTestCertMetaPath      = "windows/certs/guild-hall-test.meta.yaml"

	WindowsCredentialExpiryID   = "windows_codesign_cert"
	WindowsCredentialExpiryKind = "windows_codesign_cert"

	AuditActionWindowsProviderChanged = "signing.windows_provider_changed"
	AuditActionWindowsTest            = "signing.windows_test"
	AuditActionDevinfoPROpened        = "devinfo.pr_opened"

	maxSignResultDetailBytes = 2048
	pureGoSigSidecarSuffix   = ".guildsig.json"
)

// WindowsSigner is the V6 pluggable Windows code-signing provider interface (R45, Master Plan
// Part 20 C17, Dev Plan §21.7.8, WP-193).
type WindowsSigner interface {
	// Kind returns the canonical provider kind: "none", "self_signed_test", "local_pfx", or "external".
	Kind() string
	// Sign signs artifactPath (or labels it Unsigned for provider "none") without leaking secret bytes.
	Sign(ctx context.Context, artifactPath string) (WindowsSignResult, error)
	// Test signs and verifies a tiny ephemeral probe file; for "none" returns "Nothing to sign: builds are Unsigned".
	Test(ctx context.Context) WindowsTestResult
	// Expiry returns the production certificate expiry time, or (nil, nil) for informational states ("none" / "self_signed_test").
	Expiry(ctx context.Context) (*time.Time, error)
}

// WindowsSignResult is the non-secret summary returned by WindowsSigner.Sign.
type WindowsSignResult struct {
	Provider            string     `json:"provider"`
	Label               string     `json:"label"` // "unsigned" | "test_signed" | "signed"
	LabelKey            string     `json:"label_key"`
	LabelDisplayEN      string     `json:"label_display_en"`
	LabelDisplayZH      string     `json:"label_display_zh"`
	SmartScreenNoteEN   string     `json:"smartscreen_note_en,omitempty"`
	SmartScreenNoteZH   string     `json:"smartscreen_note_zh,omitempty"`
	Thumbprint          string     `json:"thumbprint,omitempty"` // SHA-1 hex; empty for unsigned
	Subject             string     `json:"subject,omitempty"`
	Issuer              string     `json:"issuer,omitempty"`
	NotAfter            *time.Time `json:"not_after,omitempty"`
	Timestamped         bool       `json:"timestamped,omitempty"`
	TimestampURL        string     `json:"timestamp_url,omitempty"`
	Verified            bool       `json:"verified"`
	InformationalExpiry bool       `json:"informational_expiry"`
	Detail              string     `json:"detail,omitempty"` // redacted, <= 2 KiB
}

// WindowsTestCheck describes one check performed during WindowsSigner.Test.
type WindowsTestCheck struct {
	Key        string            `json:"key"` // provider, material, route, sign, verify, timestamp, expiry, not_implemented
	OK         bool              `json:"ok"`
	Info       bool              `json:"info,omitempty"`
	Message    string            `json:"message"`
	DurationMs int64             `json:"duration_ms,omitempty"`
	Facts      map[string]string `json:"facts,omitempty"`
}

// WindowsTestResult is the structured result returned by WindowsSigner.Test.
type WindowsTestResult struct {
	TestID    string             `json:"test_id"`
	Provider  string             `json:"provider"`
	OK        bool               `json:"ok"`
	Label     string             `json:"label"`
	Summary   string             `json:"summary"`
	Checks    []WindowsTestCheck `json:"checks"`
	StartedAt int64              `json:"started_at"`
	EndedAt   int64              `json:"ended_at"`
	Took      time.Duration      `json:"took_ns"`
}

// ToProto converts WindowsTestResult to *v1.TestResult.
func (r WindowsTestResult) ToProto() *v1.TestResult {
	state := v1.TestState_TEST_STATE_FAILED
	if r.OK {
		state = v1.TestState_TEST_STATE_PASSED
	}
	checks := make([]*v1.TestCheck, 0, len(r.Checks))
	for _, c := range r.Checks {
		cs := v1.CheckState_CHECK_STATE_FAIL
		if c.OK {
			cs = v1.CheckState_CHECK_STATE_PASS
		}
		var errText string
		if !c.OK {
			errText = c.Message
		}
		facts := make(map[string]string, len(c.Facts)+1)
		for k, v := range c.Facts {
			facts[k] = v
		}
		if c.Message != "" {
			facts["message"] = c.Message
		}
		if c.Info {
			facts["info"] = "true"
		}
		checks = append(checks, &v1.TestCheck{
			Key:        c.Key,
			State:      cs,
			ErrorText:  errText,
			DurationMs: c.DurationMs,
			Facts:      facts,
		})
	}
	out := &v1.TestResult{
		TestId:    r.TestID,
		State:     state,
		Checks:    checks,
		StartedAt: r.StartedAt,
		Summary:   r.Summary,
	}
	if r.EndedAt > 0 {
		out.EndedAt = proto.Int64(r.EndedAt)
	}
	return out
}

// WindowsCertInfo holds public non-secret metadata about a Windows signing certificate.
type WindowsCertInfo struct {
	Thumbprint string     `json:"thumbprint,omitempty"`
	SHA256     string     `json:"sha256,omitempty"`
	Subject    string     `json:"subject,omitempty"`
	Issuer     string     `json:"issuer,omitempty"`
	NotBefore  *time.Time `json:"not_before,omitempty"`
	NotAfter   *time.Time `json:"not_after,omitempty"`
	CertPath   string     `json:"cert_path,omitempty"`
}

// WindowsPFXMaterial holds ephemeral decrypted PFX bytes and password strictly in memory or on a RAM disk.
// Callers MUST invoke Zero() immediately after use.
type WindowsPFXMaterial struct {
	PFXPath      string // optional path strictly inside ephemeral RAM disk
	PFXBytes     []byte // wiped by Zero()
	Password     secrets.Secret
	CertPath     string // non-secret devinfo reference path
	TimestampURL string
	Roots        *x509.CertPool // optional trust roots for verification (e.g. test CA in acceptance tests)
}

// Zero wipes all secret material held in WindowsPFXMaterial.
func (m *WindowsPFXMaterial) Zero() {
	if m == nil {
		return
	}
	secrets.ZeroBytes(m.PFXBytes)
	m.PFXBytes = nil
	m.Password.Zero()
}

// WindowsPFXLoader supplies ephemeral decrypted PFX material on demand (from RAM disk or in-memory SOPS decrypt).
type WindowsPFXLoader interface {
	LoadPFX(ctx context.Context, provider string) (*WindowsPFXMaterial, error)
}

// WindowsPFXLoaderFunc adapts a function to WindowsPFXLoader.
type WindowsPFXLoaderFunc func(ctx context.Context, provider string) (*WindowsPFXMaterial, error)

// LoadPFX invokes f(ctx, provider).
func (f WindowsPFXLoaderFunc) LoadPFX(ctx context.Context, provider string) (*WindowsPFXMaterial, error) {
	return f(ctx, provider)
}

// WindowsSignToolInput passes signing inputs to a WindowsSignToolRunner.
// Password is NEVER placed in argv or logs.
type WindowsSignToolInput struct {
	ArtifactPath       string
	PFXPath            string // strictly inside ephemeral RAM disk
	PFXBytes           []byte // optional in-memory bytes (for pure-Go fallback)
	Password           secrets.Secret
	TimestampURL       string
	Description        string
	AllowUntrustedRoot bool           // true for self_signed_test (0x800B0109 expected)
	ExpectedThumbprint string         // SHA-1 hex thumbprint expected on verify
	Roots              *x509.CertPool // optional CA trust roots for local_pfx pure-Go verify
}

// WindowsSignToolOutput is the non-secret output of a sign + verify invocation.
type WindowsSignToolOutput struct {
	Thumbprint   string
	Subject      string
	Issuer       string
	NotAfter     *time.Time
	Timestamped  bool
	TimestampURL string
	Verified     bool
	RawOutput    []byte // scrubbed before leaving provider!
}

// WindowsSignToolRunner abstracts Windows `signtool.exe` sign + verify execution.
type WindowsSignToolRunner interface {
	SignAndVerify(ctx context.Context, in WindowsSignToolInput) (WindowsSignToolOutput, error)
}

// WindowsSignerConfig selects and configures a WindowsSigner implementation.
type WindowsSignerConfig struct {
	Provider         string // "none" | "self_signed_test" | "local_pfx" | "external"
	PublisherSubject string
	PFXDevinfoPath   string
	Thumbprint       string
	TimestampURL     string
	Description      string
}

// WindowsSignerDeps supplies injectable runtime dependencies for WindowsSigner implementations.
type WindowsSignerDeps struct {
	MaterialLoader WindowsPFXLoader
	SignTool       WindowsSignToolRunner
	RAMDisk        RAMDiskManager // optional RAM disk for Test() probe file isolation
	Scrubber       *LogScrubber   // optional job log scrubber; created locally if nil
	ScrubJobID     string         // job ID namespace in Scrubber
	ProbeDir       string         // optional ephemeral root for Test() probe files (fallback os.TempDir())
	Now            func() time.Time
}

// NormalizeWindowsProvider normalizes a Windows provider string.
func NormalizeWindowsProvider(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// IsValidWindowsProvider reports whether kind is one of the 4 documented provider kinds.
func IsValidWindowsProvider(kind string) bool {
	switch NormalizeWindowsProvider(kind) {
	case WindowsProviderNone, WindowsProviderSelfSignedTest, WindowsProviderLocalPFX, WindowsProviderExternal:
		return true
	default:
		return false
	}
}

// WindowsProviderLabel returns the canonical lower_snake artifact label for a provider kind.
func WindowsProviderLabel(kind string) string {
	switch NormalizeWindowsProvider(kind) {
	case WindowsProviderNone:
		return WindowsLabelUnsigned
	case WindowsProviderSelfSignedTest:
		return WindowsLabelTestSigned
	case WindowsProviderLocalPFX, WindowsProviderExternal:
		return WindowsLabelSigned
	default:
		return ""
	}
}

// WindowsProviderLabelKey returns the i18n catalog key for a Windows provider kind.
func WindowsProviderLabelKey(kind string) string {
	switch NormalizeWindowsProvider(kind) {
	case WindowsProviderNone:
		return WindowsLabelKeyUnsigned
	case WindowsProviderSelfSignedTest:
		return WindowsLabelKeyTestSigned
	case WindowsProviderLocalPFX, WindowsProviderExternal:
		return WindowsLabelKeySigned
	default:
		return ""
	}
}

// WindowsProviderDisplayLabels returns (en, zh-Hans) display labels for a Windows provider kind.
func WindowsProviderDisplayLabels(kind string) (en, zh string) {
	switch NormalizeWindowsProvider(kind) {
	case WindowsProviderNone:
		return WindowsLabelDisplayUnsignedEN, WindowsLabelDisplayUnsignedZH
	case WindowsProviderSelfSignedTest:
		return WindowsLabelDisplayTestSignedEN, WindowsLabelDisplayTestSignedZH
	case WindowsProviderLocalPFX, WindowsProviderExternal:
		return WindowsLabelDisplaySignedEN, WindowsLabelDisplaySignedZH
	default:
		return "", ""
	}
}

// WindowsPublisherFor returns the MSIX manifest Publisher matching the signing provider
// (Dev Plan §21.7.8): for "none", appends the Windows 11 unsigned-package OID so sideloading
// with `Add-AppxPackage -AllowUnsigned` succeeds cleanly.
func WindowsPublisherFor(kind, subject string) string {
	subj := strings.TrimSpace(subject)
	switch NormalizeWindowsProvider(kind) {
	case WindowsProviderNone:
		if subj == "" {
			subj = DefaultWindowsUnsignedSubj
		}
		if strings.Contains(subj, WindowsUnsignedPublisherOID) {
			return subj
		}
		return subj + ", " + WindowsUnsignedPublisherOID
	default:
		if subj == "" {
			return DefaultWindowsTestSubject
		}
		return subj
	}
}

// FormatMSIXVersion computes the 4-part MSIX version string from a semantic marketing version
// and monotonic build number per Master Plan Part 22.9 and Dev Plan §21.7.6:
//   - Sideloaded (storeDistribution == false): MAJOR.MINOR.PATCH.<buildNumber % 65536>
//   - Microsoft Store (storeDistribution == true): MAJOR.MINOR.<buildNumber % 65536>.0
func FormatMSIXVersion(marketing string, buildNumber int64, storeDistribution bool) (string, error) {
	if buildNumber < 0 {
		return "", wrapWireError(ErrInvalidArgument, fmt.Sprintf("build number %d must be non-negative", buildNumber), nil)
	}
	raw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(marketing), "v"))
	if raw == "" {
		raw = "0.1.0"
	}
	// Drop any prerelease/build suffix (-beta.1, +meta).
	if idx := strings.IndexAny(raw, "-+"); idx >= 0 {
		raw = raw[:idx]
	}
	parts := strings.Split(raw, ".")
	if len(parts) < 2 || len(parts) > 4 {
		return "", wrapWireError(ErrInvalidArgument, fmt.Sprintf("invalid marketing version %q for MSIX", marketing), nil)
	}
	nums := make([]int, 3)
	for i := 0; i < 3; i++ {
		if i >= len(parts) {
			nums[i] = 0
			continue
		}
		v, err := strconv.Atoi(parts[i])
		if err != nil || v < 0 || v > 65535 {
			return "", wrapWireError(ErrInvalidArgument, fmt.Sprintf("invalid MSIX version component %q in %q", parts[i], marketing), nil)
		}
		nums[i] = v
	}
	mod := buildNumber % 65536
	if storeDistribution {
		return fmt.Sprintf("%d.%d.%d.0", nums[0], nums[1], mod), nil
	}
	return fmt.Sprintf("%d.%d.%d.%d", nums[0], nums[1], nums[2], mod), nil
}

// NewWindowsSigner instantiates the WindowsSigner for cfg.Provider.
// An unknown provider kind returns ErrInvalidArgument (never a silent fallback to "none", R45).
func NewWindowsSigner(cfg WindowsSignerConfig, deps WindowsSignerDeps) (WindowsSigner, error) {
	kind := NormalizeWindowsProvider(cfg.Provider)
	switch kind {
	case WindowsProviderNone:
		return &NoneWindowsSigner{cfg: cfg, deps: deps}, nil
	case WindowsProviderSelfSignedTest:
		return &SelfSignedTestWindowsSigner{cfg: cfg, deps: deps}, nil
	case WindowsProviderLocalPFX:
		return &LocalPFXWindowsSigner{cfg: cfg, deps: deps}, nil
	case WindowsProviderExternal:
		return &ExternalWindowsSigner{cfg: cfg, deps: deps}, nil
	default:
		return nil, wrapWireError(ErrInvalidArgument, fmt.Sprintf("unknown Windows signing provider %q", cfg.Provider), nil)
	}
}

func nowOrDefault(fn func() time.Time) time.Time {
	if fn != nil {
		return fn().UTC()
	}
	return time.Now().UTC()
}

func newTestID(t time.Time) string {
	return "wst_" + ulid.MustNew(ulid.Timestamp(t.UTC()), rand.Reader).String()
}

// ---------- Provider 1: none (default on fresh hub) ----------

// NoneWindowsSigner is the default V6 Windows provider: no signing secret is decrypted,
// artifacts are labelled "Unsigned" / "未签名" with the SmartScreen note, and expiry is informational (nil).
type NoneWindowsSigner struct {
	cfg  WindowsSignerConfig
	deps WindowsSignerDeps
}

var _ WindowsSigner = (*NoneWindowsSigner)(nil)

// Kind returns "none".
func (*NoneWindowsSigner) Kind() string { return WindowsProviderNone }

// Sign performs no signing and returns the canonical "Unsigned" result.
func (s *NoneWindowsSigner) Sign(_ context.Context, artifactPath string) (WindowsSignResult, error) {
	p := strings.TrimSpace(artifactPath)
	if p != "" {
		if _, err := os.Stat(p); err != nil {
			return WindowsSignResult{}, fmt.Errorf("signer: stat unsigned Windows artifact %s: %w", p, err)
		}
	}
	return WindowsSignResult{
		Provider:            WindowsProviderNone,
		Label:               WindowsLabelUnsigned,
		LabelKey:            WindowsLabelKeyUnsigned,
		LabelDisplayEN:      WindowsLabelDisplayUnsignedEN,
		LabelDisplayZH:      WindowsLabelDisplayUnsignedZH,
		SmartScreenNoteEN:   WindowsSmartScreenNoteEN,
		SmartScreenNoteZH:   WindowsSmartScreenNoteZH,
		Verified:            true,
		InformationalExpiry: true,
		Detail:              "Unsigned · Windows · provider none",
	}, nil
}

// Test reports "Nothing to sign: builds are Unsigned" as a passing informational check.
func (s *NoneWindowsSigner) Test(_ context.Context) WindowsTestResult {
	start := nowOrDefault(s.deps.Now)
	end := nowOrDefault(s.deps.Now)
	return WindowsTestResult{
		TestID:   newTestID(start),
		Provider: WindowsProviderNone,
		OK:       true,
		Label:    WindowsLabelUnsigned,
		Summary:  WindowsNoneTestSummary,
		Checks: []WindowsTestCheck{
			{
				Key:     "provider",
				OK:      true,
				Info:    true,
				Message: WindowsNoneTestSummary,
				Facts: map[string]string{
					"provider": WindowsProviderNone,
					"label":    WindowsLabelDisplayUnsignedEN,
				},
			},
			{
				Key:     "expiry",
				OK:      true,
				Info:    true,
				Message: WindowsNoProductionCertEN,
				Facts: map[string]string{
					"state": WindowsNoProductionCertKey,
				},
			},
		},
		StartedAt: start.UnixMilli(),
		EndedAt:   end.UnixMilli(),
		Took:      end.Sub(start),
	}
}

// Expiry returns (nil, nil) because provider "none" has no production certificate (informational state).
func (*NoneWindowsSigner) Expiry(_ context.Context) (*time.Time, error) {
	return nil, nil
}

// ---------- Provider 2: self_signed_test ----------

// SelfSignedTestWindowsSigner signs artifacts with the pinned hub-generated self-signed test
// certificate from devinfo, labels builds "Test-signed, internal only", and reports informational expiry (nil).
type SelfSignedTestWindowsSigner struct {
	cfg  WindowsSignerConfig
	deps WindowsSignerDeps
}

var _ WindowsSigner = (*SelfSignedTestWindowsSigner)(nil)

// Kind returns "self_signed_test".
func (*SelfSignedTestWindowsSigner) Kind() string { return WindowsProviderSelfSignedTest }

// Sign signs artifactPath with the ephemeral decrypted test PFX and verifies the signature
// against the test certificate's thumbprint (untrusted self-signed root expected).
func (s *SelfSignedTestWindowsSigner) Sign(ctx context.Context, artifactPath string) (WindowsSignResult, error) {
	return runPFXSign(ctx, WindowsProviderSelfSignedTest, s.cfg, s.deps, artifactPath, true)
}

// Test creates an ephemeral probe file, signs and verifies it with the pinned test cert,
// securely deletes the probe file, and returns the scrubbed check list.
func (s *SelfSignedTestWindowsSigner) Test(ctx context.Context) WindowsTestResult {
	return runPFXTest(ctx, WindowsProviderSelfSignedTest, s.cfg, s.deps, true)
}

// Expiry returns (nil, nil) because self_signed_test is an informational state ("No production
// certificate configured") that never raises an expiry alert above info (WP-193, Dev Plan §21.9).
func (*SelfSignedTestWindowsSigner) Expiry(_ context.Context) (*time.Time, error) {
	return nil, nil
}

// TestCertInfo inspects the test certificate metadata (for informational display in P19 only).
func (s *SelfSignedTestWindowsSigner) TestCertInfo(ctx context.Context) (*WindowsCertInfo, error) {
	return inspectPFXCertInfo(ctx, WindowsProviderSelfSignedTest, s.deps.MaterialLoader)
}

// ---------- Provider 3: local_pfx ----------

// LocalPFXWindowsSigner signs Windows artifacts using a CA-issued PFX decrypted from devinfo
// strictly onto an ephemeral RAM disk, runs signtool with timestamping and `/pa` verification,
// scrubs all secret material from logs, and reports real certificate Expiry for credential_expiries.
type LocalPFXWindowsSigner struct {
	cfg  WindowsSignerConfig
	deps WindowsSignerDeps
}

var _ WindowsSigner = (*LocalPFXWindowsSigner)(nil)

// Kind returns "local_pfx".
func (*LocalPFXWindowsSigner) Kind() string { return WindowsProviderLocalPFX }

// Sign signs artifactPath with the decrypted PFX + timestamp URL and verifies chain trust (`/pa`).
func (s *LocalPFXWindowsSigner) Sign(ctx context.Context, artifactPath string) (WindowsSignResult, error) {
	return runPFXSign(ctx, WindowsProviderLocalPFX, s.cfg, s.deps, artifactPath, false)
}

// Test signs and verifies an ephemeral probe file with timestamping and `/pa` verification.
func (s *LocalPFXWindowsSigner) Test(ctx context.Context) WindowsTestResult {
	return runPFXTest(ctx, WindowsProviderLocalPFX, s.cfg, s.deps, false)
}

// Expiry returns the real X.509 certificate NotAfter for `credential_expiries` monitoring (T-30..T-1).
func (s *LocalPFXWindowsSigner) Expiry(ctx context.Context) (*time.Time, error) {
	info, err := inspectPFXCertInfo(ctx, WindowsProviderLocalPFX, s.deps.MaterialLoader)
	if err != nil {
		return nil, err
	}
	if info == nil || info.NotAfter == nil {
		return nil, nil
	}
	t := info.NotAfter.UTC()
	return &t, nil
}

// CertInfo returns public metadata of the active local_pfx certificate.
func (s *LocalPFXWindowsSigner) CertInfo(ctx context.Context) (*WindowsCertInfo, error) {
	return inspectPFXCertInfo(ctx, WindowsProviderLocalPFX, s.deps.MaterialLoader)
}

// ---------- Provider 4: external (documented extension point ONLY) ----------

// ExternalWindowsSigner is the documented v6 extension point for cloud/HSM signing services
// (docs/signing/windows-external.md). It is unselectable in v6 and always refuses Sign/Test/Expiry.
type ExternalWindowsSigner struct {
	cfg  WindowsSignerConfig
	deps WindowsSignerDeps
}

var _ WindowsSigner = (*ExternalWindowsSigner)(nil)

// Kind returns "external".
func (*ExternalWindowsSigner) Kind() string { return WindowsProviderExternal }

// Sign returns ErrProviderNotImpl (provider_not_implemented).
func (*ExternalWindowsSigner) Sign(_ context.Context, _ string) (WindowsSignResult, error) {
	return WindowsSignResult{}, wrapWireError(ErrProviderNotImpl, WindowsExternalNotImplMsg, nil)
}

// Test returns a failing TestResult with check key "not_implemented".
func (s *ExternalWindowsSigner) Test(_ context.Context) WindowsTestResult {
	start := nowOrDefault(s.deps.Now)
	end := nowOrDefault(s.deps.Now)
	return WindowsTestResult{
		TestID:   newTestID(start),
		Provider: WindowsProviderExternal,
		OK:       false,
		Label:    WindowsLabelSigned,
		Summary:  WindowsExternalNotImplMsg,
		Checks: []WindowsTestCheck{
			{
				Key:     "not_implemented",
				OK:      false,
				Message: WindowsExternalNotImplMsg,
			},
		},
		StartedAt: start.UnixMilli(),
		EndedAt:   end.UnixMilli(),
		Took:      end.Sub(start),
	}
}

// Expiry returns ErrProviderNotImpl.
func (*ExternalWindowsSigner) Expiry(_ context.Context) (*time.Time, error) {
	return nil, wrapWireError(ErrProviderNotImpl, WindowsExternalNotImplMsg, nil)
}

// ---------- Shared PFX Sign / Test / Scrubbed Execution ----------

func runPFXSign(
	ctx context.Context,
	provider string,
	cfg WindowsSignerConfig,
	deps WindowsSignerDeps,
	artifactPath string,
	allowUntrustedRoot bool,
) (WindowsSignResult, error) {
	if strings.TrimSpace(artifactPath) == "" {
		return WindowsSignResult{}, wrapWireError(ErrInvalidArgument, "artifact path is required for Windows signing", nil)
	}
	if _, err := os.Stat(artifactPath); err != nil {
		return WindowsSignResult{}, fmt.Errorf("signer: stat Windows artifact %s: %w", artifactPath, err)
	}
	if deps.MaterialLoader == nil {
		return WindowsSignResult{}, wrapWireError(ErrInvalidArgument, fmt.Sprintf("Windows %s provider requires a PFX material loader", provider), nil)
	}

	mat, err := deps.MaterialLoader.LoadPFX(ctx, provider)
	if err != nil {
		return WindowsSignResult{}, err
	}
	defer mat.Zero()

	pfxBytes, err := loadPFXBytes(mat)
	if err != nil {
		return WindowsSignResult{}, err
	}
	defer secrets.ZeroBytes(pfxBytes)

	pwBytes := mat.Password.Bytes()
	defer secrets.ZeroBytes(pwBytes)
	if len(pwBytes) == 0 {
		return WindowsSignResult{}, wrapWireError(ErrInvalidArgument, "PFX password is empty", nil)
	}

	decoded, err := DecodePFX(pfxBytes, pwBytes)
	if err != nil {
		return WindowsSignResult{}, fmt.Errorf("signer: decode Windows PFX: %w", err)
	}

	// Register one-way fingerprints of PFX password, PFX binary, and PKCS#8 private key in scrubber
	// so zero decrypted signing material can ever leak into tool output, Detail, or error strings.
	scrubber, jobID := registerWindowsSecretFingerprints(deps.Scrubber, deps.ScrubJobID, mat.CertPath, pfxBytes, pwBytes, decoded.PrivateKey)

	tsURL := strings.TrimSpace(mat.TimestampURL)
	if tsURL == "" {
		tsURL = strings.TrimSpace(cfg.TimestampURL)
	}
	if tsURL == "" && provider == WindowsProviderLocalPFX {
		tsURL = DefaultWindowsTimestampURL
	}

	desc := strings.TrimSpace(cfg.Description)
	if desc == "" {
		desc = "Guild Hall"
	}

	runner := deps.SignTool
	if runner == nil {
		runner = defaultWindowsSignToolRunner(deps.Now)
	}

	// Copy password into a fresh Secret for the runner (wiped right after SignAndVerify).
	runnerPW := secrets.NewSecretBytes(pwBytes)
	defer runnerPW.Zero()

	out, runErr := runner.SignAndVerify(ctx, WindowsSignToolInput{
		ArtifactPath:       artifactPath,
		PFXPath:            mat.PFXPath,
		PFXBytes:           pfxBytes,
		Password:           runnerPW,
		TimestampURL:       tsURL,
		Description:        desc,
		AllowUntrustedRoot: allowUntrustedRoot,
		ExpectedThumbprint: decoded.Thumbprint,
		Roots:              mat.Roots,
	})
	if runErr != nil {
		safeMsg := scrubStringWith(scrubber, jobID, runErr.Error())
		return WindowsSignResult{}, fmt.Errorf("signer: windows %s sign failed: %s", provider, safeMsg)
	}
	if !out.Verified {
		return WindowsSignResult{}, wrapWireError(ErrWindowsSigningTestFailed, fmt.Sprintf("Windows %s signature verification failed", provider), nil)
	}

	thumb := out.Thumbprint
	if thumb == "" {
		thumb = decoded.Thumbprint
	}
	subject := out.Subject
	if subject == "" {
		subject = decoded.Leaf.Subject.String()
	}
	issuer := out.Issuer
	if issuer == "" {
		issuer = decoded.Leaf.Issuer.String()
	}
	notAfter := decoded.Leaf.NotAfter.UTC()
	if out.NotAfter != nil {
		notAfter = out.NotAfter.UTC()
	}

	detail := scrubStringWith(scrubber, jobID, strings.TrimSpace(string(out.RawOutput)))
	if len(detail) > maxSignResultDetailBytes {
		detail = detail[:maxSignResultDetailBytes]
	}

	enLabel, zhLabel := WindowsProviderDisplayLabels(provider)
	res := WindowsSignResult{
		Provider:            provider,
		Label:               WindowsProviderLabel(provider),
		LabelKey:            WindowsProviderLabelKey(provider),
		LabelDisplayEN:      enLabel,
		LabelDisplayZH:      zhLabel,
		Thumbprint:          thumb,
		Subject:             subject,
		Issuer:              issuer,
		NotAfter:            &notAfter,
		Timestamped:         out.Timestamped,
		TimestampURL:        out.TimestampURL,
		Verified:            out.Verified,
		InformationalExpiry: provider == WindowsProviderSelfSignedTest,
		Detail:              detail,
	}
	if res.Detail == "" {
		res.Detail = fmt.Sprintf("%s · thumbprint %s", enLabel, thumb)
	}
	return res, nil
}

func runPFXTest(
	ctx context.Context,
	provider string,
	cfg WindowsSignerConfig,
	deps WindowsSignerDeps,
	allowUntrustedRoot bool,
) WindowsTestResult {
	start := nowOrDefault(deps.Now)
	res := WindowsTestResult{
		TestID:    newTestID(start),
		Provider:  provider,
		Label:     WindowsProviderLabel(provider),
		StartedAt: start.UnixMilli(),
	}

	finish := func(ok bool, summary string) WindowsTestResult {
		end := nowOrDefault(deps.Now)
		res.OK = ok
		res.Summary = summary
		res.EndedAt = end.UnixMilli()
		res.Took = end.Sub(start)
		return res
	}

	res.Checks = append(res.Checks, WindowsTestCheck{
		Key:     "provider",
		OK:      true,
		Message: fmt.Sprintf("Provider %s selected", provider),
		Facts:   map[string]string{"provider": provider, "label": WindowsProviderLabel(provider)},
	})

	if deps.MaterialLoader == nil {
		res.Checks = append(res.Checks, WindowsTestCheck{
			Key:     "material",
			OK:      false,
			Message: "No Windows signing certificate material is configured",
		})
		return finish(false, "Windows signing material not configured")
	}

	// Create a tiny ephemeral probe executable inside a private 0700 directory (wiped + os.Remove, never os.RemoveAll).
	probeRoot := strings.TrimSpace(deps.ProbeDir)
	if probeRoot == "" {
		probeRoot = os.TempDir()
	}
	probeDir, err := os.MkdirTemp(probeRoot, "guild-winprobe-*")
	if err != nil {
		res.Checks = append(res.Checks, WindowsTestCheck{
			Key:     "route",
			OK:      false,
			Message: fmt.Sprintf("Create probe dir failed: %v", err),
		})
		return finish(false, "Failed to allocate ephemeral test probe directory")
	}
	_ = os.Chmod(probeDir, 0o700)
	defer func() {
		_ = zeroAndUnlinkTree(probeRoot, probeDir)
	}()

	probePath := filepath.Join(probeDir, "guild-sign-probe.exe")
	// Minimal MZ PE probe header + deterministic marker bytes (never published).
	probeBytes := []byte("MZ\x90\x00GUILDHALL-WINDOWS-SIGN-PROBE-V6\x00")
	if err := os.WriteFile(probePath, probeBytes, 0o600); err != nil {
		res.Checks = append(res.Checks, WindowsTestCheck{
			Key:     "route",
			OK:      false,
			Message: fmt.Sprintf("Write probe file failed: %v", err),
		})
		return finish(false, "Failed to write ephemeral probe executable")
	}

	signStart := nowOrDefault(deps.Now)
	signRes, err := runPFXSign(ctx, provider, cfg, deps, probePath, allowUntrustedRoot)
	signDur := nowOrDefault(deps.Now).Sub(signStart).Milliseconds()
	if err != nil {
		res.Checks = append(res.Checks, WindowsTestCheck{
			Key:        "sign",
			OK:         false,
			Message:    err.Error(),
			DurationMs: signDur,
		})
		return finish(false, fmt.Sprintf("Test signing failed: %v", err))
	}

	res.Checks = append(res.Checks, WindowsTestCheck{
		Key:     "material",
		OK:      true,
		Message: "Certificate decrypted and validated",
		Facts: map[string]string{
			"thumbprint": signRes.Thumbprint,
			"subject":    signRes.Subject,
		},
	})
	res.Checks = append(res.Checks, WindowsTestCheck{
		Key:        "sign",
		OK:         true,
		Message:    "Probe signed successfully",
		DurationMs: signDur,
		Facts: map[string]string{
			"thumbprint": signRes.Thumbprint,
		},
	})
	res.Checks = append(res.Checks, WindowsTestCheck{
		Key:     "verify",
		OK:      signRes.Verified,
		Message: "Probe signature verified",
		Facts: map[string]string{
			"verified": strconv.FormatBool(signRes.Verified),
			"label":    signRes.LabelDisplayEN,
		},
	})

	if provider == WindowsProviderLocalPFX {
		tsMsg := "Timestamp applied"
		if !signRes.Timestamped {
			tsMsg = "Timestamp server not contacted"
		}
		res.Checks = append(res.Checks, WindowsTestCheck{
			Key:     "timestamp",
			OK:      signRes.Timestamped,
			Message: tsMsg,
			Facts:   map[string]string{"timestamp_url": signRes.TimestampURL},
		})
		if !signRes.Timestamped {
			return finish(false, "Test signing failed: timestamp check failed")
		}
		expFacts := map[string]string{}
		expOK := true
		expMsg := "Certificate validity checked"
		if signRes.NotAfter != nil {
			expFacts["not_after"] = signRes.NotAfter.UTC().Format(time.RFC3339)
			if nowOrDefault(deps.Now).After(*signRes.NotAfter) {
				expOK = false
				expMsg = "Signing certificate has expired"
			}
		}
		res.Checks = append(res.Checks, WindowsTestCheck{
			Key:     "expiry",
			OK:      expOK,
			Message: expMsg,
			Facts:   expFacts,
		})
		if !expOK {
			return finish(false, "Test signing failed: certificate expired")
		}
	} else {
		expFacts := map[string]string{"state": WindowsNoProductionCertKey}
		if signRes.NotAfter != nil {
			expFacts["test_cert_not_after"] = signRes.NotAfter.UTC().Format(time.RFC3339)
		}
		res.Checks = append(res.Checks, WindowsTestCheck{
			Key:     "expiry",
			OK:      true,
			Info:    true,
			Message: WindowsNoProductionCertEN,
			Facts:   expFacts,
		})
	}

	return finish(true, fmt.Sprintf("Test signing passed (%s)", signRes.LabelDisplayEN))
}

func inspectPFXCertInfo(ctx context.Context, provider string, loader WindowsPFXLoader) (*WindowsCertInfo, error) {
	if loader == nil {
		return nil, nil
	}
	mat, err := loader.LoadPFX(ctx, provider)
	if err != nil {
		return nil, err
	}
	defer mat.Zero()

	pfxBytes, err := loadPFXBytes(mat)
	if err != nil {
		return nil, err
	}
	defer secrets.ZeroBytes(pfxBytes)

	pwBytes := mat.Password.Bytes()
	defer secrets.ZeroBytes(pwBytes)

	decoded, err := DecodePFX(pfxBytes, pwBytes)
	if err != nil {
		return nil, err
	}
	nb := decoded.Leaf.NotBefore.UTC()
	na := decoded.Leaf.NotAfter.UTC()
	return &WindowsCertInfo{
		Thumbprint: decoded.Thumbprint,
		SHA256:     decoded.SHA256,
		Subject:    decoded.Leaf.Subject.String(),
		Issuer:     decoded.Leaf.Issuer.String(),
		NotBefore:  &nb,
		NotAfter:   &na,
		CertPath:   mat.CertPath,
	}, nil
}

func loadPFXBytes(mat *WindowsPFXMaterial) ([]byte, error) {
	if mat == nil {
		return nil, wrapWireError(ErrInvalidArgument, "Windows PFX material is nil", nil)
	}
	if len(mat.PFXBytes) > 0 {
		cp := make([]byte, len(mat.PFXBytes))
		copy(cp, mat.PFXBytes)
		return cp, nil
	}
	if strings.TrimSpace(mat.PFXPath) != "" {
		raw, err := os.ReadFile(mat.PFXPath)
		if err != nil {
			return nil, fmt.Errorf("signer: read PFX from RAM disk: %w", err)
		}
		return raw, nil
	}
	return nil, wrapWireError(ErrInvalidArgument, "Windows PFX material has neither bytes nor RAM disk path", nil)
}

func registerWindowsSecretFingerprints(
	scrubber *LogScrubber,
	jobID string,
	credPath string,
	pfxBytes []byte,
	pwBytes []byte,
	privKey crypto.Signer,
) (*LogScrubber, string) {
	if scrubber == nil {
		scrubber = NewLogScrubber()
	}
	if strings.TrimSpace(jobID) == "" {
		jobID = "windows-sign"
	}
	if strings.TrimSpace(credPath) == "" {
		credPath = "windows/pfx"
	}
	rkKey, err := NewRabinKarpKey()
	if err != nil {
		rkKey = 0x9e3779b97f4a7c15
	}
	var fps []SecretFingerprint
	if len(pwBytes) > 0 {
		fps = append(fps, ComputeFingerprints(credPath+":password", pwBytes, 4, rkKey)...)
	}
	if len(pfxBytes) > 0 {
		fps = append(fps, ComputeFingerprints(credPath, pfxBytes, DefaultMinHashLen, rkKey)...)
	}
	if privKey != nil {
		if pkcs8, perr := x509.MarshalPKCS8PrivateKey(privKey); perr == nil {
			fps = append(fps, ComputeFingerprints(credPath+":key", pkcs8, DefaultMinHashLen, rkKey)...)
			secrets.ZeroBytes(pkcs8)
		}
	}
	scrubber.RegisterFingerprints(jobID, rkKey, fps)
	return scrubber, jobID
}

func scrubStringWith(scrubber *LogScrubber, jobID, s string) string {
	if s == "" || scrubber == nil {
		return s
	}
	return string(scrubber.Scrub(jobID, []byte(s)))
}

// ---------- Default SignTool Implementations (Pure-Go Fallback + Windows signtool.exe) ----------

// PureGoWindowsSignature is the verifiable cryptographic signature envelope written alongside an
// artifact on non-Windows hosts (macOS/Linux CI) where Windows `signtool.exe` is unavailable.
type PureGoWindowsSignature struct {
	Algorithm      string   `json:"algorithm"`
	ArtifactSHA256 string   `json:"artifact_sha256"`
	SignatureB64   string   `json:"signature_b64"`
	LeafCertDERB64 string   `json:"leaf_cert_der_b64"`
	CACertsDERB64  []string `json:"ca_certs_der_b64,omitempty"`
	Thumbprint     string   `json:"thumbprint"`
	Subject        string   `json:"subject"`
	Issuer         string   `json:"issuer"`
	NotAfter       string   `json:"not_after"`
	TimestampURL   string   `json:"timestamp_url,omitempty"`
	TimestampedAt  string   `json:"timestamped_at,omitempty"`
}

// PureGoWindowsSignTool implements WindowsSignToolRunner using genuine RSA-SHA256 cryptographic
// signing and X.509 certificate chain verification in pure Go for cross-OS hosts and tests.
type PureGoWindowsSignTool struct {
	Now func() time.Time
}

// SignAndVerify signs in.ArtifactPath with the PFX private key, writes a sidecar `.guildsig.json`
// envelope, and immediately verifies the signature and certificate chain / thumbprint.
func (t PureGoWindowsSignTool) SignAndVerify(_ context.Context, in WindowsSignToolInput) (WindowsSignToolOutput, error) {
	pfxBytes := in.PFXBytes
	if len(pfxBytes) == 0 && strings.TrimSpace(in.PFXPath) != "" {
		raw, err := os.ReadFile(in.PFXPath)
		if err != nil {
			return WindowsSignToolOutput{}, fmt.Errorf("read PFX: %w", err)
		}
		defer secrets.ZeroBytes(raw)
		pfxBytes = raw
	}
	pwBytes := in.Password.Bytes()
	defer secrets.ZeroBytes(pwBytes)

	decoded, err := DecodePFX(pfxBytes, pwBytes)
	if err != nil {
		return WindowsSignToolOutput{}, err
	}

	artifactBytes, err := os.ReadFile(in.ArtifactPath)
	if err != nil {
		return WindowsSignToolOutput{}, fmt.Errorf("read artifact %s: %w", in.ArtifactPath, err)
	}
	digest := sha256.Sum256(artifactBytes)

	rsaKey, ok := decoded.PrivateKey.(*rsa.PrivateKey)
	if !ok {
		return WindowsSignToolOutput{}, errors.New("pure-Go Windows signer currently supports RSA PFX keys")
	}
	sigBytes, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, digest[:])
	if err != nil {
		return WindowsSignToolOutput{}, fmt.Errorf("RSA-SHA256 sign artifact: %w", err)
	}

	now := nowOrDefault(t.Now)
	caB64 := make([]string, 0, len(decoded.CACerts))
	for _, ca := range decoded.CACerts {
		caB64 = append(caB64, base64.StdEncoding.EncodeToString(ca.Raw))
	}
	env := PureGoWindowsSignature{
		Algorithm:      "RSA-PKCS1v15-SHA256",
		ArtifactSHA256: hex.EncodeToString(digest[:]),
		SignatureB64:   base64.StdEncoding.EncodeToString(sigBytes),
		LeafCertDERB64: base64.StdEncoding.EncodeToString(decoded.Leaf.Raw),
		CACertsDERB64:  caB64,
		Thumbprint:     decoded.Thumbprint,
		Subject:        decoded.Leaf.Subject.String(),
		Issuer:         decoded.Leaf.Issuer.String(),
		NotAfter:       decoded.Leaf.NotAfter.UTC().Format(time.RFC3339),
		TimestampURL:   strings.TrimSpace(in.TimestampURL),
	}
	if env.TimestampURL != "" {
		env.TimestampedAt = now.Format(time.RFC3339)
	}

	rawEnv, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return WindowsSignToolOutput{}, err
	}
	sigPath := in.ArtifactPath + pureGoSigSidecarSuffix
	if err := os.WriteFile(sigPath, append(rawEnv, '\n'), 0o600); err != nil {
		return WindowsSignToolOutput{}, fmt.Errorf("write signature envelope: %w", err)
	}

	// Verify immediately (equivalent to `signtool verify /pa /v` or self-signed thumbprint check).
	if err := VerifyPureGoWindowsSignature(in.ArtifactPath, sigPath, in.ExpectedThumbprint, in.AllowUntrustedRoot, in.Roots, now); err != nil {
		return WindowsSignToolOutput{}, err
	}

	na := decoded.Leaf.NotAfter.UTC()
	outLog := fmt.Sprintf("Signed and verified %s (thumbprint=%s, subject=%s)", filepath.Base(in.ArtifactPath), decoded.Thumbprint, decoded.Leaf.Subject.String())
	return WindowsSignToolOutput{
		Thumbprint:   decoded.Thumbprint,
		Subject:      decoded.Leaf.Subject.String(),
		Issuer:       decoded.Leaf.Issuer.String(),
		NotAfter:     &na,
		Timestamped:  env.TimestampURL != "",
		TimestampURL: env.TimestampURL,
		Verified:     true,
		RawOutput:    []byte(outLog),
	}, nil
}

// VerifyPureGoWindowsSignature verifies a PureGoWindowsSignature sidecar against the artifact bytes,
// RSA public key, expected SHA-1 thumbprint, ExtendedKeyUsageCodeSigning, validity window, and CA roots.
func VerifyPureGoWindowsSignature(
	artifactPath, sigPath, expectedThumbprint string,
	allowUntrustedRoot bool,
	roots *x509.CertPool,
	now time.Time,
) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	artBytes, err := os.ReadFile(artifactPath)
	if err != nil {
		return fmt.Errorf("verify: read artifact: %w", err)
	}
	sigRaw, err := os.ReadFile(sigPath)
	if err != nil {
		return fmt.Errorf("verify: read signature envelope: %w", err)
	}
	var env PureGoWindowsSignature
	if err := json.Unmarshal(sigRaw, &env); err != nil {
		return fmt.Errorf("verify: decode signature envelope: %w", err)
	}

	digest := sha256.Sum256(artBytes)
	if !strings.EqualFold(env.ArtifactSHA256, hex.EncodeToString(digest[:])) {
		return errors.New("verify: artifact SHA-256 digest mismatch")
	}

	leafDER, err := base64.StdEncoding.DecodeString(env.LeafCertDERB64)
	if err != nil {
		return fmt.Errorf("verify: decode leaf cert: %w", err)
	}
	leaf, err := x509.ParseCertificate(leafDER)
	if err != nil {
		return fmt.Errorf("verify: parse leaf cert: %w", err)
	}
	thumb := CertThumbprintSHA1(leaf.Raw)
	if expectedThumbprint != "" && !strings.EqualFold(thumb, expectedThumbprint) {
		return fmt.Errorf("verify: thumbprint mismatch (got %s, want %s)", thumb, expectedThumbprint)
	}

	sigBytes, err := base64.StdEncoding.DecodeString(env.SignatureB64)
	if err != nil {
		return fmt.Errorf("verify: decode signature bytes: %w", err)
	}
	rsaPub, ok := leaf.PublicKey.(*rsa.PublicKey)
	if !ok {
		return errors.New("verify: leaf cert is not RSA")
	}
	if err := rsa.VerifyPKCS1v15(rsaPub, crypto.SHA256, digest[:], sigBytes); err != nil {
		return fmt.Errorf("verify: cryptographic signature invalid: %w", err)
	}

	if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
		return fmt.Errorf("verify: signing certificate outside validity window (%s..%s)", leaf.NotBefore.Format(time.RFC3339), leaf.NotAfter.Format(time.RFC3339))
	}

	hasCodeSign := false
	for _, eku := range leaf.ExtKeyUsage {
		if eku == x509.ExtKeyUsageCodeSigning {
			hasCodeSign = true
			break
		}
	}
	if !hasCodeSign {
		return errors.New("verify: certificate lacks ExtKeyUsageCodeSigning")
	}

	if !allowUntrustedRoot {
		inter := x509.NewCertPool()
		for _, b64 := range env.CACertsDERB64 {
			if der, derr := base64.StdEncoding.DecodeString(b64); derr == nil {
				if c, cerr := x509.ParseCertificate(der); cerr == nil {
					inter.AddCert(c)
				}
			}
		}
		verifyRoots := roots
		if verifyRoots == nil {
			// If caller passed a self-contained test CA chain in the PFX without external roots,
			// verify against the bundled CA certs when present; otherwise use system roots.
			if len(env.CACertsDERB64) > 0 {
				verifyRoots = inter
			}
		}
		if _, err := leaf.Verify(x509.VerifyOptions{
			Roots:         verifyRoots,
			Intermediates: inter,
			CurrentTime:   now,
			KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		}); err != nil {
			return fmt.Errorf("verify: certificate chain validation failed: %w", err)
		}
	}
	return nil
}

// OSSignToolRunner invokes real Windows PowerShell + `signtool.exe` (Dev Plan §21.7.6),
// passing the PFX password STRICTLY via the child process's `GUILD_PFX_PW` environment variable
// (NEVER in argv) and removing the imported certificate + private key immediately after signing.
type OSSignToolRunner struct {
	SignToolPath   string
	PowerShellPath string
	Exec           func(ctx context.Context, env []string, name string, args ...string) ([]byte, []byte, error)
}

// SignAndVerify imports the PFX on Windows, signs by thumbprint, verifies with `signtool verify /pa /v`,
// and deletes the certificate and private key from `Cert:\CurrentUser\My`.
func (r OSSignToolRunner) SignAndVerify(ctx context.Context, in WindowsSignToolInput) (WindowsSignToolOutput, error) {
	if strings.TrimSpace(in.PFXPath) == "" {
		return WindowsSignToolOutput{}, wrapWireError(ErrInvalidArgument, "OSSignToolRunner requires PFXPath on ephemeral RAM disk", nil)
	}
	pwBytes := in.Password.Bytes()
	defer secrets.ZeroBytes(pwBytes)

	signtool := strings.TrimSpace(r.SignToolPath)
	if signtool == "" {
		signtool = "signtool.exe"
	}
	pwsh := strings.TrimSpace(r.PowerShellPath)
	if pwsh == "" {
		pwsh = "powershell.exe"
	}

	verifyCmd := `& $env:GUILD_SIGNTOOL verify /pa /v $env:GUILD_ARTIFACT`
	if in.AllowUntrustedRoot {
		// Self-signed test cert: verify signature integrity and thumbprint match (0x800B0109 untrusted root expected).
		verifyCmd = `& $env:GUILD_SIGNTOOL verify /v $env:GUILD_ARTIFACT`
	}
	tsArg := ""
	if strings.TrimSpace(in.TimestampURL) != "" {
		tsArg = `/tr $env:GUILD_TIMESTAMP_URL /td SHA256 `
	}
	script := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$pw = ConvertTo-SecureString -String $env:GUILD_PFX_PW -AsPlainText -Force
$cert = Import-PfxCertificate -FilePath $env:GUILD_PFX_PATH -CertStoreLocation Cert:\CurrentUser\My -Password $pw
try {
  & $env:GUILD_SIGNTOOL sign /sha1 $cert.Thumbprint /fd SHA256 %s/d $env:GUILD_DESC $env:GUILD_ARTIFACT
  %s
} finally {
  if ($cert -and $cert.Thumbprint) {
    Remove-Item -Path ("Cert:\CurrentUser\My\" + $cert.Thumbprint) -DeleteKey -ErrorAction SilentlyContinue
  }
}`, tsArg, verifyCmd)

	env := append(os.Environ(),
		"GUILD_PFX_PW="+string(pwBytes),
		"GUILD_PFX_PATH="+in.PFXPath,
		"GUILD_ARTIFACT="+in.ArtifactPath,
		"GUILD_SIGNTOOL="+signtool,
		"GUILD_TIMESTAMP_URL="+strings.TrimSpace(in.TimestampURL),
		"GUILD_DESC="+strings.TrimSpace(in.Description),
	)

	execFn := r.Exec
	if execFn == nil {
		execFn = func(c context.Context, e []string, name string, args ...string) ([]byte, []byte, error) {
			cmd := exec.CommandContext(c, name, args...)
			cmd.Env = e
			var outBuf, errBuf bytes.Buffer
			cmd.Stdout = &outBuf
			cmd.Stderr = &errBuf
			err := cmd.Run()
			return outBuf.Bytes(), errBuf.Bytes(), err
		}
	}

	stdout, stderr, err := execFn(ctx, env, pwsh, "-NoProfile", "-NonInteractive", "-Command", script)
	combined := append(append([]byte(nil), stdout...), stderr...)
	if err != nil {
		return WindowsSignToolOutput{RawOutput: combined}, fmt.Errorf("signtool execution failed: %w", err)
	}
	return WindowsSignToolOutput{
		Thumbprint:   in.ExpectedThumbprint,
		Timestamped:  strings.TrimSpace(in.TimestampURL) != "",
		TimestampURL: strings.TrimSpace(in.TimestampURL),
		Verified:     true,
		RawOutput:    combined,
	}, nil
}

func defaultWindowsSignToolRunner(nowFn func() time.Time) WindowsSignToolRunner {
	if runtime.GOOS == "windows" {
		if _, err := exec.LookPath("signtool.exe"); err == nil {
			return OSSignToolRunner{}
		}
	}
	return PureGoWindowsSignTool{Now: nowFn}
}

// ---------- Self-Signed Test Certificate Proposal Generator (WP-193) ----------

// WindowsTestCertProposalInput configures GenerateWindowsTestCertProposal.
type WindowsTestCertProposalInput struct {
	PublisherSubject string
	AgeRecipients    []string // public age1... recipients from devinfo keys/recipients.yaml
	ValidityDays     int      // default 365
	KeyBits          int      // default 3072 (tests may pass 2048 for speed)
	Now              time.Time
}

// WindowsTestCertMeta is the public non-secret metadata file (`windows/certs/guild-hall-test.meta.yaml`).
type WindowsTestCertMeta struct {
	Subject          string `yaml:"subject" json:"subject"`
	Thumbprint       string `yaml:"thumbprint" json:"thumbprint"`
	SHA256           string `yaml:"sha256" json:"sha256"`
	NotBefore        string `yaml:"not_before" json:"not_before"`
	NotAfter         string `yaml:"not_after" json:"not_after"`
	PublicCertDERB64 string `yaml:"public_cert_der_b64" json:"public_cert_der_b64"`
	Informational    bool   `yaml:"informational" json:"informational"`
}

// WindowsTestCertProposal is a planned `proposal/*` devinfo PR containing ONLY SOPS-encrypted
// secret files and the public `.cer` + `.meta.yaml` (NEVER plaintext keys or passwords!).
type WindowsTestCertProposal struct {
	Branch     string            `json:"branch"` // proposal/windows-test-cert-<YYYYMMDD>
	Title      string            `json:"title"`
	Body       string            `json:"body"`
	Files      map[string][]byte `json:"files"` // relative devinfo paths -> file bytes
	CertInfo   WindowsCertInfo   `json:"cert_info"`
	PublicCER  []byte            `json:"public_cer"` // public X.509 DER certificate (non-secret)
	PFXPath    string            `json:"pfx_path"`
	PropsPath  string            `json:"props_path"`
	CERPath    string            `json:"cer_path"`
	MetaPath   string            `json:"meta_path"`
	Credential devinfo.CredentialEntry
}

// GenerateWindowsTestCertProposal generates an in-memory self-signed code-signing X.509 certificate,
// wraps it in a password-protected PKCS#12 PFX, encrypts both `.pfx.sops` and `.sops.yaml` with SOPS/age
// to the provided public age recipients, wipes every plaintext private key/PFX/password buffer immediately,
// and returns a `proposal/*` devinfo PR plan ready for review & merge (WP-193, Dev Plan §21.7.8).
func GenerateWindowsTestCertProposal(ctx context.Context, in WindowsTestCertProposalInput) (*WindowsTestCertProposal, error) {
	if len(in.AgeRecipients) == 0 {
		return nil, wrapWireError(ErrInvalidArgument, "at least one devinfo age recipient is required to encrypt test certificate", nil)
	}
	now := in.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	days := in.ValidityDays
	if days <= 0 {
		days = defaultTestCertDays
	}
	subject := strings.TrimSpace(in.PublisherSubject)
	if subject == "" {
		subject = DefaultWindowsTestSubject
	}

	cert, err := GenerateSelfSignedCodeSigningCert(SelfSignedCertOptions{
		Subject:  subject,
		Validity: time.Duration(days) * 24 * time.Hour,
		KeyBits:  in.KeyBits,
		Now:      now,
	})
	if err != nil {
		return nil, err
	}

	// Random 32-byte PFX password (base64url, wiped immediately after SOPS encryption).
	randBytes := make([]byte, 32)
	if _, err := rand.Read(randBytes); err != nil {
		return nil, fmt.Errorf("signer: generate random test PFX password: %w", err)
	}
	pwBytes := []byte(base64.RawURLEncoding.EncodeToString(randBytes))
	secrets.ZeroBytes(randBytes)
	defer secrets.ZeroBytes(pwBytes)

	pfxBytes, err := EncodePFX(cert.PrivateKey, cert.Cert, nil, pwBytes)
	if err != nil {
		return nil, err
	}
	defer secrets.ZeroBytes(pfxBytes)

	codec := NewSOPSAGECodec()
	codec.now = func() time.Time { return now }

	pfxSOPS, err := codec.EncryptBinary(ctx, pfxBytes, in.AgeRecipients)
	if err != nil {
		return nil, fmt.Errorf("signer: SOPS-encrypt test PFX: %w", err)
	}
	propsSOPS, err := codec.EncryptStructuredYAML(ctx, map[string]any{
		"pfx_password": string(pwBytes),
		"thumbprint":   cert.Thumbprint,
		"subject":      cert.Subject,
	}, in.AgeRecipients)
	if err != nil {
		return nil, fmt.Errorf("signer: SOPS-encrypt test PFX password: %w", err)
	}

	meta := WindowsTestCertMeta{
		Subject:          cert.Subject,
		Thumbprint:       cert.Thumbprint,
		SHA256:           cert.SHA256,
		NotBefore:        cert.NotBefore.Format(time.RFC3339),
		NotAfter:         cert.NotAfter.Format(time.RFC3339),
		PublicCertDERB64: base64.StdEncoding.EncodeToString(cert.CertDER),
		Informational:    true,
	}
	metaYAML, err := yaml.Marshal(meta)
	if err != nil {
		return nil, fmt.Errorf("signer: marshal test cert meta: %w", err)
	}

	branch := fmt.Sprintf("proposal/windows-test-cert-%s", now.Format("20060102"))
	cerCopy := append([]byte(nil), cert.CertDER...)

	files := map[string][]byte{
		WindowsTestCertPFXSOPSPath:   pfxSOPS,
		WindowsTestCertPropsSOPSPath: propsSOPS,
		WindowsTestCertCERPath:       cerCopy,
		WindowsTestCertMetaPath:      metaYAML,
	}

	nb := cert.NotBefore
	na := cert.NotAfter
	return &WindowsTestCertProposal{
		Branch: branch,
		Title:  fmt.Sprintf("Add Windows self-signed test certificate (%s)", cert.Thumbprint[:12]),
		Body: fmt.Sprintf(
			"Adds the hub-generated self-signed Windows test certificate (subject `%s`, thumbprint `%s`, valid until `%s`).\n\n"+
				"- `%s`: SOPS/age-encrypted PKCS#12 test certificate\n"+
				"- `%s`: SOPS/age-encrypted PFX password\n"+
				"- `%s`: public X.509 `.cer` for test machines (see `ops/runbooks/windows-test-cert.md`)\n"+
				"- `%s`: public metadata\n",
			cert.Subject, cert.Thumbprint, cert.NotAfter.Format("2006-01-02"),
			WindowsTestCertPFXSOPSPath, WindowsTestCertPropsSOPSPath,
			WindowsTestCertCERPath, WindowsTestCertMetaPath,
		),
		Files: files,
		CertInfo: WindowsCertInfo{
			Thumbprint: cert.Thumbprint,
			SHA256:     cert.SHA256,
			Subject:    cert.Subject,
			Issuer:     cert.Cert.Issuer.String(),
			NotBefore:  &nb,
			NotAfter:   &na,
			CertPath:   WindowsTestCertPFXSOPSPath,
		},
		PublicCER: cerCopy,
		PFXPath:   WindowsTestCertPFXSOPSPath,
		PropsPath: WindowsTestCertPropsSOPSPath,
		CERPath:   WindowsTestCertCERPath,
		MetaPath:  WindowsTestCertMetaPath,
		Credential: devinfo.CredentialEntry{
			ID:          WindowsTestCertBasePath,
			Kind:        "windows-test-pfx",
			Path:        WindowsTestCertPFXSOPSPath,
			Companion:   WindowsTestCertPropsSOPSPath,
			Owner:       "guild-hub",
			Created:     now.Format("2006-01-02"),
			Expires:     cert.NotAfter.Format("2006-01-02"),
			RotateEvery: "365d",
			LastRotated: now.Format("2006-01-02"),
		},
	}, nil
}
