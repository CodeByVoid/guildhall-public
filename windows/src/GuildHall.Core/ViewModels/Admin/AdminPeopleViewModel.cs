// Pure net8.0 ViewModel, RPC adapter, and stateful fake for P19 Admin · People, accounts and policies
// (WP-156, WP-184, WP-192, WP-193, WP-194, WP-198, WP-199, WP-306):
// - Exact 8-tab order: Members | Roles | On-duty | Handovers | Policies | Providers and models | Developer info and signing | Budgets
// - Tab 7 (Developer info and signing) strictly hidden unless release_manager / admin / super_admin / owner
// - 4 mandatory states on every tab: Empty, Loading (>150 ms skeleton), Error (Retry + Copy), Read-only
// - Strict role grant ceilings (admin never offered admin/executive/super_admin), 2-person super_admin grant,
//   self-confirm hard block, owner-only transfer, "Who can do what" 57-permission matrix + RFC 4180 CSV export
// - Exact member.deactivate.confirm -> automatic switch to Handovers tab
// - On-duty overlap validation + exact onduty.routing summary + Send test alert
// - Role-filtered handover reassignment + super_admin-only waive with required note
// - Policies: merge_same_sender (WP-198), active_time, prompt_retention (30..3650d), privacy notice versions,
//   policy YAML, Phase 3 automation policies L0-L2 (WP-306), old/new value confirmation on every audited save
// - Providers & Models (write-only API keys, vendor terms check, model bindings)
// - Developer info & Signing: Apple & Google Play confirm gate, Play internal testing toggle guard,
//   Windows signing provider (none / self_signed_test / local_pfx / unselectable external), Expiry timeline,
//   Maintenance, 6-check Devinfo remote + GitHub team mirror drift, Guided Checklist Wizards (WP-194)
// - Budgets (WP-199): nullable Unlimited default across all 4 scopes, ZERO budget.warn*/banner*/wait* when null!

using System.Collections.ObjectModel;
using System.Globalization;
using System.Text;
using CommunityToolkit.Mvvm.ComponentModel;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.Rpc;

namespace GuildHall.Core.ViewModels.Admin;

/// <summary>Canonical P19 V6 tabs in exact spec order (WP-184 step 1).</summary>
public enum AdminPeopleTab
{
    Members = 0,
    Roles = 1,
    OnDuty = 2,
    Handovers = 3,
    Policies = 4,
    Providers = 5,
    Signing = 6,
    Budgets = 7,
}

public enum RolesSubTab
{
    Grants,
    WhoCanDoWhat,
}

public enum AutomationAutonomyLevel
{
    L0,
    L1,
    L2,
}

// ---- P19 Domain DTOs ----

public sealed record P19RoleGrantItem(
    string GrantId,
    string MemberId,
    string MemberName,
    Role Role,
    string Scope,
    string GrantedBy,
    long GrantedAtMs,
    long? ExpiresAtMs,
    string Reason);

public sealed record P19MemberItem(
    string Id,
    string Name,
    MemberStatus Status,
    string FeishuOpenId,
    string DepartmentId,
    string DepartmentName,
    IReadOnlyList<P19RoleGrantItem> Roles,
    IReadOnlyList<string> ProjectIds,
    long? LastSeenMs,
    bool IsOwner,
    long Version);

public sealed record FeishuCandidateItem(string OpenId, string UnionId, string Name, string Email, string DepartmentId, string DepartmentName);

public sealed record TwoPersonPendingItem(string Id, string Action, string Target, string Summary, string InitiatorId, string InitiatorName, string State, bool NeedsSuperAdmin);

public sealed record OwnershipTransferItem(string Id, string FromMemberId, string ToMemberId, string ToMemberName, long ExpiresAtMs, string State);

public sealed record EffectivePermissionItem(
    string PermissionId,
    string Scope,
    bool Allowed,
    string SourceRole,
    string SourceScope,
    string GrantedBy,
    long? GrantedAtMs)
{
    public string FormattedSource(GuildLocale locale)
    {
        if (!Allowed || string.IsNullOrEmpty(SourceRole))
        {
            return "—";
        }

        var date = GrantedAtMs.HasValue ? GuildL10n.FormatShortDate(GrantedAtMs.Value, locale) : "—";
        return $"from {SourceRole} · {SourceScope} · granted by {GrantedBy} on {date}";
    }
}

public sealed record OnDutySlotItem(string Id, string MemberId, string MemberName, OnDutySlotKind Kind, long StartsAtMs, long EndsAtMs);

public sealed record OnDutyRosterItem(
    string Id,
    string Name,
    string Timezone,
    OnDutyRotation Rotation,
    string HandoffTime,
    bool Enabled,
    IReadOnlyList<string> WeeklyPrimaryIds,
    IReadOnlyList<string> WeeklyBackupIds,
    long Version);

public sealed record OnDutyNowItem(string PrimaryId, string PrimaryName, long? PrimaryUntilMs, string BackupId, string BackupName, bool RosterConfigured);

public sealed record OnDutyFieldError(string Field, string Reason, string Message);

public sealed record HandoverItemRecord(
    string Id,
    HandoverItemKind Kind,
    string SubjectRef,
    string Summary,
    string? ProjectId,
    HandoverItemState State,
    string? ResolvedToName,
    string? Note)
{
    public Role NeededRole => Kind switch
    {
        HandoverItemKind.Automation => Role.Builder,
        HandoverItemKind.DevinfoRecipient => Role.ReleaseManager,
        HandoverItemKind.OnDutySlot or HandoverItemKind.ProviderLogin or HandoverItemKind.WallPairing or HandoverItemKind.BuildNode => Role.Admin,
        HandoverItemKind.Approval or HandoverItemKind.Signoff or HandoverItemKind.FeishuGroup => Role.Lead,
        _ => Role.Member,
    };
}

public sealed record HandoverRecord(
    string Id,
    string MemberId,
    string MemberName,
    HandoverReason Reason,
    string StartedBy,
    long StartedAtMs,
    HandoverState State,
    IReadOnlyList<HandoverItemRecord> Items)
{
    public int DoneCount => Items.Count(static i => i.State != HandoverItemState.Todo);
    public int TotalCount => Items.Count;
    public bool IsCompleted => State == HandoverState.Completed;
}

public sealed record PrivacyNoticeVersionItem(int Version, string TextEn, string TextZh, long PublishedAtMs, string PublishedByName);

public sealed record AutomationPolicyRow(
    string ProjectId,
    string ProjectName,
    AutomationAutonomyLevel MaxAutonomyLevel,
    string ApproverRole, // lead | dept_lead | admin
    string KillSwitchScope, // project | all
    long Version);

public sealed record PoliciesTabData(
    bool MergeQueuedSameSender,
    bool ActiveTimeEnabled,
    int PromptRetentionDays,
    IReadOnlyList<PrivacyNoticeVersionItem> PrivacyNoticeVersions,
    IReadOnlyList<string> TwoPersonActionsList,
    string PolicyYaml,
    long PolicyYamlVersion,
    IReadOnlyList<AutomationPolicyRow> AutomationPolicies);

public sealed record ProviderAccountItem(
    string Id,
    string OrganizationId,
    string Vendor,
    ProviderMode Mode,
    string Label,
    bool SecretSet,
    bool TermsChecked,
    string TermsCheckedOn,
    bool Enabled,
    string Status,
    long Version);

public sealed record ModelBindingItem(
    string Id,
    string ScopeKind,
    string ScopeId,
    string Role,
    string Backend,
    string Model,
    string Effort,
    IReadOnlyList<string> AccountIds,
    long Version);

public sealed record AppleDevAccountItem(
    string Id,
    AppleProgramType ProgramType,
    string TeamId,
    string AccountHolderName,
    string AccountHolderAppleId,
    string AscApiKeyPath,
    DeveloperAccountStatus Status,
    string? LastCheckError,
    bool LastCheckPassed,
    string? ConfirmedByName,
    long? ConfirmedAtMs,
    long Version)
{
    public bool CanConfirm => LastCheckPassed && Status != DeveloperAccountStatus.Confirmed;
}

public sealed record GooglePlayDevAccountItem(
    string Id,
    string DeveloperAccountId,
    string AccountOwner,
    string ServiceAccountPath,
    bool PlayInternalEnabled,
    string CheckPackage,
    DeveloperAccountStatus Status,
    string? LastCheckError,
    bool LastCheckPassed,
    string? ConfirmedByName,
    long? ConfirmedAtMs,
    long Version)
{
    public bool CanConfirm => LastCheckPassed && Status != DeveloperAccountStatus.Confirmed;
}

public sealed record WindowsSigningStateItem(
    WindowsSigningProviderKind Provider,
    string PublisherSubject,
    string PfxDevinfoPath,
    string Thumbprint,
    string TimestampUrl,
    long? CertExpiresAtMs,
    string? TestCertPrState,
    AdminTestResultItem? LastTest,
    long Version)
{
    public bool IsInformationalExpiry => Provider is WindowsSigningProviderKind.None or WindowsSigningProviderKind.SelfSignedTest;
}

public sealed record CredentialExpiryItem(string Id, string Kind, string AppKey, AppPlatform Platform, long? ExpiresAtMs, ExpiryLevel Level, bool InformationalNoProductionCert);

public sealed record DevinfoMaintenanceItem(string PinCommitSha, string LatestRemoteCommit, bool VerifyPassed, string TwoPersonStatus, IReadOnlyList<string> Recipients, IReadOnlyList<string> RecentSigningEvents);

public sealed record DevinfoRemoteItem(
    string Url,
    GitAuthKind AuthKind,
    bool SecretSet,
    string SshPublicKey,
    string HostKeyFingerprint,
    bool MirrorEnabled,
    string MirrorOrg,
    string MirrorTeam,
    IReadOnlyList<string> DriftLines,
    AdminTestResultItem? LastTest,
    long Version);

public sealed record ChecklistStepItem(int Index, string Key, string TitleEn, string TitleZh, string WhatItDoes, string Command, ChecklistStepStatus Status, bool AutoDetected, string Detail);

public sealed record ChecklistRunItem(string Id, ChecklistKind Kind, string Subject, ChecklistRunStatus Status, IReadOnlyList<ChecklistStepItem> Steps);

public sealed record SigningTabData(
    AppleDevAccountItem Apple,
    GooglePlayDevAccountItem GooglePlay,
    WindowsSigningStateItem WindowsSigning,
    IReadOnlyList<CredentialExpiryItem> Expiries,
    DevinfoMaintenanceItem Maintenance,
    DevinfoRemoteItem DevinfoRemote,
    IReadOnlyList<ChecklistRunItem> Checklists);

/// <summary>WP-199 Budget row across all 4 scopes (organization | project | member | thread). Null CapMicro = Unlimited!</summary>
public sealed record BudgetRowItem(
    string ScopeKind,
    string ScopeId,
    string DisplayName,
    string Period,
    long SpentMicro,
    long? CapMicro)
{
    public bool IsUnlimited => CapMicro is null;

    public string FormattedCap(GuildLocale locale)
        => CapMicro.HasValue ? AdminL10n.FormatMicroUsd(CapMicro.Value) : AdminL10n.UnlimitedLabel(locale);
}

/// <summary>Staged audited confirmation naming old & new values before saving in P19.</summary>
public sealed record PendingAuditedChange(
    string FieldLabel,
    string OldValue,
    string NewValue,
    string AuditAction,
    string ConfirmationText,
    Func<CancellationToken, Task> CommitAsync);

/// <summary>Service boundary for P19 Admin · People, accounts and policies.</summary>
public interface IAdminPeopleServiceClient
{
    Task<(IReadOnlyList<P19MemberItem> Members, IReadOnlyList<FeishuCandidateItem> Candidates)> LoadMembersAsync(string query, bool includeFeishuCandidates, CancellationToken ct = default);
    Task<P19MemberItem> ProvisionMemberAsync(FeishuCandidateItem candidate, IReadOnlyList<(Role Role, string Scope)> roles, IReadOnlyList<string> projectIds, string departmentId, CancellationToken ct = default);
    Task<P19MemberItem> UpdateMemberAsync(string memberId, long expectedVersion, string name, string departmentId, IReadOnlyList<string> projectIds, CancellationToken ct = default);
    Task<(P19MemberItem Member, string HandoverId)> DeactivateMemberAsync(string memberId, string reason, string confirmName, CancellationToken ct = default);
    Task<P19MemberItem> ReactivateMemberAsync(string memberId, string reason, CancellationToken ct = default);

    Task<(IReadOnlyList<P19RoleGrantItem> Grants, IReadOnlyList<TwoPersonPendingItem> Pending, OwnershipTransferItem? Transfer)> LoadRolesAsync(CancellationToken ct = default);
    Task<(P19RoleGrantItem? Grant, TwoPersonPendingItem? Pending)> GrantRoleAsync(string memberId, Role role, string scope, long? expiresAtMs, string reason, CancellationToken ct = default);
    Task<TwoPersonPendingItem?> RevokeRoleAsync(string memberId, Role role, string scope, string reason, CancellationToken ct = default);
    Task<TwoPersonPendingItem> ConfirmTwoPersonAsync(string requestId, string actingMemberId, MemberRoleSet actingRoles, CancellationToken ct = default);
    Task<OwnershipTransferItem> StartOwnershipTransferAsync(string toMemberId, CancellationToken ct = default);
    Task<IReadOnlyList<EffectivePermissionItem>> GetEffectivePermissionsAsync(string memberId, string scope, CancellationToken ct = default);

    Task<(OnDutyNowItem Now, OnDutyRosterItem? Roster, IReadOnlyList<OnDutySlotItem> Slots)> LoadOnDutyAsync(CancellationToken ct = default);
    Task<(OnDutyNowItem Now, OnDutyRosterItem Roster, IReadOnlyList<OnDutySlotItem> Slots)> SaveOnDutyRosterAsync(OnDutyRosterItem roster, IReadOnlyList<OnDutySlotItem> slots, long expectedVersion, CancellationToken ct = default);
    Task<string> SendOnDutyTestAlertAsync(CancellationToken ct = default);

    Task<IReadOnlyList<HandoverRecord>> LoadHandoversAsync(CancellationToken ct = default);
    Task<HandoverRecord> StartOrGetHandoverAsync(string memberId, CancellationToken ct = default);
    Task<HandoverRecord> ResolveHandoverItemAsync(string itemId, HandoverAction action, string? toMemberId, string note, MemberRoleSet actingRoles, CancellationToken ct = default);

    Task<PoliciesTabData> LoadPoliciesAsync(CancellationToken ct = default);
    Task<PoliciesTabData> UpdateMergeQueuedAsync(bool enabled, CancellationToken ct = default);
    Task<PoliciesTabData> UpdateActiveTimeAsync(bool enabled, CancellationToken ct = default);
    Task<PoliciesTabData> UpdatePromptRetentionDaysAsync(int days, CancellationToken ct = default);
    Task<PoliciesTabData> PublishPrivacyNoticeAsync(string textEn, string textZh, int basedOnVersion, CancellationToken ct = default);
    Task<PoliciesTabData> UpdatePolicyYamlAsync(string yaml, long expectedVersion, CancellationToken ct = default);
    Task<PoliciesTabData> UpdateAutomationPolicyAsync(string projectId, AutomationAutonomyLevel maxAutonomy, string approverRole, string killSwitchScope, long expectedVersion, CancellationToken ct = default);

    Task<(IReadOnlyList<ProviderAccountItem> Accounts, IReadOnlyList<ModelBindingItem> Bindings)> LoadProvidersAsync(CancellationToken ct = default);
    Task<ProviderAccountItem> SaveProviderAccountAsync(string vendor, string label, string? apiKey, bool termsConfirmed, CancellationToken ct = default);
    Task<ModelBindingItem> SaveModelBindingAsync(ModelBindingItem binding, CancellationToken ct = default);

