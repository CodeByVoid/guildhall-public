// xUnit tests for V6 PrivacyGateStore, WhatIsRecordedModel, and Windows CrashReporter
// (Dev Plan §7.16, §8.13, §16.11; R38, R39; WP-150/WP-151/WP-185/WP-186).

using System.Text.Json;
using GuildHall.Core.Core;
using GuildHall.Core.Diagnostics;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Rpc;
using GuildHall.Core.State.Reducers;
using GuildHall.Core.Stores;
using Xunit;

namespace GuildHall.Core.Tests;

public sealed class PrivacyAndCrashReporterTests
{
    private sealed class FakePrivacyService : IPrivacyServiceClient
    {
        public int CurrentVersion { get; set; } = 1;
        public string ContactAdminName { get; set; } = "Lin (Owner)";
        public bool FailAck { get; set; }
        public List<(int Version, string Client, string DeviceId)> RecordedAcks { get; } = new();

        public Task<GetPrivacyNoticeResponse> GetPrivacyNoticeAsync(int? version = null, CancellationToken cancellationToken = default)
        {
            var v = version ?? CurrentVersion;
            return Task.FromResult(new GetPrivacyNoticeResponse
            {
                ContactAdminName = ContactAdminName,
                Notice = new PrivacyNotice
                {
                    Version = v,
                    TextEn = "English notice v" + v + " ({days} days).",
                    TextZh = "中文隐私说明第 " + v + " 版（保留 {days} 天）。",
                    PublishedAt = 1_797_120_000_000,
                },
            });
        }

        public Task<AckPrivacyNoticeResponse> AckPrivacyNoticeAsync(int version, string client, string deviceId, CancellationToken cancellationToken = default)
        {
            if (FailAck)
            {
                throw new GuildRpcException(ConnectCode.Unavailable, "hub unavailable");
            }

            RecordedAcks.Add((version, client, deviceId));
            return Task.FromResult(new AckPrivacyNoticeResponse
            {
                Version = version,
                AckedAt = 1_797_120_500_000,
                Privacy = new PrivacyState { CurrentVersion = CurrentVersion, AckedVersion = version },
            });
        }
    }

    private sealed class RecordingCrashTransport : ICrashUploadTransport
    {
        public List<CrashReportPayload> Uploaded { get; } = new();
        public bool ReturnCrashReportsOff { get; set; }

        public Task<CrashUploadResponse> UploadAsync(
            CrashReportPayload payload,
            Uri hubBaseUri,
            string accessToken,
            CancellationToken cancellationToken = default)
        {
            if (ReturnCrashReportsOff)
            {
                throw new GuildRpcException(
                    ConnectCode.FailedPrecondition,
                    "crash_reports_off",
                    new ErrorDetail { Reason = GuildErrorReason.CrashReportsOff },
                    412);
            }

            Uploaded.Add(payload);
            return Task.FromResult(new CrashUploadResponse("err_01", "hash_01", Symbolicated: false));
        }
    }

    [Fact]
    public async Task PrivacyGateStore_BlocksUntilServerAck_TogglesLanguage_AndRetriggersOnVersionBump()
    {
        var service = new FakePrivacyService { CurrentVersion = 1, ContactAdminName = "Lin" };
        var store = new PrivacyGateStore(service, "windows 0.1.0", "dev_win_privacy");

        // No gate if no notice published yet (CurrentVersion == 0)
        await store.SyncStateAsync(new PrivacyRecord { CurrentVersion = 0, AckedVersion = 0, NeedsAck = false });
        Assert.False(store.IsBlockingWorkspace);

        // Gate activates when acked < current
        await store.SyncStateAsync(new PrivacyRecord { CurrentVersion = 1, AckedVersion = 0, NeedsAck = true });
        Assert.True(store.IsBlockingWorkspace);
        Assert.Contains("English notice v1 (180 days)", store.GetNoticeBody(GuildLocale.En));
        Assert.Equal("显示中文", store.AlternateLanguageButtonLabel(GuildLocale.En));
        Assert.Equal("Questions? Contact Lin", store.FormatContactLine(GuildLocale.En));

        // Alternate language toggle switches notice body to Chinese
        store.ToggleAlternateLanguage();
        Assert.Contains("中文隐私说明第 1 版", store.GetNoticeBody(GuildLocale.En));
        Assert.Equal("Show in English", store.AlternateLanguageButtonLabel(GuildLocale.En));

        // Failed ack MUST keep workspace blocked
        service.FailAck = true;
        Assert.False(await store.AcknowledgeAsync());
        Assert.True(store.IsBlockingWorkspace);

        // Successful ack unblocks workspace
        service.FailAck = false;
        Assert.True(await store.AcknowledgeAsync());
        Assert.False(store.IsBlockingWorkspace);
        Assert.Single(service.RecordedAcks);

        // Version bump while user is actively typing defers until foreground (§7.16)
        service.CurrentVersion = 2;
        await store.HandlePublishedNoticeVersionAsync(2, isUserActivelyTyping: true);
        Assert.False(store.IsBlockingWorkspace);
        Assert.Equal(2, store.DeferredPublishedVersion);

        await store.OnAppForegroundAsync();
        Assert.True(store.IsBlockingWorkspace);
        Assert.Equal(2, store.CurrentVersion);
    }

