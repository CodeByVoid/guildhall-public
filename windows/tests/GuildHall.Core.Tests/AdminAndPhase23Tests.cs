// Comprehensive xUnit test suite for WP-156 (V6 Admin P17-P20, P28 steps 6-13, WP-184..199, WP-320),
// WP-221 (Phase 2 P14, P15, P23, P24, P25), WP-306 (Phase 3 P10, P11+P8, P13+P12, P26+P6, P19 policies, P27/P28),
// and WP-157 (MSIX packaging & .appinstaller XML template & WindowsSigner provider gating).

using System.Text;
using System.Xml.Linq;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.Stores;
using GuildHall.Core.ViewModels.Admin;
using GuildHall.Core.ViewModels.Phase2;
using GuildHall.Core.ViewModels.Phase3;
using Xunit;

namespace GuildHall.Core.Tests;

public sealed class AdminAndPhase23Tests
{
    private static string FindRepoRoot()
    {
        var dir = new DirectoryInfo(AppContext.BaseDirectory);
        while (dir is not null)
        {
            if (File.Exists(Path.Combine(dir.FullName, "AGENTS.md")) &&
                Directory.Exists(Path.Combine(dir.FullName, "windows", "packaging")))
            {
                return dir.FullName;
            }

            dir = dir.Parent;
        }

        throw new DirectoryNotFoundException("Could not locate Guild Hall repository root from test base directory.");
    }

    // ========================================================================
    // 1. P17 Settings (WP-156 + WP-185 + WP-186 + WP-192/193)
    // ========================================================================

    [Fact]
    public async Task P17Settings_SigningCardRoleGate_AndPrivacyDiagnosticsLifecycle()
    {
        var devSvc = new FakeSettingsServiceClient();
        var devVm = new SettingsViewModel(devSvc, MemberRoleSet.MemberOnlyPreset());
        await devVm.LoadAsync();
        Assert.False(devVm.ShouldShowSigningCard);

        var rmSvc = new FakeSettingsServiceClient();
        var rmVm = new SettingsViewModel(rmSvc, MemberRoleSet.ReleaseManagerPreset());
        await rmVm.LoadAsync();
        Assert.True(rmVm.ShouldShowSigningCard);
        Assert.Equal("Unsigned", rmVm.WindowsSigningLabel(GuildLocale.En));
        Assert.Equal("未签名", rmVm.WindowsSigningLabel(GuildLocale.ZhHans));

        // Crash reporting default ON, opt-out persists, admin-off disables toggle.
        Assert.True(rmVm.EffectiveCrashReportsEnabled);
        await rmVm.SetMyCrashReportingAsync(false);
        Assert.False(rmVm.EffectiveCrashReportsEnabled);
        rmVm.ApplyLivePrivacyUpdate(promptRetentionDays: 365, activeTimeEnabled: false, adminCrashEnabled: false);
        Assert.False(rmVm.AdminCrashReportsEnabled);
        Assert.False(rmVm.EffectiveCrashReportsEnabled);
        Assert.Equal(365, rmVm.WhatIsRecordedSnapshot.PromptRetentionDays);
        Assert.False(rmVm.WhatIsRecordedSnapshot.ActiveTimeEnabled);

        // My diagnostics per-row delete & Delete all confirmation text + delete count.
        Assert.True(rmVm.Diagnostics.Count >= 2);
        var initialCount = rmVm.Diagnostics.Count;
        var confirmEn = rmVm.DeleteAllConfirmationText(GuildLocale.En);
        var confirmZh = rmVm.DeleteAllConfirmationText(GuildLocale.ZhHans);
        Assert.Contains(initialCount.ToString(), confirmEn, StringComparison.Ordinal);
        Assert.Contains(initialCount.ToString(), confirmZh, StringComparison.Ordinal);

        await rmVm.DeleteDiagnosticAsync(rmVm.Diagnostics[0].Id);
        Assert.Equal(initialCount - 1, rmVm.Diagnostics.Count);
        var deletedRest = await rmVm.ConfirmDeleteAllDiagnosticsAsync();
        Assert.Equal(initialCount - 1, deletedRest);
        Assert.Empty(rmVm.Diagnostics);
    }

    // ========================================================================
    // 2. P18 Admin · Hub & Operations (WP-156, WP-186–191, WP-320)
    // ========================================================================

