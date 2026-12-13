package diagnostics

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Service owns crash report intake, scrubbing, local symbolication, spike alerting,
// retention pruning, member diagnostics views/deletions, and admin policy/error queries.
//
// Package boundaries (AGENTS.md §4):
//   - All hub settings (`diagnostics.crash_reports.enabled`, `diagnostics.retention_days`) and
//     member settings (`me.crash_reports`) are read/written exclusively through internal/settings.
//   - Spike alerts (`client_error_spike`) are emitted exclusively through the AlertRaiser port.
//   - Role checks go exclusively through the RoleResolver port (never reading `role_grant` SQL).
type Service struct {
	store        *store.Store
	settings     *settings.Registry
	roles        RoleResolver
	verifier     TokenVerifier
	audit        TxAuditSink
	pub          Publisher
	alerts       AlertRaiser
	symbolicator *Symbolicator
	blobs        BlobStore
	filter       *feishu.OutputFilter
	metrics      Metrics
	maxBodyBytes int64
	now          func() time.Time
	logger       *slog.Logger

	spikeCountThreshold  int
	spikeMemberThreshold int
	spikeWindow          time.Duration
	spikeDedupeWindow    time.Duration

	spikeMu         sync.Mutex
	lastSpikeRaised map[string]time.Time // stack_hash -> last alert raise time

	rateMu          sync.Mutex
	maxPerDeviceHr  int
	deviceWindowLog map[string][]int64 // deviceKey -> receipt Unix ms timestamps
}

// NewService constructs a diagnostics Service backed by SQLite store st and opts.Settings.
func NewService(st *store.Store, opts Options) (*Service, error) {
	if st == nil {
		return nil, errors.New("diagnostics: store is required")
	}
	if opts.Settings == nil {
		return nil, errors.New("diagnostics: settings registry is required")
	}
	auditSink := opts.Audit
	if auditSink == nil && opts.AuditLog != nil {
		auditSink = NewAuditLogAdapter(opts.AuditLog)
	}
	filter := opts.Filter
	if filter == nil {
		filter = feishu.NewOutputFilter(nil)
	}
	met := opts.Metrics
	if met == nil {
		met = nopMetrics{}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	maxBody := MaxCrashBodyBytes
	if opts.MaxBodyBytes > 0 && opts.MaxBodyBytes < MaxCrashBodyBytes {
		maxBody = opts.MaxBodyBytes
	}
	spikeCount := opts.SpikeCountThreshold
	if spikeCount <= 0 {
		spikeCount = DefaultSpikeCountThreshold
	}
	spikeMembers := opts.SpikeMemberThreshold
	if spikeMembers <= 0 {
		spikeMembers = DefaultSpikeMemberThreshold
	}
	spikeWin := opts.SpikeWindow
	if spikeWin <= 0 {
		spikeWin = DefaultSpikeWindow
	}
	spikeDedupe := opts.SpikeDedupeWindow
	if spikeDedupe <= 0 {
		spikeDedupe = DefaultSpikeDedupeWindow
	}

	var sym *Symbolicator
	if opts.Symbols != nil {
		sym = NewSymbolicator(opts.Symbols, logger)
	}

	return &Service{
		store:                st,
		settings:             opts.Settings,
		roles:                opts.Roles,
		verifier:             opts.Verifier,
		audit:                auditSink,
		pub:                  opts.Pub,
		alerts:               opts.Alerts,
		symbolicator:         sym,
		blobs:                opts.Blobs,
		filter:               filter,
		metrics:              met,
		maxBodyBytes:         maxBody,
		now:                  nowFn,
		logger:               logger,
		spikeCountThreshold:  spikeCount,
		spikeMemberThreshold: spikeMembers,
		spikeWindow:          spikeWin,
		spikeDedupeWindow:    spikeDedupe,
		lastSpikeRaised:      make(map[string]time.Time),
		maxPerDeviceHr:       opts.MaxReportsPerDevicePerHour,
		deviceWindowLog:      make(map[string][]int64),
	}, nil
}

// ---------- Policy & Effective State ----------

// CrashReportsAdminEnabled implements identity.CrashReportsAdminPolicy by reading
// `diagnostics.crash_reports.enabled` through internal/settings (default true).
func (s *Service) CrashReportsAdminEnabled(ctx context.Context) bool {
	v, err := settings.Get[bool](ctx, s.settings, settings.KeyCrashReportsEnabled)
	if err != nil {
		return true
	}
	return v
}

// EffectiveEnabled returns true ONLY when BOTH the hub admin master switch
// (`diagnostics.crash_reports.enabled`) AND the member switch (`me.crash_reports`) are true.
func (s *Service) EffectiveEnabled(ctx context.Context, memberID string) (bool, error) {
	st, err := s.MemberReportingState(ctx, memberID)
	if err != nil {
		return false, err
	}
	return st.Effective, nil
}

// MemberReportingState returns the member switch, the admin master switch, and their conjunction.
func (s *Service) MemberReportingState(ctx context.Context, memberID string) (MyCrashReportingState, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return MyCrashReportingState{}, newError(ErrUnauthenticated, "member_id is required", nil)
	}
	adminEnabled, err := settings.Get[bool](ctx, s.settings, settings.KeyCrashReportsEnabled)
	if err != nil {
		return MyCrashReportingState{}, fmt.Errorf("diagnostics: read admin crash_reports setting: %w", err)
	}
	memberEntry, err := s.settings.GetMember(ctx, memberID, settings.KeyMeCrashReports)
	if err != nil {
		return MyCrashReportingState{}, mapSettingsError(err)
	}
	memberEnabled := strings.TrimSpace(memberEntry.ValueJSON) == "true"
	return MyCrashReportingState{
		Enabled:      memberEnabled,
		AdminEnabled: adminEnabled,
		Effective:    adminEnabled && memberEnabled,
	}, nil
}

// GetDiagnosticsPolicy returns the current hub crash reporting policy (admin/super_admin only).
func (s *Service) GetDiagnosticsPolicy(ctx context.Context, actorID string) (Policy, error) {
	if _, err := s.requireAdmin(ctx, actorID); err != nil {
		return Policy{}, err
	}
	return s.readPolicy(ctx)
}

