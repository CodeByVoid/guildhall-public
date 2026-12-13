package preview

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// PreviewCSP is the strict sandbox Content-Security-Policy applied to every served static web
// preview. The `sandbox` directive places preview documents into a unique opaque origin so preview
// scripts cannot read hub cookies, storage, or make authenticated hub API requests.
const PreviewCSP = "sandbox allow-scripts allow-forms allow-popups; " +
	"default-src 'self' data: blob:; " +
	"style-src 'self' 'unsafe-inline' data:; " +
	"img-src 'self' data: blob:; " +
	"font-src 'self' data:; " +
	"connect-src 'none'; " +
	"frame-ancestors 'self'; " +
	"base-uri 'self'; " +
	"form-action 'self'"

// HTTPConfig configures the authenticated `/preview/<thread>/` static web preview HTTP handler.
type HTTPConfig struct {
	Verifier   TokenVerifier
	Privacy    PrivacyChecker
	Recovering func() bool
	Logger     *slog.Logger
}

type httpErrorBody struct {
	Code    string `json:"code"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message"`
}

// HTTPHandler serves authenticated GET/HEAD requests for `/preview/<thread>/...` directly from
// content-addressed preview blobs with strict path traversal protection and CSP sandboxing.
type HTTPHandler struct {
	svc *Service
	cfg HTTPConfig
	log *slog.Logger
}

// NewHTTPHandler constructs an HTTPHandler backed by svc.
func NewHTTPHandler(svc *Service, cfg HTTPConfig) (*HTTPHandler, error) {
	if svc == nil {
		return nil, newError(ErrInvalidArgument, "preview service is required", nil)
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &HTTPHandler{
		svc: svc,
		cfg: cfg,
		log: logger,
	}, nil
}

// ServeHTTP handles GET/HEAD `/preview/<thread>/` and `/preview/<thread>/<file>`.
func (h *HTTPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Recovering != nil && h.cfg.Recovering() {
		w.Header().Set("Retry-After", "1")
		writeJSONError(w, http.StatusServiceUnavailable, "failed_precondition", ReasonHubRecovering,
			"hub is recovering after restart")
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSONError(w, http.StatusMethodNotAllowed, "invalid_argument", "", "method not allowed")
		return
	}

	sess, ok := h.authenticate(w, r)
	if !ok {
		return
	}

	if h.cfg.Privacy != nil {
		needsAck, err := h.cfg.Privacy.NeedsPrivacyAck(r.Context(), sess.MemberID)
		if err != nil {
			h.log.Error("preview: privacy check failed", "member_id", sess.MemberID, "err", err)
			writeJSONError(w, http.StatusInternalServerError, "internal", "internal", "internal error")
			return
		}
		if needsAck {
			writeJSONError(w, http.StatusPreconditionFailed, "failed_precondition", ReasonPrivacyAckRequired,
				"privacy notice acknowledgement required")
			return
		}
	}

	// Inspect raw path BEFORE any path cleaning to catch encoded or raw path traversal payloads.
	rawPath := r.URL.RawPath
	if rawPath == "" {
		rawPath = r.URL.Path
	}
	threadID, relPath, needsSlashRedirect, err := parsePreviewURLPath(rawPath, r.URL.Path)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_argument", ReasonInvalidPath, err.Error())
		return
	}
	if needsSlashRedirect {
		http.Redirect(w, r, "/preview/"+threadID+"/", http.StatusTemporaryRedirect)
		return
	}

	rf, err := h.svc.ResolveFile(r.Context(), sess.MemberID, threadID, relPath)
	if err != nil {
		h.writeDomainError(w, sess.MemberID, threadID, err)
		return
	}
	defer func() { _ = rf.File.Close() }()

	w.Header().Set("Content-Type", rf.ContentType)
	w.Header().Set("Content-Security-Policy", PreviewCSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("ETag", `"`+rf.SHA256+`"`)

	modTime := time.UnixMilli(rf.CreatedAt).UTC()
	http.ServeContent(w, r, rf.Path, modTime, rf.File)
}

func (h *HTTPHandler) authenticate(w http.ResponseWriter, r *http.Request) (identity.Session, bool) {
	if sess, ok := identity.SessionFromContext(r.Context()); ok && strings.TrimSpace(sess.MemberID) != "" {
		return sess, true
	}
	if h.cfg.Verifier == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthenticated", ReasonTokenExpired,
			"authentication required")
		return identity.Session{}, false
	}
	tok, ok := identity.ExtractBearerToken(r.Header.Get("Authorization"))
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthenticated", ReasonTokenExpired,
			"missing bearer token")
		return identity.Session{}, false
	}
	sess, err := h.cfg.Verifier.VerifyAccessToken(r.Context(), tok)
	if err != nil {
		var ie *identity.Error
		if errors.As(err, &ie) {
			status := http.StatusUnauthorized
			if ie.Code == identity.CodePermissionDenied {
				status = http.StatusForbidden
			}
			writeJSONError(w, status, string(ie.Code), ie.Reason, ie.Message)
			return identity.Session{}, false
		}
		h.log.Error("preview: token verification failed", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal", "internal", "internal error")
		return identity.Session{}, false
	}
	return sess, true
}