    [Fact]
    public async Task P18AdminHub_FiveTabs_StatusStripNeutral8Gb_CtrlFSearch_AndFourStates()
    {
        var svc = new FakeAdminHubServiceClient();
        var vm = new AdminHubViewModel(svc, MemberRoleSet.SuperAdminPreset(), "mem_test_remember");
        Assert.Equal(
            new[]
            {
                AdminHubTab.Health,
                AdminHubTab.Queue,
                AdminHubTab.Storage,
                AdminHubTab.Walls,
                AdminHubTab.Diagnostics,
            },
            AdminHubViewModel.CanonicalTabOrder);

        // Per-member remembered tab
        vm.SelectedTab = AdminHubTab.Walls;
        Assert.Equal(AdminHubTab.Walls, AdminHubViewModel.RememberedTabFor("mem_test_remember"));

        await vm.LoadTabAsync(AdminHubTab.Health, GuildLocale.En);
        var stripEn = vm.BuildStatusStrip(GuildLocale.En);
        var stripZh = vm.BuildStatusStrip(GuildLocale.ZhHans);
        Assert.Equal(StatusChipTone.Neutral, stripEn.ProfileTone);
        Assert.Equal("8 GB baseline", stripEn.ProfileLabel);
        Assert.Equal("8 GB 基准", stripZh.ProfileLabel);

        // Missing on-duty roster warning chip
        svc.Overview = svc.Overview with { OnDutyPrimaryName = "", OnDutyRosterConfigured = false };
        await vm.LoadTabAsync(AdminHubTab.Health, GuildLocale.En);
        var noRosterStrip = vm.BuildStatusStrip(GuildLocale.En);
        Assert.True(noRosterStrip.OnDutyMissingRoster);
        Assert.Equal("No on-duty roster", noRosterStrip.OnDutyLabel);

        // Alert inbox Ack / Assign / Resolve + audit
        var alertId = vm.Alerts[0].Id;
        await vm.AcknowledgeAlertAsync(alertId, "investigating");
        await vm.AssignAlertAsync(alertId, "mem_mei", "take over");
        await vm.ResolveAlertAsync(alertId, "disk freed");
        Assert.Contains(svc.AuditTrail, static a => a.Contains("alert.resolved", StringComparison.Ordinal));

        // Ctrl+F search across loaded + unloaded tabs shows "still loading" on unloaded tabs and jumps on Enter
        vm.SearchQuery = "win-builder";
        var groups = vm.SearchAcrossTabs();
        Assert.Contains(groups, static g => g.Tab == AdminHubTab.Health && g.Items.Count > 0);
        Assert.Contains(groups, static g => g.IsStillLoading);
        var jumped = vm.JumpToFirstSearchResult();
        Assert.NotNull(jumped);
        Assert.Equal(jumped!.Tab, vm.SelectedTab);

        // 4 states: Error recovery & Read-only for non-admin
        svc.UnavailableTabs.Add(AdminHubTab.Diagnostics);
        await vm.LoadTabAsync(AdminHubTab.Diagnostics, GuildLocale.En);
        Assert.True(vm.GetTabState(AdminHubTab.Diagnostics).IsError);
        svc.UnavailableTabs.Remove(AdminHubTab.Diagnostics);
        await vm.LoadTabAsync(AdminHubTab.Diagnostics, GuildLocale.En);
        Assert.Equal(AdminTabLoadStatus.Loaded, vm.GetTabState(AdminHubTab.Diagnostics).Status);

        var roVm = new AdminHubViewModel(svc, MemberRoleSet.MemberOnlyPreset(), "mem_ro");
        Assert.True(roVm.IsReadOnly);
    }

    [Fact]
    public async Task P18WP188_ExclusiveWindowValidation_DerivedJobs_BackupOverlap_AndZeroHardcodedDefaults()
    {
        // Invalid > 8 hours (00:00–09:00)
        var tooLong = new ExclusiveWindowConfig(true, "00:00", "09:00", new[] { "mon", "tue" }, "hub_local", "Asia/Shanghai");
        var tooLongVal = ExclusiveWindowLogic.Validate(tooLong);
        Assert.False(tooLongVal.IsValid);
        Assert.Equal("win.window.err.length", tooLongVal.ErrorKey);

        // Crosses midnight (22:00–02:00) -> derived cleanup1 23:30, cleanup2 00:30, drill 02:30
        var midnight = new ExclusiveWindowConfig(true, "22:00", "02:00", ExclusiveWindowLogic.CanonicalDays, "hub_local", "Asia/Shanghai");
        var midVal = ExclusiveWindowLogic.Validate(midnight);
        Assert.True(midVal.IsValid);
        Assert.Equal("23:30", midVal.DerivedCleanup1);
        Assert.Equal("00:30", midVal.DerivedCleanup2);
        Assert.Equal("02:30", midVal.DerivedRestoreDrill);
        Assert.False(midVal.OverlapsWeeklyBackup);

        // Overlaps Sunday 03:10 weekly backup
        var overlap = new ExclusiveWindowConfig(true, "02:00", "04:00", new[] { "sun" }, "hub_local", "Asia/Shanghai");
        var overlapVal = ExclusiveWindowLogic.Validate(overlap);
        Assert.True(overlapVal.IsValid);
        Assert.True(overlapVal.OverlapsWeeklyBackup);

        // Heavy node present -> "Not needed now" notice
        var svc = new FakeAdminHubServiceClient();
        var vm = new AdminHubViewModel(svc, MemberRoleSet.SuperAdminPreset(), "mem_win");
        await vm.LoadTabAsync(AdminHubTab.Queue, GuildLocale.En);
        Assert.NotNull(vm.ExclusiveWindowNotNeededTarget(GuildLocale.En));

        // Save custom window 22:00–02:00 and confirm ZERO hardcoded "01:00" or "05:00" in all rendered strings!
        vm.ExclusiveWindowDraft = midnight;
        Assert.True(await vm.SaveExclusiveWindowAsync(GuildLocale.En));
        var rendered = vm.ExclusiveWindowRenderedStrings(GuildLocale.En)
            .Concat(vm.ExclusiveWindowRenderedStrings(GuildLocale.ZhHans))
            .ToArray();
        Assert.DoesNotContain(rendered, static s => s.Contains("01:00", StringComparison.Ordinal) || s.Contains("05:00", StringComparison.Ordinal));
        Assert.Contains(rendered, static s => s.Contains("22:00", StringComparison.Ordinal) && s.Contains("02:00", StringComparison.Ordinal));
    }