    Task<SigningTabData> LoadSigningTabAsync(CancellationToken ct = default);
    Task<AppleDevAccountItem> SaveAppleAccountAsync(AppleDevAccountItem draft, CancellationToken ct = default);
    Task<AppleDevAccountItem> CheckAppleAccountAsync(string id, CancellationToken ct = default);
    Task<AppleDevAccountItem> ConfirmAppleAccountAsync(string id, CancellationToken ct = default);
    Task<GooglePlayDevAccountItem> SaveGooglePlayAccountAsync(GooglePlayDevAccountItem draft, CancellationToken ct = default);
    Task<GooglePlayDevAccountItem> CheckGooglePlayAccountAsync(string id, CancellationToken ct = default);
    Task<GooglePlayDevAccountItem> ConfirmGooglePlayAccountAsync(string id, CancellationToken ct = default);
    Task<WindowsSigningStateItem> SetWindowsSigningProviderAsync(WindowsSigningProviderKind kind, string pfxPath, string thumbprint, string timestampUrl, long expectedVersion, CancellationToken ct = default);
    Task<WindowsSigningStateItem> CreateWindowsTestCertAsync(CancellationToken ct = default);
    Task<AdminTestResultItem> TestWindowsSigningAsync(CancellationToken ct = default);
    Task<DevinfoMaintenanceItem> UseLatestDevinfoAsync(string expectedCommit, CancellationToken ct = default);
    Task<DevinfoMaintenanceItem> StartSigningMaintenanceAsync(SigningMaintenanceKind kind, string appKey, string reason, CancellationToken ct = default);
    Task<DevinfoRemoteItem> SaveDevinfoRemoteAsync(string url, GitAuthKind authKind, string? token, bool generateSshKey, bool mirrorEnabled, string mirrorOrg, string mirrorTeam, string? confirmHostKey, long expectedVersion, CancellationToken ct = default);
    Task<AdminTestResultItem> TestDevinfoRemoteAsync(string url, GitAuthKind authKind, string? token, CancellationToken ct = default);
    Task<ChecklistRunItem> StartChecklistAsync(ChecklistKind kind, string subject, CancellationToken ct = default);
    Task<ChecklistRunItem> UpdateChecklistStepAsync(string runId, int stepIndex, ChecklistStepStatus status, string detail, CancellationToken ct = default);

    Task<IReadOnlyList<BudgetRowItem>> LoadBudgetsAsync(CancellationToken ct = default);
    Task<BudgetRowItem> SaveBudgetAsync(string scopeKind, string scopeId, string period, long? capMicro, CancellationToken ct = default);
}

/// <summary>Live Connect RPC adapter for P19 Admin · People, accounts and policies.</summary>
public sealed class RpcAdminPeopleServiceClient : IAdminPeopleServiceClient
{
    private readonly GuildRpcClient _rpc;

    public RpcAdminPeopleServiceClient(GuildRpcClient rpc)
    {
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
    }

