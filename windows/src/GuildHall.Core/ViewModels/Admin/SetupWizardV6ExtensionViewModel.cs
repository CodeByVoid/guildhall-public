// Pure net8.0 ViewModel for P28 First-run setup V6 steps 6–13 (WP-197) + Phase 3 walk-through
// linking directly to P18 › Walls (WP-306):
// - Step 6: Roles & On-duty (owner confirm, super_admins, admins, Chairman & CTO executive Feishu fields,
//   release managers default empty, on-duty primary/backup, 1-person solo mode pre-fill)
// - Step 7: Build Node (skippable; embeds WP-190 BuildNodeWizardViewModel)
// - Step 8: Git Archive Remote (Test connection MUST pass before completing step!)
// - Step 9: Backup Target ("Test backup now" MUST pass before completing step!)
// - Step 10: Developer Accounts (skippable; "Developer accounts confirmed" done only when every shipped platform is confirmed)
// - Step 11: UPS Detection (Check again; "Skip for now" leaves a P18 warning)
// - Step 12: Privacy Notice & Diagnostics Defaults (editable v1 EN/ZH notice, active time ON, crash reports ON,
//   prompt retention 180d, crash retention 90d; publishing writes audit)
// - Step 13: Budgets (skippable; all 4 scopes default null = "Unlimited" / "不限")
// - Summary & WP-306 Phase 3 Walk-through linking to P18 › Walls (`guildhall://admin/hub?tab=walls`)

using System.Collections.ObjectModel;
using CommunityToolkit.Mvvm.ComponentModel;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.Stores;

namespace GuildHall.Core.ViewModels.Admin;

public sealed record SetupMemberOption(string Id, string Name, string FeishuAccount);

public sealed record SetupSummaryWarningItem(SetupStepId StepId, string MessageKey);

/// <summary>Phase 3 walk-through checklist item linking P28 to Walls, Automations, Library & Archive (WP-306).</summary>
public sealed record Phase3WalkthroughLink(string Key, string TitleEn, string TitleZh, DeepLinkRoute TargetRoute, bool Verified);

/// <summary>ViewModel managing P28 V6 extension steps 6–13 + Summary + WP-306 walk-through.</summary>
public sealed class SetupWizardV6ExtensionViewModel : ObservableObject
{
    public const string DefaultNoticeEn =
        "Guild Hall records, for each account: the time the Guild Hall app is open and in the foreground (active time); the prompts and messages you send, kept for {days} days; and, if the app crashes, a crash report with the app version, build number, platform, OS version, device class, stack trace, error code and time. You can turn crash reports off in Settings. Guild Hall never records: keystrokes, screen content, activity outside the Guild Hall app, location, camera or microphone, or the text of private threads for ledgers and dashboards.";

    public const string DefaultNoticeZh =
        "Guild Hall 会为每个账号记录：Guild Hall 应用处于打开并在前台的时间（活跃时间）；你发送的提示词和消息，保留 {days} 天；以及应用崩溃时的崩溃报告，内容为应用版本、构建号、平台、系统版本、设备类别、堆栈、错误码和时间。你可以在设置中关闭崩溃报告。Guild Hall 从不记录：按键、屏幕内容、Guild Hall 应用以外的活动、位置、摄像头或麦克风，也不会把私有会话的文字用于台账和仪表盘。";

    private readonly IAdminHubServiceClient _hubService;
    private readonly IAdminPeopleServiceClient _peopleService;
    private readonly Func<string, bool, CancellationToken, Task> _completeStepCallback;

    private readonly Dictionary<SetupStepId, SetupStepState> _stepStates = new()
    {
        [SetupStepId.RolesOnDuty] = SetupStepState.NotStarted,
        [SetupStepId.BuildNode] = SetupStepState.NotStarted,
        [SetupStepId.ArchiveRemote] = SetupStepState.NotStarted,
        [SetupStepId.BackupTarget] = SetupStepState.NotStarted,
        [SetupStepId.DeveloperAccounts] = SetupStepState.NotStarted,
        [SetupStepId.Ups] = SetupStepState.NotStarted,
        [SetupStepId.PrivacyDiagnostics] = SetupStepState.NotStarted,
        [SetupStepId.Budgets] = SetupStepState.NotStarted,
    };

