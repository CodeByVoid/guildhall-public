package devaccounts

import (
	"context"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// SigningHandler exposes Connect RPC methods for SigningService developer account and devinfo
// remote endpoints (signing.proto, devaccounts.proto, WP-192):
//   - ListDeveloperAccounts
//   - SaveDeveloperAccount
//   - CheckDeveloperAccount
//   - ConfirmDeveloperAccount
//   - GetDevinfoRemote
//   - SaveDevinfoRemote
//   - TestDevinfoRemote
type SigningHandler struct {
	guildhallv1connect.UnimplementedSigningServiceHandler
	svc *Service
}

var _ guildhallv1connect.SigningServiceHandler = (*SigningHandler)(nil)

// NewSigningHandler wraps svc as a Connect RPC SigningServiceHandler.
func NewSigningHandler(svc *Service) *SigningHandler {
	return &SigningHandler{svc: svc}
}

// ListDeveloperAccounts implements SigningService.ListDeveloperAccounts.
func (h *SigningHandler) ListDeveloperAccounts(
	ctx context.Context,
	_ *v1.ListDeveloperAccountsRequest,
) (*v1.ListDeveloperAccountsResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	accounts, err := h.svc.ListAccounts(ctx, sess.MemberID)
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.DeveloperAccount, 0, len(accounts))
	for i := range accounts {
		out = append(out, AccountToProto(&accounts[i]))
	}
	return &v1.ListDeveloperAccountsResponse{
		Accounts: out,
	}, nil
}

// SaveDeveloperAccount implements SigningService.SaveDeveloperAccount.
func (h *SigningHandler) SaveDeveloperAccount(
	ctx context.Context,
	req *v1.SaveDeveloperAccountRequest,
) (*v1.SaveDeveloperAccountResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	platform, err := PlatformFromProto(req.GetPlatform())
	if err != nil {
		return nil, ToConnectError(err)
	}

	in := SaveAccountInput{
		ActorID:         sess.MemberID,
		ClientKind:      sess.ClientKind,
		IdempotencyKey:  req.GetIdempotencyKey(),
		ID:              req.GetId(),
		Platform:        platform,
		ExpectedVersion: req.GetExpectedVersion(),
	}
	switch f := req.GetFields().(type) {
	case *v1.SaveDeveloperAccountRequest_Apple:
		if f.Apple != nil {
			in.Apple = &AppleFields{
				ProgramType:          AppleProgramTypeFromProto(f.Apple.GetProgramType()),
				TeamID:               f.Apple.GetTeamId(),
				AccountHolderName:    f.Apple.GetAccountHolderName(),
				AccountHolderAppleID: f.Apple.GetAccountHolderAppleId(),
				ASCAPIKeyPath:        f.Apple.GetAscApiKeyPath(),
			}
		}
	case *v1.SaveDeveloperAccountRequest_GooglePlay:
		if f.GooglePlay != nil {
			in.GooglePlay = &GooglePlayFields{
				DeveloperAccountID:  f.GooglePlay.GetDeveloperAccountId(),
				AccountOwner:        f.GooglePlay.GetAccountOwner(),
				ServiceAccountPath:  f.GooglePlay.GetServiceAccountPath(),
				PlayInternalEnabled: f.GooglePlay.GetPlayInternalEnabled(),
				CheckPackage:        f.GooglePlay.GetCheckPackage(),
			}
		}
	}

	saved, err := h.svc.SaveAccount(ctx, in)
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.SaveDeveloperAccountResponse{
		Account: AccountToProto(saved),
	}, nil
}