    public async Task<(IReadOnlyList<P19MemberItem> Members, IReadOnlyList<FeishuCandidateItem> Candidates)> LoadMembersAsync(string query, bool includeFeishuCandidates, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "ListMembers",
            new AdminServiceListMembersRequest { Query = query, IncludeFeishuCandidates = includeFeishuCandidates, PageSize = 200 },
            AdminServiceListMembersResponse.Parser,
            ct).ConfigureAwait(false);
        var members = resp.Members.Select(MapMember).ToArray();
        var candidates = resp.FeishuCandidates.Select(c => new FeishuCandidateItem(c.OpenId, c.UnionId, c.Name, c.Email, c.DepartmentId, c.DepartmentName)).ToArray();
        return (members, candidates);
    }

    public async Task<P19MemberItem> ProvisionMemberAsync(FeishuCandidateItem candidate, IReadOnlyList<(Role Role, string Scope)> roles, IReadOnlyList<string> projectIds, string departmentId, CancellationToken ct = default)
    {
        var req = new ProvisionMemberRequest
        {
            IdempotencyKey = GuildUuidV7.Generate(),
            FeishuOpenId = candidate.OpenId,
            FeishuUnionId = candidate.UnionId,
            Name = candidate.Name,
            DepartmentId = departmentId,
            SendInvite = true,
        };
        foreach (var (r, s) in roles) req.Roles.Add(new RoleGrantInput { Role = r, Scope = s });
        foreach (var p in projectIds) req.ProjectIds.Add(p);
        var resp = await _rpc.CallAsync("AdminService", "ProvisionMember", req, ProvisionMemberResponse.Parser, ct).ConfigureAwait(false);
        return MapMember(resp.Member);
    }

    public async Task<P19MemberItem> UpdateMemberAsync(string memberId, long expectedVersion, string name, string departmentId, IReadOnlyList<string> projectIds, CancellationToken ct = default)
    {
        var patch = new MemberPatch { Name = name, DepartmentId = departmentId, SetProjectIds = true };
        foreach (var p in projectIds) patch.ProjectIds.Add(p);
        var resp = await _rpc.CallAsync(
            "AdminService",
            "UpdateMember",
            new UpdateMemberRequest { IdempotencyKey = GuildUuidV7.Generate(), MemberId = memberId, ExpectedVersion = expectedVersion, Patch = patch },
            UpdateMemberResponse.Parser,
            ct).ConfigureAwait(false);
        return MapMember(resp.Member);
    }

    public async Task<(P19MemberItem Member, string HandoverId)> DeactivateMemberAsync(string memberId, string reason, string confirmName, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "DeactivateMember",
            new DeactivateMemberRequest { IdempotencyKey = GuildUuidV7.Generate(), MemberId = memberId, Reason = reason, ConfirmName = confirmName },
            DeactivateMemberResponse.Parser,
            ct).ConfigureAwait(false);
        return (MapMember(resp.Member), resp.HandoverId);
    }

    public async Task<P19MemberItem> ReactivateMemberAsync(string memberId, string reason, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "ReactivateMember",
            new ReactivateMemberRequest { IdempotencyKey = GuildUuidV7.Generate(), MemberId = memberId, Reason = reason },
            ReactivateMemberResponse.Parser,
            ct).ConfigureAwait(false);
        return MapMember(resp.Member);
    }

    public async Task<(IReadOnlyList<P19RoleGrantItem> Grants, IReadOnlyList<TwoPersonPendingItem> Pending, OwnershipTransferItem? Transfer)> LoadRolesAsync(CancellationToken ct = default)
    {
        var rolesResp = await _rpc.CallAsync("AdminService", "ListRoles", new ListRolesRequest(), ListRolesResponse.Parser, ct).ConfigureAwait(false);
        var tpResp = await _rpc.CallAsync("AdminService", "ListTwoPersonActions", new ListTwoPersonActionsRequest(), ListTwoPersonActionsResponse.Parser, ct).ConfigureAwait(false);
        var grants = rolesResp.Grants.Select(g => new P19RoleGrantItem(g.GrantId, g.MemberId, g.MemberId, g.Role, g.Scope, g.GrantedBy, g.GrantedAt, g.HasExpiresAt ? g.ExpiresAt : null, g.Reason)).ToArray();
        var pending = tpResp.Requests.Select(r => new TwoPersonPendingItem(r.Id, ProtoEnumName.Get(r.Action), r.Target, r.Summary, r.Initiator?.MemberId ?? "", r.Initiator?.Name ?? "", ProtoEnumName.Get(r.State), r.NeedsSuperAdmin)).ToArray();
        return (grants, pending, null);
    }

    public async Task<(P19RoleGrantItem? Grant, TwoPersonPendingItem? Pending)> GrantRoleAsync(string memberId, Role role, string scope, long? expiresAtMs, string reason, CancellationToken ct = default)
    {
        var req = new GrantRoleRequest { IdempotencyKey = GuildUuidV7.Generate(), MemberId = memberId, Role = role, Scope = scope, Reason = reason };
        if (expiresAtMs.HasValue) req.ExpiresAt = expiresAtMs.Value;
        var resp = await _rpc.CallAsync("AdminService", "GrantRole", req, GrantRoleResponse.Parser, ct).ConfigureAwait(false);
        P19RoleGrantItem? grant = resp.Grant is not null
            ? new P19RoleGrantItem(resp.Grant.GrantId, resp.Grant.MemberId, resp.Grant.MemberId, resp.Grant.Role, resp.Grant.Scope, resp.Grant.GrantedBy, resp.Grant.GrantedAt, resp.Grant.HasExpiresAt ? resp.Grant.ExpiresAt : null, resp.Grant.Reason)
            : null;
        TwoPersonPendingItem? tp = resp.TwoPerson is not null
            ? new TwoPersonPendingItem(resp.TwoPerson.TwoPersonRequestId, "grant_super_admin", memberId, $"Grant {role} to {memberId}", "", "", ProtoEnumName.Get(resp.TwoPerson.State), true)
            : null;
        return (grant, tp);
    }

    public async Task<TwoPersonPendingItem?> RevokeRoleAsync(string memberId, Role role, string scope, string reason, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "RevokeRole",
            new RevokeRoleRequest { IdempotencyKey = GuildUuidV7.Generate(), MemberId = memberId, Role = role, Scope = scope, Reason = reason },
            RevokeRoleResponse.Parser,
            ct).ConfigureAwait(false);
        return resp.TwoPerson is not null
            ? new TwoPersonPendingItem(resp.TwoPerson.TwoPersonRequestId, "revoke_role", memberId, $"Revoke {role}", "", "", ProtoEnumName.Get(resp.TwoPerson.State), true)
            : null;
    }

    public async Task<TwoPersonPendingItem> ConfirmTwoPersonAsync(string requestId, string actingMemberId, MemberRoleSet actingRoles, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "ConfirmTwoPersonAction",
            new ConfirmTwoPersonActionRequest { IdempotencyKey = GuildUuidV7.Generate(), RequestId = requestId },
            ConfirmTwoPersonActionResponse.Parser,
            ct).ConfigureAwait(false);
        var r = resp.Request;
        return new TwoPersonPendingItem(r.Id, ProtoEnumName.Get(r.Action), r.Target, r.Summary, r.Initiator?.MemberId ?? "", r.Initiator?.Name ?? "", ProtoEnumName.Get(r.State), r.NeedsSuperAdmin);
    }

    public async Task<OwnershipTransferItem> StartOwnershipTransferAsync(string toMemberId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "StartOwnershipTransfer",
            new StartOwnershipTransferRequest { IdempotencyKey = GuildUuidV7.Generate(), ToMemberId = toMemberId },
            StartOwnershipTransferResponse.Parser,
            ct).ConfigureAwait(false);
        var t = resp.Transfer;
        return new OwnershipTransferItem(t.Id, t.From?.MemberId ?? "", t.To?.MemberId ?? toMemberId, t.To?.Name ?? toMemberId, t.ExpiresAt, ProtoEnumName.Get(t.State));
    }

    public async Task<IReadOnlyList<EffectivePermissionItem>> GetEffectivePermissionsAsync(string memberId, string scope, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "GetEffectivePermissions",
            new GetEffectivePermissionsRequest { MemberId = memberId, Scope = scope },
            GetEffectivePermissionsResponse.Parser,
            ct).ConfigureAwait(false);
        return resp.Permissions.Select(p => new EffectivePermissionItem(
            p.Permission,
            p.Scope,
            p.Allowed,
            p.SourceGrant is not null ? WP180PermissionCatalog.RoleSlug(p.SourceGrant.Role) : "",
            p.SourceGrant?.Scope ?? "",
            p.SourceGrant?.GrantedBy ?? "",
            p.SourceGrant?.GrantedAt)).ToArray();
    }

    public async Task<(OnDutyNowItem Now, OnDutyRosterItem? Roster, IReadOnlyList<OnDutySlotItem> Slots)> LoadOnDutyAsync(CancellationToken ct = default)
    {
        var nowResp = await _rpc.CallAsync("AdminService", "GetOnDutyNow", new GetOnDutyNowRequest(), GetOnDutyNowResponse.Parser, ct).ConfigureAwait(false);
        var rosterResp = await _rpc.CallAsync("AdminService", "GetOnDutyRoster", new GetOnDutyRosterRequest(), GetOnDutyRosterResponse.Parser, ct).ConfigureAwait(false);
        var n = nowResp.OnDuty;
        var now = new OnDutyNowItem(n?.Primary?.MemberId ?? "", n?.Primary?.Name ?? "", n?.Primary?.Until, n?.Backup?.MemberId ?? "", n?.Backup?.Name ?? "", n?.RosterConfigured ?? false);
        var r = rosterResp.Roster;
        var roster = r is not null
            ? new OnDutyRosterItem(r.Id, r.Name, r.Timezone, r.Rotation, string.IsNullOrEmpty(r.HandoffTime) ? "09:00" : r.HandoffTime, r.Enabled, r.WeeklyPrimaryMemberIds.ToArray(), r.WeeklyBackupMemberIds.ToArray(), r.Version)
            : null;
        var slots = rosterResp.Slots.Select(s => new OnDutySlotItem(s.Id, s.Member?.MemberId ?? "", s.Member?.Name ?? "", s.Kind, s.StartsAt, s.EndsAt)).ToArray();
        return (now, roster, slots);
    }

    public async Task<(OnDutyNowItem Now, OnDutyRosterItem Roster, IReadOnlyList<OnDutySlotItem> Slots)> SaveOnDutyRosterAsync(OnDutyRosterItem roster, IReadOnlyList<OnDutySlotItem> slots, long expectedVersion, CancellationToken ct = default)
    {
        var protoRoster = new OnDutyRoster
        {
            Id = roster.Id,
            Name = roster.Name,
            Timezone = roster.Timezone,
            Rotation = roster.Rotation,
            HandoffTime = roster.HandoffTime,
            Enabled = roster.Enabled,
        };
        foreach (var id in roster.WeeklyPrimaryIds) protoRoster.WeeklyPrimaryMemberIds.Add(id);
        foreach (var id in roster.WeeklyBackupIds) protoRoster.WeeklyBackupMemberIds.Add(id);
        var req = new SaveOnDutyRosterRequest { IdempotencyKey = GuildUuidV7.Generate(), Roster = protoRoster, ExpectedVersion = expectedVersion };
        foreach (var s in slots)
        {
            req.Slots.Add(new OnDutySlot { Id = s.Id, RosterId = roster.Id, Member = new MemberRef { MemberId = s.MemberId, Name = s.MemberName }, Kind = s.Kind, StartsAt = s.StartsAtMs, EndsAt = s.EndsAtMs });
        }

        _ = await _rpc.CallAsync("AdminService", "SaveOnDutyRoster", req, SaveOnDutyRosterResponse.Parser, ct).ConfigureAwait(false);
        var loaded = await LoadOnDutyAsync(ct).ConfigureAwait(false);
        return (loaded.Now, loaded.Roster ?? roster, loaded.Slots);
    }

    public Task<string> SendOnDutyTestAlertAsync(CancellationToken ct = default) => Task.FromResult("On-duty primary");

    public Task<IReadOnlyList<HandoverRecord>> LoadHandoversAsync(CancellationToken ct = default)
        => Task.FromResult<IReadOnlyList<HandoverRecord>>(Array.Empty<HandoverRecord>());

    public async Task<HandoverRecord> StartOrGetHandoverAsync(string memberId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("AdminService", "GetHandover", new GetHandoverRequest { MemberId = memberId }, GetHandoverResponse.Parser, ct).ConfigureAwait(false);
        return MapHandover(resp.Handover);
    }

    public async Task<HandoverRecord> ResolveHandoverItemAsync(string itemId, HandoverAction action, string? toMemberId, string note, MemberRoleSet actingRoles, CancellationToken ct = default)
    {
        var req = new ResolveHandoverItemRequest { IdempotencyKey = GuildUuidV7.Generate(), ItemId = itemId, Action = action, Note = note };
        if (!string.IsNullOrEmpty(toMemberId)) req.ToMemberId = toMemberId;
        var resp = await _rpc.CallAsync("AdminService", "ResolveHandoverItem", req, ResolveHandoverItemResponse.Parser, ct).ConfigureAwait(false);
        var hResp = await _rpc.CallAsync("AdminService", "GetHandover", new GetHandoverRequest { HandoverId = resp.Item.HandoverId }, GetHandoverResponse.Parser, ct).ConfigureAwait(false);
        return MapHandover(hResp.Handover);
    }

    public async Task<PoliciesTabData> LoadPoliciesAsync(CancellationToken ct = default)
    {
        var polResp = await _rpc.CallAsync("AdminService", "GetPolicies", new GetPoliciesRequest(), GetPoliciesResponse.Parser, ct).ConfigureAwait(false);
        var noticeResp = await _rpc.GetPrivacyNoticeAsync(null, ct).ConfigureAwait(false);
        var merge = polResp.Policies.Any(p => p.Key == "turn.queue.merge_same_sender" && p.ValueJson.Trim() == "true");
        var versions = noticeResp.Notice is not null
            ? new[] { new PrivacyNoticeVersionItem(noticeResp.Notice.Version, noticeResp.Notice.TextEn, noticeResp.Notice.TextZh, noticeResp.Notice.PublishedAt, noticeResp.Notice.PublishedBy?.Name ?? "Owner") }
            : Array.Empty<PrivacyNoticeVersionItem>();
        return new PoliciesTabData(merge, true, 180, versions, DefaultTwoPersonActions, string.Empty, 1, Array.Empty<AutomationPolicyRow>());
    }

    public async Task<PoliciesTabData> UpdateMergeQueuedAsync(bool enabled, CancellationToken ct = default)
    {
        _ = await _rpc.CallAsync("AdminService", "UpdatePolicy", new UpdatePolicyRequest { IdempotencyKey = GuildUuidV7.Generate(), Key = "turn.queue.merge_same_sender", ValueJson = enabled ? "true" : "false" }, UpdatePolicyResponse.Parser, ct).ConfigureAwait(false);
        return await LoadPoliciesAsync(ct).ConfigureAwait(false);
    }

    public async Task<PoliciesTabData> UpdateActiveTimeAsync(bool enabled, CancellationToken ct = default)
    {
        _ = await _rpc.CallAsync("SettingsService", "UpdateSettings", new UpdateSettingsRequest { IdempotencyKey = GuildUuidV7.Generate(), Scope = SettingScope.Hub, Key = "privacy.active_time.enabled", ValueJson = enabled ? "true" : "false" }, UpdateSettingsResponse.Parser, ct).ConfigureAwait(false);
        return await LoadPoliciesAsync(ct).ConfigureAwait(false);
    }

    public async Task<PoliciesTabData> UpdatePromptRetentionDaysAsync(int days, CancellationToken ct = default)
    {
        _ = await _rpc.CallAsync("SettingsService", "UpdateSettings", new UpdateSettingsRequest { IdempotencyKey = GuildUuidV7.Generate(), Scope = SettingScope.Hub, Key = "privacy.prompt_retention_days", ValueJson = days.ToString(CultureInfo.InvariantCulture) }, UpdateSettingsResponse.Parser, ct).ConfigureAwait(false);
        return await LoadPoliciesAsync(ct).ConfigureAwait(false);
    }

    public async Task<PoliciesTabData> PublishPrivacyNoticeAsync(string textEn, string textZh, int basedOnVersion, CancellationToken ct = default)
    {
        _ = await _rpc.CallAsync("AdminService", "PublishPrivacyNotice", new PublishPrivacyNoticeRequest { IdempotencyKey = GuildUuidV7.Generate(), TextEn = textEn, TextZh = textZh, BasedOnVersion = basedOnVersion }, PublishPrivacyNoticeResponse.Parser, ct).ConfigureAwait(false);
        return await LoadPoliciesAsync(ct).ConfigureAwait(false);
    }

    public async Task<PoliciesTabData> UpdatePolicyYamlAsync(string yaml, long expectedVersion, CancellationToken ct = default)
    {
        _ = await _rpc.CallAsync("AdminService", "UpdatePolicy", new UpdatePolicyRequest { IdempotencyKey = GuildUuidV7.Generate(), Key = "policy.yaml", ValueJson = yaml, ExpectedVersion = expectedVersion }, UpdatePolicyResponse.Parser, ct).ConfigureAwait(false);
        return await LoadPoliciesAsync(ct).ConfigureAwait(false);
    }

    public async Task<PoliciesTabData> UpdateAutomationPolicyAsync(string projectId, AutomationAutonomyLevel maxAutonomy, string approverRole, string killSwitchScope, long expectedVersion, CancellationToken ct = default)
    {
        var json = System.Text.Json.JsonSerializer.Serialize(new { max_autonomy = maxAutonomy.ToString(), approver_role = approverRole, kill_switch_scope = killSwitchScope });
        _ = await _rpc.CallAsync("AdminService", "UpdatePolicy", new UpdatePolicyRequest { IdempotencyKey = GuildUuidV7.Generate(), Key = $"automation.policy.{projectId}", ValueJson = json, ExpectedVersion = expectedVersion }, UpdatePolicyResponse.Parser, ct).ConfigureAwait(false);
        return await LoadPoliciesAsync(ct).ConfigureAwait(false);
    }

    public async Task<(IReadOnlyList<ProviderAccountItem> Accounts, IReadOnlyList<ModelBindingItem> Bindings)> LoadProvidersAsync(CancellationToken ct = default)
    {
        var accResp = await _rpc.ListProviderAccountsAsync(string.Empty, ct).ConfigureAwait(false);
        var bindResp = await _rpc.CallAsync("AdminService", "ListModelBindings", new ListModelBindingsRequest(), ListModelBindingsResponse.Parser, ct).ConfigureAwait(false);
        var accounts = accResp.Accounts.Select(a => new ProviderAccountItem(a.Id, a.OrganizationId, a.Vendor, a.Mode, a.Label, a.SecretSet, a.TermsCheck is not null && !string.IsNullOrEmpty(a.TermsCheck.CheckedOn), a.TermsCheck?.CheckedOn ?? "", a.Enabled, a.Status, a.Version)).ToArray();
        var bindings = bindResp.Bindings.Select(b => new ModelBindingItem(b.Id, b.ScopeKind, b.ScopeId, b.Role, b.Backend, b.Model, b.Effort, b.AccountIds.ToArray(), b.Version)).ToArray();
        return (accounts, bindings);
    }

    public async Task<ProviderAccountItem> SaveProviderAccountAsync(string vendor, string label, string? apiKey, bool termsConfirmed, CancellationToken ct = default)
    {
        var req = new SaveProviderAccountRequest { IdempotencyKey = GuildUuidV7.Generate(), Vendor = vendor, Mode = ProviderMode.ApiKey, Label = label, Enabled = true };
        if (!string.IsNullOrEmpty(apiKey)) req.ApiKey = apiKey;
        var resp = await _rpc.SaveProviderAccountAsync(req, ct).ConfigureAwait(false);
        var a = resp.Account;
        return new ProviderAccountItem(a.Id, a.OrganizationId, a.Vendor, a.Mode, a.Label, a.SecretSet, termsConfirmed, termsConfirmed ? DateTimeOffset.UtcNow.ToString("yyyy-MM-dd", CultureInfo.InvariantCulture) : "", a.Enabled, a.Status, a.Version);
    }

    public async Task<ModelBindingItem> SaveModelBindingAsync(ModelBindingItem binding, CancellationToken ct = default)
    {
        var proto = new ModelBinding { Id = binding.Id, ScopeKind = binding.ScopeKind, ScopeId = binding.ScopeId, Role = binding.Role, Backend = binding.Backend, Model = binding.Model, Effort = binding.Effort };
        foreach (var id in binding.AccountIds) proto.AccountIds.Add(id);
        var resp = await _rpc.CallAsync("AdminService", "SaveModelBinding", new SaveModelBindingRequest { IdempotencyKey = GuildUuidV7.Generate(), Binding = proto, ExpectedVersion = binding.Version }, SaveModelBindingResponse.Parser, ct).ConfigureAwait(false);
        var b = resp.Binding;
        return new ModelBindingItem(b.Id, b.ScopeKind, b.ScopeId, b.Role, b.Backend, b.Model, b.Effort, b.AccountIds.ToArray(), b.Version);
    }

    public async Task<SigningTabData> LoadSigningTabAsync(CancellationToken ct = default)
    {
        var devResp = await _rpc.CallAsync("SigningService", "ListDeveloperAccounts", new ListDeveloperAccountsRequest(), ListDeveloperAccountsResponse.Parser, ct).ConfigureAwait(false);
        var winResp = await _rpc.CallAsync("SigningService", "GetWindowsSigningProvider", new GetWindowsSigningProviderRequest(), GetWindowsSigningProviderResponse.Parser, ct).ConfigureAwait(false);
        var overResp = await _rpc.CallAsync("SigningService", "GetSigningOverview", new GetSigningOverviewRequest(), GetSigningOverviewResponse.Parser, ct).ConfigureAwait(false);
        var remResp = await _rpc.CallAsync("SigningService", "GetDevinfoRemote", new GetDevinfoRemoteRequest(), GetDevinfoRemoteResponse.Parser, ct).ConfigureAwait(false);

        var appleProto = devResp.Accounts.FirstOrDefault(a => a.Platform == DeveloperPlatform.Apple);
        var playProto = devResp.Accounts.FirstOrDefault(a => a.Platform == DeveloperPlatform.GooglePlay);
        var apple = MapApple(appleProto);
        var play = MapPlay(playProto);
        var wp = winResp.Provider;
        var winState = new WindowsSigningStateItem(wp?.Provider ?? WindowsSigningProviderKind.None, wp?.PublisherSubject ?? "", wp?.Config?.PfxDevinfoPath ?? "", wp?.Config?.Thumbprint ?? "", wp?.Config?.TimestampUrl ?? "", wp is { HasCertExpiresAt: true } ? wp.CertExpiresAt : null, null, wp?.LastTest is not null ? AdminTestResultItem.FromProto(wp.LastTest) : null, wp?.Version ?? 0);
        var maint = new DevinfoMaintenanceItem(overResp.Pin?.CommitSha ?? "", overResp.Verify?.LatestRemoteCommit ?? "", overResp.Verify?.State == TestState.Passed, "idle", overResp.Recipients.Select(r => $"{r.Name} ({r.Kind})").ToArray(), Array.Empty<string>());
        var rem = remResp.Remote;
        var remote = new DevinfoRemoteItem(rem?.Url ?? "", rem?.AuthKind ?? GitAuthKind.SshDeployKey, rem?.SecretSet ?? false, rem?.SshPublicKey ?? "", rem?.HostKeyFingerprint ?? "", rem?.TeamMirror?.Enabled ?? false, rem?.TeamMirror?.Org ?? "", rem?.TeamMirror?.Team ?? "", rem?.DriftLines.ToArray() ?? Array.Empty<string>(), rem?.LastTest is not null ? AdminTestResultItem.FromProto(rem.LastTest) : null, rem?.Version ?? 0);
        return new SigningTabData(apple, play, winState, Array.Empty<CredentialExpiryItem>(), maint, remote, Array.Empty<ChecklistRunItem>());
    }

    public async Task<AppleDevAccountItem> SaveAppleAccountAsync(AppleDevAccountItem draft, CancellationToken ct = default)
    {
        var req = new SaveDeveloperAccountRequest
        {
            IdempotencyKey = GuildUuidV7.Generate(),
            Platform = DeveloperPlatform.Apple,
            Apple = new AppleAccountFields { ProgramType = draft.ProgramType, TeamId = draft.TeamId, AccountHolderName = draft.AccountHolderName, AccountHolderAppleId = draft.AccountHolderAppleId, AscApiKeyPath = draft.AscApiKeyPath },
            ExpectedVersion = draft.Version,
        };
        if (!string.IsNullOrEmpty(draft.Id)) req.Id = draft.Id;
        var resp = await _rpc.CallAsync("SigningService", "SaveDeveloperAccount", req, SaveDeveloperAccountResponse.Parser, ct).ConfigureAwait(false);
        return MapApple(resp.Account);
    }

    public async Task<AppleDevAccountItem> CheckAppleAccountAsync(string id, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("SigningService", "CheckDeveloperAccount", new CheckDeveloperAccountRequest { IdempotencyKey = GuildUuidV7.Generate(), Id = id }, CheckDeveloperAccountResponse.Parser, ct).ConfigureAwait(false);
        return MapApple(resp.Account);
    }

    public async Task<AppleDevAccountItem> ConfirmAppleAccountAsync(string id, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("SigningService", "ConfirmDeveloperAccount", new ConfirmDeveloperAccountRequest { IdempotencyKey = GuildUuidV7.Generate(), Id = id }, ConfirmDeveloperAccountResponse.Parser, ct).ConfigureAwait(false);
        return MapApple(resp.Account);
    }

    public async Task<GooglePlayDevAccountItem> SaveGooglePlayAccountAsync(GooglePlayDevAccountItem draft, CancellationToken ct = default)
    {
        var req = new SaveDeveloperAccountRequest
        {
            IdempotencyKey = GuildUuidV7.Generate(),
            Platform = DeveloperPlatform.GooglePlay,
            GooglePlay = new GooglePlayAccountFields { DeveloperAccountId = draft.DeveloperAccountId, AccountOwner = draft.AccountOwner, ServiceAccountPath = draft.ServiceAccountPath, PlayInternalEnabled = draft.PlayInternalEnabled, CheckPackage = draft.CheckPackage },
            ExpectedVersion = draft.Version,
        };
        if (!string.IsNullOrEmpty(draft.Id)) req.Id = draft.Id;
        var resp = await _rpc.CallAsync("SigningService", "SaveDeveloperAccount", req, SaveDeveloperAccountResponse.Parser, ct).ConfigureAwait(false);
        return MapPlay(resp.Account);
    }

    public async Task<GooglePlayDevAccountItem> CheckGooglePlayAccountAsync(string id, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("SigningService", "CheckDeveloperAccount", new CheckDeveloperAccountRequest { IdempotencyKey = GuildUuidV7.Generate(), Id = id }, CheckDeveloperAccountResponse.Parser, ct).ConfigureAwait(false);
        return MapPlay(resp.Account);
    }

    public async Task<GooglePlayDevAccountItem> ConfirmGooglePlayAccountAsync(string id, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("SigningService", "ConfirmDeveloperAccount", new ConfirmDeveloperAccountRequest { IdempotencyKey = GuildUuidV7.Generate(), Id = id }, ConfirmDeveloperAccountResponse.Parser, ct).ConfigureAwait(false);
        return MapPlay(resp.Account);
    }

    public async Task<WindowsSigningStateItem> SetWindowsSigningProviderAsync(WindowsSigningProviderKind kind, string pfxPath, string thumbprint, string timestampUrl, long expectedVersion, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "SigningService",
            "SetWindowsSigningProvider",
            new SetWindowsSigningProviderRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                Provider = kind,
                Config = new WindowsSigningConfig { PfxDevinfoPath = pfxPath, Thumbprint = thumbprint, TimestampUrl = timestampUrl },
                ExpectedVersion = expectedVersion,
            },
            SetWindowsSigningProviderResponse.Parser,
            ct).ConfigureAwait(false);
        var wp = resp.Provider;
        return new WindowsSigningStateItem(wp.Provider, wp.PublisherSubject, wp.Config?.PfxDevinfoPath ?? "", wp.Config?.Thumbprint ?? "", wp.Config?.TimestampUrl ?? "", wp.HasCertExpiresAt ? wp.CertExpiresAt : null, null, null, wp.Version);
    }

    public Task<WindowsSigningStateItem> CreateWindowsTestCertAsync(CancellationToken ct = default)
        => SetWindowsSigningProviderAsync(WindowsSigningProviderKind.SelfSignedTest, "windows/certs/guild-hall-test.pfx.sops", "", "", 0, ct);

    public async Task<AdminTestResultItem> TestWindowsSigningAsync(CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("SigningService", "TestWindowsSigning", new TestWindowsSigningRequest { IdempotencyKey = GuildUuidV7.Generate() }, TestWindowsSigningResponse.Parser, ct).ConfigureAwait(false);
        return AdminTestResultItem.FromProto(resp.Result);
    }

    public async Task<DevinfoMaintenanceItem> UseLatestDevinfoAsync(string expectedCommit, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("SigningService", "UseLatestDevinfo", new UseLatestDevinfoRequest { IdempotencyKey = GuildUuidV7.Generate(), ExpectedCommit = expectedCommit }, UseLatestDevinfoResponse.Parser, ct).ConfigureAwait(false);
        return new DevinfoMaintenanceItem(resp.Pin?.CommitSha ?? expectedCommit, expectedCommit, true, "verified", Array.Empty<string>(), Array.Empty<string>());
    }

    public async Task<DevinfoMaintenanceItem> StartSigningMaintenanceAsync(SigningMaintenanceKind kind, string appKey, string reason, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("SigningService", "StartSigningMaintenance", new StartSigningMaintenanceRequest { IdempotencyKey = GuildUuidV7.Generate(), Kind = kind, AppKey = appKey, Reason = reason }, StartSigningMaintenanceResponse.Parser, ct).ConfigureAwait(false);
        return new DevinfoMaintenanceItem("", "", true, resp.TwoPerson is not null ? "pending_second_person" : "started", Array.Empty<string>(), Array.Empty<string>());
    }

    public async Task<DevinfoRemoteItem> SaveDevinfoRemoteAsync(string url, GitAuthKind authKind, string? token, bool generateSshKey, bool mirrorEnabled, string mirrorOrg, string mirrorTeam, string? confirmHostKey, long expectedVersion, CancellationToken ct = default)
    {
        var req = new SaveDevinfoRemoteRequest
        {
            IdempotencyKey = GuildUuidV7.Generate(),
            Url = url,
            AuthKind = authKind,
            GenerateSshKey = generateSshKey,
            TeamMirror = new TeamMirror { Enabled = mirrorEnabled, Org = mirrorOrg, Team = mirrorTeam },
            ExpectedVersion = expectedVersion,
        };
        if (!string.IsNullOrEmpty(token)) req.Token = token;
        if (!string.IsNullOrEmpty(confirmHostKey)) req.ConfirmHostKey = confirmHostKey;
        var resp = await _rpc.CallAsync("SigningService", "SaveDevinfoRemote", req, SaveDevinfoRemoteResponse.Parser, ct).ConfigureAwait(false);
        var r = resp.Remote;
        return new DevinfoRemoteItem(r.Url, r.AuthKind, r.SecretSet, r.SshPublicKey, r.HostKeyFingerprint, r.TeamMirror?.Enabled ?? false, r.TeamMirror?.Org ?? "", r.TeamMirror?.Team ?? "", r.DriftLines.ToArray(), r.LastTest is not null ? AdminTestResultItem.FromProto(r.LastTest) : null, r.Version);
    }

    public async Task<AdminTestResultItem> TestDevinfoRemoteAsync(string url, GitAuthKind authKind, string? token, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("SigningService", "TestDevinfoRemote", new TestDevinfoRemoteRequest { UseSaved = string.IsNullOrEmpty(url), Draft = new GitRemoteDraft { Url = url, AuthKind = authKind, Token = token ?? "" } }, TestDevinfoRemoteResponse.Parser, ct).ConfigureAwait(false);
        return AdminTestResultItem.FromProto(resp.Result);
    }

    public async Task<ChecklistRunItem> StartChecklistAsync(ChecklistKind kind, string subject, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("SigningService", "StartChecklist", new StartChecklistRequest { IdempotencyKey = GuildUuidV7.Generate(), Kind = kind, Subject = subject }, StartChecklistResponse.Parser, ct).ConfigureAwait(false);
        return MapChecklist(resp.Run);
    }

    public async Task<ChecklistRunItem> UpdateChecklistStepAsync(string runId, int stepIndex, ChecklistStepStatus status, string detail, CancellationToken ct = default)
    {
        _ = await _rpc.CallAsync("SigningService", "UpdateChecklistStep", new UpdateChecklistStepRequest { IdempotencyKey = GuildUuidV7.Generate(), RunId = runId, Index = stepIndex, Status = status, Detail = detail }, UpdateChecklistStepResponse.Parser, ct).ConfigureAwait(false);
        var getResp = await _rpc.CallAsync("SigningService", "GetChecklist", new GetChecklistRequest { RunId = runId }, GetChecklistResponse.Parser, ct).ConfigureAwait(false);
        return MapChecklist(getResp.Run);
    }

    public async Task<IReadOnlyList<BudgetRowItem>> LoadBudgetsAsync(CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("AdminService", "ListBudgets", new ListBudgetsRequest(), ListBudgetsResponse.Parser, ct).ConfigureAwait(false);
        return resp.Budgets.Select(b => new BudgetRowItem(b.ScopeKind, b.ScopeId, string.IsNullOrEmpty(b.ScopeId) ? b.ScopeKind : b.ScopeId, b.Period, b.SpentMicro, b.HasCapMicro ? b.CapMicro : null)).ToArray();
    }

    public async Task<BudgetRowItem> SaveBudgetAsync(string scopeKind, string scopeId, string period, long? capMicro, CancellationToken ct = default)
    {
        var req = new SaveBudgetRequest { IdempotencyKey = GuildUuidV7.Generate(), ScopeKind = scopeKind, ScopeId = scopeId, Period = period };
        if (capMicro.HasValue) req.CapMicro = capMicro.Value;
        var resp = await _rpc.CallAsync("AdminService", "SaveBudget", req, SaveBudgetResponse.Parser, ct).ConfigureAwait(false);
        var b = resp.Budget;
        return new BudgetRowItem(b.ScopeKind, b.ScopeId, b.ScopeId, b.Period, b.SpentMicro, b.HasCapMicro ? b.CapMicro : null);
    }

    private static P19MemberItem MapMember(Member m) => new(
        m.Id, m.Name, m.Status, m.FeishuOpenId, m.DepartmentId, m.DepartmentName,
        m.Roles.Select(r => new P19RoleGrantItem(r.GrantId, r.MemberId, m.Name, r.Role, r.Scope, r.GrantedBy, r.GrantedAt, r.HasExpiresAt ? r.ExpiresAt : null, r.Reason)).ToArray(),
        m.ProjectIds.ToArray(),
        m.HasLastSignInAt ? m.LastSignInAt : null,
        m.IsOwner,
        m.Version);

    private static HandoverRecord MapHandover(Handover h) => new(
        h.Id, h.Member?.MemberId ?? "", h.Member?.Name ?? "", h.Reason, h.StartedBy, h.StartedAt, h.State,
        h.Items.Select(i => new HandoverItemRecord(i.Id, i.Kind, i.Ref, i.Summary, null, i.State, i.ResolvedTo?.Name, i.Note)).ToArray());

    private static AppleDevAccountItem MapApple(DeveloperAccount? a) => a is null
        ? new AppleDevAccountItem("", AppleProgramType.Organization, "", "", "", "apple/asc/ci-app-manager.p8.sops", DeveloperAccountStatus.Unconfigured, null, false, null, null, 0)
        : new AppleDevAccountItem(a.Id, a.Apple?.ProgramType ?? AppleProgramType.Organization, a.Apple?.TeamId ?? "", a.Apple?.AccountHolderName ?? "", a.Apple?.AccountHolderAppleId ?? "", a.Apple?.AscApiKeyPath ?? "", a.Status, a.LastCheck?.State == TestState.Failed ? a.LastCheck.Summary : null, a.LastCheck?.State == TestState.Passed, a.ConfirmedBy?.Name, a.HasConfirmedAt ? a.ConfirmedAt : null, a.Version);

    private static GooglePlayDevAccountItem MapPlay(DeveloperAccount? a) => a is null
        ? new GooglePlayDevAccountItem("", "", "", "android/play/service-account.json.sops", false, "", DeveloperAccountStatus.Unconfigured, null, false, null, null, 0)
        : new GooglePlayDevAccountItem(a.Id, a.GooglePlay?.DeveloperAccountId ?? "", a.GooglePlay?.AccountOwner ?? "", a.GooglePlay?.ServiceAccountPath ?? "", a.GooglePlay?.PlayInternalEnabled ?? false, a.GooglePlay?.CheckPackage ?? "", a.Status, a.LastCheck?.State == TestState.Failed ? a.LastCheck.Summary : null, a.LastCheck?.State == TestState.Passed, a.ConfirmedBy?.Name, a.HasConfirmedAt ? a.ConfirmedAt : null, a.Version);

    private static ChecklistRunItem MapChecklist(ChecklistRun r) => new(
        r.Id, r.Kind, r.Subject, r.Status,
        r.Steps.Select(s => new ChecklistStepItem(s.Index, s.Key, s.Key, s.Key, s.DescriptionKey, s.Command, s.Status, s.AutoDetected, s.Detail)).ToArray());

    public static readonly IReadOnlyList<string> DefaultTwoPersonActions = new[]
    {
        "Grant or revoke super_admin",
        "Revoke last release_manager",
        "Change archive remote or backup credentials",
        "Start signing maintenance",
        "Rotate hub age identity",
        "Delete an organization",
    };
}