    [Fact]
    public async Task P18WP189_190_191_186_StorageNodesCloudRunnersAndDiagnostics()
    {
        var svc = new FakeAdminHubServiceClient();
        var vm = new AdminHubViewModel(svc, MemberRoleSet.SuperAdminPreset(), "mem_ops");
        await vm.LoadAllTabsAsync(GuildLocale.En);

        // WP-189: 6-check archive test (pass + SSH host key fingerprint + auth failure)
        var passTest = await vm.TestArchiveRemoteAsync(useSaved: false, url: "git@git.example.com:guildhall/archive.git", authKind: GitAuthKind.SshDeployKey);
        Assert.NotNull(passTest);
        Assert.True(passTest!.Passed);
        Assert.Equal(6, passTest.Checks.Count);
        Assert.NotNull(passTest.HostKeyFingerprint);
        Assert.StartsWith("SHA256:", passTest.HostKeyFingerprint!, StringComparison.Ordinal);

        svc.SimulateArchiveTestFailAtAuth = true;
        var failTest = await vm.TestArchiveRemoteAsync(useSaved: true);
        Assert.NotNull(failTest);
        Assert.False(failTest!.Passed);
        Assert.Contains(failTest.Checks, static c => c.Key == "auth" && !c.Passed);
        svc.SimulateArchiveTestFailAtAuth = false;

        // Save backup target, run test backup now + restore drill + retention counts
        var savedTarget = await vm.SaveBackupTargetAsync(new AdminBackupTargetSaveInput(null, "Off-site USB", BackupTargetKind.ExternalDisk, MountPath: "/Volumes/GuildBackup", VolumeUuid: "vol_1"));
        Assert.NotNull(savedTarget);
        var bkpTest = await vm.RunBackupTestNowAsync(savedTarget!.Id);
        Assert.NotNull(bkpTest);
        Assert.True(bkpTest!.Passed);
        var drill = await vm.RunRestoreDrillAsync(savedTarget.Id);
        Assert.NotNull(drill);
        Assert.True(drill!.Passed && drill.IntegrityCheckOk);
        Assert.Equal(12, AdminRetentionSummary.ForDiskClass("small").HourlyCount);
        Assert.Equal(12, AdminRetentionSummary.ForDiskClass("256gb").HourlyCount);
        Assert.Equal(24, AdminRetentionSummary.ForDiskClass("512gb_plus").HourlyCount);

        // WP-190: 4-step Build Node wizard (Windows install-windows.ps1, 30m token, <=2s clock skew, smoke job)
        var wizard = vm.CreateBuildNodeWizard();
        wizard.SelectedOs = NodeOs.Windows;
        wizard.NodeName = "win-node-arm64";
        var enrol = await wizard.GenerateInstallTokenAsync();
        Assert.NotNull(enrol);
        Assert.Contains("install-windows.ps1", enrol!.InstallCommand, StringComparison.Ordinal);
        Assert.Equal(2, wizard.CurrentStep);
        Assert.True(await wizard.PollNodeConnectionAsync());
        Assert.True(wizard.AllWaitChecksPassed);
        Assert.True(await wizard.RunSmokeJobAsync());
        Assert.True(wizard.SmokePassed);

        // NodeHealthAlertEvaluator detects offline > 5m, low disk < 15%, toolchain drift & 3+ consecutive failures
        var unhealthyNode = new AdminBuildNodeItem("nod_bad", "win-bad", NodeOs.Windows, "x64", "offline", Array.Empty<string>(), Array.Empty<string>(), false, false, true, 10.0, 500, false, 3, 1_797_100_000_000, 1);
        var findings = NodeHealthAlertEvaluator.Evaluate(unhealthyNode, 1_797_100_000_000 + 600_000, hasPinnedJobQueued: true, hasReleaseJobWaiting: true);
        Assert.Contains(findings, static f => f.AlertKind == "node_offline" && f.Severity == "critical");
        Assert.Contains(findings, static f => f.AlertKind == "node_unhealthy");

        // WP-191: Cloud runner "No cap" default + write-only token never written to audit
        const string secretToken = "ghp_SUPER_SECRET_TOKEN_987654";
        var savedRunner = await vm.SaveCloudRunnerAsync(new AdminCloudRunnerSaveInput(null, "GH-Win-Cloud", CloudRunnerProvider.GithubActions, "owner/repo", new[] { "win" }, secretToken, "$0.016/min", null, 0));
        Assert.NotNull(savedRunner);
        Assert.Null(savedRunner!.SpendCapMicro);
        Assert.DoesNotContain(svc.AuditTrail, static a => a.Contains(secretToken, StringComparison.Ordinal));
        var runnerTest = await vm.TestCloudRunnerAsync(savedRunner.Id);
        Assert.NotNull(runnerTest);
        Assert.True(runnerTest!.Passed);

        // WP-186: Diagnostics policy validation (7-365d) + hub log export
        Assert.False(await vm.SaveDiagnosticsPolicyAsync(true, 3));
        Assert.True(await vm.SaveDiagnosticsPolicyAsync(true, 90));
        var export = await vm.ExportHubLogsAsync();
        Assert.NotNull(export);
        Assert.Equal(64, export!.Sha256.Length);
    }

    [Fact]
    public async Task P18WP320_WallsPairDefaults_8GbOnHubGuidance_1FpsD2Preview_AndChromeKiosk()
    {
        var svc = new FakeAdminHubServiceClient();
        var vm = new AdminHubViewModel(svc, MemberRoleSet.SuperAdminPreset(), "mem_walls");
        await vm.LoadTabAsync(AdminHubTab.Health, GuildLocale.En);
        await vm.LoadTabAsync(AdminHubTab.Walls, GuildLocale.En);

        // Defaults: Full mode, "Team room TV", scope "all_shared"
        Assert.Equal("Team room TV", AdminL10n.Get(GuildLocale.En, "win.wall.defaultName"));
        Assert.Equal("团队会议室电视", AdminL10n.Get(GuildLocale.ZhHans, "win.wall.defaultName"));
        var paired = await vm.PairWallDeviceAsync(new WallPairInput("123456"), GuildLocale.En);
        Assert.NotNull(paired);
        Assert.Equal(WallMode.Full, paired!.Mode);
        Assert.Equal("all_shared", paired.Scope);

        // 8 GB hub refuses on-hub wall with localized wall.pair.onHub text (NEVER raw wall_on_hub!)
        var onHubResult = await vm.PairWallDeviceAsync(new WallPairInput("654321", Name: "Hub Wall", IsHubLocalSession: true), GuildLocale.En);
        Assert.Null(onHubResult);
        Assert.NotNull(vm.WallPairOnHubGuidance);
        Assert.Contains("8 GB", vm.WallPairOnHubGuidance!, StringComparison.Ordinal);
        Assert.DoesNotContain("wall_on_hub", vm.WallPairOnHubGuidance!, StringComparison.OrdinalIgnoreCase);

        // 1 fps P27 preview strictly excludes private threads (D2) + Chrome --kiosk command
        var frame = await vm.RefreshWallPreviewFrameAsync(paired.Id);
        Assert.NotNull(frame);
        Assert.True(frame!.PrivateThreadsExcluded);
        Assert.DoesNotContain(frame.Threads, static t => t.ThreadId.Contains("priv", StringComparison.OrdinalIgnoreCase));
        Assert.Contains("--kiosk", vm.ChromeKioskCommand, StringComparison.Ordinal);
    }

