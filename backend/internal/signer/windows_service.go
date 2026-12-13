package signer

import (
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// WindowsProposalOpener opens a `proposal/*` devinfo PR carrying the SOPS-encrypted
// self-signed test certificate, password file, public `.cer`, and `.meta.yaml`.
type WindowsProposalOpener interface {
	OpenTestCertProposal(ctx context.Context, prop *WindowsTestCertProposal) (WindowsOpenedPR, error)
}

// WindowsProposalOpenerFunc adapts a function to WindowsProposalOpener.
type WindowsProposalOpenerFunc func(ctx context.Context, prop *WindowsTestCertProposal) (WindowsOpenedPR, error)

// OpenTestCertProposal calls f(ctx, prop).
func (f WindowsProposalOpenerFunc) OpenTestCertProposal(ctx context.Context, prop *WindowsTestCertProposal) (WindowsOpenedPR, error) {
	return f(ctx, prop)
}

// WindowsOpenedPR summarizes an opened devinfo proposal PR (non-secret metadata only).
type WindowsOpenedPR struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
	Branch string `json:"branch"`
}

// WindowsRoleResolver resolves hub-scope roles held by a member (Dev Plan §1 boundary:
// internal/signer never queries table `role_grant` directly).
type WindowsRoleResolver interface {
	RolesOf(ctx context.Context, memberID string) ([]identity.RoleGrant, error)
}

// WindowsExpiryStatus summarizes the Windows certificate expiry state for P19 and the WP-122
// expiry monitor (Dev Plan §21.9, WP-193).
type WindowsExpiryStatus struct {
	Provider      string         `json:"provider"`
	Informational bool           `json:"informational"`
	Level         v1.ExpiryLevel `json:"level"`
	MessageKey    string         `json:"message_key,omitempty"`
	MessageEN     string         `json:"message_en,omitempty"`
	MessageZH     string         `json:"message_zh,omitempty"`
	ExpiresAt     *time.Time     `json:"expires_at,omitempty"`
	TestCertUntil *time.Time     `json:"test_cert_until,omitempty"` // informational only
	CertPath      string         `json:"cert_path,omitempty"`
}

// WindowsSigningServiceOptions configures WindowsSigningService.
type WindowsSigningServiceOptions struct {
	Store            *store.Store
	Audit            *audit.Log
	Settings         *settings.Registry // REQUIRED: single owner of hub_setting (Dev Plan §1)
	Roles            WindowsRoleResolver
	Hub              *HubService // optional: supplies pinned devinfo commit + read token
	Fetcher          RepoFetcher // optional: fetches pinned devinfo for PFX / recipients
	Identity         IdentityProvider
	Decryptor        Decryptor
	MaterialLoader   WindowsPFXLoader // optional explicit override; defaults to DevinfoPFXLoader
	SignTool         WindowsSignToolRunner
	ProposalOpener   WindowsProposalOpener
	DefaultRoots     *x509.CertPool // optional CA roots for local_pfx pure-Go verification
	AgeRecipients    []string       // optional fallback recipients when keys/recipients.yaml is absent
	PublisherSubject string
	TimestampURL     string
	TestCertKeyBits  int // default 3072
	ProbeDir         string
	Alerts           AlertRaiser
	Logger           *slog.Logger
	Now              func() time.Time
}

// WindowsSigningService manages V6 Windows signing provider configuration, self-signed test
// certificate proposals, test signing, expiry synchronization (`credential_expiries`), and
// Connect RPCs (`GetWindowsSigningProvider`, `SetWindowsSigningProvider`, `TestWindowsSigning`).
type WindowsSigningService struct {
	store          *store.Store
	audit          *audit.Log
	settingsReg    *settings.Registry
	roles          WindowsRoleResolver
	hub            *HubService
	fetcher        RepoFetcher
	identity       IdentityProvider
	decryptor      Decryptor
	materialLoader WindowsPFXLoader
	signTool       WindowsSignToolRunner
	proposalOpener WindowsProposalOpener
	defaultRoots   *x509.CertPool
	ageRecipients  []string
	testCertBits   int
	probeDir       string
	alerts         AlertRaiser
	logger         *slog.Logger
	now            func() time.Time

	mu               sync.RWMutex
	publisherSubject string
	config           WindowsSigningConfigState
	lastTest         *WindowsTestResult
	lastProposal     *WindowsTestCertProposal
	lastOpenedPR     *WindowsOpenedPR
}

// WindowsSigningConfigState stores non-secret Windows provider configuration (never secret values).
type WindowsSigningConfigState struct {
	PFXDevinfoPath string `json:"pfx_devinfo_path,omitempty"`
	Thumbprint     string `json:"thumbprint,omitempty"`
	TimestampURL   string `json:"timestamp_url,omitempty"`
}

