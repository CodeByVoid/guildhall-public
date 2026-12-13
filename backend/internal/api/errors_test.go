package api_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/recovery"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

func TestIsCanonicalReasonRejectsAliasesAndUnknowns(t *testing.T) {
	validCases := []struct {
		code   connect.Code
		reason string
	}{
		{connect.CodeUnauthenticated, api.ReasonTokenExpired},
		{connect.CodeUnauthenticated, api.ReasonDeviceRevoked},
		{connect.CodeUnauthenticated, api.ReasonReauthRequired},
		{connect.CodePermissionDenied, api.ReasonRole},
		{connect.CodePermissionDenied, api.ReasonPrivateThread},
		{connect.CodePermissionDenied, api.ReasonSelfConfirm},
		{connect.CodePermissionDenied, api.ReasonDesktopRequired},
		{connect.CodePermissionDenied, api.ReasonReleaseManagerRequired},
		{connect.CodePermissionDenied, "policy:no_prod_delete"},
		{connect.CodeInvalidArgument, "setting_invalid:buildq.exclusive_window"},
		{connect.CodeInvalidArgument, api.ReasonWindowInvalid},
		{connect.CodeAborted, api.ReasonVersionConflict},
		{connect.CodeFailedPrecondition, api.ReasonHubRecovering},
		{connect.CodeFailedPrecondition, api.ReasonPrivacyAckRequired},
		{connect.CodeFailedPrecondition, api.ReasonProfileExceedsHardware},
		{connect.CodeFailedPrecondition, api.ReasonProviderNotImplemented},
		{connect.CodeResourceExhausted, api.ReasonRateLimit},
		{connect.CodeResourceExhausted, api.ReasonBodyTooLarge},
		{connect.CodeUnavailable, api.ReasonStoreBusy},
		{connect.CodeNotFound, ""},
		{connect.CodeDeadlineExceeded, ""},
		{connect.CodeInternal, api.ReasonInternal},
	}
	for _, tc := range validCases {
		if !api.IsCanonicalReason(tc.code, tc.reason) {
			t.Errorf("IsCanonicalReason(%v, %q) = false, want true", tc.code, tc.reason)
		}
	}

	// All aliases from contracts/errors.md "Aliases (never emitted)" + unknown reasons must be false.
	rejectedCases := []struct {
		code   connect.Code
		reason string
	}{
		{connect.CodeFailedPrecondition, "privacy_notice_required"},
		{connect.CodePermissionDenied, "two_person_required"},
		{connect.CodePermissionDenied, "self_approval"},
		{connect.CodeFailedPrecondition, "transfer_pending"},
		{connect.CodePermissionDenied, "account_deactivated"},
		{connect.CodeFailedPrecondition, "check_not_passed"},
		{connect.CodeFailedPrecondition, "last_check_failed"},
		{connect.CodeFailedPrecondition, "provider_not_available"},
		{connect.CodeFailedPrecondition, "windows_provider_not_implemented"},
		{connect.CodeUnauthenticated, "step_up_required"},
		{connect.CodeAborted, "setting_version_conflict"},
		{connect.CodeFailedPrecondition, "version_conflict"}, // wrong code (canonical is aborted)
		{connect.CodePermissionDenied, "not_release_manager"},
		{connect.CodeFailedPrecondition, "play_channel_disabled"},
		{connect.CodeUnavailable, "recovering"}, // canonical is failed_precondition/hub_recovering
		{connect.CodePermissionDenied, "policy:"},
		{connect.CodeInvalidArgument, "setting_invalid:"},
		{connect.CodePermissionDenied, "policy:UPPER_NOT_ALLOWED"},
		{connect.CodeResourceExhausted, "made_up_reason"},
	}
	for _, tc := range rejectedCases {
		if api.IsCanonicalReason(tc.code, tc.reason) {
			t.Errorf("IsCanonicalReason(%v, %q) = true, want false (non-canonical / alias)", tc.code, tc.reason)
		}
	}
}