func (s *Service) readPolicy(ctx context.Context) (Policy, error) {
	enEntry, err := s.settings.GetEntry(ctx, settings.KeyCrashReportsEnabled)
	if err != nil {
		return Policy{}, fmt.Errorf("diagnostics: read %s: %w", settings.KeyCrashReportsEnabled, err)
	}
	retEntry, err := s.settings.GetEntry(ctx, settings.KeyDiagnosticsRetentionDays)
	if err != nil {
		return Policy{}, fmt.Errorf("diagnostics: read %s: %w", settings.KeyDiagnosticsRetentionDays, err)
	}
	enabled, err := settings.Get[bool](ctx, s.settings, settings.KeyCrashReportsEnabled)
	if err != nil {
		return Policy{}, fmt.Errorf("diagnostics: decode %s: %w", settings.KeyCrashReportsEnabled, err)
	}
	retDays, err := settings.Get[int](ctx, s.settings, settings.KeyDiagnosticsRetentionDays)
	if err != nil {
		return Policy{}, fmt.Errorf("diagnostics: decode %s: %w", settings.KeyDiagnosticsRetentionDays, err)
	}
	return Policy{
		CrashReportsEnabled: enabled,
		RetentionDays:       int32(retDays), //nolint:gosec // validated 7..365 by internal/settings
		Version:             enEntry.Version + retEntry.Version,
	}, nil
}

// SetDiagnosticsPolicy updates `diagnostics.crash_reports.enabled` and `diagnostics.retention_days`
// through internal/settings so validation, optimistic version checks, `setting.changed` audit rows,
// and `hub` stream events are guaranteed (admin/super_admin on desktop only).
func (s *Service) SetDiagnosticsPolicy(ctx context.Context, in SetPolicyInput) (Policy, error) {
	actorRoles, err := s.requireAdmin(ctx, in.ActorID)
	if err != nil {
		return Policy{}, err
	}
	if api.IsMobileOrH5Client(in.ClientKind) {
		return Policy{}, newError(ErrDesktopRequired, "changing diagnostics policy requires a desktop client", nil)
	}
	if in.ExpectedVersion < 0 {
		return Policy{}, newInvalidFieldError("expected_version must be >= 0", FieldError{
			Field:   "expected_version",
			Reason:  "invalid_version",
			Message: "expected_version cannot be negative",
		})
	}
	if in.RetentionDays < settings.MinDiagnosticsRetentionDays || in.RetentionDays > settings.MaxDiagnosticsRetentionDays {
		return Policy{}, &Error{
			Code:    ErrInvalidArgument.Code,
			Reason:  "setting_invalid:" + settings.KeyDiagnosticsRetentionDays,
			Message: fmt.Sprintf("%s must be between %d and %d", settings.KeyDiagnosticsRetentionDays, settings.MinDiagnosticsRetentionDays, settings.MaxDiagnosticsRetentionDays),
			FieldErrors: []FieldError{{
				Field:   "retention_days",
				Reason:  "out_of_range",
				Message: fmt.Sprintf("value must be in range %d..%d", settings.MinDiagnosticsRetentionDays, settings.MaxDiagnosticsRetentionDays),
			}},
		}
	}

	enEntry, err := s.settings.GetEntry(ctx, settings.KeyCrashReportsEnabled)
	if err != nil {
		return Policy{}, fmt.Errorf("diagnostics: read %s: %w", settings.KeyCrashReportsEnabled, err)
	}
	retEntry, err := s.settings.GetEntry(ctx, settings.KeyDiagnosticsRetentionDays)
	if err != nil {
		return Policy{}, fmt.Errorf("diagnostics: read %s: %w", settings.KeyDiagnosticsRetentionDays, err)
	}
	curPolicy, err := s.readPolicy(ctx)
	if err != nil {
		return Policy{}, err
	}
	if in.ExpectedVersion > 0 && curPolicy.Version != in.ExpectedVersion {
		return Policy{}, newPolicyVersionConflictError(curPolicy)
	}

	if curPolicy.CrashReportsEnabled != in.CrashReportsEnabled {
		valJSON := "false"
		if in.CrashReportsEnabled {
			valJSON = "true"
		}
		if _, err := s.settings.Set(ctx, settings.SetInput{
			Key:             settings.KeyCrashReportsEnabled,
			ValueJSON:       valJSON,
			ExpectedVersion: enEntry.Version,
			ActorID:         in.ActorID,
			Roles:           actorRoles,
			Confirm:         true,
		}); err != nil {
			return Policy{}, mapSettingsError(err)
		}
	}

	if curPolicy.RetentionDays != in.RetentionDays {
		if _, err := s.settings.Set(ctx, settings.SetInput{
			Key:             settings.KeyDiagnosticsRetentionDays,
			ValueJSON:       strconv.Itoa(int(in.RetentionDays)),
			ExpectedVersion: retEntry.Version,
			ActorID:         in.ActorID,
			Roles:           actorRoles,
			Confirm:         true,
		}); err != nil {
			return Policy{}, mapSettingsError(err)
		}
	}

	return s.readPolicy(ctx)
}

// SetMyCrashReporting toggles the caller's own `me.crash_reports` switch via internal/settings
// (updating `member.crash_reports` and writing an atomic `setting.changed` audit row).
func (s *Service) SetMyCrashReporting(ctx context.Context, memberID string, enabled bool) (MyCrashReportingState, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return MyCrashReportingState{}, newError(ErrUnauthenticated, "member_id is required", nil)
	}
	valJSON := "false"
	if enabled {
		valJSON = "true"
	}
	if _, err := s.settings.SetMember(ctx, settings.SetMemberInput{
		MemberID:  memberID,
		Key:       settings.KeyMeCrashReports,
		ValueJSON: valJSON,
	}); err != nil {
		return MyCrashReportingState{}, mapSettingsError(err)
	}
	adminEnabled, err := settings.Get[bool](ctx, s.settings, settings.KeyCrashReportsEnabled)
	if err != nil {
		return MyCrashReportingState{}, fmt.Errorf("diagnostics: read admin crash_reports setting: %w", err)
	}
	return MyCrashReportingState{
		Enabled:      enabled,
		AdminEnabled: adminEnabled,
		Effective:    enabled && adminEnabled,
	}, nil
}

// ---------- Crash Report & Diagnostics Intake ----------