func (h *HTTPHandler) writeDomainError(w http.ResponseWriter, memberID, threadID string, err error) {
	switch {
	case errors.Is(err, ErrUnauthenticated):
		writeJSONError(w, http.StatusUnauthorized, "unauthenticated", ReasonTokenExpired, "authentication required")
	case errors.Is(err, ErrPrivateThread):
		writeJSONError(w, http.StatusForbidden, "permission_denied", ReasonPrivateThread,
			"private thread preview is creator-only")
	case errors.Is(err, ErrAccessDenied):
		writeJSONError(w, http.StatusForbidden, "permission_denied", ReasonRole, "access denied")
	case errors.Is(err, ErrInvalidPath):
		writeJSONError(w, http.StatusBadRequest, "invalid_argument", ReasonInvalidPath, err.Error())
	case errors.Is(err, ErrInvalidArgument):
		writeJSONError(w, http.StatusBadRequest, "invalid_argument", "", err.Error())
	case errors.Is(err, ErrExpired):
		writeJSONError(w, http.StatusGone, "failed_precondition", ReasonPreviewExpired,
			"preview environment has expired")
	case errors.Is(err, ErrNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", "", "preview not found")
	default:
		h.log.Error("preview: serve failed", "member_id", memberID, "thread_id", threadID, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal", "internal", "internal error")
	}
}

// parsePreviewURLPath parses `/preview/<thread>/[relPath]` (or `/<thread>/[relPath]` when mounted
// under http.StripPrefix) while strictly rejecting any raw or percent-encoded traversal sequences.
func parsePreviewURLPath(rawPath, decodedPath string) (threadID, relPath string, needsRedirect bool, err error) {
	for _, candidate := range []string{rawPath, decodedPath} {
		low := strings.ToLower(candidate)
		if strings.Contains(candidate, "\x00") ||
			strings.Contains(candidate, `\`) ||
			strings.Contains(low, "%5c") ||
			strings.Contains(low, "%00") ||
			strings.Contains(low, "%2e%2e") ||
			strings.Contains(low, ".%2e") ||
			strings.Contains(low, "%2e.") {
			return "", "", false, newError(ErrInvalidPath, "path traversal is forbidden", nil)
		}
		for _, seg := range strings.Split(candidate, "/") {
			if seg == ".." {
				return "", "", false, newError(ErrInvalidPath, "path traversal is forbidden", nil)
			}
			if unesc, uerr := url.PathUnescape(seg); uerr == nil {
				if unesc == ".." || strings.ContainsAny(unesc, `/\`) || strings.ContainsRune(unesc, '\x00') {
					return "", "", false, newError(ErrInvalidPath, "path traversal is forbidden", nil)
				}
			}
		}
	}

	p := decodedPath
	if strings.HasPrefix(p, "/preview/") {
		p = strings.TrimPrefix(p, "/preview/")
	} else if p == "/preview" {
		return "", "", false, newError(ErrInvalidPath, "thread id is required", nil)
	} else {
		p = strings.TrimPrefix(p, "/")
	}

	if p == "" {
		return "", "", false, newError(ErrInvalidPath, "thread id is required", nil)
	}

	slash := strings.IndexByte(p, '/')
	if slash < 0 {
		threadID = p
		if !validThreadIDSegment(threadID) {
			return "", "", false, newError(ErrInvalidPath, "invalid thread id", nil)
		}
		return threadID, "", true, nil
	}

	threadID = p[:slash]
	if !validThreadIDSegment(threadID) {
		return "", "", false, newError(ErrInvalidPath, "invalid thread id", nil)
	}
	rest := p[slash+1:]
	if rest == "" {
		return threadID, "", false, nil
	}
	clean, serr := sanitizeRelPath(rest)
	if serr != nil {
		return "", "", false, serr
	}
	return threadID, clean, false, nil
}

func validThreadIDSegment(id string) bool {
	if id == "" || id == "." || id == ".." || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func writeJSONError(w http.ResponseWriter, status int, code, reason, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(httpErrorBody{
		Code:    code,
		Reason:  reason,
		Message: msg,
	})
}