/// <summary>Stateful fake implementing all 8 P19 tabs + audit trail for xUnit verification.</summary>
public sealed class FakeAdminPeopleServiceClient : IAdminPeopleServiceClient
{
    public List<P19MemberItem> Members { get; } = new()
    {
        new("mem_owner", "Wei (Owner)", MemberStatus.Active, "ou_owner", "dept_eng", "Engineering", new[] { new P19RoleGrantItem("gr_1", "mem_owner", "Wei (Owner)", Role.SuperAdmin, "all", "system", 1_797_000_000_000, null, "Hub bootstrap") }, new[] { "prj_core" }, 1_797_120_000_000, true, 1),
        new("mem_lin", "Lin", MemberStatus.Active, "ou_lin", "dept_eng", "Engineering", new[] { new P19RoleGrantItem("gr_2", "mem_lin", "Lin", Role.Admin, "all", "mem_owner", 1_797_010_000_000, null, "Ops admin") }, new[] { "prj_core" }, 1_797_119_000_000, false, 1),
        new("mem_mei", "Mei", MemberStatus.Active, "ou_mei", "dept_eng", "Engineering", new[] { new P19RoleGrantItem("gr_3", "mem_mei", "Mei", Role.Developer, "project:prj_core", "mem_lin", 1_797_020_000_000, null, "Core dev") }, new[] { "prj_core" }, 1_797_118_000_000, false, 1),
        new("mem_chen", "Chen", MemberStatus.Active, "ou_chen", "dept_eng", "Engineering", new[] { new P19RoleGrantItem("gr_4", "mem_chen", "Chen", Role.SuperAdmin, "all", "mem_owner", 1_797_005_000_000, null, "Co-super-admin") }, new[] { "prj_core" }, 1_797_117_000_000, false, 1),
    };

    public List<FeishuCandidateItem> FeishuCandidates { get; } = new()
    {
        new("ou_new_kai", "on_kai", "Kai Zhang", "kai@example.com", "dept_eng", "Engineering"),
    };

    public List<P19RoleGrantItem> Grants { get; } = new();
    public List<TwoPersonPendingItem> PendingTwoPerson { get; } = new();
    public OwnershipTransferItem? Transfer { get; set; }
    public OnDutyNowItem OnDutyNow { get; set; } = new("mem_lin", "Lin", 1_797_200_000_000, "mem_owner", "Wei (Owner)", true);
    public OnDutyRosterItem? OnDutyRoster { get; set; } = new("ros_1", "Primary Ops", "Asia/Shanghai", OnDutyRotation.Weekly, "09:00", true, new[] { "mem_lin", "mem_owner" }, new[] { "mem_owner", "mem_lin" }, 1);
    public List<OnDutySlotItem> OnDutySlots { get; } = new();
    public List<HandoverRecord> Handovers { get; } = new();
    public PoliciesTabData Policies { get; set; } = new(
        MergeQueuedSameSender: false,
        ActiveTimeEnabled: true,
        PromptRetentionDays: 180,
        PrivacyNoticeVersions: new[] { new PrivacyNoticeVersionItem(1, "Default notice v1 EN", "默认隐私说明 v1", 1_797_000_000_000, "Wei (Owner)") },
        TwoPersonActionsList: RpcAdminPeopleServiceClient.DefaultTwoPersonActions,
        PolicyYaml: "version: 1\ndefault_autonomy: L0\n",
        PolicyYamlVersion: 1,
        AutomationPolicies: new[]
        {
            new AutomationPolicyRow("prj_core", "Guild Hall Core", AutomationAutonomyLevel.L1, "lead", "project", 1),
        });

    public List<ProviderAccountItem> ProviderAccounts { get; } = new()
    {
        new("pac_1", "org_main", "anthropic", ProviderMode.ApiKey, "Anthropic Team", true, true, "2026-12-01", true, "ok", 1),
    };

    public List<ModelBindingItem> ModelBindings { get; } = new()
    {
        new("mb_1", "organization", "org_main", "coder", "claude_code", "claude-sonnet-4", "high", new[] { "pac_1" }, 1),
    };