    // ========================================================================
    // 3. P19 Admin · People, Accounts & Policies (WP-156, WP-184, WP-192..199, WP-306)
    // ========================================================================

    [Fact]
    public async Task P19AdminPeople_EightTabs_SigningTabVisibility_MembersDeactivate_RolesCeiling_AndTwoPerson()
    {
        var svc = new FakeAdminPeopleServiceClient();

        // Tab 7 (Signing) hidden for non-release-manager/non-admin
        var memberVm = new AdminPeopleViewModel(svc, MemberRoleSet.MemberOnlyPreset(), "mem_mei");
        Assert.False(memberVm.CanViewSigningTab);
        Assert.DoesNotContain(AdminPeopleTab.Signing, memberVm.VisibleTabs);

        // Admin cannot be offered admin, executive, or super_admin!
        var adminVm = new AdminPeopleViewModel(svc, MemberRoleSet.AdminPreset(), "mem_lin");
        Assert.True(adminVm.CanViewSigningTab);
        Assert.Equal(8, adminVm.VisibleTabs.Count);
        var adminGrantable = WP180PermissionCatalog.GrantableRoles(MemberRoleSet.AdminPreset());
        Assert.DoesNotContain(Role.Admin, adminGrantable);
        Assert.DoesNotContain(Role.Executive, adminGrantable);
        Assert.DoesNotContain(Role.SuperAdmin, adminGrantable);

        // Super admin (mem_owner) grants super_admin -> pending 2-person; self-confirm blocked; second super_admin (mem_chen) confirms
        var super1 = new AdminPeopleViewModel(svc, MemberRoleSet.OwnerPreset(), "mem_owner");
        await super1.LoadTabAsync(AdminPeopleTab.Roles, GuildLocale.En);
        var (grant, pending) = await super1.GrantRoleAsync("mem_mei", Role.SuperAdmin, "all", null, "promote", GuildLocale.En);
        Assert.Null(grant);
        Assert.NotNull(pending);

        var selfConfirm = await super1.ConfirmTwoPersonAsync(pending!.Id, GuildLocale.En);
        Assert.Null(selfConfirm);
        Assert.Contains("cannot confirm your own", super1.ActionError ?? "", StringComparison.OrdinalIgnoreCase);

        var super2 = new AdminPeopleViewModel(svc, MemberRoleSet.SuperAdminPreset(), "mem_chen");
        await super2.LoadTabAsync(AdminPeopleTab.Roles, GuildLocale.En);
        var confirmed = await super2.ConfirmTwoPersonAsync(pending.Id, GuildLocale.En);
        Assert.NotNull(confirmed);
        Assert.Equal("TWO_PERSON_STATE_CONFIRMED", confirmed!.State);

        // "Who can do what" 57 permissions + CSV export for developer (mem_mei before promotion or via fresh fake)
        var freshSvc = new FakeAdminPeopleServiceClient();
        var permVm = new AdminPeopleViewModel(freshSvc, MemberRoleSet.SuperAdminPreset(), "mem_owner");
        Assert.Equal(57, WP180PermissionCatalog.All.Count);
        await permVm.LoadEffectivePermissionsAsync("mem_mei");
        Assert.True(permVm.FindEffectivePermission("terminal.takeover")?.Allowed);
        Assert.False(permVm.FindEffectivePermission("admin.hub")?.Allowed);
        var csv = permVm.ExportWhoCanDoWhatCsv(GuildLocale.En);
        Assert.Contains("permission_id,name,scope,allowed,source_grant", csv, StringComparison.Ordinal);

        // Deactivate member requires exact name -> auto-switches to Handovers tab
        await super1.LoadTabAsync(AdminPeopleTab.Members, GuildLocale.En);
        var target = super1.Members.First(static m => m.Id == "mem_mei");
        var wrongConfirm = await super1.ConfirmDeactivateMemberAsync(target, "WRONG", "offboard", GuildLocale.En);
        Assert.Null(wrongConfirm);
        var handoverId = await super1.ConfirmDeactivateMemberAsync(target, target.Name, "offboard", GuildLocale.En);
        Assert.NotNull(handoverId);
        Assert.Equal(AdminPeopleTab.Handovers, super1.SelectedTab);
    }

