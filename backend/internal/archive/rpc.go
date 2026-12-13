package archive

import (
	"context"
	"strings"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Handler exposes all Connect RPC methods of `guildhall.v1.ArchiveService` (archive.proto, WP-301).
type Handler struct {
	svc *Service
}

var _ guildhallv1connect.ArchiveServiceHandler = (*Handler)(nil)

// NewHandler wraps svc as a Connect ArchiveServiceHandler.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// ListStages implements ArchiveService.ListStages.
func (h *Handler) ListStages(
	ctx context.Context,
	req *v1.ListStagesRequest,
) (*v1.ListStagesResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	stages, err := h.svc.ListStages(ctx, sess.MemberID, req.GetProjectId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.Stage, 0, len(stages))
	for _, stg := range stages {
		out = append(out, StageToProto(stg))
	}
	return &v1.ListStagesResponse{Stages: out}, nil
}

// GetStage implements ArchiveService.GetStage.
func (h *Handler) GetStage(
	ctx context.Context,
	req *v1.GetStageRequest,
) (*v1.GetStageResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	stg, err := h.svc.GetStage(ctx, sess.MemberID, req.GetProjectId(), req.GetStage())
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.GetStageResponse{Stage: StageToProto(stg)}, nil
}

// UploadDocument implements ArchiveService.UploadDocument.
func (h *Handler) UploadDocument(
	ctx context.Context,
	req *v1.UploadDocumentRequest,
) (*v1.UploadDocumentResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	return runIdempotent(ctx, h.svc.idempotency, sess.MemberID,
		guildhallv1connect.ArchiveServiceUploadDocumentProcedure,
		req.GetIdempotencyKey(), req,
		func() *v1.UploadDocumentResponse { return &v1.UploadDocumentResponse{} },
		func() (*v1.UploadDocumentResponse, error) {
			doc, err := h.svc.UploadDocument(ctx, UploadDocumentInput{
				ActorID:        sess.MemberID,
				IdempotencyKey: req.GetIdempotencyKey(),
				ProjectID:      req.GetProjectId(),
				Stage:          req.GetStage(),
				Name:           req.GetName(),
				BlobSHA256:     req.GetBlobSha256(),
			})
			if err != nil {
				return nil, ToConnectError(err)
			}
			api.MarkAuditRecorded(ctx)
			return &v1.UploadDocumentResponse{Document: StageDocumentToProto(doc)}, nil
		},
	)
}

// WaiveDocument implements ArchiveService.WaiveDocument.
func (h *Handler) WaiveDocument(
	ctx context.Context,
	req *v1.WaiveDocumentRequest,
) (*v1.WaiveDocumentResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	return runIdempotent(ctx, h.svc.idempotency, sess.MemberID,
		guildhallv1connect.ArchiveServiceWaiveDocumentProcedure,
		req.GetIdempotencyKey(), req,
		func() *v1.WaiveDocumentResponse { return &v1.WaiveDocumentResponse{} },
		func() (*v1.WaiveDocumentResponse, error) {
			doc, err := h.svc.WaiveDocument(ctx, WaiveDocumentInput{
				ActorID:        sess.MemberID,
				IdempotencyKey: req.GetIdempotencyKey(),
				DocumentID:     req.GetDocumentId(),
				Reason:         req.GetReason(),
			})
			if err != nil {
				return nil, ToConnectError(err)
			}
			api.MarkAuditRecorded(ctx)
			return &v1.WaiveDocumentResponse{Document: StageDocumentToProto(doc)}, nil
		},
	)
}

// CloseStage implements ArchiveService.CloseStage.
func (h *Handler) CloseStage(
	ctx context.Context,
	req *v1.CloseStageRequest,
) (*v1.CloseStageResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	return runIdempotent(ctx, h.svc.idempotency, sess.MemberID,
		guildhallv1connect.ArchiveServiceCloseStageProcedure,
		req.GetIdempotencyKey(), req,
		func() *v1.CloseStageResponse { return &v1.CloseStageResponse{} },
		func() (*v1.CloseStageResponse, error) {
			res, err := h.svc.CloseStage(ctx, CloseStageInput{
				ActorID:        sess.MemberID,
				IdempotencyKey: req.GetIdempotencyKey(),
				ProjectID:      req.GetProjectId(),
				Stage:          req.GetStage(),
			})
			if err != nil {
				return nil, ToConnectError(err)
			}
			api.MarkAuditRecorded(ctx)
			return &v1.CloseStageResponse{
				Stage:    StageToProto(res.Stage),
				Snapshot: StageSnapshotToProto(res.Snapshot),
			}, nil
		},
	)
}

// ReopenStage implements ArchiveService.ReopenStage.
func (h *Handler) ReopenStage(
	ctx context.Context,
	req *v1.ReopenStageRequest,
) (*v1.ReopenStageResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	return runIdempotent(ctx, h.svc.idempotency, sess.MemberID,
		guildhallv1connect.ArchiveServiceReopenStageProcedure,
		req.GetIdempotencyKey(), req,
		func() *v1.ReopenStageResponse { return &v1.ReopenStageResponse{} },
		func() (*v1.ReopenStageResponse, error) {
			stg, err := h.svc.ReopenStage(ctx, ReopenStageInput{
				ActorID:        sess.MemberID,
				IdempotencyKey: req.GetIdempotencyKey(),
				ProjectID:      req.GetProjectId(),
				Stage:          req.GetStage(),
				Reason:         req.GetReason(),
			})
			if err != nil {
				return nil, ToConnectError(err)
			}
			api.MarkAuditRecorded(ctx)
			return &v1.ReopenStageResponse{Stage: StageToProto(stg)}, nil
		},
	)
}

// GetSnapshot implements ArchiveService.GetSnapshot.
func (h *Handler) GetSnapshot(
	ctx context.Context,
	req *v1.ArchiveServiceGetSnapshotRequest,
) (*v1.ArchiveServiceGetSnapshotResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	snap, err := h.svc.GetSnapshot(ctx, sess.MemberID, req.GetSnapshotId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.ArchiveServiceGetSnapshotResponse{Snapshot: StageSnapshotToProto(snap)}, nil
}

// ExportToFeishuDoc implements ArchiveService.ExportToFeishuDoc.
func (h *Handler) ExportToFeishuDoc(
	ctx context.Context,
	req *v1.ExportToFeishuDocRequest,
) (*v1.ExportToFeishuDocResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	return runIdempotent(ctx, h.svc.idempotency, sess.MemberID,
		guildhallv1connect.ArchiveServiceExportToFeishuDocProcedure,
		req.GetIdempotencyKey(), req,
		func() *v1.ExportToFeishuDocResponse { return &v1.ExportToFeishuDocResponse{} },
		func() (*v1.ExportToFeishuDocResponse, error) {
			res, err := h.svc.ExportToFeishuDoc(ctx, ExportToFeishuDocInput{
				ActorID:        sess.MemberID,
				IdempotencyKey: req.GetIdempotencyKey(),
				ProjectID:      req.GetProjectId(),
				Stage:          req.GetStage(),
			})
			if err != nil {
				return nil, ToConnectError(err)
			}
			api.MarkAuditRecorded(ctx)
			return &v1.ExportToFeishuDocResponse{SideEffectId: res.SideEffectID}, nil
		},
	)
}

func (h *Handler) requireSession(ctx context.Context) (identity.Session, error) {
	if sess, ok := identity.SessionFromContext(ctx); ok && sess.MemberID != "" {
		return sess, nil
	}
	call, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return identity.Session{}, newError(ErrUnauthenticated, "missing authentication", nil)
	}
	tok, ok := identity.ExtractBearerToken(call.RequestHeader().Get("Authorization"))
	if !ok {
		return identity.Session{}, newError(ErrUnauthenticated, "missing bearer token", nil)
	}
	if h.svc.verifier == nil {
		return identity.Session{}, newError(ErrUnauthenticated, "token verifier not configured", nil)
	}
	return h.svc.verifier.VerifyAccessToken(ctx, tok)
}

func runIdempotent[Resp proto.Message](
	ctx context.Context,
	idem *api.IdempotencyStore,
	memberID, procedure, idemKey string,
	req proto.Message,
	newResp func() Resp,
	exec func() (Resp, error),
) (Resp, error) {
	var zero Resp
	idemKey = strings.TrimSpace(idemKey)
	if idem == nil || idemKey == "" {
		return exec()
	}

	reqHash, err := api.HashProtoRequest(req)
	if err != nil {
		return zero, ToConnectError(err)
	}
	composite := api.CompositeKey(memberID, procedure, idemKey)
	release, err := idem.AcquireKey(ctx, composite)
	if err != nil {
		return zero, ToConnectError(err)
	}
	defer release()

	status, cachedBytes, err := idem.Lookup(ctx, memberID, procedure, idemKey, reqHash)
	if err != nil {
		return zero, ToConnectError(err)
	}
	switch status {
	case api.IdemHit:
		resp := newResp()
		if uerr := proto.Unmarshal(cachedBytes, resp); uerr != nil {
			return zero, ToConnectError(uerr)
		}
		return resp, nil
	case api.IdemMismatch:
		return zero, ToConnectError(newError(ErrInvalidArgument, "idempotency_key reused with different request payload", nil))
	}

	resp, err := exec()
	if err != nil {
		return zero, err
	}
	_ = idem.Save(ctx, memberID, procedure, idemKey, reqHash, resp)
	return resp, nil
}
