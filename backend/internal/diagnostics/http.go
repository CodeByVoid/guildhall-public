package diagnostics

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// HTTPConfig configures the POST /crash HTTP handler.
type HTTPConfig struct {
	Verifier   TokenVerifier
	Privacy    PrivacyChecker
	Recovering func() bool
	Logger     *slog.Logger
}

// HTTPHandler serves POST /crash (and alias POST /v1/diagnostics/report) with Bearer
// authentication, a hard <= 256 KiB body cap, strict allowlist JSON decoding
// (DisallowUnknownFields), admin/member switch enforcement, scrubbing, and symbolication.
type HTTPHandler struct {
	svc *Service
	cfg HTTPConfig
	log *slog.Logger
}

// NewHTTPHandler creates an http.Handler for POST /crash backed by svc.
func NewHTTPHandler(svc *Service, cfg HTTPConfig) (*HTTPHandler, error) {
	if svc == nil {
		return nil, errors.New("diagnostics: service is required")
	}
	log := cfg.Logger
	if log == nil {
		log = svc.logger
	}
	if cfg.Verifier == nil {
		cfg.Verifier = svc.verifier
	}
	return &HTTPHandler{
		svc: svc,
		cfg: cfg,
		log: log,
	}, nil
}

// crashJSONPayload is the STRICT allowlist schema for POST /crash (WP-186, R39, ADR 0280).
// Any JSON field outside this struct (e.g. "message", "prompt", "token", "file_content",
// "member_id") is rejected by json.Decoder.DisallowUnknownFields with invalid_argument.
type crashJSONPayload struct {
	AppVersion  string        `json:"app_version"`
	Build       string        `json:"build"`
	BuildNumber string        `json:"build_number"`
	Platform    string        `json:"platform"`
	OSVersion   string        `json:"os_version"`
	DeviceClass string        `json:"device_class"`
	Kind        string        `json:"kind"`
	Stack       string        `json:"stack"`
	StackTrace  string        `json:"stack_trace"`
	ErrorCode   string        `json:"error_code"`
	OccurredAt  *flexUnixTime `json:"occurred_at"`
	Time        *flexUnixTime `json:"time"`
}

// flexUnixTime accepts either an integer millisecond UTC timestamp or an RFC3339 timestamp string.
type flexUnixTime struct {
	ms int64
}

func (t *flexUnixTime) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return fmt.Errorf("invalid time string: %w", err)
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return nil
		}
		parsed, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			parsed, err = time.Parse(time.RFC3339, s)
			if err != nil {
				return fmt.Errorf("time string must be RFC3339: %w", err)
			}
		}
		t.ms = parsed.UTC().UnixMilli()
		return nil
	}
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&num); err != nil {
		return fmt.Errorf("time must be integer ms UTC or RFC3339 string")
	}
	v, err := num.Int64()
	if err != nil || v < 0 {
		return fmt.Errorf("time must be a non-negative integer ms UTC")
	}
	t.ms = v
	return nil
}

type httpErrorBody struct {
	Code    string `json:"code"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message"`
}

type crashHTTPResponse struct {
	ID           string `json:"id"`
	StackHash    string `json:"stack_hash"`
	Symbolicated bool   `json:"symbolicated"`
}

// ServeHTTP handles POST /crash and POST /v1/diagnostics/report.
func (h *HTTPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch strings.TrimSuffix(r.URL.Path, "/") {
	case "", "/crash", "/v1/diagnostics/report":
		// Supported crash intake paths (direct mount, StripPrefix, WP-186 /crash, A15 /v1/diagnostics/report).
	default:
		writeJSONError(w, http.StatusNotFound, "not_found", "", "endpoint not found")
		return
	}

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "invalid_argument", "", "method not allowed; use POST")
		return
	}

	if h.cfg.Recovering != nil && h.cfg.Recovering() {
		w.Header().Set("Retry-After", "1")
		writeJSONError(w, http.StatusServiceUnavailable, "failed_precondition", "hub_recovering",
			"hub is recovering after restart")
		return
	}

	sess, ok := h.authenticate(w, r)
	if !ok {
		return
	}

	if h.cfg.Privacy != nil {
		needsAck, err := h.cfg.Privacy.NeedsPrivacyAck(r.Context(), sess.MemberID)
		if err != nil {
			h.log.Error("diagnostics: privacy check failed", "member_id", sess.MemberID, "err", err)
			writeJSONError(w, http.StatusInternalServerError, "internal", "internal", "internal error")
			return
		}
		if needsAck {
			writeJSONError(w, http.StatusPreconditionFailed, "failed_precondition", ReasonPrivacyAckRequired,
				"privacy notice acknowledgement required")
			return
		}
	}

	// Enforce hard <= 256 KiB payload limit BEFORE decoding JSON.
	maxBody := h.svc.maxBodyBytes
	if r.ContentLength > maxBody {
		h.svc.metrics.IncReportRejected(ReasonBodyTooLarge)
		writeJSONError(w, http.StatusRequestEntityTooLarge, "invalid_argument", ReasonBodyTooLarge,
			fmt.Sprintf("crash report payload exceeds %d byte limit", maxBody))
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_argument", "", "failed to read request body")
		return
	}
	if int64(len(raw)) > maxBody {
		h.svc.metrics.IncReportRejected(ReasonBodyTooLarge)
		writeJSONError(w, http.StatusRequestEntityTooLarge, "invalid_argument", ReasonBodyTooLarge,
			fmt.Sprintf("crash report payload exceeds %d byte limit", maxBody))
		return
	}

	// Check admin master switch and member opt-out before storing anything.
	if err := h.svc.checkSwitches(r.Context(), sess.MemberID); err != nil {
		h.svc.metrics.IncReportRejected(ReasonCrashReportsOff)
		status, code, reason, msg := httpStatusForError(err)
		writeJSONError(w, status, code, reason, msg)
		return
	}

	in, err := decodeStrictCrashJSON(raw, sess)
	if err != nil {
		h.svc.metrics.IncReportRejected("invalid_argument")
		status, code, reason, msg := httpStatusForError(err)
		writeJSONError(w, status, code, reason, msg)
		return
	}

	stored, err := h.svc.SubmitCrashReport(r.Context(), in)
	if err != nil {
		var de *Error
		if errors.As(err, &de) && de.RetryAfterMs > 0 {
			sec := (de.RetryAfterMs + 999) / 1000
			if sec < 1 {
				sec = 1
			}
			w.Header().Set("Retry-After", strconv.FormatInt(sec, 10))
		}
		status, code, reason, msg := httpStatusForError(err)
		writeJSONError(w, status, code, reason, msg)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(crashHTTPResponse{
		ID:           stored.ID,
		StackHash:    stored.StackHash,
		Symbolicated: stored.Symbolicated,
	})
}

