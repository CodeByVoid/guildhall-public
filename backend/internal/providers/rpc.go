package providers

import (
	"context"
	"errors"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// AdminHandler adapts providers.Service onto the organization, provider account, model binding,
// and budget RPCs of guildhall.v1.AdminService so internal/api (WP-017) can delegate directly.
//
// Write-only secrets guarantee (Dev Plan §16.11): Get/List/Save responses NEVER include raw
// credentials — only `secret_set` and non-secret metadata.
type AdminHandler struct {
	svc  *Service
	auth AdminAuthorizer
}

// NewAdminHandler creates an AdminService provider RPC adapter.
// If auth is nil, any authenticated identity.Session in ctx is accepted (tests and WP-017 middleware).
func NewAdminHandler(svc *Service, auth AdminAuthorizer) *AdminHandler {
	return &AdminHandler{svc: svc, auth: auth}
}

func (h *AdminHandler) requireAdmin(ctx context.Context) (identity.Session, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok || sess.MemberID == "" {
		return identity.Session{}, ErrUnauthenticated
	}
	if h.auth != nil {
		if err := h.auth.RequireAdmin(ctx, sess); err != nil {
			return identity.Session{}, err
		}
	}
	return sess, nil
}

// ListOrganizations implements AdminService.ListOrganizations.
func (h *AdminHandler) ListOrganizations(ctx context.Context, _ *v1.ListOrganizationsRequest) (*v1.ListOrganizationsResponse, error) {
	if _, err := h.requireAdmin(ctx); err != nil {
		return nil, ToConnectError(err)
	}
	orgs, err := h.svc.ListOrganizations(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.Organization, 0, len(orgs))
	for _, o := range orgs {
		out = append(out, OrganizationToProto(o))
	}
	return &v1.ListOrganizationsResponse{Organizations: out}, nil
}

// SaveOrganization implements AdminService.SaveOrganization.
func (h *AdminHandler) SaveOrganization(ctx context.Context, req *v1.SaveOrganizationRequest) (*v1.SaveOrganizationResponse, error) {
	sess, err := h.requireAdmin(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	pOrg := req.GetOrganization()
	if pOrg == nil {
		return nil, ToConnectError(newError(ErrInvalidArgument, "organization is required", nil))
	}
	kind, err := OrgKindFromProto(pOrg.GetKind())
	if err != nil {
		return nil, ToConnectError(err)
	}
	org, err := h.svc.SaveOrganization(ctx, sess.MemberID, SaveOrganizationInput{
		ID:              pOrg.GetId(),
		Name:            pOrg.GetName(),
		Kind:            kind,
		BillingContact:  pOrg.GetBillingContact(),
		ExpectedVersion: req.GetExpectedVersion(),
	})
	if err != nil {
		if errors.Is(err, ErrVersionConflict) && pOrg.GetId() != "" {
			if cur, gerr := h.svc.GetOrganization(ctx, pOrg.GetId()); gerr == nil {
				err = attachCurrentEntity(err, "guildhall.v1.Organization", OrganizationToProto(cur))
			}
		}
		return nil, ToConnectError(err)
	}
	return &v1.SaveOrganizationResponse{Organization: OrganizationToProto(org)}, nil
}

// ListProviderAccounts implements AdminService.ListProviderAccounts (never returns credentials).
func (h *AdminHandler) ListProviderAccounts(ctx context.Context, req *v1.ListProviderAccountsRequest) (*v1.ListProviderAccountsResponse, error) {
	if _, err := h.requireAdmin(ctx); err != nil {
		return nil, ToConnectError(err)
	}
	accounts, err := h.svc.ListProviderAccounts(ctx, req.GetOrganizationId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.ProviderAccount, 0, len(accounts))
	for _, a := range accounts {
		out = append(out, ProviderAccountToProto(a))
	}
	return &v1.ListProviderAccountsResponse{Accounts: out}, nil
}

// SaveProviderAccount implements AdminService.SaveProviderAccount (write-only api_key).
func (h *AdminHandler) SaveProviderAccount(ctx context.Context, req *v1.SaveProviderAccountRequest) (*v1.SaveProviderAccountResponse, error) {
	sess, err := h.requireAdmin(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	mode, err := ProviderModeFromProto(req.GetMode())
	if err != nil {
		return nil, ToConnectError(err)
	}
	var id string
	if req.Id != nil {
		id = req.GetId()
	}
	var apiKey *string
	if req.ApiKey != nil {
		v := req.GetApiKey()
		apiKey = &v
	}
	acc, err := h.svc.SaveProviderAccount(ctx, sess.MemberID, SaveProviderAccountInput{
		ID:              id,
		OrgID:           req.GetOrganizationId(),
		Vendor:          req.GetVendor(),
		Mode:            mode,
		Label:           req.GetLabel(),
		APIKey:          apiKey,
		Enabled:         req.GetEnabled(),
		LimitsJSON:      req.GetLimitsJson(),
		ExpectedVersion: req.GetExpectedVersion(),
	})
	if err != nil {
		if errors.Is(err, ErrVersionConflict) && id != "" {
			if cur, gerr := h.svc.GetProviderAccount(ctx, id); gerr == nil {
				err = attachCurrentEntity(err, "guildhall.v1.ProviderAccount", ProviderAccountToProto(cur))
			}
		}
		return nil, ToConnectError(err)
	}
	return &v1.SaveProviderAccountResponse{Account: ProviderAccountToProto(acc)}, nil
}

// StartProviderLogin implements AdminService.StartProviderLogin.
func (h *AdminHandler) StartProviderLogin(ctx context.Context, req *v1.StartProviderLoginRequest) (*v1.StartProviderLoginResponse, error) {
	sess, err := h.requireAdmin(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	res, err := h.svc.StartProviderLogin(ctx, sess.MemberID, req.GetAccountId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.StartProviderLoginResponse{
		LoginUrl:  res.LoginURL,
		UserCode:  res.UserCode,
		ExpiresAt: res.ExpiresAt,
	}, nil
}

// RecordTermsCheck implements AdminService.RecordTermsCheck.
func (h *AdminHandler) RecordTermsCheck(ctx context.Context, req *v1.RecordTermsCheckRequest) (*v1.RecordTermsCheckResponse, error) {
	sess, err := h.requireAdmin(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	tc := req.GetTermsCheck()
	if tc == nil {
		return nil, ToConnectError(newError(ErrInvalidArgument, "terms_check is required", nil))
	}
	acc, err := h.svc.RecordTermsCheck(ctx, sess.MemberID, req.GetAccountId(), TermsCheckInput{
		Vendor:    tc.GetVendor(),
		Plan:      tc.GetPlan(),
		Use:       tc.GetUse(),
		CheckedOn: tc.GetCheckedOn(),
		Link:      tc.GetLink(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.RecordTermsCheckResponse{Account: ProviderAccountToProto(acc)}, nil
}

// TestProviderAccount implements AdminService.TestProviderAccount.
func (h *AdminHandler) TestProviderAccount(ctx context.Context, req *v1.TestProviderAccountRequest) (*v1.TestProviderAccountResponse, error) {
	sess, err := h.requireAdmin(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	res, err := h.svc.TestProviderAccount(ctx, sess.MemberID, req.GetAccountId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.TestProviderAccountResponse{Result: TestResultToProto(res)}, nil
}

// ListModelBindings implements AdminService.ListModelBindings.
func (h *AdminHandler) ListModelBindings(ctx context.Context, req *v1.ListModelBindingsRequest) (*v1.ListModelBindingsResponse, error) {
	if _, err := h.requireAdmin(ctx); err != nil {
		return nil, ToConnectError(err)
	}
	bindings, err := h.svc.ListModelBindings(ctx, req.GetScopeKind(), req.GetScopeId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.ModelBinding, 0, len(bindings))
	for _, b := range bindings {
		out = append(out, ModelBindingToProto(b))
	}
	return &v1.ListModelBindingsResponse{Bindings: out}, nil
}

// SaveModelBinding implements AdminService.SaveModelBinding.
func (h *AdminHandler) SaveModelBinding(ctx context.Context, req *v1.SaveModelBindingRequest) (*v1.SaveModelBindingResponse, error) {
	sess, err := h.requireAdmin(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	pb := req.GetBinding()
	if pb == nil {
		return nil, ToConnectError(newError(ErrInvalidArgument, "binding is required", nil))
	}
	b, err := h.svc.SaveModelBinding(ctx, sess.MemberID, SaveModelBindingInput{
		ID:              pb.GetId(),
		ScopeKind:       pb.GetScopeKind(),
		ScopeID:         pb.GetScopeId(),
		Role:            pb.GetRole(),
		Backend:         pb.GetBackend(),
		Model:           pb.GetModel(),
		Effort:          pb.GetEffort(),
		AccountIDs:      pb.GetAccountIds(),
		ExpectedVersion: req.GetExpectedVersion(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.SaveModelBindingResponse{Binding: ModelBindingToProto(b)}, nil
}

// ListBudgets implements AdminService.ListBudgets (cap_micro absent = Unlimited, R50).
func (h *AdminHandler) ListBudgets(ctx context.Context, req *v1.ListBudgetsRequest) (*v1.ListBudgetsResponse, error) {
	if _, err := h.requireAdmin(ctx); err != nil {
		return nil, ToConnectError(err)
	}
	budgets, err := h.svc.ListBudgets(ctx, req.GetScopeKind())
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.Budget, 0, len(budgets))
	for _, b := range budgets {
		out = append(out, BudgetToProto(b))
	}
	return &v1.ListBudgetsResponse{Budgets: out}, nil
}

// SaveBudget implements AdminService.SaveBudget (cap_micro absent = Unlimited, R50).
func (h *AdminHandler) SaveBudget(ctx context.Context, req *v1.SaveBudgetRequest) (*v1.SaveBudgetResponse, error) {
	sess, err := h.requireAdmin(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	var capMicro *int64
	if req.CapMicro != nil {
		v := req.GetCapMicro()
		capMicro = &v
	}
	b, err := h.svc.SaveBudget(ctx, sess.MemberID, SaveBudgetInput{
		ScopeKind: req.GetScopeKind(),
		ScopeID:   req.GetScopeId(),
		Period:    req.GetPeriod(),
		CapMicro:  capMicro,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.SaveBudgetResponse{Budget: BudgetToProto(b)}, nil
}

func attachCurrentEntity(err error, typ string, msg proto.Message) error {
	var pe *Error
	if !errors.As(err, &pe) {
		return err
	}
	raw, merr := proto.Marshal(msg)
	if merr != nil {
		return err
	}
	cp := *pe
	cp.CurrentEntity = raw
	cp.CurrentEntityType = typ
	return &cp
}

// ToConnectError converts a providers *Error into a *connect.Error carrying a canonical
// guildhall.v1.ErrorDetail (contracts/errors.md, R1).
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var pe *Error
	if !errors.As(err, &pe) {
		return connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
	}
	code := connect.CodeInternal
	switch pe.Code {
	case CodeUnauthenticated:
		code = connect.CodeUnauthenticated
	case CodePermissionDenied:
		code = connect.CodePermissionDenied
	case CodeInvalidArgument:
		code = connect.CodeInvalidArgument
	case CodeNotFound:
		code = connect.CodeNotFound
	case CodeAlreadyExists:
		code = connect.CodeAlreadyExists
	case CodeAborted:
		code = connect.CodeAborted
	case CodeFailedPrecondition:
		code = connect.CodeFailedPrecondition
	case CodeResourceExhausted:
		code = connect.CodeResourceExhausted
	case CodeUnavailable:
		code = connect.CodeUnavailable
	}
	out := connect.NewError(code, pe.Message).WithCause(err)
	if pe.Reason != "" {
		if det, derr := connectproto.NewErrorDetail(&v1.ErrorDetail{
			Reason:            pe.Reason,
			Message:           pe.Message,
			Params:            pe.Params,
			CurrentEntity:     pe.CurrentEntity,
			CurrentEntityType: pe.CurrentEntityType,
		}); derr == nil {
			out = out.WithDetail(det)
		}
	}
	return out
}

// ---------- Proto converters ----------

// OrgKindToProto maps OrganizationKind to guildhall.v1.OrganizationKind.
func OrgKindToProto(k OrganizationKind) v1.OrganizationKind {
	switch k {
	case OrgKindPersonal:
		return v1.OrganizationKind_ORGANIZATION_KIND_PERSONAL
	case OrgKindCompany:
		return v1.OrganizationKind_ORGANIZATION_KIND_COMPANY
	default:
		return v1.OrganizationKind_ORGANIZATION_KIND_UNSPECIFIED
	}
}

// OrgKindFromProto maps guildhall.v1.OrganizationKind to OrganizationKind.
func OrgKindFromProto(k v1.OrganizationKind) (OrganizationKind, error) {
	switch k {
	case v1.OrganizationKind_ORGANIZATION_KIND_PERSONAL:
		return OrgKindPersonal, nil
	case v1.OrganizationKind_ORGANIZATION_KIND_COMPANY:
		return OrgKindCompany, nil
	default:
		return "", newError(ErrInvalidArgument, "organization kind must be personal or company", nil)
	}
}

// OrganizationToProto converts Organization to *v1.Organization.
func OrganizationToProto(o Organization) *v1.Organization {
	return &v1.Organization{
		Id:             o.ID,
		Name:           o.Name,
		Kind:           OrgKindToProto(o.Kind),
		BillingContact: o.BillingContact,
		CreatedAt:      o.CreatedAt,
		Version:        o.Version,
	}
}

// ProviderModeToProto maps ProviderMode to guildhall.v1.ProviderMode.
func ProviderModeToProto(m ProviderMode) v1.ProviderMode {
	switch m {
	case ModeSubscription:
		return v1.ProviderMode_PROVIDER_MODE_SUBSCRIPTION
	case ModeAPIKey:
		return v1.ProviderMode_PROVIDER_MODE_API_KEY
	case ModeCloud:
		return v1.ProviderMode_PROVIDER_MODE_CLOUD
	default:
		return v1.ProviderMode_PROVIDER_MODE_UNSPECIFIED
	}
}

// ProviderModeFromProto maps guildhall.v1.ProviderMode to ProviderMode.
func ProviderModeFromProto(m v1.ProviderMode) (ProviderMode, error) {
	switch m {
	case v1.ProviderMode_PROVIDER_MODE_SUBSCRIPTION:
		return ModeSubscription, nil
	case v1.ProviderMode_PROVIDER_MODE_API_KEY:
		return ModeAPIKey, nil
	case v1.ProviderMode_PROVIDER_MODE_CLOUD:
		return ModeCloud, nil
	default:
		return "", newError(ErrInvalidArgument, "provider mode must be subscription, api_key, or cloud", nil)
	}
}

// ProviderAccountToProto converts ProviderAccount to *v1.ProviderAccount.
// Credentials are NEVER present on the wire (only secret_set).
func ProviderAccountToProto(a ProviderAccount) *v1.ProviderAccount {
	out := &v1.ProviderAccount{
		Id:             a.ID,
		OrganizationId: a.OrgID,
		Vendor:         a.Vendor,
		Mode:           ProviderModeToProto(a.Mode),
		Label:          a.Label,
		SecretSet:      a.SecretSet,
		Enabled:        a.Enabled,
		LimitsJson:     a.LimitsJSON,
		Status:         string(a.Status),
		Version:        a.Version,
	}
	if a.TermsCheck != nil {
		out.TermsCheck = TermsCheckToProto(*a.TermsCheck)
	}
	if a.WindowResetAt != nil {
		out.WindowResetAt = proto.Int64(*a.WindowResetAt)
	}
	if a.LastTest != nil {
		out.LastTest = TestResultToProto(*a.LastTest)
	}
	return out
}

// TermsCheckToProto converts TermsCheck to *v1.TermsCheck.
func TermsCheckToProto(tc TermsCheck) *v1.TermsCheck {
	out := &v1.TermsCheck{
		Vendor:    tc.Vendor,
		Plan:      tc.Plan,
		Use:       tc.Use,
		CheckedOn: tc.CheckedOn,
		Link:      tc.Link,
	}
	if tc.CheckedByID != "" || tc.CheckedByName != "" {
		out.CheckedBy = &v1.MemberRef{
			MemberId: tc.CheckedByID,
			Name:     tc.CheckedByName,
		}
	}
	return out
}

// TestResultToProto converts TestResult to *v1.TestResult.
func TestResultToProto(tr TestResult) *v1.TestResult {
	state := v1.TestState_TEST_STATE_UNSPECIFIED
	switch tr.State {
	case TestStateRunning:
		state = v1.TestState_TEST_STATE_RUNNING
	case TestStatePassed:
		state = v1.TestState_TEST_STATE_PASSED
	case TestStateFailed:
		state = v1.TestState_TEST_STATE_FAILED
	}
	checks := make([]*v1.TestCheck, 0, len(tr.Checks))
	for _, c := range tr.Checks {
		cs := v1.CheckState_CHECK_STATE_UNSPECIFIED
		switch c.State {
		case CheckStatePending:
			cs = v1.CheckState_CHECK_STATE_PENDING
		case CheckStateRunning:
			cs = v1.CheckState_CHECK_STATE_RUNNING
		case CheckStatePass:
			cs = v1.CheckState_CHECK_STATE_PASS
		case CheckStateWarn:
			cs = v1.CheckState_CHECK_STATE_WARN
		case CheckStateFail:
			cs = v1.CheckState_CHECK_STATE_FAIL
		case CheckStateSkipped:
			cs = v1.CheckState_CHECK_STATE_SKIPPED
		}
		checks = append(checks, &v1.TestCheck{
			Key:        c.Key,
			State:      cs,
			ErrorText:  c.ErrorText,
			DurationMs: c.DurationMs,
			Facts:      c.Facts,
		})
	}
	out := &v1.TestResult{
		TestId:    tr.TestID,
		State:     state,
		Checks:    checks,
		StartedAt: tr.StartedAt,
		Summary:   tr.Summary,
	}
	if tr.EndedAt != nil {
		out.EndedAt = proto.Int64(*tr.EndedAt)
	}
	return out
}

// ModelBindingToProto converts ModelBinding to *v1.ModelBinding.
func ModelBindingToProto(b ModelBinding) *v1.ModelBinding {
	return &v1.ModelBinding{
		Id:         b.ID,
		ScopeKind:  b.ScopeKind,
		ScopeId:    b.ScopeID,
		Role:       b.Role,
		Backend:    b.Backend,
		Model:      b.Model,
		Effort:     b.Effort,
		AccountIds: append([]string(nil), b.AccountIDs...),
		Version:    b.Version,
	}
}

// BudgetToProto converts Budget to *v1.Budget. CapMicro nil omits the optional proto field (Unlimited, R50).
func BudgetToProto(b Budget) *v1.Budget {
	out := &v1.Budget{
		ScopeKind:  b.ScopeKind,
		ScopeId:    b.ScopeID,
		Period:     b.Period,
		SpentMicro: b.SpentMicro,
	}
	if b.CapMicro != nil {
		out.CapMicro = proto.Int64(*b.CapMicro)
	}
	return out
}
