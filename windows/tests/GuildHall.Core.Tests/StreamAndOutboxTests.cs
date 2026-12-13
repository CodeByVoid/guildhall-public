// xUnit tests for StreamClient (ref-counted multi-window sharing, gap rule, Resync, 4003 revocation),
// GuildRpcClient (single-flight refresh, canonical error aliases, CurrentEntity conflict, hub-host-only),
// GuildCacheStore (2,000-event cap & 20-thread LRU), and GuildOutboxStore (FIFO & emergency refusal).

using System.Collections.Concurrent;
using System.Net;
using System.Net.Http.Headers;
using System.Net.WebSockets;
using System.Text;
using System.Threading.Channels;
using Google.Protobuf;
using GuildHall.Core.Auth;
using GuildHall.Core.Core;
using GuildHall.Core.Data;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.Net;
using GuildHall.Core.Rpc;
using Xunit;

namespace GuildHall.Core.Tests;

public sealed class StreamAndOutboxTests
{
    private sealed class FakeWebSocketTransport : IWebSocketTransport
    {
        private readonly Channel<(WebSocketMessageType, byte[], bool)> _inbound = Channel.CreateUnbounded<(WebSocketMessageType, byte[], bool)>();
        public ConcurrentQueue<ClientFrame> SentFrames { get; } = new();

        public WebSocketState State { get; private set; } = WebSocketState.None;
        public WebSocketCloseStatus? CloseStatus { get; private set; }
        public int? RawCloseCode { get; private set; }
        public string? CloseStatusDescription { get; private set; }

        public Task ConnectAsync(Uri uri, CancellationToken cancellationToken)
        {
            State = WebSocketState.Open;
            return Task.CompletedTask;
        }

        public Task SendBinaryAsync(ReadOnlyMemory<byte> payload, CancellationToken cancellationToken)
        {
            SentFrames.Enqueue(ClientFrame.Parser.ParseFrom(payload.ToArray()));
            return Task.CompletedTask;
        }

        public async Task<(WebSocketMessageType MessageType, byte[] Payload, bool EndOfMessage)> ReceiveMessageAsync(CancellationToken cancellationToken)
            => await _inbound.Reader.ReadAsync(cancellationToken).ConfigureAwait(false);

        public Task CloseAsync(WebSocketCloseStatus closeStatus, string? statusDescription, CancellationToken cancellationToken)
        {
            State = WebSocketState.Closed;
            CloseStatus = closeStatus;
            RawCloseCode = (int)closeStatus;
            CloseStatusDescription = statusDescription;
            return Task.CompletedTask;
        }

        public void PushServerFrame(ServerFrame frame)
            => _inbound.Writer.TryWrite((WebSocketMessageType.Binary, frame.ToByteArray(), true));

        public void PushClose(int code, string description)
        {
            RawCloseCode = code;
            CloseStatusDescription = description;
            State = WebSocketState.CloseReceived;
            _inbound.Writer.TryWrite((WebSocketMessageType.Close, Array.Empty<byte>(), true));
        }

        public ValueTask DisposeAsync()
        {
            _inbound.Writer.TryComplete();
            State = WebSocketState.Closed;
            return ValueTask.CompletedTask;
        }
    }

    private sealed class DelegateHttpMessageHandler : HttpMessageHandler
    {
        private readonly Func<HttpRequestMessage, CancellationToken, Task<HttpResponseMessage>> _handler;

        public DelegateHttpMessageHandler(Func<HttpRequestMessage, CancellationToken, Task<HttpResponseMessage>> handler)
        {
            _handler = handler;
        }