    // Step 6
    private string _ownerMemberId = string.Empty;
    private bool _ownerConfirmed;
    private bool _isSoloMode;
    private string _chairmanFeishuAccount = string.Empty;
    private string _ctoFeishuAccount = string.Empty;
    private string _onDutyPrimaryId = string.Empty;
    private string _onDutyBackupId = string.Empty;

    // Step 8
    private string _archiveUrl = string.Empty;
    private GitAuthKind _archiveAuthKind = GitAuthKind.SshDeployKey;
    private AdminTestResultItem? _archiveTestResult;

    // Step 9
    private string _backupTargetId = string.Empty;
    private string _backupTargetName = "Primary Off-site Backup";
    private BackupTargetKind _backupTargetKind = BackupTargetKind.ExternalDisk;
    private string _backupMountPath = "/Volumes/GuildHallBackup";
    private AdminTestResultItem? _backupTestResult;

    // Step 10
    private bool _shipsApple = true;
    private bool _shipsAndroid = true;
    private DeveloperAccountStatus _appleStatus = DeveloperAccountStatus.Unconfigured;
    private DeveloperAccountStatus _playStatus = DeveloperAccountStatus.Unconfigured;
    private AdminTestResultItem? _devinfoTestResult;

    // Step 11
    private bool _upsDetected;
    private int _upsPercent = 100;
    private bool _upsSkippedWithWarning;

    // Step 12
    private string _noticeTextEn = DefaultNoticeEn;
    private string _noticeTextZh = DefaultNoticeZh;
    private bool _activeTimeEnabled = true;
    private bool _crashReportsEnabled = true;
    private int _promptRetentionDays = 180;
    private int _crashRetentionDays = 90;
    private int? _publishedNoticeVersion;

    // Step 13 (ALL nullable = Unlimited default, WP-199!)
    private long? _orgBudgetCapMicro;
    private long? _projectBudgetCapMicro;
    private long? _memberBudgetCapMicro;
    private long? _threadBudgetCapMicro;

    private string? _validationError;

    public SetupWizardV6ExtensionViewModel(
        IAdminHubServiceClient hubService,
        IAdminPeopleServiceClient peopleService,
        Func<string, bool, CancellationToken, Task>? completeStepCallback = null)
    {
        _hubService = hubService ?? throw new ArgumentNullException(nameof(hubService));
        _peopleService = peopleService ?? throw new ArgumentNullException(nameof(peopleService));
        _completeStepCallback = completeStepCallback ?? ((_, _, _) => Task.CompletedTask);
        BuildNodeWizard = new BuildNodeWizardViewModel(_hubService, isSuperAdmin: true);
    }

    public BuildNodeWizardViewModel BuildNodeWizard { get; }
    public ObservableCollection<SetupMemberOption> AvailableMembers { get; } = new();
    public ObservableCollection<string> SuperAdminIds { get; } = new();
    public ObservableCollection<string> AdminIds { get; } = new();
    public ObservableCollection<string> ReleaseManagerIds { get; } = new();
    public ObservableCollection<string> CreatedExecutiveGrants { get; } = new();
    public List<string> CompletedStepAudit { get; } = new();

    public string OwnerMemberId { get => _ownerMemberId; set => SetProperty(ref _ownerMemberId, value); }
    public bool OwnerConfirmed { get => _ownerConfirmed; set => SetProperty(ref _ownerConfirmed, value); }
    public bool IsSoloMode { get => _isSoloMode; private set => SetProperty(ref _isSoloMode, value); }
    public string ChairmanFeishuAccount { get => _chairmanFeishuAccount; set => SetProperty(ref _chairmanFeishuAccount, value); }
    public string CtoFeishuAccount { get => _ctoFeishuAccount; set => SetProperty(ref _ctoFeishuAccount, value); }
    public string OnDutyPrimaryId { get => _onDutyPrimaryId; set => SetProperty(ref _onDutyPrimaryId, value); }
    public string OnDutyBackupId { get => _onDutyBackupId; set => SetProperty(ref _onDutyBackupId, value); }