    [Fact]
    public async Task P19OnDuty_Handovers_Policies_Signing_Checklists_AndUnlimitedBudgets()
    {
        var svc = new FakeAdminPeopleServiceClient();
        var superVm = new AdminPeopleViewModel(svc, MemberRoleSet.SuperAdminPreset(), "mem_chen");
        foreach (var tab in superVm.VisibleTabs)
        {
            await superVm.LoadTabAsync(tab, GuildLocale.En);
        }

        // Trigger a deactivation so an active Handover with items exists
        var target = superVm.Members.First(static m => m.Id == "mem_mei");
        var hid = await superVm.ConfirmDeactivateMemberAsync(target, target.Name, "leaving", GuildLocale.En);
        Assert.NotNull(hid);
        await superVm.LoadTabAsync(AdminPeopleTab.Handovers, GuildLocale.En);
        Assert.NotEmpty(superVm.Handovers);

        // On-duty overlap & same primary/backup validation + test alert
        var badSlots = new[]
        {
            new OnDutySlotItem("s1", "mem_lin", "Lin", OnDutySlotKind.Primary, 1_000, 5_000),
            new OnDutySlotItem("s2", "mem_lin", "Lin", OnDutySlotKind.Backup, 2_000, 6_000),
            new OnDutySlotItem("s3", "mem_owner", "Wei", OnDutySlotKind.Primary, 3_000, 7_000),
        };
        var errs = superVm.ValidateOnDutySlots(badSlots, GuildLocale.En);
        Assert.True(errs.Count >= 2);
        Assert.Equal("Lin", await superVm.SendOnDutyTestAlertAsync());

        // Handovers: admin waive refused; super_admin waive without note refused; with note succeeds
        var ho = superVm.Handovers[0];
        var item = ho.Items[0];
        var adminVm = new AdminPeopleViewModel(svc, MemberRoleSet.AdminPreset(), "mem_lin");
        await adminVm.LoadTabAsync(AdminPeopleTab.Handovers, GuildLocale.En);
        Assert.False(await adminVm.ResolveHandoverItemAsync(item, HandoverAction.Waive, null, "waiving", GuildLocale.En));
        Assert.False(await superVm.ResolveHandoverItemAsync(item, HandoverAction.Waive, null, "", GuildLocale.En));
        Assert.True(await superVm.ResolveHandoverItemAsync(item, HandoverAction.Waive, null, "verified transferred externally", GuildLocale.En));

        // Policies: WP-198 merge_same_sender + prompt retention + WP-306 automation policies L0-L2 + privacy publish
        superVm.StageMergeQueuedChange(true, GuildLocale.En);
        Assert.NotNull(superVm.PendingAuditedChange);
        Assert.True(await superVm.CommitPendingAuditedChangeAsync());
        Assert.True(superVm.Policies.MergeQueuedSameSender);

        superVm.StagePromptRetentionChange(10, GuildLocale.En); // out of 30..3650 range
        Assert.Null(superVm.PendingAuditedChange);
        superVm.StagePromptRetentionChange(365, GuildLocale.En);
        Assert.True(await superVm.CommitPendingAuditedChangeAsync());
        Assert.Equal(365, superVm.Policies.PromptRetentionDays);

        superVm.StageAutomationPolicyChange("prj_core", AutomationAutonomyLevel.L2, "lead", "none", GuildLocale.En);
        Assert.True(await superVm.CommitPendingAuditedChangeAsync());
        Assert.True(await superVm.PublishPrivacyNoticeAsync("Notice EN v2", "隐私说明 v2"));

        // WP-192 Apple confirm gate & Play internal testing toggle blocked until Play confirmed
        Assert.False(await superVm.SetPlayInternalTestingAsync(true, GuildLocale.En));
        Assert.Contains("Confirm the Google Play developer account", superVm.PlayInternalError ?? "", StringComparison.Ordinal);
        await superVm.CheckAndConfirmGooglePlayAsync();
        Assert.True(await superVm.SetPlayInternalTestingAsync(true, GuildLocale.En));

        var appleDraft = superVm.Signing!.Apple with { TeamId = "TEAM123456" };
        await superVm.SaveAndCheckAppleAsync(appleDraft);
        Assert.True(await superVm.ConfirmAppleAccountAsync());

        // WP-193 Windows signing provider gating + "Nothing to sign: builds are Unsigned"
        Assert.False(AdminPeopleViewModel.IsWindowsProviderSelectable(WindowsSigningProviderKind.External));
        Assert.True(AdminPeopleViewModel.IsWindowsProviderSelectable(WindowsSigningProviderKind.None));
        Assert.True(AdminPeopleViewModel.IsWindowsProviderSelectable(WindowsSigningProviderKind.SelfSignedTest));
        Assert.True(AdminPeopleViewModel.IsWindowsProviderSelectable(WindowsSigningProviderKind.LocalPfx));
        var winTest = await superVm.TestWindowsSigningAsync();
        Assert.NotNull(winTest);
        Assert.Contains("Nothing to sign", winTest!.Summary, StringComparison.Ordinal);

        // Devinfo 6-check & mirror drift & WP-194 Guided checklist wizard
        var devTest = await superVm.TestDevinfoRemoteAsync();
        Assert.NotNull(devTest);
        Assert.Equal(6, devTest!.Checks.Count);
        Assert.NotEmpty(superVm.FormattedMirrorDriftLines(GuildLocale.En));
        var checklist = await superVm.StartChecklistWizardAsync(ChecklistKind.AddApp, "GuildHallMobile");
        Assert.NotNull(checklist);
        Assert.NotEmpty(checklist!.Steps);

        // WP-199 Budgets: Unlimited default across all 4 scopes, ZERO budget warn/banner/wait even at 10x spend!
        Assert.Equal(4, superVm.Budgets.Count);
        Assert.All(superVm.Budgets, static b => Assert.Null(b.CapMicro));
        var budgetText = string.Join("\n", superVm.RenderedBudgetAuditStrings(GuildLocale.En));
        Assert.Contains("Unlimited", budgetText, StringComparison.Ordinal);
        Assert.DoesNotContain("budget.warn", budgetText, StringComparison.OrdinalIgnoreCase);
        Assert.DoesNotContain("budget.banner", budgetText, StringComparison.OrdinalIgnoreCase);
        Assert.DoesNotContain("budget.wait", budgetText, StringComparison.OrdinalIgnoreCase);
    }

    // ========================================================================
    // 4. P20 Audit Log & P28 V6 Setup Extension (WP-156 / WP-197 / WP-306)
    // ========================================================================