        protected override Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken)
            => _handler(request, cancellationToken);
    }

    [Fact]
    public async Task StreamClient_SharesRefCountedSubscriptionsAcrossMultipleWindows()
    {
        var transport = new FakeWebSocketTransport();
        var connected = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);

        await using var client = new StreamClient(new StreamClientOptions
        {
            HubBaseUri = new Uri("https://hub.example.ts.net"),
            AccessTokenProvider = _ => ValueTask.FromResult("tok_valid"),
            DeviceId = "dev_win_01",
            TransportFactory = () => transport,
            DelayAsync = (_, ct) => Task.Delay(Timeout.InfiniteTimeSpan, ct),
        });
        client.WelcomeReceived += (_, _) => connected.TrySetResult(true);

        await client.StartAsync();
        transport.PushServerFrame(new ServerFrame { Welcome = new Welcome { ServerTime = 1_797_120_000_000, ProtocolVersion = 1 } });
        await connected.Task.WaitAsync(TimeSpan.FromSeconds(5));

        // Window 1 and Window 2 both subscribe to thread:thr_01 -> only ONE Subscribe frame sent!
        var h1 = await client.AcquireSubscriptionAsync("thread:thr_01", 0);
        var h2 = await client.AcquireSubscriptionAsync("thread:thr_01", 0);
        Assert.Equal(2, client.GetTopicRefCount("thread:thr_01"));

        var subs = transport.SentFrames.Where(f => f.FrameCase == ClientFrame.FrameOneofCase.Subscribe && f.Subscribe.Topic == "thread:thr_01").ToArray();
        Assert.Single(subs);

        // Closing Window 1 keeps topic subscribed (ref count 2 -> 1).
        await h1.DisposeAsync();
        Assert.Equal(1, client.GetTopicRefCount("thread:thr_01"));
        Assert.DoesNotContain(transport.SentFrames, f => f.FrameCase == ClientFrame.FrameOneofCase.Unsubscribe);

        // Closing Window 2 drops ref count to 0 and sends exactly ONE Unsubscribe frame.
        await h2.DisposeAsync();
        Assert.Equal(0, client.GetTopicRefCount("thread:thr_01"));
        var unsubs = transport.SentFrames.Where(f => f.FrameCase == ClientFrame.FrameOneofCase.Unsubscribe && f.Unsubscribe.Topic == "thread:thr_01").ToArray();
        Assert.Single(unsubs);
    }

    [Fact]
    public async Task StreamClient_DetectsGapAndResubscribesFromLastGoodSeq_AndHandlesResync()
    {
        var transport = new FakeWebSocketTransport();
        var connected = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
        var received = new ConcurrentQueue<ServerFrame>();

        await using var client = new StreamClient(new StreamClientOptions
        {
            HubBaseUri = new Uri("https://hub.example.ts.net"),
            AccessTokenProvider = _ => ValueTask.FromResult("tok_valid"),
            DeviceId = "dev_win_02",
            TransportFactory = () => transport,
            DelayAsync = (_, ct) => Task.Delay(Timeout.InfiniteTimeSpan, ct),
        });
        client.WelcomeReceived += (_, _) => connected.TrySetResult(true);
        client.FrameReceived += (_, f) => received.Enqueue(f);

        await client.StartAsync();
        transport.PushServerFrame(new ServerFrame { Welcome = new Welcome { ServerTime = 1_797_120_000_000, ProtocolVersion = 1 } });
        await connected.Task.WaitAsync(TimeSpan.FromSeconds(5));

        await using var sub = await client.AcquireSubscriptionAsync("thread:thr_gap", 0);

        // Snapshot at seq 10
        transport.PushServerFrame(new ServerFrame
        {
            Snapshot = new Snapshot { Topic = "thread:thr_gap", Seq = 10, Thread = new ThreadSnapshot() },
        });

        // Gap event at seq 13 (expected 11) -> MUST be discarded & trigger Subscribe(from_seq=10)
        transport.PushServerFrame(new ServerFrame
        {
            Event = new Event { Topic = "thread:thr_gap", Seq = 13, Type = "thread.renamed" },
        });

        // Server Resync -> MUST trigger Subscribe(from_seq=0)
        transport.PushServerFrame(new ServerFrame
        {
            Resync = new Resync { Topic = "thread:thr_gap", Reason = "replay_evicted" },
        });

        await WaitUntilAsync(() =>
            transport.SentFrames.Any(f => f.FrameCase == ClientFrame.FrameOneofCase.Subscribe && f.Subscribe.Topic == "thread:thr_gap" && f.Subscribe.FromSeq == 10) &&
            transport.SentFrames.Count(f => f.FrameCase == ClientFrame.FrameOneofCase.Subscribe && f.Subscribe.Topic == "thread:thr_gap" && f.Subscribe.FromSeq == 0) >= 2);

        // Discarded gap event seq=13 must NOT be forwarded to consumers.
        Assert.DoesNotContain(received, f => f.FrameCase == ServerFrame.FrameOneofCase.Event && f.Event.Seq == 13);
    }

    [Fact]
    public async Task StreamClient_StopsPermanentlyOnCloseCode4003DeviceRevoked()
    {
        var transportCount = 0;
        var transport = new FakeWebSocketTransport();
        var revoked = new TaskCompletionSource<string>(TaskCreationOptions.RunContinuationsAsynchronously);

        await using var client = new StreamClient(new StreamClientOptions
        {
            HubBaseUri = new Uri("https://hub.example.ts.net"),
            AccessTokenProvider = _ => ValueTask.FromResult("tok_revoked"),
            DeviceId = "dev_win_03",
            TransportFactory = () =>
            {
                Interlocked.Increment(ref transportCount);
                return transport;
            },
            DelayAsync = (_, ct) => Task.Delay(TimeSpan.FromMilliseconds(25), ct),
        });
        client.DeviceRevoked += (_, reason) => revoked.TrySetResult(reason);

        await client.StartAsync();
        transport.PushClose(StreamClient.DeviceRevokedCloseCode, "device_revoked");

        var reason = await revoked.Task.WaitAsync(TimeSpan.FromSeconds(5));
        Assert.Equal("device_revoked", reason);
        Assert.Equal(StreamConnectionStatus.Revoked, client.ConnectionState.Status);
        Assert.Equal(1, transportCount);
    }

    [Fact]
    public async Task GuildRpcClient_DeduplicatesConcurrentTokenRefreshSingleFlight()
    {
        var clock = new FakeGuildClock(1_797_120_000_000);
        var vault = new InMemoryTokenVault(new StoredSessionTokens
        {
            HubUrl = "https://hub.example.ts.net",
            AccessToken = "expired_tok",
            AccessExpiresAt = 1_797_120_500_000,
            RefreshToken = "refresh_1",
            RefreshExpiresAt = 1_798_000_000_000,
            DeviceId = "dev_sf_1",
        });

        var refreshCalls = 0;
        var handler = new DelegateHttpMessageHandler(async (req, _) =>
        {
            var path = req.RequestUri!.AbsolutePath;
            if (path.EndsWith("AuthService/Refresh", StringComparison.Ordinal))
            {
                Interlocked.Increment(ref refreshCalls);
                await Task.Delay(30);
                var r = new RefreshResponse
                {
                    AccessToken = "fresh_tok",
                    AccessExpiresAt = clock.UtcNowMs() + 3_600_000,
                    RefreshToken = "refresh_2",
                };
                return ProtoOk(r);
            }

            if (req.Headers.Authorization?.Parameter == "expired_tok")
            {
                var detailBytes = new ErrorDetail { Reason = GuildErrorReason.TokenExpired }.ToByteArray();
                var errJson = $"{{\"code\":\"unauthenticated\",\"message\":\"expired\",\"details\":[{{\"type\":\"guildhall.v1.ErrorDetail\",\"value\":\"{Convert.ToBase64String(detailBytes)}\"}}]}}";
                return new HttpResponseMessage(HttpStatusCode.Unauthorized)
                {
                    Content = new StringContent(errJson, Encoding.UTF8, "application/json"),
                };
            }

            return ProtoOk(new GetMeResponse { IsOwner = true });
        });

        using var http = new HttpClient(handler);
        using var rpc = new GuildRpcClient(new GuildRpcClientOptions
        {
            HubBaseUri = new Uri("https://hub.example.ts.net"),
            TokenVault = vault,
            Clock = clock,
        }, http);

        var tasks = Enumerable.Range(0, 5).Select(_ => rpc.GetMeAsync()).ToArray();
        var responses = await Task.WhenAll(tasks);

        Assert.Equal(1, refreshCalls);
        Assert.All(responses, static r => Assert.True(r.IsOwner));
        Assert.Equal("fresh_tok", vault.Load()!.AccessToken);
    }

    [Fact]
    public void GuildErrorReason_NormalizesAll14Aliases_AndDecodesCurrentEntityConflict()
    {
        Assert.Equal(GuildErrorReason.PrivacyAckRequired, GuildErrorReason.Normalize("privacy_notice_required"));
        Assert.Equal(GuildErrorReason.SelfConfirm, GuildErrorReason.Normalize("two_person_required"));
        Assert.Equal(GuildErrorReason.SelfConfirm, GuildErrorReason.Normalize("self_approval"));
        Assert.Equal(GuildErrorReason.OwnershipTransferPending, GuildErrorReason.Normalize("transfer_pending"));
        Assert.Equal(GuildErrorReason.MemberDeactivated, GuildErrorReason.Normalize("account_deactivated"));
        Assert.Equal(GuildErrorReason.CheckRequired, GuildErrorReason.Normalize("check_not_passed"));
        Assert.Equal(GuildErrorReason.CheckRequired, GuildErrorReason.Normalize("last_check_failed"));
        Assert.Equal(GuildErrorReason.ProviderNotImplemented, GuildErrorReason.Normalize("provider_not_available"));
        Assert.Equal(GuildErrorReason.ProviderNotImplemented, GuildErrorReason.Normalize("windows_provider_not_implemented"));
        Assert.Equal(GuildErrorReason.ReauthRequired, GuildErrorReason.Normalize("step_up_required"));
        Assert.Equal(GuildErrorReason.VersionConflict, GuildErrorReason.Normalize("setting_version_conflict"));
        Assert.Equal(GuildErrorReason.VersionConflict, GuildErrorReason.Normalize("failed_precondition/version_conflict"));
        Assert.Equal(GuildErrorReason.ReleaseManagerRequired, GuildErrorReason.Normalize("not_release_manager"));
        Assert.Equal(GuildErrorReason.ChannelDisabled, GuildErrorReason.Normalize("play_channel_disabled"));

        var serverSetting = new Setting { Key = "buildq.exclusive_window", Version = 7, ValueJson = "{}" };
        var detail = new ErrorDetail
        {
            Reason = "setting_version_conflict",
            CurrentEntityType = "guildhall.v1.Setting",
            CurrentEntity = serverSetting.ToByteString(),
        };
        var ex = new GuildRpcException(ConnectCode.Aborted, "conflict", detail, 409);
        Assert.True(ex.IsVersionConflict);
        Assert.Equal(GuildErrorReason.VersionConflict, ex.Reason);
        Assert.True(ex.TryDecodeCurrentEntity(Setting.Parser, out var decoded));
        Assert.NotNull(decoded);
        Assert.Equal(7, decoded!.Version);
    }

    [Fact]
    public void HubHostValidator_RejectsThirdPartyAndNonLoopbackHttpHosts()
    {
        Assert.True(HubHostValidator.TryValidateHubBaseUri("https://hub.team.ts.net", out var hub, out _));
        Assert.NotNull(hub);
        Assert.True(HubHostValidator.TryValidateHubBaseUri("http://127.0.0.1:8080", out _, out _));
        Assert.False(HubHostValidator.TryValidateHubBaseUri("http://api.openai.com", out _, out _));

        Assert.Throws<InvalidOperationException>(() =>
            HubHostValidator.EnsureSameHubOrigin(hub!, new Uri("https://api.anthropic.com/v1/messages")));
    }

    [Fact]
    public void GuildCacheStore_Enforces2000EventCapAnd20ThreadLruEviction()
    {
        using var cache = GuildCacheStore.CreateInMemory(maxEventsPerThread: 5, maxCachedThreads: 3);

        // Insert 8 events into thr_1 -> only newest 5 (seq 4..8) retained
        var batch = Enumerable.Range(1, 8)
            .Select(i => new CachedThreadEvent("thr_1", i, Encoding.UTF8.GetBytes($"ev-{i}"), 1_000 + i))
            .ToArray();
        cache.AppendThreadEvents("thr_1", batch, openedAtMs: 100);
        var loaded = cache.LoadThreadEvents("thr_1");
        Assert.Equal(new long[] { 4, 5, 6, 7, 8 }, loaded.Select(static e => e.Seq).ToArray());

        // Open 3 more threads (total 4 > maxCachedThreads 3) -> oldest thr_1 evicted
        cache.AppendThreadEvents("thr_2", new[] { new CachedThreadEvent("thr_2", 1, new byte[] { 1 }, 200) }, openedAtMs: 200);
        cache.AppendThreadEvents("thr_3", new[] { new CachedThreadEvent("thr_3", 1, new byte[] { 2 }, 300) }, openedAtMs: 300);
        cache.AppendThreadEvents("thr_4", new[] { new CachedThreadEvent("thr_4", 1, new byte[] { 3 }, 400) }, openedAtMs: 400);

        var cachedThreads = cache.ListCachedThreadIds();
        Assert.Equal(3, cachedThreads.Count);
        Assert.DoesNotContain("thr_1", cachedThreads);
        Assert.Empty(cache.LoadThreadEvents("thr_1"));
    }

    [Fact]
    public async Task GuildOutboxStore_FlushesFifoIdempotently_AndRefusesEmergencyActionsOffline()
    {
        using var cache = GuildCacheStore.CreateInMemory();
        var outbox = new GuildOutboxStore(cache);

        // Emergency admin actions MUST be refused offline and NEVER persisted (§16.11).
        var ex = Assert.Throws<EmergencyActionOfflineException>(() =>
            outbox.Enqueue("thr_1", "kill_switch", 1_000, actionKind: OutboxActionKind.EmergencyAdminAction));
        Assert.Equal("admin.emergency.offline", ex.LocalizationKey);
        Assert.Equal(0, outbox.CountPending());

        // Enqueue 3 messages with duplicate client_msg_id on the second
        var m1 = outbox.Enqueue("thr_1", "first", 1_001, clientMsgId: "cid_1");
        var m2 = outbox.Enqueue("thr_1", "second", 1_002, clientMsgId: "cid_2");
        var m2Dup = outbox.Enqueue("thr_1", "second-dup", 1_003, clientMsgId: "cid_2");
        var m3 = outbox.Enqueue("thr_1", "third", 1_004, clientMsgId: "cid_3");

        Assert.Equal(m2.Id, m2Dup.Id);
        Assert.Equal(3, outbox.CountPending());

        var deliveredOrder = new List<string>();
        var res = await outbox.FlushAsync((msg, _) =>
        {
            deliveredOrder.Add(msg.ClientMsgId);
            if (msg.ClientMsgId == "cid_2")
            {
                // Server already received cid_2 before reconnect -> must treat as idempotent success.
                throw new GuildRpcException(
                    ConnectCode.AlreadyExists,
                    "duplicate",
                    new ErrorDetail { Reason = GuildErrorReason.ClientMsgId },
                    409);
            }

            return Task.CompletedTask;
        });

        Assert.Equal(new[] { "cid_1", "cid_2", "cid_3" }, deliveredOrder);
        Assert.Equal(3, res.DeliveredCount);
        Assert.Equal(0, res.RemainingCount);
    }

    private static HttpResponseMessage ProtoOk(IMessage msg)
    {
        var resp = new HttpResponseMessage(HttpStatusCode.OK)
        {
            Content = new ByteArrayContent(msg.ToByteArray()),
        };
        resp.Content.Headers.ContentType = new MediaTypeHeaderValue("application/proto");
        return resp;
    }

    private static async Task WaitUntilAsync(Func<bool> predicate)
    {
        var deadline = DateTime.UtcNow.AddSeconds(5);
        while (DateTime.UtcNow < deadline)
        {
            if (predicate())
            {
                return;
            }

            await Task.Delay(15);
        }

        Assert.True(predicate(), "Condition was not met within timeout.");
    }
}