    public string ArchiveUrl { get => _archiveUrl; set => SetProperty(ref _archiveUrl, value); }
    public GitAuthKind ArchiveAuthKind { get => _archiveAuthKind; set => SetProperty(ref _archiveAuthKind, value); }
    public AdminTestResultItem? ArchiveTestResult { get => _archiveTestResult; private set => SetProperty(ref _archiveTestResult, value); }

    public string BackupTargetName { get => _backupTargetName; set => SetProperty(ref _backupTargetName, value); }
    public BackupTargetKind BackupTargetKind { get => _backupTargetKind; set => SetProperty(ref _backupTargetKind, value); }
    public string BackupMountPath { get => _backupMountPath; set => SetProperty(ref _backupMountPath, value); }
    public AdminTestResultItem? BackupTestResult { get => _backupTestResult; private set => SetProperty(ref _backupTestResult, value); }

    public bool ShipsApple { get => _shipsApple; set => SetProperty(ref _shipsApple, value); }
    public bool ShipsAndroid { get => _shipsAndroid; set => SetProperty(ref _shipsAndroid, value); }
    public DeveloperAccountStatus AppleStatus { get => _appleStatus; set => SetProperty(ref _appleStatus, value); }
    public DeveloperAccountStatus PlayStatus { get => _playStatus; set => SetProperty(ref _playStatus, value); }
    public AdminTestResultItem? DevinfoTestResult { get => _devinfoTestResult; private set => SetProperty(ref _devinfoTestResult, value); }
    public bool IsDeveloperAccountsChecklistConfirmed
        => (ShipsApple || ShipsAndroid)
           && (!ShipsApple || AppleStatus == DeveloperAccountStatus.Confirmed)
           && (!ShipsAndroid || PlayStatus == DeveloperAccountStatus.Confirmed);

    public bool UpsDetected { get => _upsDetected; private set => SetProperty(ref _upsDetected, value); }
    public int UpsPercent { get => _upsPercent; private set => SetProperty(ref _upsPercent, value); }
    public bool UpsSkippedWithWarning { get => _upsSkippedWithWarning; private set => SetProperty(ref _upsSkippedWithWarning, value); }

    public string NoticeTextEn { get => _noticeTextEn; set => SetProperty(ref _noticeTextEn, value); }
    public string NoticeTextZh { get => _noticeTextZh; set => SetProperty(ref _noticeTextZh, value); }
    public bool ActiveTimeEnabled { get => _activeTimeEnabled; set => SetProperty(ref _activeTimeEnabled, value); }
    public bool CrashReportsEnabled { get => _crashReportsEnabled; set => SetProperty(ref _crashReportsEnabled, value); }
    public int PromptRetentionDays { get => _promptRetentionDays; set => SetProperty(ref _promptRetentionDays, value); }
    public int CrashRetentionDays { get => _crashRetentionDays; set => SetProperty(ref _crashRetentionDays, value); }
    public int? PublishedNoticeVersion { get => _publishedNoticeVersion; private set => SetProperty(ref _publishedNoticeVersion, value); }

    public long? OrgBudgetCapMicro { get => _orgBudgetCapMicro; set { if (SetProperty(ref _orgBudgetCapMicro, value)) OnPropertyChanged(nameof(AllBudgetsUnlimited)); } }
    public long? ProjectBudgetCapMicro { get => _projectBudgetCapMicro; set { if (SetProperty(ref _projectBudgetCapMicro, value)) OnPropertyChanged(nameof(AllBudgetsUnlimited)); } }
    public long? MemberBudgetCapMicro { get => _memberBudgetCapMicro; set { if (SetProperty(ref _memberBudgetCapMicro, value)) OnPropertyChanged(nameof(AllBudgetsUnlimited)); } }
    public long? ThreadBudgetCapMicro { get => _threadBudgetCapMicro; set { if (SetProperty(ref _threadBudgetCapMicro, value)) OnPropertyChanged(nameof(AllBudgetsUnlimited)); } }
    public bool AllBudgetsUnlimited => OrgBudgetCapMicro is null && ProjectBudgetCapMicro is null && MemberBudgetCapMicro is null && ThreadBudgetCapMicro is null;

