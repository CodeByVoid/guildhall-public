package preview

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	connect "connectrpc.com/connect/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// ProcedureGetPreview is the Connect RPC procedure path for GetPreview.
const ProcedureGetPreview = "/guildhall.v1.PreviewService/GetPreview"

// GetPreviewRequest is the unary Connect request payload for GetPreview.
type GetPreviewRequest struct {
	ThreadID string `json:"thread_id"`
}

// GetPreviewResponse is the unary Connect response payload for GetPreview, returning the live
// preview URL, commit SHA, expiry time, and current status.
type GetPreviewResponse struct {
	ThreadID      string `json:"thread_id"`
	ProjectID     string `json:"project_id,omitempty"`
	JobID         string `json:"job_id,omitempty"`
	URL           string `json:"url,omitempty"`
	CommitSHA     string `json:"commit_sha,omitempty"`
	Branch        string `json:"branch,omitempty"`
	Status        Status `json:"status"`
	CreatedAt     int64  `json:"created_at,omitempty"`
	ExpiresAt     *int64 `json:"expires_at,omitempty"`
	RetentionDays int    `json:"retention_days"`
	FileCount     int    `json:"file_count"`
	TotalBytes    int64  `json:"total_bytes"`
	EntryPoint    string `json:"entry_point,omitempty"`
}

// RPCHandler exposes Connect-compatible GetPreview RPC handling backed by *Service.
type RPCHandler struct {
	svc      *Service
	verifier TokenVerifier
}

// NewRPCHandler creates a Connect RPC handler for preview operations.
func NewRPCHandler(svc *Service, verifier TokenVerifier) *RPCHandler {
	return &RPCHandler{
		svc:      svc,
		verifier: verifier,
	}
}

// GetPreview implements Connect RPC GetPreview, authenticating the caller (from context session
// or Bearer header), enforcing private-thread creator-only isolation, and returning the live
// preview URL, commit SHA, expiry time, and status.
func (h *RPCHandler) GetPreview(ctx context.Context, req *GetPreviewRequest) (*GetPreviewResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	if req == nil || strings.TrimSpace(req.ThreadID) == "" {
		return nil, ToConnectError(newError(ErrInvalidArgument, "thread_id is required", nil))
	}

	info, err := h.svc.GetPreview(ctx, sess.MemberID, req.ThreadID)
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &GetPreviewResponse{
		ThreadID:      info.ThreadID,
		ProjectID:     info.ProjectID,
		JobID:         info.JobID,
		URL:           info.URL,
		CommitSHA:     info.CommitSHA,
		Branch:        info.Branch,
		Status:        info.Status,
		CreatedAt:     info.CreatedAt,
		ExpiresAt:     info.ExpiresAt,
		RetentionDays: info.RetentionDays,
		FileCount:     info.FileCount,
		TotalBytes:    info.TotalBytes,
		EntryPoint:    info.EntryPoint,
	}, nil
}

// Handler returns an http.Handler mounted at ProcedureGetPreview supporting Connect JSON POST
// calls (POST /guildhall.v1.PreviewService/GetPreview with `Content-Type: application/json`).
func (h *RPCHandler) Handler() (string, http.Handler) {
	return ProcedureGetPreview, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeJSONError(w, http.StatusMethodNotAllowed, "invalid_argument", "", "method not allowed")
			return
		}
		ctx := r.Context()
		if _, ok := identity.SessionFromContext(ctx); !ok {
			if h.verifier != nil {
				if tok, ok := identity.ExtractBearerToken(r.Header.Get("Authorization")); ok {
					sess, err := h.verifier.VerifyAccessToken(ctx, tok)
					if err != nil {
						writeJSONError(w, http.StatusUnauthorized, "unauthenticated", ReasonTokenExpired, "invalid access token")
						return
					}
					ctx = identity.WithSession(ctx, sess)
				}
			}
		}

		var req GetPreviewRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_argument", "", "invalid JSON request body")
			return
		}
		resp, err := h.GetPreview(ctx, &req)
		if err != nil {
			writeConnectErrorHTTP(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(resp)
	})
}

func (h *RPCHandler) requireSession(ctx context.Context) (identity.Session, error) {
	if sess, ok := identity.SessionFromContext(ctx); ok && strings.TrimSpace(sess.MemberID) != "" {
		return sess, nil
	}
	call, ok := connect.CallInfoForServerContext(ctx)
	if ok && h.verifier != nil {
		if tok, hasTok := identity.ExtractBearerToken(call.RequestHeader().Get("Authorization")); hasTok {
			sess, err := h.verifier.VerifyAccessToken(ctx, tok)
			if err != nil {
				return identity.Session{}, newError(ErrUnauthenticated, "invalid access token", err)
			}
			return sess, nil
		}
	}
	return identity.Session{}, ErrUnauthenticated
}

func writeConnectErrorHTTP(w http.ResponseWriter, err error) {
	var ce *connect.Error
	if !errors.As(err, &ce) {
		writeJSONError(w, http.StatusInternalServerError, "internal", "internal", "internal error")
		return
	}
	status := http.StatusInternalServerError
	switch ce.Code() {
	case connect.CodeInvalidArgument:
		status = http.StatusBadRequest
	case connect.CodeUnauthenticated:
		status = http.StatusUnauthorized
	case connect.CodePermissionDenied:
		status = http.StatusForbidden
	case connect.CodeNotFound:
		status = http.StatusNotFound
	case connect.CodeFailedPrecondition:
		status = http.StatusPreconditionFailed
	}
	reason := ""
	var pe *Error
	if errors.As(err, &pe) {
		reason = pe.Reason
	}
	writeJSONError(w, status, ce.Code().String(), reason, ce.Message())
}