    [Fact]
    public async Task P20Audit_Immutable_HashChainVerifyAndTamperDetect_CsvJsonExport()
    {
        var svc = new FakeAuditServiceClient();
        var vm = new AuditViewModel(svc, MemberRoleSet.OwnerPreset());
        Assert.False(vm.CanDeleteOrDisableRows); // R5: even owner cannot delete/disable audit rows!

        await vm.QueryAsync();
        Assert.True(vm.ChainVerified);
        Assert.Equal("Hash chain verified", vm.ChainStatusText(GuildLocale.En));
        Assert.Equal("哈希链校验通过", vm.ChainStatusText(GuildLocale.ZhHans));

        var csv = vm.ExportCsvSnapshot();
        var json = vm.ExportJsonSnapshot();
        Assert.Contains("seq,at_ms,actor,action", csv, StringComparison.Ordinal);
        Assert.Contains("\"chain_verified\": true", json, StringComparison.Ordinal);

        // Tampering a hash breaks verification immediately.
        var tampered = vm.Records.ToList();
        tampered[1] = tampered[1] with { HashHex = "0000tampered" };
        var (ok, mismatchSeq) = AuditViewModel.VerifyHashChain(tampered);
        Assert.False(ok);
        Assert.Equal(tampered[1].Seq, mismatchSeq);
    }

    [Fact]
    public async Task P28SetupV6Extension_Steps6To13_SoloMode_Gates_AndPhase3WallsLink()
    {
        var hubSvc = new FakeAdminHubServiceClient();
        var peopleSvc = new FakeAdminPeopleServiceClient();
        var vm = new SetupWizardV6ExtensionViewModel(hubSvc, peopleSvc);

        // Solo mode pre-fill
        vm.LoadMemberOptions(new[] { new SetupMemberOption("mem_solo", "Solo Founder", "solo@feishu") });
        Assert.True(vm.IsSoloMode);
        Assert.Equal("mem_solo", vm.OwnerMemberId);
        Assert.Equal("mem_solo", vm.OnDutyPrimaryId);

        // Step 6 with Chairman + CTO executive grants
        vm.ChairmanFeishuAccount = "chair@feishu";
        vm.CtoFeishuAccount = "cto@feishu";
        Assert.True(await vm.CompleteStep6RolesAndOnDutyAsync());
        Assert.Equal(SetupStepState.Passed, vm.GetStepState(SetupStepId.RolesOnDuty));
        Assert.Equal(2, vm.CreatedExecutiveGrants.Count);

        // Step 8 archive gate: blocked before passing test, succeeds after passing test
        vm.ArchiveUrl = "git@git.example.com:guildhall/archive.git";
        Assert.False(await vm.CompleteStep8ArchiveRemoteAsync(GuildLocale.En));
        var archTest = await vm.TestStep8ArchiveRemoteAsync();
        Assert.True(archTest.Passed);
        Assert.True(await vm.CompleteStep8ArchiveRemoteAsync(GuildLocale.En));

        // Step 9 backup gate
        Assert.False(await vm.CompleteStep9BackupTargetAsync(GuildLocale.En));
        var bkpTest = await vm.RunStep9BackupTestNowAsync();
        Assert.True(bkpTest.Passed);
        Assert.True(await vm.CompleteStep9BackupTargetAsync(GuildLocale.En));

        // Step 11 UPS skip adds persistent warning
        await vm.CompleteStep11UpsAsync(skip: true);
        Assert.Contains(vm.OpenSummaryWarnings, static w => w.StepId == SetupStepId.Ups);

        // Step 12 privacy v1 publish & Step 13 Unlimited budgets
        Assert.True(await vm.CompleteStep12PrivacyAndDiagnosticsAsync());
        await vm.CompleteStep13BudgetsAsync(skip: false);
        Assert.Equal(SetupStepState.Passed, vm.GetStepState(SetupStepId.Budgets));
        Assert.True(vm.AllBudgetsUnlimited);

        // WP-306 Summary walk-through links directly to P18 › Walls (guildhall://admin/hub?tab=walls)
        Assert.Contains(vm.Phase3WalkthroughLinks, static l => l.TargetRoute.ToCanonicalUriString() == "guildhall://admin/hub?tab=walls");
    }

    // ========================================================================
    // 5. WP-221 Phase 2 Pages (P14, P15, P23, P24, P25)
    // ========================================================================

    [Fact]
    public async Task WP221Phase2_Analytics_TeamDashboard_MorningBrief_Ledger_AndDailyLog()
    {
        // P14 Analytics
        var p14 = new AnalyticsViewModel(new FakeAnalyticsServiceClient());
        await p14.LoadAsync();
        Assert.True(p14.Snapshot.PrivateThreadsExcluded);
        Assert.True(p14.Snapshot.QueueWaitP95Seconds >= p14.Snapshot.QueueWaitP50Seconds);
        Assert.Contains(p14.Snapshot.RouteBreakdown, static r => r.RouteLabel == "hub");
        Assert.Contains(p14.Snapshot.RouteBreakdown, static r => r.RouteLabel.StartsWith("node: ", StringComparison.Ordinal));
        Assert.Contains(p14.Snapshot.RouteBreakdown, static r => r.RouteLabel.StartsWith("cloud: ", StringComparison.Ordinal));

        // P15 Team dashboard: active time ON by default, clean disabled text when off, D2 shared-only drilldown
        var p15 = new TeamDashboardViewModel(new FakeTeamDashboardServiceClient(), MemberRoleSet.AdminPreset(), activeTimeEnabled: true);
        await p15.LoadAsync();
        Assert.True(p15.ActiveTimeEnabled);
        await p15.OpenDrilldownAsync("mem_lin", isProject: false);
        Assert.NotNull(p15.SelectedDrilldown);
        Assert.DoesNotContain(p15.SelectedDrilldown!.SharedThreadIds, static id => id.Contains("priv", StringComparison.OrdinalIgnoreCase));
        p15.ActiveTimeEnabled = false;
        Assert.Equal("Active time is not recorded on this hub", p15.ActiveTimeStatusMessage(GuildLocale.En));
        Assert.Equal("本中枢未记录活跃时间", p15.ActiveTimeStatusMessage(GuildLocale.ZhHans));

        // P23 Morning brief: missed brief -> Run now -> Ready with Markdown sections
        var briefSvc = new FakeMorningBriefServiceClient("2026-12-13", missedByDefault: true);
        var p23 = new MorningBriefViewModel(briefSvc, "2026-12-13");
        await p23.LoadAsync();
        Assert.True(p23.CanRunNow);
        var generated = await p23.RunNowAsync();
        Assert.NotNull(generated);
        Assert.True(generated!.IsReady);
        Assert.NotEmpty(generated.ParseSections());

        // P24 Ledger: permanent WhatIsRecordedCard, Unlimited default, ZERO Q17 banner, ZERO budget warnings
        var p24 = new LedgerViewModel(new FakeLedgerServiceClient("2026-12-13"), MemberRoleSet.AdminPreset());
        await p24.LoadAsync();
        Assert.True(p24.AllBudgetsUnlimited);
        var p24Audit = string.Join("\n", p24.RenderedAuditStrings(GuildLocale.En));
        Assert.Contains("Unlimited", p24Audit, StringComparison.Ordinal);
        Assert.DoesNotContain("Q17", p24Audit, StringComparison.OrdinalIgnoreCase);
        Assert.DoesNotContain("budget.warn", p24Audit, StringComparison.OrdinalIgnoreCase);
        Assert.Equal("guildhall-ledger.csv", await p24.ExportCsvAsync());

        // P25 Daily log: kind filter + 08:05 daily update confirm & post
        var p25 = new DailyLogViewModel(new FakeDailyLogServiceClient(), "prj_core", "2026-12-13");
        await p25.LoadAsync();
        p25.SelectedKindFilter = "build";
        Assert.All(p25.FilteredEntries, static e => Assert.Equal("build", e.Kind));
        p25.DailyUpdateEditText = "Shipped Windows Phase 2/3 pages.";
        var posted = await p25.ConfirmAndPostDailyUpdateAsync();
        Assert.NotNull(posted);
        Assert.True(posted!.Confirmed);
    }