func TestNormalizeErrorNeverLeaksInternalsOrUnknownReasons(t *testing.T) {
	const corrID = "req_01JTESTCORRELATIONID000001"

	// 1. Raw Go error with sensitive SQL/path text.
	rawErr := errors.New("sqlite3: UNIQUE constraint failed on /Users/guildhall/db/guild.db secret=ghp_123")
	ce, meta := api.NormalizeError(rawErr, corrID)
	if ce.Code() != connect.CodeInternal || !meta.Internal {
		t.Fatalf("raw error: code=%v meta=%+v, want internal", ce.Code(), meta)
	}
	if strings.Contains(ce.Message(), "sqlite3") || strings.Contains(ce.Message(), "guild.db") || strings.Contains(ce.Message(), "ghp_123") {
		t.Fatalf("wire message leaked internal error: %q", ce.Message())
	}
	det, ok := api.ExtractErrorDetail(ce)
	if !ok {
		t.Fatalf("missing ErrorDetail on internal error")
	}
	if det.GetReason() != api.ReasonInternal || det.GetCorrelationId() != corrID {
		t.Fatalf("unexpected ErrorDetail: %+v", det)
	}

	// 2. Non-canonical reason in *api.Error is scrubbed to internal + correlation_id.
	badAPI := api.NewError(connect.CodeFailedPrecondition, "privacy_notice_required", "secret internal text")
	ce, meta = api.NormalizeError(badAPI, corrID)
	if ce.Code() != connect.CodeInternal || !meta.Internal {
		t.Fatalf("non-canonical api.Error: code=%v meta=%+v", ce.Code(), meta)
	}
	det, _ = api.ExtractErrorDetail(ce)
	if det.GetReason() != api.ReasonInternal || det.GetCorrelationId() != corrID || strings.Contains(ce.Message(), "secret") {
		t.Fatalf("non-canonical api.Error leaked: msg=%q det=%+v", ce.Message(), det)
	}

	// 3. Non-canonical reason in local *connect.Error is scrubbed to internal.
	rawDet, _ := connectproto.NewErrorDetail(&v1.ErrorDetail{Reason: "two_person_required", Message: "leaked"})
	badCE := connect.NewError(connect.CodePermissionDenied, "leaked").WithDetail(rawDet)
	ce, meta = api.NormalizeError(badCE, corrID)
	if ce.Code() != connect.CodeInternal || !meta.Internal {
		t.Fatalf("non-canonical connect.Error: code=%v meta=%+v", ce.Code(), meta)
	}

	// 4. Remote *connect.Error is never forwarded as-is.
	remoteErr := connect.NewError(connect.CodePermissionDenied, "downstream secret").WithRemote()
	ce, meta = api.NormalizeError(remoteErr, corrID)
	if ce.Code() != connect.CodeInternal || !meta.Internal || strings.Contains(ce.Message(), "downstream") {
		t.Fatalf("remote connect.Error leaked: code=%v msg=%q", ce.Code(), ce.Message())
	}

	// 5. Well-known domain errors map to exact canonical reasons.
	domainCases := []struct {
		name           string
		err            error
		wantCode       connect.Code
		wantReason     string
		wantRetryAfter bool
	}{
		{"store busy", store.ErrBusy, connect.CodeUnavailable, api.ReasonStoreBusy, true},
		{"hub recovering", recovery.ErrHubRecovering, connect.CodeFailedPrecondition, api.ReasonHubRecovering, true},
		{"lock held", locks.ErrLockHeld, connect.CodeFailedPrecondition, api.ReasonLockHeld, false},
		{"stale fencing", locks.ErrStaleFencingToken, connect.CodeFailedPrecondition, api.ReasonStaleFencingToken, false},
		{"profile exceeds", profile.ErrProfileExceedsHardware, connect.CodeFailedPrecondition, api.ReasonProfileExceedsHardware, false},
		{"identity revoked", identity.ErrDeviceRevoked, connect.CodeUnauthenticated, api.ReasonDeviceRevoked, false},
		{"max bytes", &http.MaxBytesError{Limit: 4 << 20}, connect.CodeResourceExhausted, api.ReasonBodyTooLarge, false},
		{"deadline", context.DeadlineExceeded, connect.CodeDeadlineExceeded, "", false},
	}
	for _, tc := range domainCases {
		t.Run(tc.name, func(t *testing.T) {
			got, gotMeta := api.NormalizeError(tc.err, corrID)
			if got.Code() != tc.wantCode {
				t.Fatalf("code = %v, want %v", got.Code(), tc.wantCode)
			}
			det, ok := api.ExtractErrorDetail(got)
			if !ok {
				t.Fatalf("missing ErrorDetail")
			}
			if det.GetReason() != tc.wantReason {
				t.Fatalf("reason = %q, want %q", det.GetReason(), tc.wantReason)
			}
			if det.GetCorrelationId() != corrID {
				t.Fatalf("correlation_id = %q, want %q", det.GetCorrelationId(), corrID)
			}
			if tc.wantRetryAfter && gotMeta.RetryAfterMs <= 0 {
				t.Fatalf("expected RetryAfterMs > 0, got %d", gotMeta.RetryAfterMs)
			}
		})
	}
}