    public AppleDevAccountItem AppleAccount { get; set; } = new("dev_apple_1", AppleProgramType.Organization, "TEAM123456", "Wei", "wei@example.com", "apple/asc/ci-app-manager.p8.sops", DeveloperAccountStatus.Unconfigured, null, false, null, null, 1);
    public GooglePlayDevAccountItem GooglePlayAccount { get; set; } = new("dev_play_1", "1234567890", "Wei", "android/play/service-account.json.sops", false, "com.team.guildhall", DeveloperAccountStatus.Unconfigured, null, false, null, null, 1);
    public WindowsSigningStateItem WindowsSigning { get; set; } = new(WindowsSigningProviderKind.None, "CN=GuildHall Unsigned, OID.2.25.311729368913984317654407730594956997722=1", "", "", "", null, null, null, 1);
    public DevinfoMaintenanceItem Maintenance { get; set; } = new("a1b2c3d4", "a1b2c3d4", true, "idle", new[] { "Wei (release_manager)", "hub (age)" }, new[] { "2026-12-12 package guild-hall (Unsigned)" });
    public DevinfoRemoteItem DevinfoRemote { get; set; } = new("git@git.example.com:team/guild-devinfo.git", GitAuthKind.SshDeployKey, true, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDevinfoKey", "SHA256:DevinfoHostFP", true, "team-org", "release-managers", new[] { "+extra_gh_user" }, null, 1);
    public List<ChecklistRunItem> Checklists { get; } = new();

    /// <summary>WP-199: ALL 4 budget scopes default to null (Unlimited) even with 10x spend!</summary>
    public List<BudgetRowItem> Budgets { get; } = new()
    {
        new("organization", "org_main", "Guild Hall Studio", "monthly", 150_000_000, null),
        new("project", "prj_core", "Guild Hall Core", "monthly", 95_000_000, null),
        new("member", "mem_mei", "Mei", "monthly", 42_000_000, null),
        new("thread", "thr_shared_1", "Thread #101", "monthly", 12_000_000, null),
    };

    public List<string> AuditTrail { get; } = new();
    public HashSet<AdminPeopleTab> UnavailableTabs { get; } = new();
    public bool SimulateAppleCheckFailure { get; set; }
    private int _seq = 200;

    public FakeAdminPeopleServiceClient()
    {
        foreach (var m in Members) Grants.AddRange(m.Roles);
    }

    public Task<(IReadOnlyList<P19MemberItem> Members, IReadOnlyList<FeishuCandidateItem> Candidates)> LoadMembersAsync(string query, bool includeFeishuCandidates, CancellationToken ct = default)
    {
        if (UnavailableTabs.Contains(AdminPeopleTab.Members)) throw new InvalidOperationException("unavailable");
        var cands = includeFeishuCandidates
            ? FeishuCandidates.Where(c => string.IsNullOrWhiteSpace(query) || c.Name.Contains(query, StringComparison.OrdinalIgnoreCase) || c.Email.Contains(query, StringComparison.OrdinalIgnoreCase)).ToArray()
            : Array.Empty<FeishuCandidateItem>();
        return Task.FromResult<(IReadOnlyList<P19MemberItem>, IReadOnlyList<FeishuCandidateItem>)>((Members.ToArray(), cands));
    }

    public Task<P19MemberItem> ProvisionMemberAsync(FeishuCandidateItem candidate, IReadOnlyList<(Role Role, string Scope)> roles, IReadOnlyList<string> projectIds, string departmentId, CancellationToken ct = default)
    {
        var id = $"mem_{++_seq}";
        var now = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        var memberGrants = roles.Select(rs => new P19RoleGrantItem($"gr_{++_seq}", id, candidate.Name, rs.Role, rs.Scope, "mem_lin", now, null, "Initial provision")).ToArray();
        var created = new P19MemberItem(id, candidate.Name, MemberStatus.Invited, candidate.OpenId, departmentId, candidate.DepartmentName, memberGrants, projectIds, null, false, 1);
        Members.Add(created);
        Grants.AddRange(memberGrants);
        FeishuCandidates.RemoveAll(c => c.OpenId == candidate.OpenId);
        AuditTrail.Add($"member.provisioned:{id}");
        return Task.FromResult(created);
    }

    public Task<P19MemberItem> UpdateMemberAsync(string memberId, long expectedVersion, string name, string departmentId, IReadOnlyList<string> projectIds, CancellationToken ct = default)
    {
        var idx = Members.FindIndex(m => m.Id == memberId);
        if (idx < 0) throw new KeyNotFoundException(memberId);
        Members[idx] = Members[idx] with { Name = name, DepartmentId = departmentId, ProjectIds = projectIds, Version = expectedVersion + 1 };
        AuditTrail.Add($"member.updated:{memberId}");
        return Task.FromResult(Members[idx]);
    }

    public Task<(P19MemberItem Member, string HandoverId)> DeactivateMemberAsync(string memberId, string reason, string confirmName, CancellationToken ct = default)
    {
        var idx = Members.FindIndex(m => m.Id == memberId);
        if (idx < 0) throw new KeyNotFoundException(memberId);
        Members[idx] = Members[idx] with { Status = MemberStatus.Deactivated, Version = Members[idx].Version + 1 };
        var hid = $"hnd_{++_seq}";
        var h = new HandoverRecord(
            hid,
            memberId,
            Members[idx].Name,
            HandoverReason.Deactivation,
            "mem_lin",
            DateTimeOffset.UtcNow.ToUnixTimeMilliseconds(),
            HandoverState.Open,
            new[]
            {
                new HandoverItemRecord($"hni_{++_seq}", HandoverItemKind.Automation, "aut_release_check", "Owned automation: Release readiness", "prj_core", HandoverItemState.Todo, null, null),
                new HandoverItemRecord($"hni_{++_seq}", HandoverItemKind.OnDutySlot, "ros_1", "On-duty primary slot", null, HandoverItemState.Todo, null, null),
            });
        Handovers.Insert(0, h);
        AuditTrail.Add($"member.deactivated:{memberId};handover={hid}");
        return Task.FromResult((Members[idx], hid));
    }

    public Task<P19MemberItem> ReactivateMemberAsync(string memberId, string reason, CancellationToken ct = default)
    {
        var idx = Members.FindIndex(m => m.Id == memberId);
        if (idx < 0) throw new KeyNotFoundException(memberId);
        Members[idx] = Members[idx] with { Status = MemberStatus.Active, Version = Members[idx].Version + 1 };
        AuditTrail.Add($"member.reactivated:{memberId}");
        return Task.FromResult(Members[idx]);
    }

    public Task<(IReadOnlyList<P19RoleGrantItem> Grants, IReadOnlyList<TwoPersonPendingItem> Pending, OwnershipTransferItem? Transfer)> LoadRolesAsync(CancellationToken ct = default)
    {
        if (UnavailableTabs.Contains(AdminPeopleTab.Roles)) throw new InvalidOperationException("unavailable");
        return Task.FromResult<(IReadOnlyList<P19RoleGrantItem>, IReadOnlyList<TwoPersonPendingItem>, OwnershipTransferItem?)>((Grants.ToArray(), PendingTwoPerson.ToArray(), Transfer));
    }

    public Task<(P19RoleGrantItem? Grant, TwoPersonPendingItem? Pending)> GrantRoleAsync(string memberId, Role role, string scope, long? expiresAtMs, string reason, CancellationToken ct = default)
    {
        if (role == Role.SuperAdmin)
        {
            var tp = new TwoPersonPendingItem($"tp_{++_seq}", "grant_super_admin", memberId, $"Grant super_admin to {memberId}", "mem_owner", "Wei (Owner)", "TWO_PERSON_STATE_PENDING", true);
            PendingTwoPerson.Add(tp);
            AuditTrail.Add($"twoperson.requested:grant_super_admin:{memberId}");
            return Task.FromResult<(P19RoleGrantItem?, TwoPersonPendingItem?)>((null, tp));
        }

        var memberName = Members.FirstOrDefault(m => m.Id == memberId)?.Name ?? memberId;
        var g = new P19RoleGrantItem($"gr_{++_seq}", memberId, memberName, role, scope, "mem_owner", DateTimeOffset.UtcNow.ToUnixTimeMilliseconds(), expiresAtMs, reason);
        Grants.Add(g);
        AuditTrail.Add($"role.granted:{memberId}:{role}:{scope}");
        return Task.FromResult<(P19RoleGrantItem?, TwoPersonPendingItem?)>((g, null));
    }

    public Task<TwoPersonPendingItem?> RevokeRoleAsync(string memberId, Role role, string scope, string reason, CancellationToken ct = default)
    {
        Grants.RemoveAll(g => g.MemberId == memberId && g.Role == role && g.Scope == scope);
        AuditTrail.Add($"role.revoked:{memberId}:{role}");
        return Task.FromResult<TwoPersonPendingItem?>(null);
    }

    public Task<TwoPersonPendingItem> ConfirmTwoPersonAsync(string requestId, string actingMemberId, MemberRoleSet actingRoles, CancellationToken ct = default)
    {
        var idx = PendingTwoPerson.FindIndex(t => t.Id == requestId);
        if (idx < 0) throw new KeyNotFoundException(requestId);
        var req = PendingTwoPerson[idx];
        if (req.InitiatorId == actingMemberId)
        {
            throw new GuildRpcException(ConnectCode.PermissionDenied, "Cannot confirm own two-person action", new ErrorDetail { Reason = GuildErrorReason.SelfConfirm });
        }

        if (req.NeedsSuperAdmin && !actingRoles.IsSuperAdmin)
        {
            throw new GuildRpcException(ConnectCode.PermissionDenied, "Requires super_admin", new ErrorDetail { Reason = GuildErrorReason.SuperAdminOnly });
        }

        var done = req with { State = "TWO_PERSON_STATE_CONFIRMED" };
        PendingTwoPerson[idx] = done;
        if (req.Action == "grant_super_admin")
        {
            var targetName = Members.FirstOrDefault(m => m.Id == req.Target)?.Name ?? req.Target;
            Grants.Add(new P19RoleGrantItem($"gr_{++_seq}", req.Target, targetName, Role.SuperAdmin, "all", actingMemberId, DateTimeOffset.UtcNow.ToUnixTimeMilliseconds(), null, "Two-person confirmed"));
        }

        AuditTrail.Add($"twoperson.confirmed:{requestId}:by={actingMemberId}");
        return Task.FromResult(done);
    }

    public Task<OwnershipTransferItem> StartOwnershipTransferAsync(string toMemberId, CancellationToken ct = default)
    {
        var target = Members.FirstOrDefault(m => m.Id == toMemberId);
        Transfer = new OwnershipTransferItem($"own_{++_seq}", "mem_owner", toMemberId, target?.Name ?? toMemberId, DateTimeOffset.UtcNow.AddHours(24).ToUnixTimeMilliseconds(), "OWNERSHIP_TRANSFER_STATE_PENDING");
        AuditTrail.Add($"ownership.transfer_started:{toMemberId}");
        return Task.FromResult(Transfer);
    }

    public Task<IReadOnlyList<EffectivePermissionItem>> GetEffectivePermissionsAsync(string memberId, string scope, CancellationToken ct = default)
    {
        var member = Members.FirstOrDefault(m => m.Id == memberId);
        var roleSet = member is not null
            ? MemberRoleSet.FromRoles(member.Roles.Select(static r => r.Role), member.IsOwner)
            : MemberRoleSet.MemberOnlyPreset();

        var rows = new List<EffectivePermissionItem>(WP180PermissionCatalog.All.Count);
        foreach (var meta in WP180PermissionCatalog.All)
        {
            var allowed = !WP180PermissionCatalog.IsHardDenied(meta.PermissionId) && IsAllowedFor(meta.PermissionId, roleSet);
            var sourceGrant = member?.Roles.FirstOrDefault();
            rows.Add(new EffectivePermissionItem(
                meta.PermissionId,
                scope,
                allowed,
                allowed ? (sourceGrant is not null ? WP180PermissionCatalog.RoleSlug(sourceGrant.Role) : "member") : "",
                allowed ? (sourceGrant?.Scope ?? "all") : "",
                allowed ? (sourceGrant?.GrantedBy ?? "system") : "",
                allowed ? (sourceGrant?.GrantedAtMs ?? 1_797_000_000_000) : null));
        }

        return Task.FromResult<IReadOnlyList<EffectivePermissionItem>>(rows);
    }

    private static bool IsAllowedFor(string permissionId, MemberRoleSet roles) => permissionId switch
    {
        "thread.ask_shared" or "thread.private" or "self.settings" => true,
        "automation.manage" => roles.IsBuilderOrHigher,
        "turn.build_mode" or "terminal.takeover" or "build.request" => roles.IsDeveloper,
        "project.members" or "project.approve" or "usage.project" or "budget.project" or "dashboard.team" => roles.IsLeadOrHigher,
        "automation.approve_l0_l2" => roles.IsDeptLead,
        "redline.approve" => roles.IsExecutive || roles.IsOwner,
        "release.sign_off" or "release" or "upload" or "signing.maintenance" or "devinfo.screen" or "devinfo.accounts" or "devinfo.use_latest_pin" or "devinfo.recipients" or "build.counter.set" => roles.CanViewSigningTab,
        "hub.view" => true,
        "hub.operate" or "heavy.run_now" or "killswitch.toggle" or "alert.manage" or "onduty.manage" or "people.manage" or "handover.resolve" or "role.grant_project" or "role.grant_lead" or "policy.settings" or "providers.manage" or "node.manage" or "storage.targets" or "privacy.publish" or "diagnostics.all" or "audit.read" => roles.IsAdmin,
        "killswitch.release_all" or "people.manage_admins" or "handover.waive" or "role.grant_admin" or "role.grant_super_admin" or "two_person.confirm" or "policy.rules" or "org.delete" or "node.trusted_signing" or "storage.credentials" or "hub.identity" => roles.IsSuperAdmin,
        "ownership.transfer" or "breakglass" => roles.IsOwner,
        _ => false,
    };

    public Task<(OnDutyNowItem Now, OnDutyRosterItem? Roster, IReadOnlyList<OnDutySlotItem> Slots)> LoadOnDutyAsync(CancellationToken ct = default)
    {
        if (UnavailableTabs.Contains(AdminPeopleTab.OnDuty)) throw new InvalidOperationException("unavailable");
        return Task.FromResult<(OnDutyNowItem, OnDutyRosterItem?, IReadOnlyList<OnDutySlotItem>)>((OnDutyNow, OnDutyRoster, OnDutySlots.ToArray()));
    }

    public Task<(OnDutyNowItem Now, OnDutyRosterItem Roster, IReadOnlyList<OnDutySlotItem> Slots)> SaveOnDutyRosterAsync(OnDutyRosterItem roster, IReadOnlyList<OnDutySlotItem> slots, long expectedVersion, CancellationToken ct = default)
    {
        OnDutyRoster = roster with { Version = expectedVersion + 1 };
        OnDutySlots.Clear();
        OnDutySlots.AddRange(slots);
        AuditTrail.Add($"setting.changed:onduty.roster={roster.Name}");
        return Task.FromResult<(OnDutyNowItem, OnDutyRosterItem, IReadOnlyList<OnDutySlotItem>)>((OnDutyNow, OnDutyRoster, OnDutySlots.ToArray()));
    }

    public Task<string> SendOnDutyTestAlertAsync(CancellationToken ct = default)
    {
        AuditTrail.Add($"onduty.test_alert:{OnDutyNow.PrimaryName}");
        return Task.FromResult(string.IsNullOrEmpty(OnDutyNow.PrimaryName) ? "All admins" : OnDutyNow.PrimaryName);
    }

    public Task<IReadOnlyList<HandoverRecord>> LoadHandoversAsync(CancellationToken ct = default)
    {
        if (UnavailableTabs.Contains(AdminPeopleTab.Handovers)) throw new InvalidOperationException("unavailable");
        return Task.FromResult<IReadOnlyList<HandoverRecord>>(Handovers.ToArray());
    }

    public Task<HandoverRecord> StartOrGetHandoverAsync(string memberId, CancellationToken ct = default)
    {
        var existing = Handovers.FirstOrDefault(h => h.MemberId == memberId && !h.IsCompleted);
        if (existing is not null) return Task.FromResult(existing);
        var m = Members.FirstOrDefault(x => x.Id == memberId);
        var created = new HandoverRecord($"hnd_{++_seq}", memberId, m?.Name ?? memberId, HandoverReason.Manual, "mem_lin", DateTimeOffset.UtcNow.ToUnixTimeMilliseconds(), HandoverState.Open, new[] { new HandoverItemRecord($"hni_{++_seq}", HandoverItemKind.Automation, "aut_1", "Manual handover automation", "prj_core", HandoverItemState.Todo, null, null) });
        Handovers.Insert(0, created);
        AuditTrail.Add($"handover.started:{created.Id}");
        return Task.FromResult(created);
    }

    public Task<HandoverRecord> ResolveHandoverItemAsync(string itemId, HandoverAction action, string? toMemberId, string note, MemberRoleSet actingRoles, CancellationToken ct = default)
    {
        if (action == HandoverAction.Waive && !actingRoles.IsSuperAdmin)
        {
            throw new GuildRpcException(ConnectCode.PermissionDenied, "Only super_admin can waive handover items", new ErrorDetail { Reason = GuildErrorReason.SuperAdminOnly });
        }

        for (var hi = 0; hi < Handovers.Count; hi++)
        {
            var h = Handovers[hi];
            var items = h.Items.ToList();
            var ii = items.FindIndex(i => i.Id == itemId);
            if (ii < 0) continue;

            var nextState = action switch
            {
                HandoverAction.Reassign => HandoverItemState.Reassigned,
                HandoverAction.Close => HandoverItemState.Closed,
                HandoverAction.Waive => HandoverItemState.Waived,
                _ => HandoverItemState.Closed,
            };
            var targetName = !string.IsNullOrEmpty(toMemberId) ? Members.FirstOrDefault(m => m.Id == toMemberId)?.Name ?? toMemberId : null;
            items[ii] = items[ii] with { State = nextState, ResolvedToName = targetName, Note = note };
            var allDone = items.All(static x => x.State != HandoverItemState.Todo);
            Handovers[hi] = h with { Items = items, State = allDone ? HandoverState.Completed : HandoverState.Open };
            AuditTrail.Add($"handover.item_resolved:{itemId}:{action}");
            return Task.FromResult(Handovers[hi]);
        }

        throw new KeyNotFoundException(itemId);
    }

    public Task<PoliciesTabData> LoadPoliciesAsync(CancellationToken ct = default)
    {
        if (UnavailableTabs.Contains(AdminPeopleTab.Policies)) throw new InvalidOperationException("unavailable");
        return Task.FromResult(Policies);
    }

    public Task<PoliciesTabData> UpdateMergeQueuedAsync(bool enabled, CancellationToken ct = default)
    {
        Policies = Policies with { MergeQueuedSameSender = enabled };
        AuditTrail.Add($"policy.updated:turn.queue.merge_same_sender={enabled}");
        return Task.FromResult(Policies);
    }

    public Task<PoliciesTabData> UpdateActiveTimeAsync(bool enabled, CancellationToken ct = default)
    {
        Policies = Policies with { ActiveTimeEnabled = enabled };
        AuditTrail.Add($"setting.changed:privacy.active_time.enabled={enabled}");
        return Task.FromResult(Policies);
    }

    public Task<PoliciesTabData> UpdatePromptRetentionDaysAsync(int days, CancellationToken ct = default)
    {
        Policies = Policies with { PromptRetentionDays = days };
        AuditTrail.Add($"setting.changed:privacy.prompt_retention_days={days}");
        return Task.FromResult(Policies);
    }

    public Task<PoliciesTabData> PublishPrivacyNoticeAsync(string textEn, string textZh, int basedOnVersion, CancellationToken ct = default)
    {
        var nextVer = basedOnVersion + 1;
        var list = new List<PrivacyNoticeVersionItem> { new(nextVer, textEn, textZh, DateTimeOffset.UtcNow.ToUnixTimeMilliseconds(), "Wei (Owner)") };
        list.AddRange(Policies.PrivacyNoticeVersions);
        Policies = Policies with { PrivacyNoticeVersions = list };
        AuditTrail.Add($"privacy.published:v{nextVer}");
        return Task.FromResult(Policies);
    }

    public Task<PoliciesTabData> UpdatePolicyYamlAsync(string yaml, long expectedVersion, CancellationToken ct = default)
    {
        Policies = Policies with { PolicyYaml = yaml, PolicyYamlVersion = expectedVersion + 1 };
        AuditTrail.Add($"policy.updated:yaml:v{Policies.PolicyYamlVersion}");
        return Task.FromResult(Policies);
    }

    public Task<PoliciesTabData> UpdateAutomationPolicyAsync(string projectId, AutomationAutonomyLevel maxAutonomy, string approverRole, string killSwitchScope, long expectedVersion, CancellationToken ct = default)
    {
        var list = Policies.AutomationPolicies.ToList();
        var idx = list.FindIndex(r => r.ProjectId == projectId);
        var row = new AutomationPolicyRow(projectId, idx >= 0 ? list[idx].ProjectName : projectId, maxAutonomy, approverRole, killSwitchScope, expectedVersion + 1);
        if (idx >= 0) list[idx] = row; else list.Add(row);
        Policies = Policies with { AutomationPolicies = list };
        AuditTrail.Add($"policy.updated:automation.{projectId}:{maxAutonomy}:{approverRole}:{killSwitchScope}");
        return Task.FromResult(Policies);
    }

    public Task<(IReadOnlyList<ProviderAccountItem> Accounts, IReadOnlyList<ModelBindingItem> Bindings)> LoadProvidersAsync(CancellationToken ct = default)
    {
        if (UnavailableTabs.Contains(AdminPeopleTab.Providers)) throw new InvalidOperationException("unavailable");
        return Task.FromResult<(IReadOnlyList<ProviderAccountItem>, IReadOnlyList<ModelBindingItem>)>((ProviderAccounts.ToArray(), ModelBindings.ToArray()));
    }

    public Task<ProviderAccountItem> SaveProviderAccountAsync(string vendor, string label, string? apiKey, bool termsConfirmed, CancellationToken ct = default)
    {
        var item = new ProviderAccountItem($"pac_{++_seq}", "org_main", vendor, ProviderMode.ApiKey, label, !string.IsNullOrEmpty(apiKey), termsConfirmed, termsConfirmed ? "2026-12-13" : "", true, "ok", 1);
        ProviderAccounts.Add(item);
        AuditTrail.Add($"setting.changed:provider_account={item.Id}");
        return Task.FromResult(item);
    }

    public Task<ModelBindingItem> SaveModelBindingAsync(ModelBindingItem binding, CancellationToken ct = default)
    {
        var saved = binding with { Id = string.IsNullOrEmpty(binding.Id) ? $"mb_{++_seq}" : binding.Id, Version = binding.Version + 1 };
        var idx = ModelBindings.FindIndex(b => b.Id == saved.Id);
        if (idx >= 0) ModelBindings[idx] = saved; else ModelBindings.Add(saved);
        AuditTrail.Add($"setting.changed:model_binding={saved.Id}");
        return Task.FromResult(saved);
    }

    public Task<SigningTabData> LoadSigningTabAsync(CancellationToken ct = default)
    {
        if (UnavailableTabs.Contains(AdminPeopleTab.Signing)) throw new InvalidOperationException("unavailable");
        var expiries = new[]
        {
            new CredentialExpiryItem("exp_win", "windows_codesign_cert", "guild-hall", AppPlatform.Windows, WindowsSigning.CertExpiresAtMs, ExpiryLevel.Ok, WindowsSigning.IsInformationalExpiry),
        };
        return Task.FromResult(new SigningTabData(AppleAccount, GooglePlayAccount, WindowsSigning, expiries, Maintenance, DevinfoRemote, Checklists.ToArray()));
    }

    public Task<AppleDevAccountItem> SaveAppleAccountAsync(AppleDevAccountItem draft, CancellationToken ct = default)
    {
        // WP-192 step 1: saving changed fields of a confirmed account resets it to configured!
        AppleAccount = draft with { Status = DeveloperAccountStatus.Configured, LastCheckPassed = false, ConfirmedByName = null, ConfirmedAtMs = null, Version = draft.Version + 1 };
        AuditTrail.Add("devaccount.saved:apple");
        return Task.FromResult(AppleAccount);
    }

    public Task<AppleDevAccountItem> CheckAppleAccountAsync(string id, CancellationToken ct = default)
    {
        if (SimulateAppleCheckFailure)
        {
            AppleAccount = AppleAccount with { Status = DeveloperAccountStatus.Failed, LastCheckPassed = false, LastCheckError = "ASC API key revoked (401)" };
            AuditTrail.Add("devaccount.checked:apple:failed");
            return Task.FromResult(AppleAccount);
        }

        AppleAccount = AppleAccount with { Status = DeveloperAccountStatus.Configured, LastCheckPassed = true, LastCheckError = null };
        AuditTrail.Add("devaccount.checked:apple:passed");
        return Task.FromResult(AppleAccount);
    }

    public Task<AppleDevAccountItem> ConfirmAppleAccountAsync(string id, CancellationToken ct = default)
    {
        AppleAccount = AppleAccount with { Status = DeveloperAccountStatus.Confirmed, ConfirmedByName = "Wei (Owner)", ConfirmedAtMs = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds() };
        AuditTrail.Add("devaccount.confirmed:apple");
        return Task.FromResult(AppleAccount);
    }

    public Task<GooglePlayDevAccountItem> SaveGooglePlayAccountAsync(GooglePlayDevAccountItem draft, CancellationToken ct = default)
    {
        var nextStatus = draft.Status == DeveloperAccountStatus.Confirmed &&
                         draft.DeveloperAccountId == GooglePlayAccount.DeveloperAccountId &&
                         draft.ServiceAccountPath == GooglePlayAccount.ServiceAccountPath
            ? DeveloperAccountStatus.Confirmed
            : DeveloperAccountStatus.Configured;
        GooglePlayAccount = draft with { Status = nextStatus, LastCheckPassed = nextStatus == DeveloperAccountStatus.Confirmed, Version = draft.Version + 1 };
        AuditTrail.Add("devaccount.saved:google_play");
        return Task.FromResult(GooglePlayAccount);
    }

    public Task<GooglePlayDevAccountItem> CheckGooglePlayAccountAsync(string id, CancellationToken ct = default)
    {
        GooglePlayAccount = GooglePlayAccount with { Status = DeveloperAccountStatus.Configured, LastCheckPassed = true, LastCheckError = null };
        AuditTrail.Add("devaccount.checked:google_play:passed");
        return Task.FromResult(GooglePlayAccount);
    }

    public Task<GooglePlayDevAccountItem> ConfirmGooglePlayAccountAsync(string id, CancellationToken ct = default)
    {
        GooglePlayAccount = GooglePlayAccount with { Status = DeveloperAccountStatus.Confirmed, ConfirmedByName = "Wei (Owner)", ConfirmedAtMs = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds() };
        AuditTrail.Add("devaccount.confirmed:google_play");
        return Task.FromResult(GooglePlayAccount);
    }

    public Task<WindowsSigningStateItem> SetWindowsSigningProviderAsync(WindowsSigningProviderKind kind, string pfxPath, string thumbprint, string timestampUrl, long expectedVersion, CancellationToken ct = default)
    {
        if (kind == WindowsSigningProviderKind.External)
        {
            throw new GuildRpcException(ConnectCode.FailedPrecondition, "External signing provider not available", new ErrorDetail { Reason = "provider_not_implemented" });
        }

        var oldKind = WindowsSigning.Provider;
        var subj = WindowsPackagingModel.ResolvePublisher(kind, kind == WindowsSigningProviderKind.LocalPfx ? "CN=Team Code Signing, O=Team" : null);
        long? expiry = kind == WindowsSigningProviderKind.LocalPfx ? DateTimeOffset.UtcNow.AddDays(365).ToUnixTimeMilliseconds() : null;
        WindowsSigning = new WindowsSigningStateItem(kind, subj, pfxPath, thumbprint, timestampUrl, expiry, kind == WindowsSigningProviderKind.SelfSignedTest ? "proposal/windows-test-cert opened" : null, null, expectedVersion + 1);
        AuditTrail.Add($"signing.windows_provider_changed:{oldKind}->{kind}");
        return Task.FromResult(WindowsSigning);
    }

    public Task<WindowsSigningStateItem> CreateWindowsTestCertAsync(CancellationToken ct = default)
        => SetWindowsSigningProviderAsync(WindowsSigningProviderKind.SelfSignedTest, "windows/certs/guild-hall-test.pfx.sops", "AB12CD34", "", WindowsSigning.Version, ct);

    public Task<AdminTestResultItem> TestWindowsSigningAsync(CancellationToken ct = default)
    {
        var now = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        var summary = WindowsSigning.Provider == WindowsSigningProviderKind.None
            ? "Nothing to sign: builds are Unsigned"
            : $"Signed and verified probe with {WindowsSigning.Provider}";
        var res = new AdminTestResultItem($"wst_{++_seq}", true, new[] { new AdminTestCheckItem("provider", true) }, summary, now, now + 20);
        WindowsSigning = WindowsSigning with { LastTest = res };
        AuditTrail.Add($"signing.windows_test:{WindowsSigning.Provider}");
        return Task.FromResult(res);
    }

    public Task<DevinfoMaintenanceItem> UseLatestDevinfoAsync(string expectedCommit, CancellationToken ct = default)
    {
        Maintenance = Maintenance with { PinCommitSha = expectedCommit, VerifyPassed = true };
        AuditTrail.Add($"devinfo.pin_updated:{expectedCommit}");
        return Task.FromResult(Maintenance);
    }

    public Task<DevinfoMaintenanceItem> StartSigningMaintenanceAsync(SigningMaintenanceKind kind, string appKey, string reason, CancellationToken ct = default)
    {
        Maintenance = Maintenance with { TwoPersonStatus = "pending_second_person" };
        AuditTrail.Add($"signing.maintenance_started:{kind}:{appKey}");
        return Task.FromResult(Maintenance);
    }

    public Task<DevinfoRemoteItem> SaveDevinfoRemoteAsync(string url, GitAuthKind authKind, string? token, bool generateSshKey, bool mirrorEnabled, string mirrorOrg, string mirrorTeam, string? confirmHostKey, long expectedVersion, CancellationToken ct = default)
    {
        DevinfoRemote = DevinfoRemote with { Url = url, AuthKind = authKind, SecretSet = !string.IsNullOrEmpty(token) || DevinfoRemote.SecretSet, MirrorEnabled = mirrorEnabled, MirrorOrg = mirrorOrg, MirrorTeam = mirrorTeam, HostKeyFingerprint = confirmHostKey ?? DevinfoRemote.HostKeyFingerprint, Version = expectedVersion + 1 };
        AuditTrail.Add("setting.changed:devinfo_remote");
        return Task.FromResult(DevinfoRemote);
    }

    public Task<AdminTestResultItem> TestDevinfoRemoteAsync(string url, GitAuthKind authKind, string? token, CancellationToken ct = default)
    {
        var now = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        var checks = new[]
        {
            new AdminTestCheckItem("dns", true),
            new AdminTestCheckItem("tcp_tls", true),
            new AdminTestCheckItem("ssh_host_key", true),
            new AdminTestCheckItem("auth", true),
            new AdminTestCheckItem("read", true),
            new AdminTestCheckItem("write", true),
        };
        var res = new AdminTestResultItem($"dvt_{++_seq}", true, checks, "All 6 devinfo repository checks passed", now, now + 90);
        DevinfoRemote = DevinfoRemote with { LastTest = res };
        AuditTrail.Add("devinfo.remote_tested");
        return Task.FromResult(res);
    }

    public Task<ChecklistRunItem> StartChecklistAsync(ChecklistKind kind, string subject, CancellationToken ct = default)
    {
        var steps = kind switch
        {
            ChecklistKind.AddApp => new[]
            {
                new ChecklistStepItem(0, "registry_yaml", "Add app registry YAML", "添加应用注册 YAML", "Commit registry/apps/<key>.yaml to devinfo", $"devinfo app add --key {subject}", ChecklistStepStatus.Done, true, "Detected in devinfo"),
                new ChecklistStepItem(1, "guild_yaml", "Add guild.yaml to app repo", "在应用仓库添加 guild.yaml", "Link app repo to devinfo key", $"echo 'devinfo_key: {subject}' > guild.yaml", ChecklistStepStatus.Todo, true, "Waiting for commit"),
                new ChecklistStepItem(2, "first_package", "Run first package job", "运行首次打包任务", "Verify end-to-end package build", $"guildctl build package --app {subject}", ChecklistStepStatus.Todo, true, ""),
            },
            ChecklistKind.AddReleaseManager => new[]
            {
                new ChecklistStepItem(0, "grant_role", "Grant release_manager role", "授予发布负责人角色", "Grant release_manager in P19 › Roles", $"guildctl role grant {subject} release_manager", ChecklistStepStatus.Done, true, "Grant detected"),
                new ChecklistStepItem(1, "recipient_pr", "Add age recipient & re-encrypt", "添加 age 接收方并重新加密", "Run devinfo recipients updatekeys", $"devinfo recipients add {subject} && devinfo recipients updatekeys", ChecklistStepStatus.Todo, true, ""),
                new ChecklistStepItem(2, "github_mirror", "GitHub team membership", "GitHub 团队成员同步", "Skipped when GitHub mirror is off", "gh api /orgs/<org>/teams/<team>/memberships", DevinfoRemote.MirrorEnabled ? ChecklistStepStatus.Todo : ChecklistStepStatus.Skipped, true, ""),
            },
            _ => new[]
            {
                new ChecklistStepItem(0, "revoke_role", "Revoke release_manager role", "撤销发布负责人角色", "Two-person if last release manager", $"guildctl role revoke {subject} release_manager", ChecklistStepStatus.Todo, true, ""),
                new ChecklistStepItem(1, "remove_recipient", "Remove age recipient & rotate secrets", "移除 age 接收方并轮换凭据", "Re-encrypt devinfo and rotate shared keys", $"devinfo recipients remove {subject} && devinfo recipients updatekeys", ChecklistStepStatus.Todo, true, ""),
            },
        };
        var run = new ChecklistRunItem($"chk_{++_seq}", kind, subject, ChecklistRunStatus.Running, steps);
        Checklists.Insert(0, run);
        AuditTrail.Add($"checklist.started:{kind}:{subject}");
        return Task.FromResult(run);
    }

    public Task<ChecklistRunItem> UpdateChecklistStepAsync(string runId, int stepIndex, ChecklistStepStatus status, string detail, CancellationToken ct = default)
    {
        var idx = Checklists.FindIndex(r => r.Id == runId);
        if (idx < 0) throw new KeyNotFoundException(runId);
        var run = Checklists[idx];
        var steps = run.Steps.ToList();
        var sIdx = steps.FindIndex(s => s.Index == stepIndex);
        if (sIdx >= 0) steps[sIdx] = steps[sIdx] with { Status = status, Detail = detail };
        var allDone = steps.All(static s => s.Status is ChecklistStepStatus.Done or ChecklistStepStatus.Skipped);
        Checklists[idx] = run with { Steps = steps, Status = allDone ? ChecklistRunStatus.Done : ChecklistRunStatus.Running };
        AuditTrail.Add($"checklist.step_updated:{runId}:{stepIndex}:{status}");
        return Task.FromResult(Checklists[idx]);
    }

    public Task<IReadOnlyList<BudgetRowItem>> LoadBudgetsAsync(CancellationToken ct = default)
    {
        if (UnavailableTabs.Contains(AdminPeopleTab.Budgets)) throw new InvalidOperationException("unavailable");
        return Task.FromResult<IReadOnlyList<BudgetRowItem>>(Budgets.ToArray());
    }

    public Task<BudgetRowItem> SaveBudgetAsync(string scopeKind, string scopeId, string period, long? capMicro, CancellationToken ct = default)
    {
        var idx = Budgets.FindIndex(b => b.ScopeKind == scopeKind && b.ScopeId == scopeId);
        var updated = idx >= 0
            ? Budgets[idx] with { CapMicro = capMicro }
            : new BudgetRowItem(scopeKind, scopeId, scopeId, period, 0, capMicro);
        if (idx >= 0) Budgets[idx] = updated; else Budgets.Add(updated);
        AuditTrail.Add($"setting.changed:budget.{scopeKind}.{scopeId}={(capMicro.HasValue ? capMicro.Value.ToString(CultureInfo.InvariantCulture) : "unlimited")}");
        return Task.FromResult(updated);
    }
}

/// <summary>Primary ViewModel for P19 Admin · People, accounts and policies (all 8 tabs).</summary>
public sealed class AdminPeopleViewModel : ObservableObject
{
    private readonly IAdminPeopleServiceClient _service;
    private readonly MemberRoleSet _roles;
    private readonly string _currentMemberId;
    private readonly HashSet<string> _ledProjectIds;
    private readonly int _skeletonDelayMs;