    // ========================================================================
    // 6. WP-306 Phase 3 Pages (P10, P11+P8, P13+P12, P26+P6)
    // ========================================================================

    [Fact]
    public async Task WP306Phase3_Automations_BuilderP8_LibraryP12_AndStageArchiveP6()
    {
        // P10 Automations: Unlimited budget + Pause / Resume
        var autoSvc = new FakeAutomationServiceClient();
        var p10 = new AutomationsViewModel(autoSvc);
        await p10.LoadAsync();
        Assert.All(p10.Automations, static a => Assert.True(a.IsUnlimitedBudget));
        var firstId = p10.Automations[0].Id;
        await p10.PauseAsync(firstId);
        Assert.Equal(AutomationLifecycleState.Paused, p10.Automations.First(a => a.Id == firstId).State);
        await p10.ResumeAsync(firstId);
        Assert.Equal(AutomationLifecycleState.Published, p10.Automations.First(a => a.Id == firstId).State);

        // P11 Builder + P8 Proposals: Publish blocked until TestRun passes; P8 proposals require human confirm
        var p11 = new AutomationBuilderViewModel(autoSvc);
        await p11.LoadTemplatesAsync();
        p11.ApplyTemplate(p11.Templates.First(static t => t.Id == "tpl_auto_p8"));
        var draft = await p11.SaveDraftAsync();
        Assert.NotNull(draft);
        Assert.False(p11.CanPublish);
        Assert.Null(await p11.PublishAsync(GuildLocale.En));

        var testRun = await p11.RunTestAsync();
        Assert.NotNull(testRun);
        Assert.True(p11.CanPublish);
        Assert.NotNull(p11.PendingProposals);
        Assert.All(p11.PendingProposals!.Proposals, static p => Assert.False(p.Confirmed));

        var acceptedId = p11.PendingProposals.Proposals[0].Id;
        var confirmedBatch = await p11.ConfirmSelectedProposalsAsync(new[] { acceptedId });
        Assert.NotNull(confirmedBatch?.ConfirmedAtMs);
        Assert.Single(confirmedBatch!.Proposals, static p => p.Confirmed);

        var published = await p11.PublishAsync(GuildLocale.En);
        Assert.NotNull(published);
        Assert.Equal(AutomationLifecycleState.Published, published!.State);

        // P13 Library + P12 D2 strict private-thread exclusion
        var p13 = new LibraryViewModel(new FakeLibraryServiceClient());
        await p13.LoadAsync();
        var createdTpl = await p13.CreateTemplateAsync(LibraryTemplateKind.Prompt, "WinUI Audit", "Checks XAML", "Audit XAML tokens", new[] { "win" });
        Assert.Equal(1, createdTpl.Version);
        var stats = await p13.LoadPromptStatsAsync(p13.Templates.Last().Id);
        Assert.True(stats.PrivateThreadsExcluded);
        Assert.DoesNotContain(stats.RecentSharedThreadIds, static id => id.Contains("priv", StringComparison.OrdinalIgnoreCase));

        // P26 Stage Archive + real SHA-256 verification + Feishu export + P6 release notes
        var p26 = new StageArchiveViewModel(new FakeStageArchiveServiceClient(), "prj_core");
        await p26.LoadAsync();
        var rnDraft = await p26.DraftReleaseNotesAsync("Release", "v0.1.0");
        Assert.False(rnDraft.Published);
        var rnPub = await p26.PublishReleaseNotesAsync();
        Assert.NotNull(rnPub);
        Assert.True(rnPub!.Published);
        Assert.Equal(64, rnPub.PublishedSha256!.Length);

        var snap = await p26.CloseStageAsync("Release");
        Assert.NotNull(snap);
        Assert.True(snap!.Sha256Verified);
        Assert.Equal(StageSnapshotItem.ComputeSha256Hex(snap.ManifestPayload), snap.TarSha256);

        var feishuSeId = await p26.ExportToFeishuDocAsync("Release");
        Assert.StartsWith("se_feishu_", feishuSeId, StringComparison.Ordinal);
    }

    // ========================================================================
    // 7. WP-157 MSIX Packaging, .appinstaller XML Validity & Provider Gating
    // ========================================================================

