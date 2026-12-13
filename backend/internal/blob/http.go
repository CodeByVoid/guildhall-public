package blob

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// TokenVerifier authenticates a Bearer access token into an identity.Session.
// Satisfied directly by *identity.Service.
type TokenVerifier interface {
	VerifyAccessToken(ctx context.Context, rawToken string) (identity.Session, error)
}

// PrivacyChecker reports whether memberID must acknowledge the current privacy notice before
// accessing non-exempt endpoints (Dev Plan §2.2 step 8, ADR 0013).
type PrivacyChecker interface {
	NeedsPrivacyAck(ctx context.Context, memberID string) (bool, error)
}

// AccessChecker authorizes a member's read of blob sha256 (e.g. checking thread/project membership
// or private-thread ownership). Return nil to allow, ErrAccessDenied / ErrPrivateThread /
// ErrNotFound (or any *identity.Error) to deny.
type AccessChecker func(ctx context.Context, sess identity.Session, sha256 string) error

// Sentinel authorization errors for AccessChecker hooks.
var (
	ErrAccessDenied  = errors.New("blob: access denied")
	ErrPrivateThread = errors.New("blob: private thread")
)

// HTTPConfig configures the /blob HTTP handler.
type HTTPConfig struct {
	Verifier    TokenVerifier
	AccessCheck AccessChecker
	Recovering  func() bool
	Privacy     PrivacyChecker
	Logger      *slog.Logger
}

// PutResponse is the JSON payload returned by PUT /blob.
type PutResponse struct {
	ID          string `json:"id"`
	SHA256      string `json:"sha256"`
	SizeBytes   int64  `json:"size_bytes"`
	ContentType string `json:"content_type"`
	Class       string `json:"class"`
	Name        string `json:"name,omitempty"`
	CreatedAt   int64  `json:"created_at"`
}

type httpErrorBody struct {
	Code    string `json:"code"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message"`
}

// Handler serves PUT /blob and GET/HEAD /blob/{id} with authentication, size caps, safe content
// headers, and full RFC 9110 Range support.
type Handler struct {
	store *Store
	cfg   HTTPConfig
	log   *slog.Logger
}

// NewHandler constructs an HTTP handler for /blob backed by st.
func NewHandler(st *Store, cfg HTTPConfig) (*Handler, error) {
	if st == nil {
		return nil, errors.New("blob: store is required")
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Handler{
		store: st,
		cfg:   cfg,
		log:   log,
	}, nil
}

// ServeHTTP routes PUT /blob and GET/HEAD /blob/{sha256}. It accepts paths both with and without
// a leading "/blob" prefix so callers may mount it directly or behind http.StripPrefix.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
			h.log.Error("blob: privacy check failed", "member_id", sess.MemberID, "err", err)
			writeJSONError(w, http.StatusInternalServerError, "internal", "internal", "internal error")
			return
		}
		if needsAck {
			writeJSONError(w, http.StatusPreconditionFailed, "failed_precondition", "privacy_ack_required",
				"privacy notice acknowledgement required")
			return
		}
	}

	rel := trimBlobPrefix(r.URL.Path)
	switch rel {
	case "", "/":
		if r.Method != http.MethodPut {
			w.Header().Set("Allow", http.MethodPut)
			writeJSONError(w, http.StatusMethodNotAllowed, "invalid_argument", "", "method not allowed")
			return
		}
		h.handlePut(w, r, sess)
	default:
		id := strings.TrimPrefix(rel, "/")
		if strings.Contains(id, "/") {
			writeJSONError(w, http.StatusNotFound, "not_found", "", "blob not found")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeJSONError(w, http.StatusMethodNotAllowed, "invalid_argument", "", "method not allowed")
			return
		}
		h.handleGet(w, r, sess, id)
	}
}

func (h *Handler) authenticate(w http.ResponseWriter, r *http.Request) (identity.Session, bool) {
	if sess, ok := identity.SessionFromContext(r.Context()); ok {
		return sess, true
	}
	if h.cfg.Verifier == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthenticated", identity.ReasonTokenExpired,
			"authentication required")
		return identity.Session{}, false
	}
	tok, ok := identity.ExtractBearerToken(r.Header.Get("Authorization"))
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthenticated", identity.ReasonTokenExpired,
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
		h.log.Error("blob: token verification failed", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal", "internal", "internal error")
		return identity.Session{}, false
	}
	return sess, true
}