// SubmitCrashReport validates, checks switches, scrubs via feishu.OutputFilter, locally
// symbolicates by (platform, build), computes the normalized top-10-frame stack_hash,
// persists one row in `client_error`, notifies `me:<member_id>`, and evaluates spike alerts.
func (s *Service) SubmitCrashReport(ctx context.Context, in CrashReportInput) (ClientError, error) {
	memberID := strings.TrimSpace(in.MemberID)
	if memberID == "" {
		return ClientError{}, newError(ErrUnauthenticated, "member_id is required", nil)
	}

	// 1. Check switches (admin master switch + member opt-out) before storing anything.
	if err := s.checkSwitches(ctx, memberID); err != nil {
		s.metrics.IncReportRejected(ReasonCrashReportsOff)
		return ClientError{}, err
	}

	// 2. Enforce optional per-device hourly rate limit (Master Plan 23.15).
	if err := s.checkDeviceRateLimit(in.DeviceID, memberID); err != nil {
		s.metrics.IncReportRejected(ReasonRateLimit)
		return ClientError{}, err
	}

	// 3. Enforce hard <= 256 KiB payload size cap.
	approxSize := int64(len(in.Stack) + len(in.ErrorCode) + len(in.AppVersion) + len(in.Build) + len(in.OSVersion) + len(in.DeviceClass) + len(in.Platform) + len(in.Kind) + len(in.PayloadBlob))
	if approxSize > s.maxBodyBytes {
		s.metrics.IncReportRejected(ReasonBodyTooLarge)
		return ClientError{}, newInvalidFieldError(
			fmt.Sprintf("crash report payload exceeds %d byte limit", s.maxBodyBytes),
			FieldError{Field: "stack", Reason: "too_large", Message: fmt.Sprintf("payload exceeds %d byte limit", s.maxBodyBytes)},
		)
	}

	// 4. Validate allowlisted fields.
	platform, err := NormalizePlatform(in.Platform)
	if err != nil {
		s.metrics.IncReportRejected("invalid_argument")
		return ClientError{}, err
	}
	kind, err := NormalizeKind(in.Kind)
	if err != nil {
		s.metrics.IncReportRejected("invalid_argument")
		return ClientError{}, err
	}
	appVersion := strings.TrimSpace(in.AppVersion)
	if appVersion == "" || len(appVersion) > MaxMetadataFieldLen || containsControlChar(appVersion) {
		s.metrics.IncReportRejected("invalid_argument")
		return ClientError{}, newInvalidFieldError("app_version is required and must be valid text", FieldError{
			Field:   "app_version",
			Reason:  "required",
			Message: "app_version must be non-empty and <= 256 chars",
		})
	}
	build := strings.TrimSpace(in.Build)
	if build == "" || len(build) > MaxMetadataFieldLen || containsControlChar(build) {
		s.metrics.IncReportRejected("invalid_argument")
		return ClientError{}, newInvalidFieldError("build is required and must be valid text", FieldError{
			Field:   "build",
			Reason:  "required",
			Message: "build must be non-empty and <= 256 chars",
		})
	}
	if strings.TrimSpace(in.Stack) == "" {
		s.metrics.IncReportRejected("invalid_argument")
		return ClientError{}, newInvalidFieldError("stack is required", FieldError{
			Field:   "stack",
			Reason:  "required",
			Message: "stack trace must not be empty",
		})
	}
	if in.OccurredAt < 0 {
		s.metrics.IncReportRejected("invalid_argument")
		return ClientError{}, newInvalidFieldError("occurred_at must be non-negative", FieldError{
			Field:   "occurred_at",
			Reason:  "invalid_time",
			Message: "occurred_at must be >= 0",
		})
	}
	osVersion := strings.TrimSpace(in.OSVersion)
	if len(osVersion) > MaxMetadataFieldLen || containsControlChar(osVersion) {
		s.metrics.IncReportRejected("invalid_argument")
		return ClientError{}, newInvalidFieldError("os_version is invalid", FieldError{
			Field:   "os_version",
			Reason:  "too_long",
			Message: "os_version must be <= 256 chars without control characters",
		})
	}
	deviceClass := strings.TrimSpace(in.DeviceClass)
	if len(deviceClass) > MaxMetadataFieldLen || containsControlChar(deviceClass) {
		s.metrics.IncReportRejected("invalid_argument")
		return ClientError{}, newInvalidFieldError("device_class is invalid", FieldError{
			Field:   "device_class",
			Reason:  "too_long",
			Message: "device_class must be <= 256 chars without control characters",
		})
	}
	errorCode := strings.TrimSpace(in.ErrorCode)
	if len(errorCode) > MaxMetadataFieldLen || containsControlChar(errorCode) {
		s.metrics.IncReportRejected("invalid_argument")
		return ClientError{}, newInvalidFieldError("error_code is invalid", FieldError{
			Field:   "error_code",
			Reason:  "too_long",
			Message: "error_code must be <= 256 chars without control characters",
		})
	}
	payloadBlob := strings.ToLower(strings.TrimSpace(in.PayloadBlob))
	if payloadBlob != "" {
		if !blob.ValidSHA256(payloadBlob) {
			s.metrics.IncReportRejected("invalid_argument")
			return ClientError{}, newInvalidFieldError("payload_blob must be a 64-char lowercase hex sha256", FieldError{
				Field:   "payload_blob",
				Reason:  "invalid_sha256",
				Message: "expected 64-char lowercase hex sha256",
			})
		}
		if s.blobs != nil {
			if _, serr := s.blobs.Stat(ctx, payloadBlob); serr != nil {
				if errors.Is(serr, blob.ErrNotFound) {
					return ClientError{}, newError(ErrNotFound, "payload_blob not found", serr)
				}
				return ClientError{}, fmt.Errorf("diagnostics: stat payload_blob: %w", serr)
			}
		}
	}

	// 5. Scrub stack & error_code through feishu.OutputFilter BEFORE symbolication and storage.
	scrubbedStack, stackRedacted := s.filter.FilterTextReport(in.Stack)
	scrubbedCode, codeRedacted := s.filter.FilterTextReport(errorCode)
	// Scrub version/device metadata only if a credential pattern is detected (avoids clobbering
	// dotted version numbers like "10.0.1.2" that look like RFC 1918 IPv4 addresses).
	scrubbedAppVer, verRedacted := s.scrubMetadataIfCredential(appVersion)
	scrubbedBuild, bldRedacted := s.scrubMetadataIfCredential(build)
	scrubbedOSVer, osRedacted := s.scrubMetadataIfCredential(osVersion)
	scrubbedDevClass, devRedacted := s.scrubMetadataIfCredential(deviceClass)
	if stackRedacted || codeRedacted || verRedacted || bldRedacted || osRedacted || devRedacted {
		s.metrics.IncScrubbed()
	}

	// 6. Local-only symbolication by (platform, build) — zero outbound network calls.
	finalStack := scrubbedStack
	symbolicated := false
	if s.symbolicator != nil {
		if resolvedStack, ok := s.symbolicator.Symbolicate(ctx, platform, scrubbedBuild, scrubbedStack); ok {
			// Defence in depth: scrub symbolicated output as well.
			cleanResolved, symRedacted := s.filter.FilterTextReport(resolvedStack)
			if symRedacted {
				s.metrics.IncScrubbed()
			}
			finalStack = cleanResolved
			symbolicated = true
		}
	}

	// 7. Compute deterministic stack_hash over normalized top 10 frames.
	stackHash := ComputeStackHash(finalStack)

	// 8. Persist to SQLite `client_error`.
	nowMs := s.now().UTC().UnixMilli()
	id := "cer_" + ulid.Make().String()
	symInt := 0
	if symbolicated {
		symInt = 1
	}

	var memberTotal int32
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if payloadBlob != "" && s.blobs != nil {
			if err := s.blobs.AddRef(ctx, w, payloadBlob); err != nil {
				if errors.Is(err, blob.ErrNotFound) {
					return newError(ErrNotFound, "payload_blob not found", err)
				}
				return fmt.Errorf("diagnostics: pin payload_blob: %w", err)
			}
		}
		_, err := w.ExecContext(ctx, `
			INSERT INTO client_error (
				id, member_id, platform, app_version, build, os_version, device_class,
				kind, error_code, stack_hash, stack, symbolicated, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, memberID, platform, scrubbedAppVer, scrubbedBuild,
			nullableText(scrubbedOSVer), nullableText(scrubbedDevClass),
			kind, nullableText(scrubbedCode), stackHash, finalStack, symInt, nowMs,
		)
		if err != nil {
			return fmt.Errorf("diagnostics: insert client_error: %w", err)
		}
		if err := w.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM client_error WHERE member_id = ?`, memberID,
		).Scan(&memberTotal); err != nil {
			return fmt.Errorf("diagnostics: count member errors: %w", err)
		}
		return nil
	})
	if err != nil {
		return ClientError{}, err
	}

	stored := ClientError{
		ID:           id,
		MemberID:     memberID,
		Platform:     platform,
		AppVersion:   scrubbedAppVer,
		Build:        scrubbedBuild,
		OSVersion:    scrubbedOSVer,
		DeviceClass:  scrubbedDevClass,
		Kind:         kind,
		ErrorCode:    scrubbedCode,
		StackHash:    stackHash,
		Stack:        finalStack,
		Symbolicated: symbolicated,
		CreatedAt:    nowMs,
	}

	s.metrics.IncReportAccepted(platform, kind, symbolicated)
	s.publishMemberDiagnosticsChanged(ctx, memberID, memberTotal)

	// 9. Evaluate spike alert rule (>= 20 times or > 3 distinct members in 1 hour).
	s.evaluateSpike(ctx, stored)

	return stored, nil
}