func TestCanonicalReasonsMatchContractsErrorsMD(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "errors.md"))
	if err != nil {
		t.Fatalf("read contracts/errors.md: %v", err)
	}

	sectionToCode := map[string]connect.Code{
		"unauthenticated":     connect.CodeUnauthenticated,
		"permission_denied":   connect.CodePermissionDenied,
		"invalid_argument":    connect.CodeInvalidArgument,
		"already_exists":      connect.CodeAlreadyExists,
		"aborted":             connect.CodeAborted,
		"failed_precondition": connect.CodeFailedPrecondition,
		"resource_exhausted":  connect.CodeResourceExhausted,
		"unavailable":         connect.CodeUnavailable,
	}

	var currentSection string
	inAliases := false
	checkedCanonical := 0
	checkedAliases := 0

	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "## ") {
			sec := strings.TrimSpace(strings.TrimPrefix(line, "## "))
			inAliases = strings.HasPrefix(sec, "Aliases")
			currentSection = sec
			continue
		}
		if !strings.HasPrefix(line, "| `") {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) < 3 {
			continue
		}
		reason := strings.TrimSpace(parts[1])
		reason = strings.Trim(reason, "`")
		if reason == "" {
			continue
		}

		if inAliases {
			// Skip compound "code/reason" aliases when checking bare reason across all codes.
			if !strings.Contains(reason, "/") {
				for _, code := range sectionToCode {
					if api.IsCanonicalReason(code, reason) {
						t.Errorf("alias %q from contracts/errors.md unexpectedly accepted for code %v", reason, code)
					}
				}
				checkedAliases++
			}
			continue
		}

		code, ok := sectionToCode[currentSection]
		if !ok {
			continue
		}
		sample := reason
		if strings.HasSuffix(sample, ":<name>") {
			sample = strings.TrimSuffix(sample, "<name>") + "demo_rule"
		} else if strings.HasSuffix(sample, ":<key>") {
			sample = strings.TrimSuffix(sample, "<key>") + "buildq.exclusive_window"
		}
		if !api.IsCanonicalReason(code, sample) {
			t.Errorf("canonical reason %q (section %s) from contracts/errors.md rejected by IsCanonicalReason", reason, currentSection)
		}
		checkedCanonical++
	}

	if checkedCanonical < 70 {
		t.Fatalf("expected >= 70 canonical RPC reasons parsed from contracts/errors.md, got %d", checkedCanonical)
	}
	if checkedAliases < 10 {
		t.Fatalf("expected >= 10 aliases verified from contracts/errors.md, got %d", checkedAliases)
	}
}