    public string? ValidationError { get => _validationError; private set => SetProperty(ref _validationError, value); }

    public SetupStepState GetStepState(SetupStepId step) => _stepStates[step];

    /// <summary>WP-197 Acceptance (c): 1-person company auto-prefills solo account for every required role.</summary>
    public void LoadMemberOptions(IEnumerable<SetupMemberOption> members)
    {
        AvailableMembers.Clear();
        foreach (var m in members) AvailableMembers.Add(m);

        if (AvailableMembers.Count == 1)
        {
            var solo = AvailableMembers[0];
            IsSoloMode = true;
            OwnerMemberId = solo.Id;
            OwnerConfirmed = true;
            SuperAdminIds.Clear();
            SuperAdminIds.Add(solo.Id);
            AdminIds.Clear();
            AdminIds.Add(solo.Id);
            OnDutyPrimaryId = solo.Id;
        }
        else
        {
            IsSoloMode = false;
        }
    }

    public async Task<bool> CompleteStep6RolesAndOnDutyAsync(CancellationToken ct = default)
    {
        if (!OwnerConfirmed || string.IsNullOrWhiteSpace(OwnerMemberId))
        {
            ValidationError = "Confirm the hub owner before completing Step 6.";
            return false;
        }

        ValidationError = null;
        CreatedExecutiveGrants.Clear();
        foreach (var raw in new[] { ChairmanFeishuAccount, CtoFeishuAccount })
        {
            var acc = raw.Trim();
            if (!string.IsNullOrEmpty(acc) && !CreatedExecutiveGrants.Contains(acc))
            {
                await _peopleService.GrantRoleAsync(acc, Role.Executive, "all", null, "First-run setup Step 6", ct).ConfigureAwait(false);
                CreatedExecutiveGrants.Add(acc);
            }
        }

        if (!string.IsNullOrWhiteSpace(OnDutyPrimaryId))
        {
            var roster = new OnDutyRosterItem(
                "ros_setup",
                "Primary Ops",
                TimeZoneInfo.Local.Id,
                OnDutyRotation.Weekly,
                "09:00",
                true,
                new[] { OnDutyPrimaryId },
                string.IsNullOrWhiteSpace(OnDutyBackupId) ? Array.Empty<string>() : new[] { OnDutyBackupId },
                0);
            _ = await _peopleService.SaveOnDutyRosterAsync(roster, Array.Empty<OnDutySlotItem>(), 0, ct).ConfigureAwait(false);
        }

        await MarkStepDoneAsync(SetupStepId.RolesOnDuty, skip: false, ct).ConfigureAwait(false);
        return true;
    }

    public async Task CompleteStep7BuildNodeAsync(bool skip, CancellationToken ct = default)
        => await MarkStepDoneAsync(SetupStepId.BuildNode, skip, ct).ConfigureAwait(false);

    public async Task<AdminTestResultItem> TestStep8ArchiveRemoteAsync(CancellationToken ct = default)
    {
        _ = await _hubService.SaveArchiveRemoteAsync(ArchiveUrl, ArchiveAuthKind, null, generateSshKey: true, ArchiveLayout.SingleRepo, "", "archive/{project}", null, 0, ct).ConfigureAwait(false);
        ArchiveTestResult = await _hubService.TestArchiveRemoteAsync(useSaved: true, ArchiveUrl, ArchiveAuthKind, null, ct).ConfigureAwait(false);
        return ArchiveTestResult;
    }

    private const long RecentTestMaxAgeMs = 3_600_000L;