// SubmitDiagnostics records a manual diagnostics bundle uploaded via PUT /blob first
// (DiagnosticsService.SubmitDiagnostics).
func (s *Service) SubmitDiagnostics(ctx context.Context, in DiagnosticsBundleInput) (ClientError, error) {
	memberID := strings.TrimSpace(in.MemberID)
	if memberID == "" {
		return ClientError{}, newError(ErrUnauthenticated, "member_id is required", nil)
	}
	if err := s.checkSwitches(ctx, memberID); err != nil {
		s.metrics.IncReportRejected(ReasonCrashReportsOff)
		return ClientError{}, err
	}
	digest := strings.ToLower(strings.TrimSpace(in.Blob))
	if !blob.ValidSHA256(digest) {
		s.metrics.IncReportRejected("invalid_argument")
		return ClientError{}, newInvalidFieldError("blob must be a 64-char lowercase hex sha256", FieldError{
			Field:   "blob",
			Reason:  "invalid_sha256",
			Message: "expected 64-char lowercase hex sha256",
		})
	}
	platform, err := NormalizePlatform(in.Platform)
	if err != nil {
		s.metrics.IncReportRejected("invalid_argument")
		return ClientError{}, err
	}
	appVersion := strings.TrimSpace(in.AppVersion)
	if appVersion == "" || len(appVersion) > MaxMetadataFieldLen || containsControlChar(appVersion) {
		s.metrics.IncReportRejected("invalid_argument")
		return ClientError{}, newInvalidFieldError("app_version is required", FieldError{
			Field:   "app_version",
			Reason:  "required",
			Message: "app_version must be non-empty and <= 256 chars",
		})
	}
	if len(in.Note) > MaxNoteLen {
		s.metrics.IncReportRejected("invalid_argument")
		return ClientError{}, newInvalidFieldError("note exceeds 2048 byte limit", FieldError{
			Field:   "note",
			Reason:  "too_long",
			Message: "note must be <= 2048 bytes",
		})
	}
	if s.blobs != nil {
		if _, serr := s.blobs.Stat(ctx, digest); serr != nil {
			if errors.Is(serr, blob.ErrNotFound) {
				return ClientError{}, newError(ErrNotFound, "diagnostics blob not found", serr)
			}
			return ClientError{}, fmt.Errorf("diagnostics: stat bundle blob: %w", serr)
		}
	}

	scrubbedAppVer, verRedacted := s.scrubMetadataIfCredential(appVersion)
	scrubbedNote, noteRedacted := s.filter.FilterTextReport(strings.TrimSpace(in.Note))
	if verRedacted || noteRedacted {
		s.metrics.IncScrubbed()
	}

	summary := "blob:" + digest
	if scrubbedNote != "" {
		summary += "\n" + scrubbedNote
	}
	nowMs := s.now().UTC().UnixMilli()
	id := "cer_" + ulid.Make().String()

	var memberTotal int32
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if s.blobs != nil {
			if err := s.blobs.AddRef(ctx, w, digest); err != nil {
				if errors.Is(err, blob.ErrNotFound) {
					return newError(ErrNotFound, "diagnostics blob not found", err)
				}
				return fmt.Errorf("diagnostics: pin bundle blob: %w", err)
			}
		}
		_, err := w.ExecContext(ctx, `
			INSERT INTO client_error (
				id, member_id, platform, app_version, build, os_version, device_class,
				kind, error_code, stack_hash, stack, symbolicated, created_at
			) VALUES (?, ?, ?, ?, 'bundle', NULL, NULL, ?, 'diagnostics_bundle', ?, ?, 0, ?)`,
			id, memberID, platform, scrubbedAppVer, KindUnhandledError, digest, summary, nowMs,
		)
		if err != nil {
			return fmt.Errorf("diagnostics: insert bundle row: %w", err)
		}
		if err := w.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM client_error WHERE member_id = ?`, memberID,
		).Scan(&memberTotal); err != nil {
			return fmt.Errorf("diagnostics: count member errors: %w", err)
		}
		return nil
	})
	if err != nil {
		return ClientError{}, err
	}

	stored := ClientError{
		ID:         id,
		MemberID:   memberID,
		Platform:   platform,
		AppVersion: scrubbedAppVer,
		Build:      "bundle",
		Kind:       KindUnhandledError,
		ErrorCode:  "diagnostics_bundle",
		StackHash:  digest,
		Stack:      summary,
		CreatedAt:  nowMs,
	}
	s.metrics.IncReportAccepted(platform, KindUnhandledError, false)
	s.publishMemberDiagnosticsChanged(ctx, memberID, memberTotal)
	return stored, nil
}

// ---------- Spike Detection ----------

func (s *Service) evaluateSpike(ctx context.Context, latest ClientError) {
	if s.alerts == nil {
		return
	}
	now := s.now().UTC()
	nowMs := now.UnixMilli()
	windowStartMs := now.Add(-s.spikeWindow).UnixMilli()

	var count, memberCount int
	err := s.store.Read(ctx, func(rd *store.Reader) error {
		return rd.QueryRowContext(ctx, `
			SELECT COUNT(*), COUNT(DISTINCT member_id)
			FROM client_error
			WHERE stack_hash = ? AND created_at >= ? AND created_at <= ?`,
			latest.StackHash, windowStartMs, nowMs,
		).Scan(&count, &memberCount)
	})
	if err != nil {
		s.logger.Warn("diagnostics: spike check query failed", "stack_hash", latest.StackHash, "err", err)
		return
	}

	byCount := count >= s.spikeCountThreshold
	byMembers := memberCount > s.spikeMemberThreshold
	if !byCount && !byMembers {
		return
	}

	s.spikeMu.Lock()
	if last, ok := s.lastSpikeRaised[latest.StackHash]; ok && now.Sub(last) < s.spikeDedupeWindow {
		s.spikeMu.Unlock()
		return
	}
	// Reserve slot optimistically so concurrent goroutines do not double-raise.
	s.lastSpikeRaised[latest.StackHash] = now
	s.spikeMu.Unlock()

	trigger := "count"
	switch {
	case byCount && byMembers:
		trigger = "count_and_members"
	case byMembers:
		trigger = "members"
	}

	occ := AlertOccurrence{
		Kind:       AlertKindClientErrorSpike,
		Severity:   AlertSeverityWarning,
		Source:     AlertSourceDiagnostics,
		SubjectRef: "stack_hash:" + latest.StackHash,
		TitleKey:   AlertTitleKeyClientErrorSpike,
		DedupeKey:  AlertKindClientErrorSpike + ":" + latest.StackHash,
		Detail: map[string]any{
			"stack_hash":     latest.StackHash,
			"count":          count,
			"member_count":   memberCount,
			"platform":       latest.Platform,
			"app_version":    latest.AppVersion,
			"window_minutes": int(s.spikeWindow / time.Minute),
			"trigger":        trigger,
		},
	}

	if err := s.alerts.Raise(ctx, occ); err != nil {
		// Clear reservation so a subsequent report can retry delivery.
		s.spikeMu.Lock()
		if cur, ok := s.lastSpikeRaised[latest.StackHash]; ok && cur.Equal(now) {
			delete(s.lastSpikeRaised, latest.StackHash)
		}
		s.spikeMu.Unlock()
		s.logger.Warn("diagnostics: raise client_error_spike alert failed",
			"stack_hash", latest.StackHash, "err", err)
		return
	}
	s.metrics.IncSpikeAlertRaised()
}

// ---------- Retention Sweeper ----------

// PruneExpired deletes `client_error` rows older than `diagnostics.retention_days` (default 90d,
// read via internal/settings) using the injectable clock (WP-186, Dev Plan §3.4 & §5.5).
func (s *Service) PruneExpired(ctx context.Context) (PruneResult, error) {
	days, err := settings.Get[int](ctx, s.settings, settings.KeyDiagnosticsRetentionDays)
	if err != nil {
		return PruneResult{}, fmt.Errorf("diagnostics: read %s: %w", settings.KeyDiagnosticsRetentionDays, err)
	}
	if days < settings.MinDiagnosticsRetentionDays {
		days = settings.DefaultDiagnosticsRetentionDays
	}
	cutoffMs := s.now().UTC().AddDate(0, 0, -days).UnixMilli()

	var deleted int64
	affectedCounts := make(map[string]int32)

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		// Record distinct members impacted so we can broadcast diagnostics.changed after commit.
		var affectedMembers []string
		if s.pub != nil {
			rows, qerr := w.QueryContext(ctx,
				`SELECT DISTINCT member_id FROM client_error WHERE created_at < ?`, cutoffMs)
			if qerr != nil {
				return fmt.Errorf("diagnostics: query expired members: %w", qerr)
			}
			for rows.Next() {
				var mid string
				if serr := rows.Scan(&mid); serr != nil {
					_ = rows.Close()
					return fmt.Errorf("diagnostics: scan expired member: %w", serr)
				}
				affectedMembers = append(affectedMembers, mid)
			}
			_ = rows.Close()
			if rerr := rows.Err(); rerr != nil {
				return fmt.Errorf("diagnostics: iterate expired members: %w", rerr)
			}
		}

		res, derr := w.ExecContext(ctx, `DELETE FROM client_error WHERE created_at < ?`, cutoffMs)
		if derr != nil {
			return fmt.Errorf("diagnostics: delete expired client_error rows: %w", derr)
		}
		deleted, _ = res.RowsAffected()

		for _, mid := range affectedMembers {
			var rem int32
			if cerr := w.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM client_error WHERE member_id = ?`, mid,
			).Scan(&rem); cerr == nil {
				affectedCounts[mid] = rem
			}
		}
		return nil
	})
	if err != nil {
		return PruneResult{}, err
	}

	if deleted > 0 {
		s.metrics.IncPruned(deleted)
	}
	for mid, rem := range affectedCounts {
		s.publishMemberDiagnosticsChanged(ctx, mid, rem)
	}
	return PruneResult{
		Deleted:       deleted,
		CutoffMs:      cutoffMs,
		RetentionDays: days,
	}, nil
}