func (h *HTTPHandler) authenticate(w http.ResponseWriter, r *http.Request) (identity.Session, bool) {
	if sess, ok := identity.SessionFromContext(r.Context()); ok && sess.MemberID != "" {
		return sess, true
	}
	tok, ok := identity.ExtractBearerToken(r.Header.Get("Authorization"))
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthenticated", ReasonTokenExpired, "missing bearer token")
		return identity.Session{}, false
	}
	if h.cfg.Verifier == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthenticated", ReasonTokenExpired, "token verifier not configured")
		return identity.Session{}, false
	}
	sess, err := h.cfg.Verifier.VerifyAccessToken(r.Context(), tok)
	if err != nil {
		status, code, reason, msg := httpStatusForError(err)
		writeJSONError(w, status, code, reason, msg)
		return identity.Session{}, false
	}
	return sess, true
}

func decodeStrictCrashJSON(raw []byte, sess identity.Session) (CrashReportInput, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return CrashReportInput{}, newInvalidFieldError("crash report body must be a JSON object")
	}

	var p crashJSONPayload
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return CrashReportInput{}, newInvalidFieldError(
			fmt.Sprintf("invalid crash report payload: %v", err),
			FieldError{Field: "body", Reason: "disallowed_or_malformed_json", Message: err.Error()},
		)
	}
	// Reject any trailing JSON tokens after the single top-level object.
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return CrashReportInput{}, newInvalidFieldError("unexpected trailing data after JSON object")
	}

	build := strings.TrimSpace(p.Build)
	buildNum := strings.TrimSpace(p.BuildNumber)
	if build != "" && buildNum != "" && build != buildNum {
		return CrashReportInput{}, newInvalidFieldError(
			"conflicting build and build_number fields",
			FieldError{Field: "build", Reason: "conflict", Message: "build and build_number must match when both are provided"},
		)
	}
	if build == "" {
		build = buildNum
	}

	stack := p.Stack
	if stack != "" && p.StackTrace != "" && stack != p.StackTrace {
		return CrashReportInput{}, newInvalidFieldError(
			"conflicting stack and stack_trace fields",
			FieldError{Field: "stack", Reason: "conflict", Message: "stack and stack_trace must match when both are provided"},
		)
	}
	if stack == "" {
		stack = p.StackTrace
	}

	var occurredAt int64
	if p.OccurredAt != nil && p.Time != nil && p.OccurredAt.ms != p.Time.ms {
		return CrashReportInput{}, newInvalidFieldError(
			"conflicting occurred_at and time fields",
			FieldError{Field: "occurred_at", Reason: "conflict", Message: "occurred_at and time must match when both are provided"},
		)
	}
	if p.OccurredAt != nil {
		occurredAt = p.OccurredAt.ms
	} else if p.Time != nil {
		occurredAt = p.Time.ms
	}

	return CrashReportInput{
		MemberID:    sess.MemberID,
		DeviceID:    sess.DeviceID,
		Platform:    p.Platform,
		AppVersion:  p.AppVersion,
		Build:       build,
		OSVersion:   p.OSVersion,
		DeviceClass: p.DeviceClass,
		Kind:        p.Kind,
		ErrorCode:   p.ErrorCode,
		Stack:       stack,
		OccurredAt:  occurredAt,
	}, nil
}

func writeJSONError(w http.ResponseWriter, status int, code, reason, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(httpErrorBody{
		Code:    code,
		Reason:  reason,
		Message: message,
	})
}