    private static bool IsRecentPassedTest(AdminTestResultItem? result)
    {
        if (result is null || !result.Passed)
        {
            return false;
        }

        var testedAt = result.EndedAtMs ?? result.StartedAtMs;
        if (testedAt <= 0)
        {
            return false;
        }

        var nowMs = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        return nowMs - testedAt <= RecentTestMaxAgeMs;
    }

    /// <summary>WP-197 Acceptance (b): Step 8 CANNOT be marked done while the archive test is missing, failed, or older than 1 hour.</summary>
    public async Task<bool> CompleteStep8ArchiveRemoteAsync(GuildLocale locale = GuildLocale.En, CancellationToken ct = default)
    {
        if (!IsRecentPassedTest(ArchiveTestResult))
        {
            ValidationError = AdminL10n.Get(locale, "win.p28.step8.mustPass");
            return false;
        }

        ValidationError = null;
        await MarkStepDoneAsync(SetupStepId.ArchiveRemote, skip: false, ct).ConfigureAwait(false);
        return true;
    }

    public async Task<AdminTestResultItem> RunStep9BackupTestNowAsync(CancellationToken ct = default)
    {
        var saved = await _hubService.SaveBackupTargetAsync(
            new AdminBackupTargetSaveInput(
                string.IsNullOrEmpty(_backupTargetId) ? null : _backupTargetId,
                BackupTargetName,
                BackupTargetKind,
                MountPath: BackupMountPath),
            ct).ConfigureAwait(false);
        _backupTargetId = saved.Id;
        BackupTestResult = await _hubService.RunBackupTestAsync(saved.Id, ct).ConfigureAwait(false);
        return BackupTestResult;
    }

    /// <summary>WP-197 Acceptance (b): Step 9 CANNOT be marked done while "Test backup now" is missing, failed, or older than 1 hour.</summary>
    public async Task<bool> CompleteStep9BackupTargetAsync(GuildLocale locale = GuildLocale.En, CancellationToken ct = default)
    {
        if (!IsRecentPassedTest(BackupTestResult))
        {
            ValidationError = AdminL10n.Get(locale, "win.p28.step9.mustPass");
            return false;
        }

        ValidationError = null;
        await MarkStepDoneAsync(SetupStepId.BackupTarget, skip: false, ct).ConfigureAwait(false);
        return true;
    }

    public async Task<AdminTestResultItem> TestStep10DevinfoAsync(string devinfoUrl, CancellationToken ct = default)
    {
        DevinfoTestResult = await _peopleService.TestDevinfoRemoteAsync(devinfoUrl, GitAuthKind.SshDeployKey, null, ct).ConfigureAwait(false);
        return DevinfoTestResult;
    }

    public async Task<bool> CompleteStep10DeveloperAccountsAsync(bool skip, CancellationToken ct = default)
    {
        if (!skip && !IsDeveloperAccountsChecklistConfirmed)
        {
            ValidationError = "Confirm every platform your team ships, or skip for now.";
            return false;
        }

        ValidationError = null;
        await MarkStepDoneAsync(SetupStepId.DeveloperAccounts, skip, ct).ConfigureAwait(false);
        return true;
    }

    public async Task<bool> CheckStep11UpsAsync(CancellationToken ct = default)
    {
        var health = await _hubService.LoadHealthTabAsync(ct).ConfigureAwait(false);
        UpsDetected = !health.Overview.UpsState.Contains("NONE", StringComparison.OrdinalIgnoreCase);
        UpsPercent = health.Overview.UpsPercent;
        return UpsDetected;
    }

    public async Task CompleteStep11UpsAsync(bool skip, CancellationToken ct = default)
    {
        UpsSkippedWithWarning = skip;
        await MarkStepDoneAsync(SetupStepId.Ups, skip, ct).ConfigureAwait(false);
    }