func (h *Handler) handlePut(w http.ResponseWriter, r *http.Request, sess identity.Session) {
	maxBytes := h.store.MaxPutBytes()
	if r.ContentLength > maxBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "resource_exhausted", "body_too_large",
			fmt.Sprintf("blob exceeds %d byte limit", maxBytes))
		return
	}

	class := strings.TrimSpace(r.Header.Get("X-Guild-Blob-Class"))
	if class == "" {
		class = strings.TrimSpace(r.URL.Query().Get("class"))
	}
	if class == "" {
		class = ClassAttachment
	}
	if !ValidClass(class) {
		writeJSONError(w, http.StatusBadRequest, "invalid_argument", "", "invalid blob retention class")
		return
	}

	expectedSHA := strings.TrimSpace(r.Header.Get("X-Guild-SHA256"))
	name := sanitizeFilename(firstNonEmpty(r.Header.Get("X-Guild-Blob-Name"), r.URL.Query().Get("name")))
	contentType := normalizeContentType(r.Header.Get("Content-Type"))

	meta, err := h.store.Put(r.Context(), r.Body, PutOptions{
		Class:          class,
		ExpectedSHA256: expectedSHA,
		MaxBytes:       maxBytes,
	})
	if err != nil {
		switch {
		case errors.Is(err, ErrTooLarge):
			writeJSONError(w, http.StatusRequestEntityTooLarge, "resource_exhausted", "body_too_large",
				fmt.Sprintf("blob exceeds %d byte limit", maxBytes))
		case errors.Is(err, ErrInvalidHash), errors.Is(err, ErrHashMismatch), errors.Is(err, ErrInvalidClass):
			writeJSONError(w, http.StatusBadRequest, "invalid_argument", "", err.Error())
		case errors.Is(err, store.ErrBusy):
			w.Header().Set("Retry-After", "1")
			writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "store_busy", "hub store busy")
		default:
			h.log.Error("blob: put failed", "member_id", sess.MemberID, "err", err)
			writeJSONError(w, http.StatusInternalServerError, "internal", "internal", "internal error")
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", `"`+meta.SHA256+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(PutResponse{
		ID:          meta.SHA256,
		SHA256:      meta.SHA256,
		SizeBytes:   meta.Size,
		ContentType: contentType,
		Class:       meta.Class,
		Name:        name,
		CreatedAt:   meta.CreatedAt,
	})
}

func (h *Handler) handleGet(w http.ResponseWriter, r *http.Request, sess identity.Session, id string) {
	if !ValidSHA256(id) {
		writeJSONError(w, http.StatusBadRequest, "invalid_argument", "", "invalid blob id")
		return
	}

	if h.cfg.AccessCheck != nil {
		if err := h.cfg.AccessCheck(r.Context(), sess, id); err != nil {
			switch {
			case errors.Is(err, ErrNotFound):
				writeJSONError(w, http.StatusNotFound, "not_found", "", "blob not found")
			case errors.Is(err, ErrPrivateThread):
				writeJSONError(w, http.StatusForbidden, "permission_denied", "private_thread",
					"private thread blob is creator-only")
			case errors.Is(err, ErrAccessDenied):
				writeJSONError(w, http.StatusForbidden, "permission_denied", "role", "access denied")
			default:
				var ie *identity.Error
				if errors.As(err, &ie) {
					status := http.StatusForbidden
					if ie.Code == identity.CodeNotFound {
						status = http.StatusNotFound
					}
					writeJSONError(w, status, string(ie.Code), ie.Reason, ie.Message)
					return
				}
				h.log.Error("blob: access check error", "member_id", sess.MemberID, "blob_id", id, "err", err)
				writeJSONError(w, http.StatusInternalServerError, "internal", "internal", "internal error")
			}
			return
		}
	}

	f, meta, err := h.store.OpenFile(r.Context(), id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", "", "blob not found")
			return
		}
		h.log.Error("blob: open failed", "member_id", sess.MemberID, "blob_id", id, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal", "internal", "internal error")
		return
	}
	defer func() { _ = f.Close() }()

	contentType := safeDownloadContentType(r.URL.Query().Get("content_type"), f)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		h.log.Error("blob: seek failed", "blob_id", id, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal", "internal", "internal error")
		return
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", formatContentDisposition(r.URL.Query().Get("name")))
	w.Header().Set("ETag", `"`+meta.SHA256+`"`)
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Guild-Blob-Size", strconv.FormatInt(meta.Size, 10))

	modTime := time.UnixMilli(meta.CreatedAt).UTC()
	http.ServeContent(w, r, "", modTime, f)
}

func trimBlobPrefix(p string) string {
	cleaned := path.Clean("/" + p)
	if cleaned == "/blob" {
		return ""
	}
	if strings.HasPrefix(cleaned, "/blob/") {
		return strings.TrimPrefix(cleaned, "/blob")
	}
	return cleaned
}

func normalizeContentType(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "application/octet-stream"
	}
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil || mediaType == "" {
		return "application/octet-stream"
	}
	return mediaType
}

// safeDownloadContentType chooses a Content-Type that cannot trigger active script execution on the
// hub origin (neutralizing HTML, SVG, XHTML, and JavaScript).
func safeDownloadContentType(requested string, f io.Reader) string {
	ct := ""
	if strings.TrimSpace(requested) != "" {
		if mt, _, err := mime.ParseMediaType(requested); err == nil {
			ct = mt
		}
	}
	if ct == "" {
		var head [512]byte
		n, _ := f.Read(head[:])
		if n > 0 {
			ct = http.DetectContentType(head[:n])
			if mt, _, err := mime.ParseMediaType(ct); err == nil {
				ct = mt
			}
		} else {
			ct = "application/octet-stream"
		}
	}
	switch strings.ToLower(ct) {
	case "text/html", "application/xhtml+xml", "image/svg+xml",
		"text/javascript", "application/javascript", "application/x-javascript",
		"text/xml", "application/xml":
		return "application/octet-stream"
	default:
		return ct
	}
}

func formatContentDisposition(rawName string) string {
	clean := sanitizeFilename(rawName)
	if clean == "" {
		return "attachment"
	}
	formatted := mime.FormatMediaType("attachment", map[string]string{"filename": clean})
	if formatted == "" {
		return "attachment"
	}
	return formatted
}

func sanitizeFilename(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	// Strip directory components from either POSIX or Windows separators.
	if idx := strings.LastIndexAny(raw, `/\`); idx >= 0 {
		raw = raw[idx+1:]
	}
	var b strings.Builder
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || r == '"' || r == ';' {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 180 {
			break
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "." || out == ".." {
		return ""
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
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