// NewWindowsSigningService constructs a WindowsSigningService.
func NewWindowsSigningService(opts WindowsSigningServiceOptions) (*WindowsSigningService, error) {
	if opts.Settings == nil {
		return nil, wrapWireError(ErrInvalidArgument, "settings registry is required for WindowsSigningService", nil)
	}
	decryptor := opts.Decryptor
	if decryptor == nil {
		decryptor = NewSOPSAGECodec()
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	tsURL := strings.TrimSpace(opts.TimestampURL)
	if tsURL == "" {
		tsURL = DefaultWindowsTimestampURL
	}
	subj := strings.TrimSpace(opts.PublisherSubject)
	if subj == "" {
		subj = DefaultWindowsTestSubject
	}

	svc := &WindowsSigningService{
		store:            opts.Store,
		audit:            opts.Audit,
		settingsReg:      opts.Settings,
		roles:            opts.Roles,
		hub:              opts.Hub,
		fetcher:          opts.Fetcher,
		identity:         opts.Identity,
		decryptor:        decryptor,
		materialLoader:   opts.MaterialLoader,
		signTool:         opts.SignTool,
		proposalOpener:   opts.ProposalOpener,
		defaultRoots:     opts.DefaultRoots,
		ageRecipients:    append([]string(nil), opts.AgeRecipients...),
		testCertBits:     opts.TestCertKeyBits,
		probeDir:         opts.ProbeDir,
		alerts:           opts.Alerts,
		logger:           logger,
		now:              nowFn,
		publisherSubject: subj,
		config: WindowsSigningConfigState{
			TimestampURL: tsURL,
		},
	}
	if svc.materialLoader == nil && svc.fetcher != nil && svc.identity != nil {
		svc.materialLoader = svc.devinfoPFXLoader()
	}
	return svc, nil
}

// CurrentProvider reads `signing.windows.provider` strictly via settings.Get[string] (default "none").
func (s *WindowsSigningService) CurrentProvider(ctx context.Context) (string, int64, error) {
	entry, err := s.settingsReg.GetEntry(ctx, settings.KeyWindowsSigningProvider)
	if err != nil {
		return WindowsProviderNone, 0, fmt.Errorf("signer: read %s setting: %w", settings.KeyWindowsSigningProvider, err)
	}
	prov, err := settings.Get[string](ctx, s.settingsReg, settings.KeyWindowsSigningProvider)
	if err != nil {
		return WindowsProviderNone, entry.Version, fmt.Errorf("signer: decode %s setting: %w", settings.KeyWindowsSigningProvider, err)
	}
	norm := NormalizeWindowsProvider(prov)
	if norm == "" {
		norm = WindowsProviderNone
	}
	return norm, entry.Version, nil
}

// ActiveSigner builds a WindowsSigner instance for the currently active `signing.windows.provider`
// (or an explicit providerOverride when non-empty, e.g. frozen on a running build job).
func (s *WindowsSigningService) ActiveSigner(ctx context.Context, providerOverride string, scrubber *LogScrubber, jobID string) (WindowsSigner, error) {
	prov := NormalizeWindowsProvider(providerOverride)
	if prov == "" {
		var err error
		prov, _, err = s.CurrentProvider(ctx)
		if err != nil {
			return nil, err
		}
	}
	s.mu.RLock()
	cfg := WindowsSignerConfig{
		Provider:         prov,
		PublisherSubject: s.publisherSubject,
		PFXDevinfoPath:   s.config.PFXDevinfoPath,
		Thumbprint:       s.config.Thumbprint,
		TimestampURL:     s.config.TimestampURL,
	}
	s.mu.RUnlock()

	return NewWindowsSigner(cfg, WindowsSignerDeps{
		MaterialLoader: s.materialLoader,
		SignTool:       s.signTool,
		Scrubber:       scrubber,
		ScrubJobID:     jobID,
		ProbeDir:       s.probeDir,
		Now:            s.now,
	})
}

// GetProvider returns the full non-secret WindowsSigningProvider state for P19.
func (s *WindowsSigningService) GetProvider(ctx context.Context, actorID string, roles []identity.Role) (*v1.WindowsSigningProvider, error) {
	if err := s.requireRole(ctx, actorID, roles, identity.RoleReleaseManager, identity.RoleAdmin); err != nil {
		return nil, err
	}
	return s.buildProviderProto(ctx)
}

func (s *WindowsSigningService) buildProviderProto(ctx context.Context) (*v1.WindowsSigningProvider, error) {
	prov, ver, err := s.CurrentProvider(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	cfg := s.config
	subj := s.publisherSubject
	var lastTest *v1.TestResult
	if s.lastTest != nil {
		lastTest = s.lastTest.ToProto()
	}
	s.mu.RUnlock()

	pb := &v1.WindowsSigningProvider{
		Provider:         windowsProviderToProto(prov),
		LabelKey:         WindowsProviderLabelKey(prov),
		PublisherSubject: subj,
		LastTest:         lastTest,
		Config: &v1.WindowsSigningConfig{
			PfxDevinfoPath: cfg.PFXDevinfoPath,
			Thumbprint:     cfg.Thumbprint,
			TimestampUrl:   cfg.TimestampURL,
		},
		Version: ver,
	}

	if prov == WindowsProviderLocalPFX {
		if ws, werr := s.ActiveSigner(ctx, prov, nil, ""); werr == nil {
			if exp, eerr := ws.Expiry(ctx); eerr == nil && exp != nil {
				pb.CertExpiresAt = proto.Int64(exp.UTC().UnixMilli())
			}
		}
	}
	return pb, nil
}

// SetWindowsProviderInput specifies a provider change request.
type SetWindowsProviderInput struct {
	ActorID          string
	Roles            []identity.Role
	Provider         string
	PFXDevinfoPath   string
	Thumbprint       string
	TimestampURL     string
	PublisherSubject string
	Reason           string
	ExpectedVersion  int64
}

// SetWindowsProviderResult returns the updated provider state plus any planned test-cert proposal PR.
type SetWindowsProviderResult struct {
	Provider *v1.WindowsSigningProvider
	Proposal *WindowsTestCertProposal
	OpenedPR *WindowsOpenedPR
}

// SetProvider changes `signing.windows.provider` via settings.Registry (refusing `external`),
// atomically recording `setting.changed` and `signing.windows_provider_changed` audit rows,
// syncing `credential_expiries`, and optionally planning a `proposal/*` devinfo PR when switching
// to `self_signed_test` before a test certificate is pinned.
func (s *WindowsSigningService) SetProvider(ctx context.Context, in SetWindowsProviderInput) (SetWindowsProviderResult, error) {
	if err := s.requireRole(ctx, in.ActorID, in.Roles, identity.RoleReleaseManager, identity.RoleAdmin); err != nil {
		return SetWindowsProviderResult{}, err
	}

	target := NormalizeWindowsProvider(in.Provider)
	switch target {
	case WindowsProviderNone, WindowsProviderSelfSignedTest, WindowsProviderLocalPFX:
		// Valid selectable v6 providers.
	case WindowsProviderExternal:
		return SetWindowsProviderResult{}, wrapWireError(ErrProviderNotImpl, WindowsExternalNotImplMsg, nil)
	default:
		return SetWindowsProviderResult{}, wrapWireError(ErrInvalidArgument, fmt.Sprintf("unsupported Windows signing provider %q", in.Provider), nil)
	}

	if strings.TrimSpace(in.PublisherSubject) != "" {
		if _, err := ParseDistinguishedName(in.PublisherSubject); err != nil {
			return SetWindowsProviderResult{}, err
		}
	}

	valJSON, _ := json.Marshal(target)
	_, err := s.settingsReg.Set(ctx, settings.SetInput{
		Key:             settings.KeyWindowsSigningProvider,
		ValueJSON:       string(valJSON),
		ExpectedVersion: in.ExpectedVersion,
		ActorID:         in.ActorID,
		Roles:           in.Roles,
		Confirm:         true,
	})
	if err != nil {
		return SetWindowsProviderResult{}, mapSettingsError(err)
	}

	// Persist non-secret configuration fields (NEVER secrets!).
	s.mu.Lock()
	if strings.TrimSpace(in.PFXDevinfoPath) != "" {
		s.config.PFXDevinfoPath = strings.TrimSpace(in.PFXDevinfoPath)
	}
	if strings.TrimSpace(in.Thumbprint) != "" {
		s.config.Thumbprint = strings.ToUpper(strings.TrimSpace(in.Thumbprint))
	}
	if strings.TrimSpace(in.TimestampURL) != "" {
		s.config.TimestampURL = strings.TrimSpace(in.TimestampURL)
	}
	if strings.TrimSpace(in.PublisherSubject) != "" {
		s.publisherSubject = strings.TrimSpace(in.PublisherSubject)
	}
	s.lastTest = nil
	s.mu.Unlock()

	var (
		proposal *WindowsTestCertProposal
		openedPR *WindowsOpenedPR
	)
	if target == WindowsProviderSelfSignedTest && !s.hasPinnedTestCert(ctx) {
		prop, pr, perr := s.planAndMaybeOpenTestCert(ctx, in.ActorID, "")
		if perr == nil && prop != nil {
			proposal = prop
			openedPR = pr
		}
	}

	// Sync credential_expiries: none & self_signed_test are informational (no production cert row);
	// local_pfx records the real certificate's NotAfter when available.
	_, _ = s.CheckExpiryState(ctx)

	pb, err := s.buildProviderProto(ctx)
	if err != nil {
		return SetWindowsProviderResult{}, err
	}
	return SetWindowsProviderResult{
		Provider: pb,
		Proposal: proposal,
		OpenedPR: openedPR,
	}, nil
}

// CreateWindowsTestCert generates a self-signed test certificate + PKCS#12 PFX + public `.cer`,
// SOPS-encrypts the PFX and password to devinfo's age recipients, plans a `proposal/*` devinfo PR,
// optionally opens it via ProposalOpener, and writes a non-secret `devinfo.pr_opened` audit row.
func (s *WindowsSigningService) CreateWindowsTestCert(ctx context.Context, actorID string, roles []identity.Role, publisherSubject string) (*WindowsTestCertProposal, *WindowsOpenedPR, error) {
	if err := s.requireRole(ctx, actorID, roles, identity.RoleReleaseManager, identity.RoleAdmin); err != nil {
		return nil, nil, err
	}
	return s.planAndMaybeOpenTestCert(ctx, actorID, publisherSubject)
}

func (s *WindowsSigningService) planAndMaybeOpenTestCert(ctx context.Context, actorID, publisherSubject string) (*WindowsTestCertProposal, *WindowsOpenedPR, error) {
	recips := s.resolveAgeRecipients(ctx)
	if len(recips) == 0 {
		return nil, nil, wrapWireError(ErrInvalidArgument, "no devinfo age recipients configured to encrypt Windows test certificate", nil)
	}
	subj := strings.TrimSpace(publisherSubject)
	if subj == "" {
		s.mu.RLock()
		subj = s.publisherSubject
		s.mu.RUnlock()
	}
	prop, err := GenerateWindowsTestCertProposal(ctx, WindowsTestCertProposalInput{
		PublisherSubject: subj,
		AgeRecipients:    recips,
		KeyBits:          s.testCertBits,
		Now:              s.now(),
	})
	if err != nil {
		return nil, nil, err
	}

	var opened *WindowsOpenedPR
	if s.proposalOpener != nil {
		pr, oerr := s.proposalOpener.OpenTestCertProposal(ctx, prop)
		if oerr != nil {
			return prop, nil, fmt.Errorf("signer: open Windows test cert proposal PR: %w", oerr)
		}
		opened = &pr
	}

	s.mu.Lock()
	s.lastProposal = prop
	s.lastOpenedPR = opened
	s.config.Thumbprint = prop.CertInfo.Thumbprint
	s.mu.Unlock()

	if s.audit != nil {
		details := map[string]any{
			"branch":     prop.Branch,
			"files":      []string{prop.PFXPath, prop.PropsPath, prop.CERPath, prop.MetaPath},
			"thumbprint": prop.CertInfo.Thumbprint,
			"subject":    prop.CertInfo.Subject,
			"kind":       "windows_test_cert",
		}
		if opened != nil {
			details["pr_number"] = opened.Number
			details["pr_url"] = opened.URL
		}
		_, _ = s.audit.Append(ctx, audit.Entry{
			Actor:   actorID,
			Action:  AuditActionDevinfoPROpened,
			Target:  prop.Branch,
			Details: details,
			At:      s.now().UTC().UnixMilli(),
		})
	}
	return prop, opened, nil
}

// LastTestCertProposal returns the most recently planned self-signed test certificate proposal (non-secret).
func (s *WindowsSigningService) LastTestCertProposal() (*WindowsTestCertProposal, *WindowsOpenedPR) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastProposal, s.lastOpenedPR
}

// TestSigning runs WindowsSigner.Test for the active provider, records last_test, writes
// hash-chained `signing.windows_test` audit (never secret material), and syncs credential_expiries.
func (s *WindowsSigningService) TestSigning(ctx context.Context, actorID string, roles []identity.Role) (WindowsTestResult, error) {
	if err := s.requireRole(ctx, actorID, roles, identity.RoleReleaseManager, identity.RoleAdmin); err != nil {
		return WindowsTestResult{}, err
	}
	ws, err := s.ActiveSigner(ctx, "", nil, "windows-test")
	if err != nil {
		return WindowsTestResult{}, err
	}
	res := ws.Test(ctx)

	s.mu.Lock()
	cp := res
	s.lastTest = &cp
	s.mu.Unlock()

	if res.OK && ws.Kind() == WindowsProviderLocalPFX {
		_, _ = s.CheckExpiryState(ctx)
	}

	if s.audit != nil {
		details := map[string]any{
			"provider": res.Provider,
			"ok":       res.OK,
			"label":    res.Label,
			"summary":  res.Summary,
			"test_id":  res.TestID,
		}
		for _, chk := range res.Checks {
			if tp := chk.Facts["thumbprint"]; tp != "" {
				details["thumbprint"] = tp
			}
			if sub := chk.Facts["subject"]; sub != "" {
				details["subject"] = sub
			}
			if na := chk.Facts["not_after"]; na != "" {
				details["not_after"] = na
			}
		}
		_, _ = s.audit.Append(ctx, audit.Entry{
			Actor:   actorID,
			Action:  AuditActionWindowsTest,
			Target:  res.Provider,
			Details: details,
			At:      s.now().UTC().UnixMilli(),
		})
	}
	return res, nil
}

// CheckExpiryState evaluates the active Windows signing provider's expiry state and synchronizes
// `credential_expiries` (Dev Plan §21.9, WP-193):
//   - `none` and `self_signed_test`: informational state "No production certificate configured",
//     NEVER a failure, NEVER writes a production cert expiry alert above `info`, clears any
//     stale `windows_codesign_cert` row in `credential_expiries`.
//   - `local_pfx`: extracts the real certificate `NotAfter` and upserts `windows_codesign_cert`
//     into `credential_expiries` so the WP-122 expiry monitor tracks T-30..T-1 notices.
func (s *WindowsSigningService) CheckExpiryState(ctx context.Context) (WindowsExpiryStatus, error) {
	prov, _, err := s.CurrentProvider(ctx)
	if err != nil {
		return WindowsExpiryStatus{}, err
	}
	ws, err := s.ActiveSigner(ctx, prov, nil, "")
	if err != nil {
		return WindowsExpiryStatus{}, err
	}

	switch prov {
	case WindowsProviderNone, WindowsProviderSelfSignedTest:
		s.deleteProductionExpiryRow(ctx)
		st := WindowsExpiryStatus{
			Provider:      prov,
			Informational: true,
			Level:         v1.ExpiryLevel_EXPIRY_LEVEL_INFORMATIONAL,
			MessageKey:    WindowsNoProductionCertKey,
			MessageEN:     WindowsNoProductionCertEN,
			MessageZH:     WindowsNoProductionCertZH,
		}
		if sst, ok := ws.(*SelfSignedTestWindowsSigner); ok {
			if info, ierr := sst.TestCertInfo(ctx); ierr == nil && info != nil {
				st.TestCertUntil = info.NotAfter
				st.CertPath = info.CertPath
			}
		}
		return st, nil

	case WindowsProviderLocalPFX:
		exp, err := ws.Expiry(ctx)
		if err != nil {
			return WindowsExpiryStatus{}, err
		}
		s.mu.RLock()
		certPath := s.config.PFXDevinfoPath
		s.mu.RUnlock()
		if certPath == "" {
			certPath = "windows/signing/local_pfx"
		}
		if exp != nil {
			if err := s.upsertProductionExpiryRow(ctx, certPath, exp.UTC().UnixMilli()); err != nil {
				return WindowsExpiryStatus{}, err
			}
		}
		level := computeExpiryLevel(s.now().UTC(), exp)
		return WindowsExpiryStatus{
			Provider:      prov,
			Informational: false,
			Level:         level,
			ExpiresAt:     exp,
			CertPath:      certPath,
		}, nil

	default:
		return WindowsExpiryStatus{}, wrapWireError(ErrProviderNotImpl, WindowsExternalNotImplMsg, nil)
	}
}

func computeExpiryLevel(now time.Time, exp *time.Time) v1.ExpiryLevel {
	if exp == nil {
		return v1.ExpiryLevel_EXPIRY_LEVEL_INFORMATIONAL
	}
	rem := exp.Sub(now)
	switch {
	case rem <= 0:
		return v1.ExpiryLevel_EXPIRY_LEVEL_EXPIRED
	case rem <= 24*time.Hour:
		return v1.ExpiryLevel_EXPIRY_LEVEL_CRITICAL
	case rem <= 7*24*time.Hour:
		return v1.ExpiryLevel_EXPIRY_LEVEL_WARNING
	case rem <= 30*24*time.Hour:
		return v1.ExpiryLevel_EXPIRY_LEVEL_NOTICE
	default:
		return v1.ExpiryLevel_EXPIRY_LEVEL_OK
	}
}

func (s *WindowsSigningService) upsertProductionExpiryRow(ctx context.Context, path string, expiresAtMs int64) error {
	if s.store == nil {
		return nil
	}
	return s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT INTO credential_expiries (id, kind, path, expires_at, notified_levels)
			 VALUES (?, ?, ?, ?, '[]')
			 ON CONFLICT(id) DO UPDATE SET
			   kind = excluded.kind,
			   path = excluded.path,
			   expires_at = excluded.expires_at`,
			WindowsCredentialExpiryID, WindowsCredentialExpiryKind, path, expiresAtMs,
		)
		return err
	})
}

func (s *WindowsSigningService) deleteProductionExpiryRow(ctx context.Context) {
	if s.store == nil {
		return
	}
	_ = s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `DELETE FROM credential_expiries WHERE id = ?`, WindowsCredentialExpiryID)
		return err
	})
}

func (s *WindowsSigningService) hasPinnedTestCert(ctx context.Context) bool {
	if s.fetcher == nil || s.hub == nil {
		return false
	}
	pin, err := s.hub.GetDevinfoPin(ctx, DefaultTeamID)
	if err != nil {
		return false
	}
	tok, err := s.hub.MintDevinfoReadToken(ctx, "guildsign")
	if err != nil {
		return false
	}
	defer tok.Zero()
	snap, err := s.fetcher.FetchCommit(ctx, pin.CommitSHA, tok)
	if err != nil {
		return false
	}
	return snap.Exists(WindowsTestCertPFXSOPSPath) && snap.Exists(WindowsTestCertPropsSOPSPath)
}

func (s *WindowsSigningService) resolveAgeRecipients(ctx context.Context) []string {
	if s.fetcher != nil && s.hub != nil {
		if pin, err := s.hub.GetDevinfoPin(ctx, DefaultTeamID); err == nil {
			if tok, terr := s.hub.MintDevinfoReadToken(ctx, "guildsign"); terr == nil {
				defer tok.Zero()
				if snap, serr := s.fetcher.FetchCommit(ctx, pin.CommitSHA, tok); serr == nil {
					if raw, rerr := snap.ReadFile("keys/recipients.yaml"); rerr == nil {
						var reg devinfo.RecipientsRegistry
						if yerr := yaml.Unmarshal(raw, &reg); yerr == nil && len(reg.Recipients) > 0 {
							out := make([]string, 0, len(reg.Recipients))
							for _, rec := range reg.Recipients {
								if a := strings.TrimSpace(rec.Age); a != "" {
									out = append(out, a)
								}
							}
							if len(out) > 0 {
								return out
							}
						}
					}
				}
			}
		}
	}
	return append([]string(nil), s.ageRecipients...)
}

func (s *WindowsSigningService) devinfoPFXLoader() WindowsPFXLoader {
	return WindowsPFXLoaderFunc(func(ctx context.Context, provider string) (*WindowsPFXMaterial, error) {
		if s.hub == nil || s.fetcher == nil || s.identity == nil {
			return nil, wrapWireError(ErrInvalidArgument, "devinfo fetcher, hub service, and age identity are required to load PFX", nil)
		}
		pin, err := s.hub.GetDevinfoPin(ctx, DefaultTeamID)
		if err != nil {
			return nil, err
		}
		readTok, err := s.hub.MintDevinfoReadToken(ctx, "guildsign")
		if err != nil {
			return nil, err
		}
		defer readTok.Zero()

		snap, err := s.fetcher.FetchCommit(ctx, pin.CommitSHA, readTok)
		if err != nil {
			return nil, err
		}

		var certBase string
		switch NormalizeWindowsProvider(provider) {
		case WindowsProviderSelfSignedTest:
			certBase = WindowsTestCertBasePath
		case WindowsProviderLocalPFX:
			s.mu.RLock()
			certBase = strings.TrimSpace(s.config.PFXDevinfoPath)
			s.mu.RUnlock()
		}
		if certBase == "" {
			return nil, wrapWireError(ErrNotFound, fmt.Sprintf("no PFX devinfo path configured for provider %q", provider), nil)
		}

		pfxPath := resolveWindowsPFXPath(certBase, snap.Exists)
		propsPath := resolveWindowsPropsPath(certBase, snap.Exists)
		if !snap.Exists(pfxPath) {
			return nil, wrapWireError(ErrNotFound, fmt.Sprintf("encrypted Windows PFX %s not found at pinned devinfo commit %s", pfxPath, pin.CommitSHA), nil)
		}
		if propsPath == "" || !snap.Exists(propsPath) {
			return nil, wrapWireError(ErrNotFound, fmt.Sprintf("encrypted Windows PFX password file for %s not found at pinned commit %s", certBase, pin.CommitSHA), nil)
		}

		ageID, err := s.identity.LoadAgeIdentity(ctx)
		if err != nil {
			return nil, err
		}
		defer ageID.Zero()

		pfxCT, err := snap.ReadFile(pfxPath)
		if err != nil {
			return nil, fmt.Errorf("signer: read %s: %w", pfxPath, err)
		}
		pfxDec, err := s.decryptor.Decrypt(ctx, pfxPath, pfxCT, ageID)
		if err != nil {
			return nil, fmt.Errorf("signer: decrypt %s failed", pfxPath)
		}
		defer pfxDec.Zero()

		propsCT, err := snap.ReadFile(propsPath)
		if err != nil {
			return nil, fmt.Errorf("signer: read %s: %w", propsPath, err)
		}
		propsDec, err := s.decryptor.Decrypt(ctx, propsPath, propsCT, ageID)
		if err != nil {
			return nil, fmt.Errorf("signer: decrypt %s failed", propsPath)
		}
		defer propsDec.Zero()

		pw, err := extractPFXPasswordFromYAML(propsDec.Plaintext)
		if err != nil {
			return nil, err
		}

		pfxCopy := make([]byte, len(pfxDec.Plaintext))
		copy(pfxCopy, pfxDec.Plaintext)

		s.mu.RLock()
		tsURL := s.config.TimestampURL
		s.mu.RUnlock()
		if team, terr := LoadTeamRegistry(snap); terr == nil && team != nil && strings.TrimSpace(team.TimestampURL) != "" {
			tsURL = strings.TrimSpace(team.TimestampURL)
		}

		return &WindowsPFXMaterial{
			PFXBytes:     pfxCopy,
			Password:     pw,
			CertPath:     pfxPath,
			TimestampURL: tsURL,
			Roots:        s.defaultRoots,
		}, nil
	})
}

func extractPFXPasswordFromYAML(raw []byte) (secrets.Secret, error) {
	var m map[string]any
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return secrets.Secret{}, errors.New("signer: parse decrypted Windows PFX password YAML failed")
	}
	for _, k := range []string{"pfx_password", "password", "PFX_PASSWORD", "pfxPassword"} {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && s != "" {
				return secrets.NewSecret(s), nil
			}
		}
	}
	return secrets.Secret{}, errors.New("signer: decrypted Windows PFX props file missing pfx_password")
}

func (s *WindowsSigningService) requireRole(ctx context.Context, actorID string, provided []identity.Role, allowed ...identity.Role) error {
	actor := strings.TrimSpace(actorID)
	if actor == "" {
		return ErrUnauthenticated
	}
	held := provided
	if len(held) == 0 && s.roles != nil {
		grants, err := s.roles.RolesOf(ctx, actor)
		if err != nil {
			return fmt.Errorf("signer: resolve roles for %s: %w", actor, err)
		}
		for _, g := range grants {
			if g.Scope == "" || g.Scope == identity.ScopeAll {
				held = append(held, g.Role)
			}
		}
	}
	for _, h := range held {
		for _, want := range allowed {
			if h == want || (h == identity.RoleSuperAdmin && want == identity.RoleAdmin) {
				return nil
			}
		}
	}
	return ErrPermissionDenied
}

func mapSettingsError(err error) error {
	if err == nil {
		return nil
	}
	var se *settings.Error
	if errors.As(err, &se) {
		return &WireError{
			Code:    se.Code,
			Reason:  se.Reason,
			Message: se.Message,
			Cause:   err,
		}
	}
	return err
}

// ---------- Connect RPC Handler for Windows Signing (SigningService subset) ----------

// WindowsSigningHandler implements the WP-193 Connect RPC methods of guildhall.v1.SigningService:
//   - GetWindowsSigningProvider
//   - SetWindowsSigningProvider
//   - TestWindowsSigning
//
// It embeds UnimplementedSigningServiceHandler for sibling methods owned by WP-119 / WP-192 / WP-194.
type WindowsSigningHandler struct {
	guildhallv1connect.UnimplementedSigningServiceHandler
	svc *WindowsSigningService
}

var _ guildhallv1connect.SigningServiceHandler = (*WindowsSigningHandler)(nil)

// NewWindowsSigningHandler wraps svc as a Connect RPC SigningServiceHandler.
func NewWindowsSigningHandler(svc *WindowsSigningService) *WindowsSigningHandler {
	return &WindowsSigningHandler{svc: svc}
}

// GetWindowsSigningProvider implements SigningService.GetWindowsSigningProvider (WP-193).
func (h *WindowsSigningHandler) GetWindowsSigningProvider(
	ctx context.Context,
	_ *v1.GetWindowsSigningProviderRequest,
) (*v1.GetWindowsSigningProviderResponse, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok || strings.TrimSpace(sess.MemberID) == "" {
		return nil, ToConnectError(ErrUnauthenticated)
	}
	prov, err := h.svc.GetProvider(ctx, sess.MemberID, nil)
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.GetWindowsSigningProviderResponse{Provider: prov}, nil
}

// SetWindowsSigningProvider implements SigningService.SetWindowsSigningProvider (WP-193).
func (h *WindowsSigningHandler) SetWindowsSigningProvider(
	ctx context.Context,
	req *v1.SetWindowsSigningProviderRequest,
) (*v1.SetWindowsSigningProviderResponse, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok || strings.TrimSpace(sess.MemberID) == "" {
		return nil, ToConnectError(ErrUnauthenticated)
	}
	if api.IsMobileOrH5Client(sess.ClientKind) {
		return nil, ToConnectError(&WireError{
			Code:    ErrPermissionDenied.Code,
			Reason:  "desktop_required",
			Message: "Continue on desktop",
		})
	}
	provStr := windowsProviderFromProto(req.GetProvider())
	cfg := req.GetConfig()
	res, err := h.svc.SetProvider(ctx, SetWindowsProviderInput{
		ActorID:         sess.MemberID,
		Provider:        provStr,
		PFXDevinfoPath:  cfg.GetPfxDevinfoPath(),
		Thumbprint:      cfg.GetThumbprint(),
		TimestampURL:    cfg.GetTimestampUrl(),
		Reason:          req.GetReason(),
		ExpectedVersion: req.GetExpectedVersion(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.SetWindowsSigningProviderResponse{Provider: res.Provider}, nil
}

// TestWindowsSigning implements SigningService.TestWindowsSigning (WP-193).
func (h *WindowsSigningHandler) TestWindowsSigning(
	ctx context.Context,
	_ *v1.TestWindowsSigningRequest,
) (*v1.TestWindowsSigningResponse, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok || strings.TrimSpace(sess.MemberID) == "" {
		return nil, ToConnectError(ErrUnauthenticated)
	}
	res, err := h.svc.TestSigning(ctx, sess.MemberID, nil)
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.TestWindowsSigningResponse{Result: res.ToProto()}, nil
}

// ListCredentialExpiries returns rows from `credential_expiries` plus the informational Windows
// row when provider is `none` or `self_signed_test` (WP-193).
func (s *WindowsSigningService) ListWindowsCredentialExpiries(ctx context.Context) ([]*v1.CredentialExpiry, error) {
	var out []*v1.CredentialExpiry
	if s.store != nil {
		err := s.store.Read(ctx, func(r *store.Reader) error {
			rows, qErr := r.QueryContext(ctx,
				`SELECT id, kind, path, expires_at FROM credential_expiries WHERE kind = ? ORDER BY id`,
				WindowsCredentialExpiryKind,
			)
			if qErr != nil {
				return qErr
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var (
					id, kind, p string
					expSQL      sql.NullInt64
				)
				if err := rows.Scan(&id, &kind, &p, &expSQL); err != nil {
					return err
				}
				ce := &v1.CredentialExpiry{
					Id:       id,
					Kind:     kind,
					Path:     p,
					Platform: v1.AppPlatform_APP_PLATFORM_WINDOWS,
				}
				if expSQL.Valid {
					v := expSQL.Int64
					ce.ExpiresAt = proto.Int64(v)
					t := time.UnixMilli(v).UTC()
					ce.Level = computeExpiryLevel(s.now().UTC(), &t)
				} else {
					ce.Level = v1.ExpiryLevel_EXPIRY_LEVEL_INFORMATIONAL
				}
				out = append(out, ce)
			}
			return rows.Err()
		})
		if err != nil {
			return nil, fmt.Errorf("signer: query credential_expiries: %w", err)
		}
	}
	if len(out) == 0 {
		out = append(out, &v1.CredentialExpiry{
			Id:       WindowsCredentialExpiryID,
			Kind:     WindowsCredentialExpiryKind,
			Path:     WindowsNoProductionCertKey,
			Platform: v1.AppPlatform_APP_PLATFORM_WINDOWS,
			Level:    v1.ExpiryLevel_EXPIRY_LEVEL_INFORMATIONAL,
		})
	}
	return out, nil
}