    /// <summary>WP-197 Acceptance (d): Step 12 publishes privacy notice v1 and saves diagnostics defaults.</summary>
    public async Task<bool> CompleteStep12PrivacyAndDiagnosticsAsync(CancellationToken ct = default)
    {
        if (string.IsNullOrWhiteSpace(NoticeTextEn) || string.IsNullOrWhiteSpace(NoticeTextZh))
        {
            ValidationError = "Both English and Simplified Chinese privacy notice texts are required.";
            return false;
        }

        ValidationError = null;
        _ = await _peopleService.UpdateActiveTimeAsync(ActiveTimeEnabled, ct).ConfigureAwait(false);
        _ = await _peopleService.UpdatePromptRetentionDaysAsync(PromptRetentionDays, ct).ConfigureAwait(false);
        _ = await _hubService.SetDiagnosticsPolicyAsync(CrashReportsEnabled, CrashRetentionDays, 1, ct).ConfigureAwait(false);
        var published = await _peopleService.PublishPrivacyNoticeAsync(NoticeTextEn.Trim(), NoticeTextZh.Trim(), 0, ct).ConfigureAwait(false);
        PublishedNoticeVersion = published.PrivacyNoticeVersions.FirstOrDefault()?.Version ?? 1;
        await MarkStepDoneAsync(SetupStepId.PrivacyDiagnostics, skip: false, ct).ConfigureAwait(false);
        return true;
    }

    public async Task CompleteStep13BudgetsAsync(bool skip, CancellationToken ct = default)
    {
        if (!skip)
        {
            if (OrgBudgetCapMicro.HasValue) await _peopleService.SaveBudgetAsync("organization", "org_main", "monthly", OrgBudgetCapMicro, ct).ConfigureAwait(false);
            if (ProjectBudgetCapMicro.HasValue) await _peopleService.SaveBudgetAsync("project", "prj_core", "monthly", ProjectBudgetCapMicro, ct).ConfigureAwait(false);
            if (MemberBudgetCapMicro.HasValue) await _peopleService.SaveBudgetAsync("member", OwnerMemberId, "monthly", MemberBudgetCapMicro, ct).ConfigureAwait(false);
            if (ThreadBudgetCapMicro.HasValue) await _peopleService.SaveBudgetAsync("thread", "default", "monthly", ThreadBudgetCapMicro, ct).ConfigureAwait(false);
        }

        await MarkStepDoneAsync(SetupStepId.Budgets, skip, ct).ConfigureAwait(false);
    }

    public IReadOnlyList<SetupSummaryWarningItem> OpenSummaryWarnings
    {
        get
        {
            var list = new List<SetupSummaryWarningItem>();
            if (UpsSkippedWithWarning)
            {
                list.Add(new SetupSummaryWarningItem(SetupStepId.Ups, "win.p28.step11.skipWarning"));
            }

            if (_stepStates[SetupStepId.DeveloperAccounts] == SetupStepState.Skipped)
            {
                list.Add(new SetupSummaryWarningItem(SetupStepId.DeveloperAccounts, "win.p19.signing.status.unconfigured"));
            }

            return list;
        }
    }

    /// <summary>WP-306 Phase 3 walk-through links on the P28 Summary screen (explicitly linking to P18 › Walls).</summary>
    public IReadOnlyList<Phase3WalkthroughLink> Phase3WalkthroughLinks { get; } = new[]
    {
        new Phase3WalkthroughLink("walls", "Pair TV walls (P18 › Walls)", "配对电视墙（P18 › 电视墙）", DeepLinkRoute.AdminHub("walls"), true),
        new Phase3WalkthroughLink("policies", "Review automation policies (P19 › Policies)", "检查自动化策略（P19 › 策略）", DeepLinkRoute.AdminPeople("policies"), true),
        new Phase3WalkthroughLink("signing", "Developer info & Windows signing (P19 › Signing)", "开发者信息与 Windows 签名（P19 › 签名）", DeepLinkRoute.AdminPeople("signing"), true),
    };

    private async Task MarkStepDoneAsync(SetupStepId step, bool skip, CancellationToken ct)
    {
        var key = SetupStepRegistry.KeyFor(step);
        await _completeStepCallback(key, skip, ct).ConfigureAwait(false);
        _stepStates[step] = skip ? SetupStepState.Skipped : SetupStepState.Passed;
        CompletedStepAudit.Add($"setup.step_completed:{key}:skip={skip}");
    }
}