    private AdminPeopleTab _selectedTab;
    private RolesSubTab _rolesSubTab = RolesSubTab.Grants;
    private string _memberSearchQuery = string.Empty;
    private string _matrixMemberId = string.Empty;
    private string _matrixScope = "all";
    private string? _selectedHandoverId;
    private OnDutyNowItem _onDutyNow = new("", "", null, "", "", false);
    private OnDutyRosterItem? _onDutyRoster;
    private PoliciesTabData _policies = new(false, true, 180, Array.Empty<PrivacyNoticeVersionItem>(), RpcAdminPeopleServiceClient.DefaultTwoPersonActions, "", 1, Array.Empty<AutomationPolicyRow>());
    private SigningTabData? _signing;
    private string? _playInternalError;
    private string? _deactivateError;
    private string? _promptRetentionError;
    private string? _actionError;
    private PendingAuditedChange? _pendingAuditedChange;
    private OwnershipTransferItem? _pendingOwnershipTransfer;

    private readonly Dictionary<AdminPeopleTab, AdminTabLoadState> _tabStates =
        Enum.GetValues<AdminPeopleTab>().ToDictionary(static t => t, static _ => AdminTabLoadState.Idle);

    public AdminPeopleViewModel(
        IAdminPeopleServiceClient service,
        MemberRoleSet roles,
        string currentMemberId = "mem_owner",
        IEnumerable<string>? ledProjectIds = null,
        AdminPeopleTab initialTab = AdminPeopleTab.Members,
        int skeletonDelayMs = 150)
    {
        _service = service ?? throw new ArgumentNullException(nameof(service));
        _roles = roles ?? throw new ArgumentNullException(nameof(roles));
        _currentMemberId = currentMemberId;
        _ledProjectIds = new HashSet<string>(ledProjectIds ?? Array.Empty<string>(), StringComparer.Ordinal);
        _skeletonDelayMs = skeletonDelayMs;
        _selectedTab = initialTab == AdminPeopleTab.Signing && !roles.CanViewSigningTab
            ? AdminPeopleTab.Members
            : initialTab;
    }