// DailyRetentionJob is a scheduler-friendly wrapper around PruneExpired for the 04:05 daily sweep.
func (s *Service) DailyRetentionJob(ctx context.Context) error {
	_, err := s.PruneExpired(ctx)
	return err
}

// ---------- Member Diagnostics ("My diagnostics") ----------

type myDiagCursor struct {
	T  int64  `json:"t"`
	ID string `json:"id"`
}

// ListMyDiagnostics returns ONLY the caller's own `client_error` rows, newest first.
func (s *Service) ListMyDiagnostics(ctx context.Context, memberID, pageToken string, pageSize int) (ListMyDiagnosticsResult, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return ListMyDiagnosticsResult{}, newError(ErrUnauthenticated, "member_id is required", nil)
	}
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	if pageSize > MaxPageSize {
		pageSize = MaxPageSize
	}

	var cursor *myDiagCursor
	if strings.TrimSpace(pageToken) != "" {
		var c myDiagCursor
		if err := decodeCursor(pageToken, &c); err != nil || c.ID == "" {
			return ListMyDiagnosticsResult{}, newInvalidFieldError("invalid page_token", FieldError{
				Field:   "page_token",
				Reason:  "invalid_cursor",
				Message: "page_token is malformed",
			})
		}
		cursor = &c
	}

	retDays, err := settings.Get[int](ctx, s.settings, settings.KeyDiagnosticsRetentionDays)
	if err != nil {
		return ListMyDiagnosticsResult{}, fmt.Errorf("diagnostics: read %s: %w", settings.KeyDiagnosticsRetentionDays, err)
	}

	var rowsOut []ClientError
	err = s.store.Read(ctx, func(rd *store.Reader) error {
		var (
			sqlRows *sql.Rows
			qerr    error
		)
		if cursor == nil {
			sqlRows, qerr = rd.QueryContext(ctx, `
				SELECT id, member_id, platform, app_version, build,
				       COALESCE(os_version, ''), COALESCE(device_class, ''),
				       kind, COALESCE(error_code, ''), stack_hash, COALESCE(stack, ''),
				       symbolicated, created_at
				FROM client_error
				WHERE member_id = ?
				ORDER BY created_at DESC, id DESC
				LIMIT ?`, memberID, pageSize+1)
		} else {
			sqlRows, qerr = rd.QueryContext(ctx, `
				SELECT id, member_id, platform, app_version, build,
				       COALESCE(os_version, ''), COALESCE(device_class, ''),
				       kind, COALESCE(error_code, ''), stack_hash, COALESCE(stack, ''),
				       symbolicated, created_at
				FROM client_error
				WHERE member_id = ?
				  AND (created_at < ? OR (created_at = ? AND id < ?))
				ORDER BY created_at DESC, id DESC
				LIMIT ?`, memberID, cursor.T, cursor.T, cursor.ID, pageSize+1)
		}
		if qerr != nil {
			return fmt.Errorf("diagnostics: query my diagnostics: %w", qerr)
		}
		defer func() { _ = sqlRows.Close() }()
		for sqlRows.Next() {
			row, serr := scanClientError(sqlRows)
			if serr != nil {
				return fmt.Errorf("diagnostics: scan my diagnostic: %w", serr)
			}
			rowsOut = append(rowsOut, row)
		}
		return sqlRows.Err()
	})
	if err != nil {
		return ListMyDiagnosticsResult{}, err
	}

	var nextToken string
	if len(rowsOut) > pageSize {
		rowsOut = rowsOut[:pageSize]
		last := rowsOut[len(rowsOut)-1]
		nextToken = encodeCursor(myDiagCursor{T: last.CreatedAt, ID: last.ID})
	}
	return ListMyDiagnosticsResult{
		Reports:       rowsOut,
		RetentionDays: int32(retDays), //nolint:gosec // validated 7..365
		NextPageToken: nextToken,
	}, nil
}