    [Fact]
    public void WP157Packaging_AppInstallerTemplateXmlValidity_ProviderGating_AndZeroSecrets()
    {
        var repoRoot = FindRepoRoot();
        var templatePath = Path.Combine(repoRoot, "windows", "packaging", "GuildHall.appinstaller.tmpl");
        Assert.True(File.Exists(templatePath), $"Missing template: {templatePath}");
        var templateText = File.ReadAllText(templatePath, Encoding.UTF8);

        // Provider: none (default) -> unsigned OID, Unsigned / 未签名, SmartScreen note, AllowUnsigned=true
        var nonePlan = WindowsPackagingModel.CreatePlan("GuildTeam", "v0.1.0", 70_000, WindowsSigningProviderKind.None, "https://hub.example.ts.net");
        Assert.Equal("GuildTeam.GuildHall", nonePlan.IdentityName);
        Assert.Equal("0.1.0.4464", nonePlan.MsixVersion); // 70000 % 65536 = 4464
        Assert.Contains(WindowsPackagingModel.UnsignedPublisherOid, nonePlan.Publisher, StringComparison.Ordinal);
        Assert.Equal("Unsigned", nonePlan.DownloadLabelEn);
        Assert.Equal("未签名", nonePlan.DownloadLabelZh);
        Assert.NotNull(nonePlan.SmartScreenNoticeEn);
        Assert.True(nonePlan.RequiresAllowUnsignedFlag);
        Assert.Equal(new[] { "x64", "ARM64" }, nonePlan.Architectures);

        var renderedNoneXml = WindowsPackagingModel.RenderAppInstallerXml(nonePlan, templateText);
        var doc = XDocument.Parse(renderedNoneXml);
        Assert.Equal("AppInstaller", doc.Root?.Name.LocalName);
        Assert.Equal("https://hub.example.ts.net/updates/win/GuildHall.appinstaller", doc.Root?.Attribute("Uri")?.Value);

        // Provider: self_signed_test -> "Test-signed, internal only" / "测试签名，仅限内部"
        var testPlan = WindowsPackagingModel.CreatePlan("GuildTeam", "0.1.0", 42, WindowsSigningProviderKind.SelfSignedTest, "https://hub.example.ts.net");
        Assert.Equal("Test-signed, internal only", testPlan.DownloadLabelEn);
        Assert.Equal("测试签名，仅限内部", testPlan.DownloadLabelZh);
        Assert.False(testPlan.RequiresAllowUnsignedFlag);
        Assert.True(testPlan.SupportsAutoAppInstallerUpdate);
        WindowsPackagingModel.ValidateAppInstallerXml(WindowsPackagingModel.RenderAppInstallerXml(testPlan, templateText));

        // Provider: local_pfx -> CA subject required, ZERO warning label or SmartScreen notice
        Assert.Throws<InvalidOperationException>(() =>
            WindowsPackagingModel.CreatePlan("GuildTeam", "0.1.0", 42, WindowsSigningProviderKind.LocalPfx, "https://hub.example.ts.net", certificateSubject: null));
        var pfxPlan = WindowsPackagingModel.CreatePlan("GuildTeam", "0.1.0", 42, WindowsSigningProviderKind.LocalPfx, "https://hub.example.ts.net", "CN=Guild Team Ltd, O=Guild Team Ltd");
        Assert.Equal(string.Empty, pfxPlan.DownloadLabelEn);
        Assert.Equal(string.Empty, pfxPlan.DownloadLabelZh);
        Assert.Null(pfxPlan.SmartScreenNoticeEn);
        WindowsPackagingModel.ValidateAppInstallerXml(WindowsPackagingModel.RenderAppInstallerXml(pfxPlan, templateText));

        // Provider: external -> refused with provider_not_implemented
        var ex = Assert.Throws<NotSupportedException>(() =>
            WindowsPackagingModel.CreatePlan("GuildTeam", "0.1.0", 42, WindowsSigningProviderKind.External, "https://hub.example.ts.net"));
        Assert.Contains("provider_not_implemented", ex.Message, StringComparison.Ordinal);

        // Zero hardcoded certs/private keys/passwords anywhere under windows/packaging/
        var packagingDir = Path.Combine(repoRoot, "windows", "packaging");
        foreach (var file in Directory.GetFiles(packagingDir, "*", SearchOption.AllDirectories))
        {
            var text = File.ReadAllText(file, Encoding.UTF8);
            Assert.DoesNotContain("BEGIN PRIVATE KEY", text, StringComparison.Ordinal);
            Assert.DoesNotContain("BEGIN RSA PRIVATE KEY", text, StringComparison.Ordinal);
            Assert.DoesNotContain("BEGIN CERTIFICATE", text, StringComparison.Ordinal);
            Assert.DoesNotContain("zh-CN", text, StringComparison.Ordinal);
        }
    }

    // ========================================================================
    // 8. Global Bilingual / Zero-Hardcoded-Window / Zero-Approve Audit
    // ========================================================================

    [Fact]
    public void BilingualStrings_NoZhCn_NoHardcodedWindowTimes_NoApproveLabels()
    {
        foreach (var (key, pair) in AdminL10n.AllExtraStrings)
        {
            Assert.False(string.IsNullOrWhiteSpace(pair.En), $"Empty EN string for {key}");
            Assert.False(string.IsNullOrWhiteSpace(pair.ZhHans), $"Empty zh-Hans string for {key}");
            Assert.DoesNotContain("zh-CN", pair.En, StringComparison.Ordinal);
            Assert.DoesNotContain("zh-CN", pair.ZhHans, StringComparison.Ordinal);
            Assert.DoesNotContain("01:00", pair.En, StringComparison.Ordinal);
            Assert.DoesNotContain("05:00", pair.En, StringComparison.Ordinal);
            Assert.DoesNotContain("01:00", pair.ZhHans, StringComparison.Ordinal);
            Assert.DoesNotContain("05:00", pair.ZhHans, StringComparison.Ordinal);
            Assert.NotEqual("Approve", pair.En.Trim());
        }
    }
}