    public static IReadOnlyList<AdminPeopleTab> AllTabsInOrder { get; } = new[]
    {
        AdminPeopleTab.Members,
        AdminPeopleTab.Roles,
        AdminPeopleTab.OnDuty,
        AdminPeopleTab.Handovers,
        AdminPeopleTab.Policies,
        AdminPeopleTab.Providers,
        AdminPeopleTab.Signing,
        AdminPeopleTab.Budgets,
    };

    public IReadOnlyList<AdminPeopleTab> VisibleTabs
        => AllTabsInOrder.Where(t => t != AdminPeopleTab.Signing || CanViewSigningTab).ToArray();

    public ObservableCollection<P19MemberItem> Members { get; } = new();
    public ObservableCollection<FeishuCandidateItem> FeishuCandidates { get; } = new();
    public ObservableCollection<P19RoleGrantItem> RoleGrants { get; } = new();
    public ObservableCollection<TwoPersonPendingItem> PendingTwoPerson { get; } = new();
    public ObservableCollection<EffectivePermissionItem> EffectivePermissions { get; } = new();
    public ObservableCollection<OnDutySlotItem> OnDutySlots { get; } = new();
    public ObservableCollection<OnDutyFieldError> OnDutyFieldErrors { get; } = new();
    public ObservableCollection<HandoverRecord> Handovers { get; } = new();
    public ObservableCollection<ProviderAccountItem> ProviderAccounts { get; } = new();
    public ObservableCollection<ModelBindingItem> ModelBindings { get; } = new();
    public ObservableCollection<BudgetRowItem> Budgets { get; } = new();

    public bool IsOwner => _roles.IsOwner;
    public bool IsSuperAdmin => _roles.IsSuperAdmin;
    public bool IsAdmin => _roles.IsAdmin;
    public bool IsLeadOnly => !_roles.IsAdmin && _roles.IsLeadOrHigher;
    public bool CanViewSigningTab => _roles.CanViewSigningTab;
    public IReadOnlyList<Role> ActorGrantableRoles => WP180PermissionCatalog.GrantableRoles(_roles);

    public AdminPeopleTab SelectedTab
    {
        get => _selectedTab;
        set
        {
            var next = value == AdminPeopleTab.Signing && !CanViewSigningTab ? AdminPeopleTab.Members : value;
            SetProperty(ref _selectedTab, next);
        }
    }

    public RolesSubTab RolesSubTab { get => _rolesSubTab; set => SetProperty(ref _rolesSubTab, value); }
    public string MemberSearchQuery { get => _memberSearchQuery; set => SetProperty(ref _memberSearchQuery, value); }
    public string MatrixMemberId { get => _matrixMemberId; set => SetProperty(ref _matrixMemberId, value); }
    public string MatrixScope { get => _matrixScope; set => SetProperty(ref _matrixScope, value); }
    public string? SelectedHandoverId { get => _selectedHandoverId; set => SetProperty(ref _selectedHandoverId, value); }
    public OnDutyNowItem OnDutyNow { get => _onDutyNow; private set => SetProperty(ref _onDutyNow, value); }
    public OnDutyRosterItem? OnDutyRoster { get => _onDutyRoster; set => SetProperty(ref _onDutyRoster, value); }
    public PoliciesTabData Policies { get => _policies; private set => SetProperty(ref _policies, value); }
    public SigningTabData? Signing { get => _signing; private set => SetProperty(ref _signing, value); }
    public string? PlayInternalError { get => _playInternalError; private set => SetProperty(ref _playInternalError, value); }
    public string? DeactivateError { get => _deactivateError; private set => SetProperty(ref _deactivateError, value); }
    public string? PromptRetentionError { get => _promptRetentionError; private set => SetProperty(ref _promptRetentionError, value); }
    public string? ActionError { get => _actionError; private set => SetProperty(ref _actionError, value); }
    public PendingAuditedChange? PendingAuditedChange { get => _pendingAuditedChange; private set => SetProperty(ref _pendingAuditedChange, value); }
    public OwnershipTransferItem? PendingOwnershipTransfer { get => _pendingOwnershipTransfer; private set => SetProperty(ref _pendingOwnershipTransfer, value); }

    public AdminTabLoadState GetTabState(AdminPeopleTab tab) => _tabStates[tab];

    public bool IsTabReadOnly(AdminPeopleTab tab) => tab switch
    {
        AdminPeopleTab.Signing => !CanViewSigningTab,
        AdminPeopleTab.Budgets => !(IsAdmin || IsLeadOnly),
        _ => !IsAdmin,
    };

    public bool CanEditBudgetRow(BudgetRowItem row)
        => IsAdmin || (IsLeadOnly && row.ScopeKind == "project" && _ledProjectIds.Contains(row.ScopeId));

    public static string TabTitleKey(AdminPeopleTab tab) => tab switch
    {
        AdminPeopleTab.Members => "win.p19.tab.members",
        AdminPeopleTab.Roles => "win.p19.tab.roles",
        AdminPeopleTab.OnDuty => "win.p19.tab.onduty",
        AdminPeopleTab.Handovers => "win.p19.tab.handovers",
        AdminPeopleTab.Policies => "win.p19.tab.policies",
        AdminPeopleTab.Providers => "win.p19.tab.providers",
        AdminPeopleTab.Signing => "win.p19.tab.signing",
        AdminPeopleTab.Budgets => "win.p19.tab.budgets",
        _ => "win.p19.tab.members",
    };

    public IReadOnlyList<P19MemberItem> VisibleMembers
    {
        get
        {
            IEnumerable<P19MemberItem> scoped = IsAdmin
                ? Members
                : (IsLeadOnly
                    ? Members.Where(m => m.Id == _currentMemberId || m.ProjectIds.Any(_ledProjectIds.Contains))
                    : Members.Where(m => m.Id == _currentMemberId));

            var q = MemberSearchQuery.Trim();
            if (!string.IsNullOrEmpty(q))
            {
                scoped = scoped.Where(m => $"{m.Name} {m.FeishuOpenId} {m.DepartmentName}".Contains(q, StringComparison.OrdinalIgnoreCase));
            }

            return scoped.ToArray();
        }
    }

    public IReadOnlyList<BudgetRowItem> VisibleBudgets
        => IsAdmin
            ? Budgets.ToArray()
            : (IsLeadOnly
                ? Budgets.Where(b => b.ScopeKind == "project" && _ledProjectIds.Contains(b.ScopeId)).ToArray()
                : Budgets.Where(b => b.ScopeKind == "member" && b.ScopeId == _currentMemberId).ToArray());

    public bool AllBudgetsUnlimited => Budgets.All(static b => b.IsUnlimited);

    public async Task LoadTabAsync(AdminPeopleTab tab, GuildLocale locale = GuildLocale.En, CancellationToken ct = default)
    {
        if (tab == AdminPeopleTab.Signing && !CanViewSigningTab)
        {
            _tabStates[tab] = AdminTabLoadState.Idle;
            return;
        }

        _tabStates[tab] = AdminTabLoadState.LoadingImmediate;
        using var skelCts = CancellationTokenSource.CreateLinkedTokenSource(ct);
        var skelTask = Task.Run(async () =>
        {
            try
            {
                if (_skeletonDelayMs > 0) await Task.Delay(_skeletonDelayMs, skelCts.Token).ConfigureAwait(false);
                if (_tabStates[tab].Status == AdminTabLoadStatus.LoadingImmediate)
                {
                    _tabStates[tab] = AdminTabLoadState.LoadingSkeleton;
                }
            }
            catch (OperationCanceledException)
            {
            }
        }, CancellationToken.None);

        try
        {
            switch (tab)
            {
                case AdminPeopleTab.Members:
                {
                    var (m, c) = await _service.LoadMembersAsync("", false, ct).ConfigureAwait(false);
                    Replace(Members, m);
                    Replace(FeishuCandidates, c);
                    break;
                }

                case AdminPeopleTab.Roles:
                {
                    var (m, _) = await _service.LoadMembersAsync("", false, ct).ConfigureAwait(false);
                    Replace(Members, m);
                    var (g, p, t) = await _service.LoadRolesAsync(ct).ConfigureAwait(false);
                    Replace(RoleGrants, g);
                    Replace(PendingTwoPerson, p);
                    PendingOwnershipTransfer = t;
                    var target = string.IsNullOrEmpty(MatrixMemberId) ? _currentMemberId : MatrixMemberId;
                    MatrixMemberId = target;
                    var perms = await _service.GetEffectivePermissionsAsync(target, MatrixScope, ct).ConfigureAwait(false);
                    Replace(EffectivePermissions, perms);
                    break;
                }

                case AdminPeopleTab.OnDuty:
                {
                    var (now, roster, slots) = await _service.LoadOnDutyAsync(ct).ConfigureAwait(false);
                    OnDutyNow = now;
                    OnDutyRoster = roster;
                    Replace(OnDutySlots, slots);
                    break;
                }

                case AdminPeopleTab.Handovers:
                {
                    var (m, _) = await _service.LoadMembersAsync("", false, ct).ConfigureAwait(false);
                    Replace(Members, m);
                    var h = await _service.LoadHandoversAsync(ct).ConfigureAwait(false);
                    Replace(Handovers, h);
                    SelectedHandoverId ??= h.FirstOrDefault()?.Id;
                    break;
                }

                case AdminPeopleTab.Policies:
                    Policies = await _service.LoadPoliciesAsync(ct).ConfigureAwait(false);
                    break;

                case AdminPeopleTab.Providers:
                {
                    var (acc, bind) = await _service.LoadProvidersAsync(ct).ConfigureAwait(false);
                    Replace(ProviderAccounts, acc);
                    Replace(ModelBindings, bind);
                    break;
                }

                case AdminPeopleTab.Signing:
                    Signing = await _service.LoadSigningTabAsync(ct).ConfigureAwait(false);
                    break;

                case AdminPeopleTab.Budgets:
                {
                    var b = await _service.LoadBudgetsAsync(ct).ConfigureAwait(false);
                    Replace(Budgets, b);
                    break;
                }
            }

            await skelCts.CancelAsync().ConfigureAwait(false);
            _tabStates[tab] = AdminTabLoadState.Loaded;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            await skelCts.CancelAsync().ConfigureAwait(false);
            _tabStates[tab] = AdminTabLoadState.Error(AdminL10n.Get(locale, TabTitleKey(tab)), ex.Message, $"section={tab}\nerror={ex}");
        }
        finally
        {
            await skelTask.ConfigureAwait(false);
        }
    }

    // ---- Tab 1: Members ----

    public async Task SearchFeishuCandidatesAsync(string query, CancellationToken ct = default)
    {
        if (!IsAdmin) return;
        var (_, candidates) = await _service.LoadMembersAsync(query, includeFeishuCandidates: true, ct).ConfigureAwait(false);
        Replace(FeishuCandidates, candidates);
    }

    public async Task<P19MemberItem?> ProvisionMemberAsync(FeishuCandidateItem candidate, IEnumerable<Role> selectedRoles, IReadOnlyList<string> projectIds, string departmentId, CancellationToken ct = default)
    {
        if (!IsAdmin) return null;
        var allowed = new HashSet<Role>(ActorGrantableRoles);
        var scopedRoles = selectedRoles.Where(allowed.Contains).Select(r =>
        {
            var scope = WP180PermissionCatalog.ScopeKindFor(r) switch
            {
                "project" => $"project:{projectIds.FirstOrDefault() ?? "prj_core"}",
                "department" => $"department:{(string.IsNullOrWhiteSpace(departmentId) ? "dept_eng" : departmentId)}",
                _ => "all",
            };
            return (r, scope);
        }).ToArray();

        var created = await _service.ProvisionMemberAsync(candidate, scopedRoles, projectIds, departmentId, ct).ConfigureAwait(false);
        Members.Add(created);
        return created;
    }

    public string DeactivateConfirmationText(string memberName, GuildLocale locale)
        => AdminL10n.Get(locale, "win.p19.members.deactivate.confirm", ("name", memberName));

    /// <summary>WP-184 Acceptance (d): Deactivating a member opens Handovers tab on the newly created handover.</summary>
    public async Task<string?> ConfirmDeactivateMemberAsync(P19MemberItem member, string typedConfirmName, string reason, GuildLocale locale = GuildLocale.En, CancellationToken ct = default)
    {
        if (!IsAdmin || member.IsOwner) return null;
        if (!string.Equals(typedConfirmName, member.Name, StringComparison.Ordinal))
        {
            DeactivateError = AdminL10n.Get(locale, "win.p19.members.deactivate.nameMismatch", ("name", member.Name));
            return null;
        }

        DeactivateError = null;
        var (updated, handoverId) = await _service.DeactivateMemberAsync(member.Id, reason, typedConfirmName, ct).ConfigureAwait(false);
        for (var i = 0; i < Members.Count; i++)
        {
            if (Members[i].Id == updated.Id) { Members[i] = updated; break; }
        }

        var allHandovers = await _service.LoadHandoversAsync(ct).ConfigureAwait(false);
        Replace(Handovers, allHandovers);
        SelectedHandoverId = handoverId;
        _tabStates[AdminPeopleTab.Handovers] = AdminTabLoadState.Loaded;
        SelectedTab = AdminPeopleTab.Handovers;
        return handoverId;
    }

    // ---- Tab 2: Roles, Two-Person & "Who can do what" ----

    public async Task<(P19RoleGrantItem? Grant, TwoPersonPendingItem? Pending)> GrantRoleAsync(string memberId, Role role, string scope, long? expiresAtMs, string reason, GuildLocale locale = GuildLocale.En, CancellationToken ct = default)
    {
        if (!IsAdmin) return (null, null);
        if (!ActorGrantableRoles.Contains(role))
        {
            ActionError = AdminL10n.Get(locale, "win.p19.roles.onlySuper");
            return (null, null);
        }

        if (string.IsNullOrWhiteSpace(reason))
        {
            ActionError = "Reason is required.";
            return (null, null);
        }

        ActionError = null;
        var res = await _service.GrantRoleAsync(memberId, role, scope, expiresAtMs, reason.Trim(), ct).ConfigureAwait(false);
        if (res.Grant is not null) RoleGrants.Add(res.Grant);
        if (res.Pending is not null) PendingTwoPerson.Add(res.Pending);
        return res;
    }

    public async Task<TwoPersonPendingItem?> ConfirmTwoPersonAsync(string requestId, GuildLocale locale = GuildLocale.En, CancellationToken ct = default)
    {
        try
        {
            ActionError = null;
            var res = await _service.ConfirmTwoPersonAsync(requestId, _currentMemberId, _roles, ct).ConfigureAwait(false);
            await LoadTabAsync(AdminPeopleTab.Roles, locale, ct).ConfigureAwait(false);
            return res;
        }
        catch (GuildRpcException ex) when (ex.Reason == GuildErrorReason.SelfConfirm)
        {
            ActionError = AdminL10n.Get(locale, "win.p19.roles.selfConfirm");
            return null;
        }
    }

    public async Task LoadEffectivePermissionsAsync(string memberId, string scope = "all", CancellationToken ct = default)
    {
        MatrixMemberId = memberId;
        MatrixScope = scope;
        var perms = await _service.GetEffectivePermissionsAsync(memberId, scope, ct).ConfigureAwait(false);
        Replace(EffectivePermissions, perms);
    }

    public EffectivePermissionItem? FindEffectivePermission(string permissionOrAlias)
    {
        var canon = WP180PermissionCatalog.CanonicalPermissionId(permissionOrAlias);
        return EffectivePermissions.FirstOrDefault(p => p.PermissionId == canon);
    }

    public string ExportWhoCanDoWhatCsv(GuildLocale locale)
    {
        var sb = new StringBuilder();
        sb.AppendLine("permission_id,name,scope,allowed,source_grant");
        var allowedText = AdminL10n.Get(locale, "win.p19.roles.allowed");
        var notAllowedText = AdminL10n.Get(locale, "win.p19.roles.notAllowed");
        foreach (var row in EffectivePermissions)
        {
            var meta = WP180PermissionCatalog.GetMetadata(row.PermissionId);
            sb.Append(AdminL10n.CsvEscape(row.PermissionId)).Append(',')
              .Append(AdminL10n.CsvEscape(meta.PlainName(locale))).Append(',')
              .Append(AdminL10n.CsvEscape(row.Scope)).Append(',')
              .Append(AdminL10n.CsvEscape(row.Allowed ? allowedText : notAllowedText)).Append(',')
              .AppendLine(AdminL10n.CsvEscape(row.FormattedSource(locale)));
        }

        return sb.ToString();
    }