// DeleteMyDiagnostic deletes one `client_error` row owned by memberID, refusing any attempt
// to delete another member's row, and writes an atomic `diagnostics.deleted` audit row (count 1, no content).
func (s *Service) DeleteMyDiagnostic(ctx context.Context, memberID, id string) error {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return newError(ErrUnauthenticated, "member_id is required", nil)
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return newInvalidFieldError("id is required", FieldError{
			Field:   "id",
			Reason:  "required",
			Message: "diagnostic report id is required",
		})
	}

	var remaining int32
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var ownerID string
		qerr := w.QueryRowContext(ctx, `SELECT member_id FROM client_error WHERE id = ?`, id).Scan(&ownerID)
		if errors.Is(qerr, sql.ErrNoRows) {
			return newError(ErrNotFound, fmt.Sprintf("diagnostic report %q not found", id), nil)
		}
		if qerr != nil {
			return fmt.Errorf("diagnostics: lookup owner for %s: %w", id, qerr)
		}
		if ownerID != memberID {
			return newError(ErrRoleDenied, "cannot delete another member's diagnostic report", nil)
		}

		res, derr := w.ExecContext(ctx, `DELETE FROM client_error WHERE id = ? AND member_id = ?`, id, memberID)
		if derr != nil {
			return fmt.Errorf("diagnostics: delete %s: %w", id, derr)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return newError(ErrNotFound, fmt.Sprintf("diagnostic report %q not found", id), nil)
		}

		if s.audit != nil {
			if aerr := s.audit.AppendTx(ctx, w, AuditEvent{
				Actor:  memberID,
				Action: "diagnostics.deleted",
				Target: memberID,
				Details: map[string]any{
					"member_id": memberID,
					"count":     1,
				},
			}); aerr != nil {
				return fmt.Errorf("diagnostics: audit diagnostics.deleted: %w", aerr)
			}
		}

		if cerr := w.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM client_error WHERE member_id = ?`, memberID,
		).Scan(&remaining); cerr != nil {
			return fmt.Errorf("diagnostics: count remaining member errors: %w", cerr)
		}
		return nil
	})
	if err != nil {
		return err
	}

	s.publishMemberDiagnosticsChanged(ctx, memberID, remaining)
	return nil
}

// DeleteAllMyDiagnostics deletes ALL `client_error` rows owned by memberID (requiring confirm=true),
// leaving all other members' rows untouched, and writes an atomic `diagnostics.deleted` audit row.
func (s *Service) DeleteAllMyDiagnostics(ctx context.Context, memberID string, confirm bool) (int32, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return 0, newError(ErrUnauthenticated, "member_id is required", nil)
	}
	if !confirm {
		return 0, newInvalidFieldError("confirm must be true to delete all diagnostics", FieldError{
			Field:   "confirm",
			Reason:  "confirmation_required",
			Message: "confirm must be true",
		})
	}

	var deleted int64
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		res, derr := w.ExecContext(ctx, `DELETE FROM client_error WHERE member_id = ?`, memberID)
		if derr != nil {
			return fmt.Errorf("diagnostics: delete all for member %s: %w", memberID, derr)
		}
		deleted, _ = res.RowsAffected()

		if s.audit != nil {
			if aerr := s.audit.AppendTx(ctx, w, AuditEvent{
				Actor:  memberID,
				Action: "diagnostics.deleted",
				Target: memberID,
				Details: map[string]any{
					"member_id": memberID,
					"count":     deleted,
				},
			}); aerr != nil {
				return fmt.Errorf("diagnostics: audit diagnostics.deleted: %w", aerr)
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}

	s.publishMemberDiagnosticsChanged(ctx, memberID, 0)
	return int32(deleted), nil //nolint:gosec // bounded by table row count
}

// ---------- Admin Client Errors Listing ----------

type adminGroupCursor struct {
	LastSeen  int64  `json:"t"`
	StackHash string `json:"h"`
}

// ListClientErrors returns matching `client_error` rows and grouped `stack_hash` summaries
// with counts, first/last seen, distinct platforms, distinct app versions, distinct member counts,
// and newest sample stack (admin/super_admin only).
func (s *Service) ListClientErrors(ctx context.Context, filter ListClientErrorsFilter) (ListClientErrorsResult, error) {
	if _, err := s.requireAdmin(ctx, filter.ActorID); err != nil {
		return ListClientErrorsResult{}, err
	}

	pageSize := filter.PageSize
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	if pageSize > MaxPageSize {
		pageSize = MaxPageSize
	}

	var cursor *adminGroupCursor
	if strings.TrimSpace(filter.PageToken) != "" {
		var c adminGroupCursor
		if err := decodeCursor(filter.PageToken, &c); err != nil || c.StackHash == "" {
			return ListClientErrorsResult{}, newInvalidFieldError("invalid page_token", FieldError{
				Field:   "page_token",
				Reason:  "invalid_cursor",
				Message: "page_token is malformed",
			})
		}
		cursor = &c
	}

	var (
		clauses []string
		args    []any
	)
	if strings.TrimSpace(filter.Platform) != "" {
		plat, err := NormalizePlatform(filter.Platform)
		if err != nil {
			return ListClientErrorsResult{}, err
		}
		clauses = append(clauses, "platform = ?")
		args = append(args, plat)
	}
	if appVer := strings.TrimSpace(filter.AppVersion); appVer != "" {
		clauses = append(clauses, "app_version = ?")
		args = append(args, appVer)
	}
	if filter.Since != nil {
		if *filter.Since < 0 {
			return ListClientErrorsResult{}, newInvalidFieldError("since must be >= 0", FieldError{
				Field:   "since",
				Reason:  "invalid_time",
				Message: "since must be non-negative ms UTC",
			})
		}
		clauses = append(clauses, "created_at >= ?")
		args = append(args, *filter.Since)
	}
	if sh := strings.TrimSpace(filter.StackHash); sh != "" {
		clauses = append(clauses, "stack_hash = ?")
		args = append(args, sh)
	}
	if mid := strings.TrimSpace(filter.MemberID); mid != "" {
		clauses = append(clauses, "member_id = ?")
		args = append(args, mid)
	}
	if strings.TrimSpace(filter.Kind) != "" {
		kind, err := NormalizeKind(filter.Kind)
		if err != nil {
			return ListClientErrorsResult{}, err
		}
		clauses = append(clauses, "kind = ?")
		args = append(args, kind)
	}

	query := `
		SELECT id, member_id, platform, app_version, build,
		       COALESCE(os_version, ''), COALESCE(device_class, ''),
		       kind, COALESCE(error_code, ''), stack_hash, COALESCE(stack, ''),
		       symbolicated, created_at
		FROM client_error`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY created_at DESC, id DESC"

	var matched []ClientError
	err := s.store.Read(ctx, func(rd *store.Reader) error {
		sqlRows, qerr := rd.QueryContext(ctx, query, args...)
		if qerr != nil {
			return fmt.Errorf("diagnostics: list client_error: %w", qerr)
		}
		defer func() { _ = sqlRows.Close() }()
		for sqlRows.Next() {
			row, serr := scanClientError(sqlRows)
			if serr != nil {
				return fmt.Errorf("diagnostics: scan client_error: %w", serr)
			}
			matched = append(matched, row)
		}
		return sqlRows.Err()
	})
	if err != nil {
		return ListClientErrorsResult{}, err
	}

	type groupAcc struct {
		stackHash   string
		count       int32
		firstSeen   int64
		lastSeen    int64
		platforms   map[string]struct{}
		appVersions map[string]struct{}
		members     map[string]struct{}
		sample      ClientError
	}

	accByHash := make(map[string]*groupAcc)
	for _, row := range matched {
		acc, ok := accByHash[row.StackHash]
		if !ok {
			acc = &groupAcc{
				stackHash:   row.StackHash,
				firstSeen:   row.CreatedAt,
				lastSeen:    row.CreatedAt,
				platforms:   make(map[string]struct{}),
				appVersions: make(map[string]struct{}),
				members:     make(map[string]struct{}),
				sample:      row, // matched is ordered newest-first, so first seen row is newest sample
			}
			accByHash[row.StackHash] = acc
		}
		acc.count++
		if row.CreatedAt < acc.firstSeen {
			acc.firstSeen = row.CreatedAt
		}
		if row.CreatedAt > acc.lastSeen {
			acc.lastSeen = row.CreatedAt
			acc.sample = row
		}
		acc.platforms[row.Platform] = struct{}{}
		acc.appVersions[row.AppVersion] = struct{}{}
		acc.members[row.MemberID] = struct{}{}
	}

	allGroups := make([]ClientErrorGroup, 0, len(accByHash))
	for _, acc := range accByHash {
		plats := sortedKeys(acc.platforms)
		vers := sortedKeys(acc.appVersions)
		allGroups = append(allGroups, ClientErrorGroup{
			StackHash:   acc.stackHash,
			Count:       acc.count,
			FirstSeen:   acc.firstSeen,
			LastSeen:    acc.lastSeen,
			Platforms:   plats,
			AppVersions: vers,
			Sample:      acc.sample,
			MemberCount: int32(len(acc.members)), //nolint:gosec // bounded by member count
		})
	}
	sort.Slice(allGroups, func(i, j int) bool {
		if allGroups[i].LastSeen != allGroups[j].LastSeen {
			return allGroups[i].LastSeen > allGroups[j].LastSeen
		}
		return allGroups[i].StackHash < allGroups[j].StackHash
	})

	if cursor != nil {
		filtered := allGroups[:0]
		for _, g := range allGroups {
			if g.LastSeen < cursor.LastSeen || (g.LastSeen == cursor.LastSeen && g.StackHash > cursor.StackHash) {
				filtered = append(filtered, g)
			}
		}
		allGroups = filtered
	}

	var nextToken string
	if len(allGroups) > pageSize {
		allGroups = allGroups[:pageSize]
		last := allGroups[len(allGroups)-1]
		nextToken = encodeCursor(adminGroupCursor{LastSeen: last.LastSeen, StackHash: last.StackHash})
	}

	return ListClientErrorsResult{
		Groups:        allGroups,
		Rows:          matched,
		NextPageToken: nextToken,
	}, nil
}

// ---------- internal helpers ----------

func (s *Service) checkSwitches(ctx context.Context, memberID string) error {
	adminEnabled, err := settings.Get[bool](ctx, s.settings, settings.KeyCrashReportsEnabled)
	if err != nil {
		return fmt.Errorf("diagnostics: read admin master switch: %w", err)
	}
	if !adminEnabled {
		return newError(ErrCrashReportsOff, "crash reports are turned off by admin policy", nil)
	}
	memberEntry, err := s.settings.GetMember(ctx, memberID, settings.KeyMeCrashReports)
	if err != nil {
		return mapSettingsError(err)
	}
	if strings.TrimSpace(memberEntry.ValueJSON) != "true" {
		return newError(ErrCrashReportsOff, "member has opted out of crash reports", nil)
	}
	return nil
}

func (s *Service) checkDeviceRateLimit(deviceID, memberID string) error {
	if s.maxPerDeviceHr <= 0 {
		return nil
	}
	key := strings.TrimSpace(deviceID)
	if key == "" {
		key = "member:" + memberID
	}
	nowMs := s.now().UTC().UnixMilli()
	cutoffMs := nowMs - int64(time.Hour/time.Millisecond)

	s.rateMu.Lock()
	defer s.rateMu.Unlock()

	if len(s.deviceWindowLog) > 1024 {
		for k, times := range s.deviceWindowLog {
			kept := pruneTimes(times, cutoffMs)
			if len(kept) == 0 {
				delete(s.deviceWindowLog, k)
			} else {
				s.deviceWindowLog[k] = kept
			}
		}
	}

	kept := pruneTimes(s.deviceWindowLog[key], cutoffMs)
	if len(kept) >= s.maxPerDeviceHr {
		waitMs := (kept[0] + int64(time.Hour/time.Millisecond)) - nowMs
		if waitMs < 1000 {
			waitMs = 1000
		}
		s.deviceWindowLog[key] = kept
		return &Error{
			Code:         ErrRateLimited.Code,
			Reason:       ReasonRateLimit,
			Message:      fmt.Sprintf("device exceeded %d crash reports per hour", s.maxPerDeviceHr),
			RetryAfterMs: waitMs,
		}
	}
	s.deviceWindowLog[key] = append(kept, nowMs)
	return nil
}

func pruneTimes(times []int64, cutoffMs int64) []int64 {
	i := 0
	for i < len(times) && times[i] <= cutoffMs {
		i++
	}
	if i == 0 {
		return times
	}
	return append([]int64(nil), times[i:]...)
}

func (s *Service) requireAdmin(ctx context.Context, actorID string) ([]identity.Role, error) {
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		return nil, newError(ErrUnauthenticated, "authentication required", nil)
	}
	if s.roles == nil {
		return nil, newError(ErrRoleDenied, "role resolver is not configured", nil)
	}
	grants, err := s.roles.RolesOf(ctx, actorID)
	if err != nil {
		return nil, fmt.Errorf("diagnostics: resolve roles for %s: %w", actorID, err)
	}
	var roles []identity.Role
	isAdmin := false
	for _, g := range grants {
		if g.Scope == identity.ScopeAll {
			roles = append(roles, g.Role)
			if g.Role == identity.RoleAdmin || g.Role == identity.RoleSuperAdmin {
				isAdmin = true
			}
		}
	}
	if !isAdmin {
		return nil, newError(ErrRoleDenied, "admin or super_admin role required", nil)
	}
	return roles, nil
}

func (s *Service) scrubMetadataIfCredential(v string) (string, bool) {
	if v == "" {
		return v, false
	}
	if feishu.ContainsCredential(v) {
		return s.filter.FilterTextReport(v)
	}
	return v, false
}

func (s *Service) publishMemberDiagnosticsChanged(ctx context.Context, memberID string, count int32) {
	if s.pub == nil || memberID == "" {
		return
	}
	if err := s.pub.Publish(ctx, "me:"+memberID, "diagnostics.changed", &v1.ListChanged{Count: count}); err != nil {
		s.logger.Warn("diagnostics: publish diagnostics.changed failed", "member_id", memberID, "err", err)
	}
}

func scanClientError(rows *sql.Rows) (ClientError, error) {
	var (
		e      ClientError
		symInt int
	)
	if err := rows.Scan(
		&e.ID, &e.MemberID, &e.Platform, &e.AppVersion, &e.Build,
		&e.OSVersion, &e.DeviceClass,
		&e.Kind, &e.ErrorCode, &e.StackHash, &e.Stack,
		&symInt, &e.CreatedAt,
	); err != nil {
		return ClientError{}, err
	}
	e.Symbolicated = symInt != 0
	return e, nil
}

func mapSettingsError(err error) error {
	if err == nil {
		return nil
	}
	var se *settings.Error
	if errors.As(err, &se) {
		fields := make([]FieldError, 0, len(se.FieldErrors))
		for _, f := range se.FieldErrors {
			fields = append(fields, FieldError{
				Field:   f.Field,
				Reason:  f.Reason,
				Message: f.Message,
			})
		}
		return &Error{
			Code:              se.Code,
			Reason:            se.Reason,
			Message:           se.Message,
			FieldErrors:       fields,
			CurrentEntity:     se.CurrentEntity,
			CurrentEntityType: se.CurrentEntityType,
			Cause:             err,
		}
	}
	return err
}

func nullableText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func containsControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func encodeCursor(v any) string {
	b, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(token string, dst any) error {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(token))
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}