    [Fact]
    public void WhatIsRecordedModel_IsBilingual_AndContainsZeroQ17OpenBanner()
    {
        var snap = new WhatIsRecordedSnapshot(
            NoticeVersion: 2,
            AckedVersion: 2,
            AckedAtMs: 1_797_120_000_000,
            PromptRetentionDays: 180,
            ActiveTimeEnabled: true,
            MemberCrashReportsEnabled: true,
            AdminCrashReportsEnabled: true,
            DiagnosticsRetentionDays: 90);

        var en = WhatIsRecordedModel.Create(snap, GuildLocale.En);
        var zh = WhatIsRecordedModel.Create(snap, GuildLocale.ZhHans);

        Assert.Contains("180", en.AllRenderedText);
        Assert.Contains("180", zh.AllRenderedText);
        Assert.DoesNotContain("Q17", en.AllRenderedText, StringComparison.OrdinalIgnoreCase);
        Assert.DoesNotContain("Q17", zh.AllRenderedText, StringComparison.OrdinalIgnoreCase);
        Assert.DoesNotContain("zh-CN", en.AllRenderedText, StringComparison.OrdinalIgnoreCase);
        Assert.DoesNotContain("zh-CN", zh.AllRenderedText, StringComparison.OrdinalIgnoreCase);
    }

    [Fact]
    public async Task CrashReporter_UsesStrict8FieldAllowlist_StackTextOnly_AndZeroHttpWhenDisabled()
    {
        var tempDir = Path.Combine(Path.GetTempPath(), "gh-crash-test-" + GuildUlid.Generate());
        try
        {
            var queue = new LocalCrashQueue(tempDir);
            var transport = new RecordingCrashTransport();
            var clock = new FakeGuildClock(1_797_120_000_000);
            using var reporter = new CrashReporter(transport, queue, clock, "0.1.0", "42");

            // On by default (R39)
            Assert.True(reporter.MemberEnabled);
            Assert.True(reporter.AdminMasterEnabled);
            Assert.True(reporter.IsEffectiveEnabled);

            Exception captured;
            try
            {
                throw new InvalidOperationException("SECRET_PROMPT_TEXT_sk-ant-1234567890_NEVER_UPLOAD");
            }
            catch (Exception ex)
            {
                captured = ex;
            }

            var outcome = reporter.CaptureException(captured, "WIN_TEST_CRASH");
            Assert.Equal(CrashUploadOutcome.QueuedLocally, outcome);
            var pendingFiles = queue.ListPendingFiles();
            Assert.Single(pendingFiles);

            // Inspect serialized file JSON: MUST contain ONLY the exact 8 allowlisted fields and NEVER the secret message text!
            var rawJson = File.ReadAllText(pendingFiles[0]);
            Assert.DoesNotContain("SECRET_PROMPT_TEXT", rawJson, StringComparison.Ordinal);
            Assert.DoesNotContain("sk-ant-", rawJson, StringComparison.Ordinal);

            using (var doc = JsonDocument.Parse(rawJson))
            {
                var keys = doc.RootElement.EnumerateObject().Select(static p => p.Name).ToHashSet(StringComparer.Ordinal);
                Assert.Equal(CrashReportPayload.AllowedJsonFields.Count, keys.Count);
                Assert.True(keys.SetEquals(CrashReportPayload.AllowedJsonFields));
                Assert.Equal("windows", doc.RootElement.GetProperty("platform").GetString());
                Assert.Equal("0.1.0", doc.RootElement.GetProperty("app_version").GetString());
                Assert.Equal("42", doc.RootElement.GetProperty("build").GetString());
                Assert.Equal("WIN_TEST_CRASH", doc.RootElement.GetProperty("error_code").GetString());
                Assert.Contains("System.InvalidOperationException", doc.RootElement.GetProperty("stack_trace").GetString());
            }

            // Member opt-out MUST delete local crash files and make ZERO HTTP requests!
            reporter.UpdateSwitches(memberEnabled: false);
            Assert.Empty(queue.ListPendingFiles());
            Assert.Equal(CrashUploadOutcome.DiscardedDisabled, reporter.CaptureException(captured, "AFTER_OPT_OUT"));
            var flushOptOut = await reporter.FlushPendingAsync(new Uri("https://hub.example.ts.net"), "tok_1");
            Assert.Empty(flushOptOut);
            Assert.Empty(transport.Uploaded);

            // Re-enable -> admin master switch off via 412 crash_reports_off purges remaining files with ZERO further requests
            reporter.UpdateSwitches(memberEnabled: true, adminMasterEnabled: true);
            reporter.CaptureException(captured, "CRASH_1");
            reporter.CaptureException(captured, "CRASH_2");
            Assert.Equal(2, queue.ListPendingFiles().Count);

            transport.ReturnCrashReportsOff = true;
            var flushAdminOff = await reporter.FlushPendingAsync(new Uri("https://hub.example.ts.net"), "tok_1");
            Assert.Contains(CrashUploadOutcome.RejectedCrashReportsOff, flushAdminOff);
            Assert.False(reporter.AdminMasterEnabled);
            Assert.Empty(queue.ListPendingFiles());
            Assert.Empty(transport.Uploaded);
        }
        finally
        {
            if (Directory.Exists(tempDir))
            {
                Directory.Delete(tempDir, recursive: true);
            }
        }
    }
}