// CheckDeveloperAccount implements SigningService.CheckDeveloperAccount.
func (h *SigningHandler) CheckDeveloperAccount(
	ctx context.Context,
	req *v1.CheckDeveloperAccountRequest,
) (*v1.CheckDeveloperAccountResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	res, err := h.svc.CheckAccount(ctx, CheckAccountInput{
		ActorID:        sess.MemberID,
		ClientKind:     sess.ClientKind,
		IdempotencyKey: req.GetIdempotencyKey(),
		ID:             req.GetId(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.CheckDeveloperAccountResponse{
		Result:  TestResultToProto(&res.Result),
		Account: AccountToProto(&res.Account),
	}, nil
}

// ConfirmDeveloperAccount implements SigningService.ConfirmDeveloperAccount.
func (h *SigningHandler) ConfirmDeveloperAccount(
	ctx context.Context,
	req *v1.ConfirmDeveloperAccountRequest,
) (*v1.ConfirmDeveloperAccountResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	confirmed, err := h.svc.ConfirmAccount(ctx, ConfirmAccountInput{
		ActorID:        sess.MemberID,
		ClientKind:     sess.ClientKind,
		IdempotencyKey: req.GetIdempotencyKey(),
		ID:             req.GetId(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.ConfirmDeveloperAccountResponse{
		Account: AccountToProto(confirmed),
	}, nil
}

// GetDevinfoRemote implements SigningService.GetDevinfoRemote (never returns secret values).
func (h *SigningHandler) GetDevinfoRemote(
	ctx context.Context,
	_ *v1.GetDevinfoRemoteRequest,
) (*v1.GetDevinfoRemoteResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	rem, err := h.svc.GetDevinfoRemote(ctx, sess.MemberID)
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.GetDevinfoRemoteResponse{
		Remote: DevinfoRemoteToProto(rem),
	}, nil
}

// SaveDevinfoRemote implements SigningService.SaveDevinfoRemote (super_admin only).
func (h *SigningHandler) SaveDevinfoRemote(
	ctx context.Context,
	req *v1.SaveDevinfoRemoteRequest,
) (*v1.SaveDevinfoRemoteResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	authKind, err := GitAuthKindFromProto(req.GetAuthKind())
	if err != nil {
		return nil, ToConnectError(err)
	}
	in := SaveDevinfoRemoteInput{
		ActorID:         sess.MemberID,
		ClientKind:      sess.ClientKind,
		IdempotencyKey:  req.GetIdempotencyKey(),
		URL:             req.GetUrl(),
		AuthKind:        authKind,
		GenerateSSHKey:  req.GetGenerateSshKey(),
		ExpectedVersion: req.GetExpectedVersion(),
	}
	if req.Token != nil {
		in.TokenProvided = true
		in.Token = secrets.NewSecret(req.GetToken())
	}
	if tm := req.GetTeamMirror(); tm != nil {
		in.TeamMirror = TeamMirror{
			Enabled: tm.GetEnabled(),
			Org:     tm.GetOrg(),
			Team:    tm.GetTeam(),
		}
	}
	if req.ConfirmHostKey != nil {
		v := req.GetConfirmHostKey()
		in.ConfirmHostKey = &v
	}

	saved, err := h.svc.SaveDevinfoRemote(ctx, in)
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.SaveDevinfoRemoteResponse{
		Remote: DevinfoRemoteToProto(saved),
	}, nil
}

// TestDevinfoRemote implements SigningService.TestDevinfoRemote.
func (h *SigningHandler) TestDevinfoRemote(
	ctx context.Context,
	req *v1.TestDevinfoRemoteRequest,
) (*v1.TestDevinfoRemoteResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	in := TestDevinfoRemoteInput{
		ActorID:    sess.MemberID,
		ClientKind: sess.ClientKind,
		UseSaved:   req.GetUseSaved(),
	}
	if d := req.GetDraft(); d != nil && !req.GetUseSaved() {
		authKind, aerr := GitAuthKindFromProto(d.GetAuthKind())
		if aerr != nil {
			return nil, ToConnectError(aerr)
		}
		draft := &DraftRemoteInput{
			URL:      d.GetUrl(),
			AuthKind: authKind,
		}
		if d.GetToken() != "" {
			draft.Token = secrets.NewSecret(d.GetToken())
		}
		in.Draft = draft
	}

	res, err := h.svc.TestDevinfoRemote(ctx, in)
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.TestDevinfoRemoteResponse{
		Result: TestResultToProto(&res),
	}, nil
}

func (h *SigningHandler) requireSession(ctx context.Context) (identity.Session, error) {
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