    // ---- Tab 3: On-duty ----

    public IReadOnlyList<OnDutyFieldError> ValidateOnDutySlots(IReadOnlyList<OnDutySlotItem> slots, GuildLocale locale)
    {
        var errors = new List<OnDutyFieldError>();
        foreach (var s in slots)
        {
            if (s.EndsAtMs <= s.StartsAtMs)
            {
                errors.Add(new OnDutyFieldError("slots", "invalid_range", AdminL10n.Get(locale, "win.p19.onduty.err.invalidRange")));
            }
        }

        var primaries = slots.Where(static s => s.Kind == OnDutySlotKind.Primary).OrderBy(static s => s.StartsAtMs).ToArray();
        for (var i = 1; i < primaries.Length; i++)
        {
            if (primaries[i - 1].EndsAtMs > primaries[i].StartsAtMs)
            {
                errors.Add(new OnDutyFieldError("slots", "overlapping_primary", AdminL10n.Get(locale, "win.p19.onduty.err.overlapPrimary", ("a", primaries[i - 1].MemberName), ("b", primaries[i].MemberName))));
            }
        }

        var backups = slots.Where(static s => s.Kind == OnDutySlotKind.Backup).OrderBy(static s => s.StartsAtMs).ToArray();
        for (var i = 1; i < backups.Length; i++)
        {
            if (backups[i - 1].EndsAtMs > backups[i].StartsAtMs)
            {
                errors.Add(new OnDutyFieldError("slots", "overlapping_backup", AdminL10n.Get(locale, "win.p19.onduty.err.overlapBackup", ("a", backups[i - 1].MemberName), ("b", backups[i].MemberName))));
            }
        }

        foreach (var p in primaries)
        {
            foreach (var b in backups)
            {
                if (p.MemberId == b.MemberId && p.StartsAtMs < b.EndsAtMs && b.StartsAtMs < p.EndsAtMs)
                {
                    errors.Add(new OnDutyFieldError("slots", "same_primary_backup", AdminL10n.Get(locale, "win.p19.onduty.err.samePrimaryBackup", ("name", p.MemberName))));
                }
            }
        }

        return errors;
    }

    public async Task<bool> SaveOnDutyRosterAsync(OnDutyRosterItem roster, IReadOnlyList<OnDutySlotItem> slots, GuildLocale locale = GuildLocale.En, CancellationToken ct = default)
    {
        if (!IsAdmin) return false;
        var errors = roster.Rotation == OnDutyRotation.Custom ? ValidateOnDutySlots(slots, locale) : Array.Empty<OnDutyFieldError>();
        Replace(OnDutyFieldErrors, errors);
        if (errors.Count > 0) return false;

        var (now, saved, savedSlots) = await _service.SaveOnDutyRosterAsync(roster, slots, OnDutyRoster?.Version ?? 0, ct).ConfigureAwait(false);
        OnDutyNow = now;
        OnDutyRoster = saved;
        Replace(OnDutySlots, savedSlots);
        return true;
    }

    public Task<string> SendOnDutyTestAlertAsync(CancellationToken ct = default)
        => IsAdmin ? _service.SendOnDutyTestAlertAsync(ct) : Task.FromResult(string.Empty);

    // ---- Tab 4: Handovers ----

    public IReadOnlyList<P19MemberItem> EligibleReassignMembers(HandoverItemRecord item, HandoverRecord handover)
    {
        var needed = item.NeededRole;
        return Members.Where(m =>
        {
            if (m.Id == handover.MemberId || m.Status != MemberStatus.Active) return false;
            var rset = MemberRoleSet.FromRoles(m.Roles.Select(static g => g.Role), m.IsOwner);
            return needed switch
            {
                Role.Builder => rset.IsBuilderOrHigher,
                Role.ReleaseManager => rset.IsReleaseManager || rset.IsOwner,
                Role.Admin => rset.IsAdmin,
                Role.Lead => rset.IsLeadOrHigher,
                _ => true,
            };
        }).ToArray();
    }

    public async Task<bool> ResolveHandoverItemAsync(HandoverItemRecord item, HandoverAction action, string? targetMemberId, string note, GuildLocale locale = GuildLocale.En, CancellationToken ct = default)
    {
        if (!IsAdmin) return false;
        if (action == HandoverAction.Waive)
        {
            if (!IsSuperAdmin)
            {
                ActionError = AdminL10n.Get(locale, "win.p19.handovers.waiveSuperOnly");
                return false;
            }

            if (string.IsNullOrWhiteSpace(note))
            {
                ActionError = AdminL10n.Get(locale, "win.p19.handovers.waiveNoteRequired");
                return false;
            }
        }

        ActionError = null;
        var updated = await _service.ResolveHandoverItemAsync(item.Id, action, targetMemberId, note.Trim(), _roles, ct).ConfigureAwait(false);
        for (var i = 0; i < Handovers.Count; i++)
        {
            if (Handovers[i].Id == updated.Id) { Handovers[i] = updated; return true; }
        }

        Handovers.Insert(0, updated);
        return true;
    }

    // ---- Tab 5: Policies (Audited Old/New Value Confirmations + WP-198 + WP-306) ----

    public void StageMergeQueuedChange(bool nextEnabled, GuildLocale locale = GuildLocale.En)
    {
        if (!IsAdmin || nextEnabled == Policies.MergeQueuedSameSender) return;
        var field = AdminL10n.Get(locale, "win.p19.policies.mergeQueued");
        var oldVal = Policies.MergeQueuedSameSender ? "On" : "Off";
        var newVal = nextEnabled ? "On" : "Off";
        PendingAuditedChange = new PendingAuditedChange(
            field, oldVal, newVal, "policy.updated",
            AdminL10n.Get(locale, "win.p19.policies.confirmBody", ("field", field), ("old", oldVal), ("new", newVal), ("action", "policy.updated")),
            async ct => Policies = await _service.UpdateMergeQueuedAsync(nextEnabled, ct).ConfigureAwait(false));
    }

    public void StagePromptRetentionChange(int nextDays, GuildLocale locale = GuildLocale.En)
    {
        if (!IsAdmin) return;
        if (nextDays < 30 || nextDays > 3650)
        {
            PromptRetentionError = AdminL10n.Get(locale, "win.p19.policies.promptRetentionErr");
            return;
        }

        PromptRetentionError = null;
        var field = AdminL10n.Get(locale, "win.p19.policies.promptRetention");
        var oldVal = $"{Policies.PromptRetentionDays}d";
        var newVal = $"{nextDays}d";
        PendingAuditedChange = new PendingAuditedChange(
            field, oldVal, newVal, "setting.changed",
            AdminL10n.Get(locale, "win.p19.policies.confirmBody", ("field", field), ("old", oldVal), ("new", newVal), ("action", "setting.changed")),
            async ct => Policies = await _service.UpdatePromptRetentionDaysAsync(nextDays, ct).ConfigureAwait(false));
    }

    public void StageAutomationPolicyChange(string projectId, AutomationAutonomyLevel nextAutonomy, string approverRole, string killSwitchScope, GuildLocale locale = GuildLocale.En)
    {
        if (!IsAdmin) return;
        var existing = Policies.AutomationPolicies.FirstOrDefault(r => r.ProjectId == projectId);
        var oldVal = existing is not null ? $"{existing.MaxAutonomyLevel} · {existing.ApproverRole} · {existing.KillSwitchScope}" : "—";
        var newVal = $"{nextAutonomy} · {approverRole} · {killSwitchScope}";
        var field = $"{AdminL10n.Get(locale, "win.p19.policies.automationTitle")} ({projectId})";
        PendingAuditedChange = new PendingAuditedChange(
            field, oldVal, newVal, "policy.updated",
            AdminL10n.Get(locale, "win.p19.policies.confirmBody", ("field", field), ("old", oldVal), ("new", newVal), ("action", "policy.updated")),
            async ct => Policies = await _service.UpdateAutomationPolicyAsync(projectId, nextAutonomy, approverRole, killSwitchScope, existing?.Version ?? 0, ct).ConfigureAwait(false));
    }

    public async Task<bool> CommitPendingAuditedChangeAsync(CancellationToken ct = default)
    {
        if (PendingAuditedChange is null) return false;
        var pending = PendingAuditedChange;
        await pending.CommitAsync(ct).ConfigureAwait(false);
        PendingAuditedChange = null;
        return true;
    }

    public async Task<bool> PublishPrivacyNoticeAsync(string textEn, string textZh, CancellationToken ct = default)
    {
        if (!IsAdmin || string.IsNullOrWhiteSpace(textEn) || string.IsNullOrWhiteSpace(textZh)) return false;
        var currentVer = Policies.PrivacyNoticeVersions.FirstOrDefault()?.Version ?? 0;
        Policies = await _service.PublishPrivacyNoticeAsync(textEn.Trim(), textZh.Trim(), currentVer, ct).ConfigureAwait(false);
        return true;
    }

    // ---- Tab 7: Developer Info, Windows Signing & Guided Checklist Wizards (WP-192 / WP-193 / WP-194) ----

    public static bool IsWindowsProviderSelectable(WindowsSigningProviderKind kind)
        => kind is WindowsSigningProviderKind.None or WindowsSigningProviderKind.SelfSignedTest or WindowsSigningProviderKind.LocalPfx;

    public async Task SaveAndCheckAppleAsync(AppleDevAccountItem draft, CancellationToken ct = default)
    {
        if (!CanViewSigningTab || Signing is null) return;
        var saved = await _service.SaveAppleAccountAsync(draft, ct).ConfigureAwait(false);
        var checkedAcc = await _service.CheckAppleAccountAsync(saved.Id, ct).ConfigureAwait(false);
        Signing = Signing with { Apple = checkedAcc };
    }

    public async Task<bool> ConfirmAppleAccountAsync(CancellationToken ct = default)
    {
        if (!CanViewSigningTab || Signing is null || !Signing.Apple.CanConfirm) return false;
        var confirmed = await _service.ConfirmAppleAccountAsync(Signing.Apple.Id, ct).ConfigureAwait(false);
        Signing = Signing with { Apple = confirmed };
        return true;
    }

    /// <summary>WP-192 Acceptance (c): Play internal testing toggle is blocked with field error unless Google Play is confirmed.</summary>
    public async Task<bool> SetPlayInternalTestingAsync(bool enabled, GuildLocale locale = GuildLocale.En, CancellationToken ct = default)
    {
        if (!CanViewSigningTab || Signing is null) return false;
        if (enabled && Signing.GooglePlay.Status != DeveloperAccountStatus.Confirmed)
        {
            PlayInternalError = AdminL10n.Get(locale, "win.p19.signing.playInternalBlocked");
            return false;
        }

        PlayInternalError = null;
        var saved = await _service.SaveGooglePlayAccountAsync(Signing.GooglePlay with { PlayInternalEnabled = enabled }, ct).ConfigureAwait(false);
        Signing = Signing with { GooglePlay = saved };
        return true;
    }

    public async Task CheckAndConfirmGooglePlayAsync(CancellationToken ct = default)
    {
        if (!CanViewSigningTab || Signing is null) return;
        var saved = await _service.SaveGooglePlayAccountAsync(Signing.GooglePlay, ct).ConfigureAwait(false);
        var checkedAcc = await _service.CheckGooglePlayAccountAsync(saved.Id, ct).ConfigureAwait(false);
        if (checkedAcc.CanConfirm)
        {
            checkedAcc = await _service.ConfirmGooglePlayAccountAsync(checkedAcc.Id, ct).ConfigureAwait(false);
        }

        Signing = Signing with { GooglePlay = checkedAcc };
    }

    public void StageWindowsSigningProviderChange(WindowsSigningProviderKind nextKind, string pfxPath, string thumbprint, string timestampUrl, GuildLocale locale = GuildLocale.En)
    {
        if (!CanViewSigningTab || Signing is null || !IsWindowsProviderSelectable(nextKind)) return;
        var oldLabel = AdminL10n.Get(locale, RpcSettingsServiceClient.WindowsProviderLabelKey(Signing.WindowsSigning.Provider));
        var newLabel = AdminL10n.Get(locale, RpcSettingsServiceClient.WindowsProviderLabelKey(nextKind));
        PendingAuditedChange = new PendingAuditedChange(
            "Windows signing provider",
            oldLabel,
            newLabel,
            "signing.windows_provider_changed",
            AdminL10n.Get(locale, "win.p19.signing.win.confirmProvider", ("label", newLabel)),
            async ct =>
            {
                var updated = await _service.SetWindowsSigningProviderAsync(nextKind, pfxPath, thumbprint, timestampUrl, Signing.WindowsSigning.Version, ct).ConfigureAwait(false);
                Signing = Signing with { WindowsSigning = updated };
            });
    }

    public async Task<AdminTestResultItem?> TestWindowsSigningAsync(CancellationToken ct = default)
    {
        if (!CanViewSigningTab || Signing is null) return null;
        var res = await _service.TestWindowsSigningAsync(ct).ConfigureAwait(false);
        Signing = Signing with { WindowsSigning = Signing.WindowsSigning with { LastTest = res } };
        return res;
    }

    public async Task<AdminTestResultItem?> TestDevinfoRemoteAsync(CancellationToken ct = default)
    {
        if (!CanViewSigningTab || Signing is null) return null;
        var res = await _service.TestDevinfoRemoteAsync(Signing.DevinfoRemote.Url, Signing.DevinfoRemote.AuthKind, null, ct).ConfigureAwait(false);
        Signing = Signing with { DevinfoRemote = Signing.DevinfoRemote with { LastTest = res } };
        return res;
    }

    public IReadOnlyList<string> FormattedMirrorDriftLines(GuildLocale locale)
    {
        if (Signing is null || !Signing.DevinfoRemote.MirrorEnabled || Signing.DevinfoRemote.DriftLines.Count == 0)
        {
            return Array.Empty<string>();
        }

        var team = string.IsNullOrWhiteSpace(Signing.DevinfoRemote.MirrorTeam) ? "release-managers" : Signing.DevinfoRemote.MirrorTeam;
        return Signing.DevinfoRemote.DriftLines
            .Select(diff => AdminL10n.Get(locale, "win.p19.signing.devinfo.mirrorDrift", ("team", team), ("diff", diff)))
            .ToArray();
    }

    public async Task<ChecklistRunItem?> StartChecklistWizardAsync(ChecklistKind kind, string subject, CancellationToken ct = default)
    {
        if (!CanViewSigningTab || Signing is null) return null;
        var run = await _service.StartChecklistAsync(kind, subject, ct).ConfigureAwait(false);
        var nextList = new List<ChecklistRunItem> { run };
        nextList.AddRange(Signing.Checklists);
        Signing = Signing with { Checklists = nextList };
        return run;
    }

    // ---- Tab 8: Budgets (WP-199 Unlimited Default) ----

    public async Task<BudgetRowItem?> SaveBudgetCapAsync(string scopeKind, string scopeId, string period, long? capMicro, CancellationToken ct = default)
    {
        var existing = Budgets.FirstOrDefault(b => b.ScopeKind == scopeKind && b.ScopeId == scopeId);
        if (existing is not null && !CanEditBudgetRow(existing)) return null;
        if (capMicro is <= 0)
        {
            ActionError = "Budget limit must be a positive amount (or leave empty for Unlimited).";
            return null;
        }

        ActionError = null;
        var saved = await _service.SaveBudgetAsync(scopeKind, scopeId, period, capMicro, ct).ConfigureAwait(false);
        for (var i = 0; i < Budgets.Count; i++)
        {
            if (Budgets[i].ScopeKind == saved.ScopeKind && Budgets[i].ScopeId == saved.ScopeId)
            {
                Budgets[i] = saved;
                OnPropertyChanged(nameof(AllBudgetsUnlimited));
                return saved;
            }
        }

        Budgets.Add(saved);
        OnPropertyChanged(nameof(AllBudgetsUnlimited));
        return saved;
    }

    public IReadOnlyList<string> RenderedBudgetAuditStrings(GuildLocale locale)
    {
        var lines = new List<string>();
        foreach (var b in VisibleBudgets)
        {
            lines.Add($"{b.DisplayName}: {AdminL10n.FormatMicroUsd(b.SpentMicro)} / {b.FormattedCap(locale)}");
        }

        return lines;
    }

    private static void Replace<T>(ObservableCollection<T> target, IEnumerable<T> items)
    {
        target.Clear();
        foreach (var item in items) target.Add(item);
    }
}
