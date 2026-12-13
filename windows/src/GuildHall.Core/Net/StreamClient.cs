// Multiplexed WebSocket stream client shared across all open Windows desktop windows
// (Dev Plan §2.4, §2.7, §8.2, §8.7, WP-150).
// Features:
// - Ref-counted topic subscriptions shared across multiple windows.
// - Gap rule (discard frame & re-subscribe from last good seq).
// - Server Resync handling (re-subscribe from 0 & ignore events until Snapshot).
// - Close code 4003 (device_revoked) terminates reconnection permanently.
// - Exponential back-off with jitter, 25 s heartbeat Ping, suspend/resume support.

using System.Net.WebSockets;
using Google.Protobuf;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;

namespace GuildHall.Core.Net;

/// <summary>Connection lifecycle state reported to <see cref="Stores.HubStatusStore"/>.</summary>
public enum StreamConnectionStatus
{
    Disconnected,
    Connecting,
    Connected,
    Reconnecting,
    Revoked,
}

/// <summary>Immutable snapshot of stream connection health.</summary>
public sealed record StreamConnectionState(
    StreamConnectionStatus Status,
    int ReconnectAttempt = 0,
    long? DisconnectedSinceMs = null,
    string? LastError = null);

/// <summary>Abstraction over <see cref="ClientWebSocket"/> enabling deterministic unit tests.</summary>
public interface IWebSocketTransport : IAsyncDisposable
{
    WebSocketState State { get; }
    WebSocketCloseStatus? CloseStatus { get; }
    int? RawCloseCode { get; }
    string? CloseStatusDescription { get; }

    Task ConnectAsync(Uri uri, CancellationToken cancellationToken);
    Task SendBinaryAsync(ReadOnlyMemory<byte> payload, CancellationToken cancellationToken);
    Task<(WebSocketMessageType MessageType, byte[] Payload, bool EndOfMessage)> ReceiveMessageAsync(CancellationToken cancellationToken);
    Task CloseAsync(WebSocketCloseStatus closeStatus, string? statusDescription, CancellationToken cancellationToken);
}

/// <summary>Live <see cref="ClientWebSocket"/> transport.</summary>
public sealed class ManagedClientWebSocket : IWebSocketTransport
{
    private readonly ClientWebSocket _ws = new();

    public WebSocketState State => _ws.State;
    public WebSocketCloseStatus? CloseStatus => _ws.CloseStatus;
    public int? RawCloseCode => _ws.CloseStatus.HasValue ? (int)_ws.CloseStatus.Value : null;
    public string? CloseStatusDescription => _ws.CloseStatusDescription;

    public Task ConnectAsync(Uri uri, CancellationToken cancellationToken)
        => _ws.ConnectAsync(uri, cancellationToken);

    public Task SendBinaryAsync(ReadOnlyMemory<byte> payload, CancellationToken cancellationToken)
        => _ws.SendAsync(payload, WebSocketMessageType.Binary, endOfMessage: true, cancellationToken).AsTask();

    public async Task<(WebSocketMessageType MessageType, byte[] Payload, bool EndOfMessage)> ReceiveMessageAsync(CancellationToken cancellationToken)
    {
        var buffer = new byte[16 * 1024];
        using var ms = new MemoryStream();
        while (true)
        {
            var result = await _ws.ReceiveAsync(new ArraySegment<byte>(buffer), cancellationToken).ConfigureAwait(false);
            if (result.MessageType == WebSocketMessageType.Close)
            {
                return (WebSocketMessageType.Close, Array.Empty<byte>(), true);
            }

            if (result.Count > 0)
            {
                ms.Write(buffer, 0, result.Count);
            }

            if (result.EndOfMessage)
            {
                return (result.MessageType, ms.ToArray(), true);
            }
        }
    }

    public async Task CloseAsync(WebSocketCloseStatus closeStatus, string? statusDescription, CancellationToken cancellationToken)
    {
        if (_ws.State is WebSocketState.Open or WebSocketState.CloseReceived)
        {
            await _ws.CloseAsync(closeStatus, statusDescription, cancellationToken).ConfigureAwait(false);
        }
    }

    public ValueTask DisposeAsync()
    {
        _ws.Dispose();
        return ValueTask.CompletedTask;
    }
}

/// <summary>Configuration options for <see cref="StreamClient"/>.</summary>
public sealed class StreamClientOptions
{
    public required Uri HubBaseUri { get; init; }
    public required Func<CancellationToken, ValueTask<string>> AccessTokenProvider { get; init; }
    public required string DeviceId { get; init; }
    public string AppVersion { get; init; } = "0.1.0";
    public int ProtocolVersion { get; init; } = 1;
    public string Language { get; init; } = "en";
    public TimeSpan PingInterval { get; init; } = TimeSpan.FromSeconds(25);
    public TimeSpan InitialBackoff { get; init; } = TimeSpan.FromMilliseconds(500);
    public TimeSpan MaxBackoff { get; init; } = TimeSpan.FromSeconds(30);
    public Func<IWebSocketTransport> TransportFactory { get; init; } = static () => new ManagedClientWebSocket();
    public Func<TimeSpan, CancellationToken, Task> DelayAsync { get; init; } = static (delay, ct) => Task.Delay(delay, ct);
    public IGuildClock Clock { get; init; } = SystemGuildClock.Instance;
}

/// <summary>Ref-counted topic subscription handle shared safely across multiple WinUI windows.</summary>
public sealed class StreamSubscriptionHandle : IAsyncDisposable
{
    private readonly StreamClient _owner;
    private readonly string _topic;
    private int _disposed;

    internal StreamSubscriptionHandle(StreamClient owner, string topic)
    {
        _owner = owner;
        _topic = topic;
    }

    public string Topic => _topic;

    public ValueTask DisposeAsync()
    {
        if (Interlocked.Exchange(ref _disposed, 1) == 0)
        {
            return _owner.ReleaseSubscriptionAsync(_topic);
        }

        return ValueTask.CompletedTask;
    }
}

/// <summary>
/// Single multiplexed WebSocket stream client for the entire Windows desktop process.
/// Multiple windows acquire ref-counted subscriptions without opening duplicate sockets.
/// </summary>
public sealed class StreamClient : IAsyncDisposable
{
    public const int DeviceRevokedCloseCode = 4003;

    private sealed class TopicTracker
    {
        public int RefCount;
        public long LastSeq;
        public bool AwaitingSnapshot;
        public bool GapRecoveryInFlight;
    }

    private readonly StreamClientOptions _options;
    private readonly Uri _streamUri;
    private readonly SemaphoreSlim _sendLock = new(1, 1);
    private readonly object _stateLock = new();
    private readonly Dictionary<string, TopicTracker> _topics = new(StringComparer.Ordinal);

    private CancellationTokenSource? _loopCts;
    private Task? _loopTask;
    private IWebSocketTransport? _activeTransport;
    private StreamConnectionState _connectionState = new(StreamConnectionStatus.Disconnected);
    private bool _suspended;
    private bool _disposed;

    public StreamClient(StreamClientOptions options)
    {
        ArgumentNullException.ThrowIfNull(options);
        if (!HubHostValidator.TryValidateHubBaseUri(options.HubBaseUri.ToString(), out var normalized, out var err) || normalized is null)
        {
            throw new ArgumentException(err ?? "Invalid hub base URI.", nameof(options));
        }

        _options = options;
        _streamUri = HubHostValidator.BuildStreamUri(normalized, "/stream");
    }

    public Uri StreamUri => _streamUri;

    public StreamConnectionState ConnectionState
    {
        get
        {
            lock (_stateLock)
            {
                return _connectionState;
            }
        }
    }

    public int ActiveTopicCount
    {
        get
        {
            lock (_stateLock)
            {
                return _topics.Count;
            }
        }
    }

    public int GetTopicRefCount(string topic)
    {
        lock (_stateLock)
        {
            return _topics.TryGetValue(topic, out var tracker) ? tracker.RefCount : 0;
        }
    }

    public long GetTopicLastSeq(string topic)
    {
        lock (_stateLock)
        {
            return _topics.TryGetValue(topic, out var tracker) ? tracker.LastSeq : 0;
        }
    }

    public event EventHandler<StreamConnectionState>? ConnectionStateChanged;
    public event EventHandler<Welcome>? WelcomeReceived;
    public event EventHandler<ServerFrame>? FrameReceived;
    public event EventHandler<string>? DeviceRevoked;

    /// <summary>Computes deterministic exponential back-off capped at <see cref="StreamClientOptions.MaxBackoff"/>.</summary>
    public TimeSpan ComputeBackoffDelay(int attempt)
    {
        var exp = Math.Min(Math.Max(0, attempt - 1), 10);
        var millis = _options.InitialBackoff.TotalMilliseconds * Math.Pow(2, exp);
        var capped = Math.Min(millis, _options.MaxBackoff.TotalMilliseconds);
        return TimeSpan.FromMilliseconds(capped);
    }

    /// <summary>Starts the background connection and reconnect loop.</summary>
    public Task StartAsync(CancellationToken cancellationToken = default)
    {
        ObjectDisposedException.ThrowIf(_disposed, this);
        lock (_stateLock)
        {
            if (_loopTask is not null && !_loopTask.IsCompleted)
            {
                return Task.CompletedTask;
            }

            _suspended = false;
            _loopCts = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
            _loopTask = Task.Run(() => RunLoopAsync(_loopCts.Token), CancellationToken.None);
        }

        return Task.CompletedTask;
    }

    /// <summary>Stops the connection loop cleanly.</summary>
    public async Task StopAsync()
    {
        CancellationTokenSource? cts;
        Task? task;
        IWebSocketTransport? transport;

        lock (_stateLock)
        {
            cts = _loopCts;
            task = _loopTask;
            transport = _activeTransport;
            _loopCts = null;
            _loopTask = null;
            _activeTransport = null;
        }

        if (cts is not null)
        {
            await cts.CancelAsync().ConfigureAwait(false);
        }

        if (transport is not null)
        {
            try
            {
                await transport.CloseAsync(WebSocketCloseStatus.NormalClosure, "client_stop", CancellationToken.None).ConfigureAwait(false);
            }
            catch (Exception)
            {
                // Ignore close races during shutdown.
            }

            await transport.DisposeAsync().ConfigureAwait(false);
        }

        if (task is not null)
        {
            try
            {
                await task.ConfigureAwait(false);
            }
            catch (OperationCanceledException)
            {
                // Expected on stop.
            }
        }

        cts?.Dispose();
        if (ConnectionState.Status != StreamConnectionStatus.Revoked)
        {
            SetConnectionState(new StreamConnectionState(StreamConnectionStatus.Disconnected));
        }
    }

    /// <summary>Closes the socket on Windows system suspend (Dev Plan §8.7).</summary>
    public async Task SuspendAsync()
    {
        lock (_stateLock)
        {
            _suspended = true;
        }

        await StopAsync().ConfigureAwait(false);
    }

    /// <summary>Reconnects the socket on Windows system resume (Dev Plan §8.7).</summary>
    public Task ResumeAsync(CancellationToken cancellationToken = default)
    {
        lock (_stateLock)
        {
            if (_connectionState.Status == StreamConnectionStatus.Revoked)
            {
                return Task.CompletedTask;
            }

            _suspended = false;
        }

        return StartAsync(cancellationToken);
    }

    /// <summary>
    /// Acquires a ref-counted subscription for <paramref name="topic"/>.
    /// Sends <c>Subscribe</c> over the single shared WebSocket only when the ref-count transitions 0 -> 1.
    /// </summary>
    public async Task<StreamSubscriptionHandle> AcquireSubscriptionAsync(
        string topic,
        long fromSeq = 0,
        CancellationToken cancellationToken = default)
    {
        ObjectDisposedException.ThrowIf(_disposed, this);
        ArgumentException.ThrowIfNullOrWhiteSpace(topic);

        var shouldSendSubscribe = false;
        long effectiveFromSeq;
        lock (_stateLock)
        {
            if (!_topics.TryGetValue(topic, out var tracker))
            {
                tracker = new TopicTracker
                {
                    RefCount = 1,
                    LastSeq = Math.Max(0, fromSeq),
                    AwaitingSnapshot = fromSeq == 0,
                };
                _topics[topic] = tracker;
                shouldSendSubscribe = true;
                effectiveFromSeq = tracker.LastSeq;
            }
            else
            {
                tracker.RefCount++;
                effectiveFromSeq = tracker.LastSeq;
            }
        }

        if (shouldSendSubscribe)
        {
            await TrySendFrameAsync(new ClientFrame
            {
                Subscribe = new Subscribe { Topic = topic, FromSeq = effectiveFromSeq },
            }, cancellationToken).ConfigureAwait(false);
        }

        return new StreamSubscriptionHandle(this, topic);
    }

    internal async ValueTask ReleaseSubscriptionAsync(string topic)
    {
        var shouldUnsubscribe = false;
        lock (_stateLock)
        {
            if (_topics.TryGetValue(topic, out var tracker))
            {
                tracker.RefCount--;
                if (tracker.RefCount <= 0)
                {
                    _topics.Remove(topic);
                    shouldUnsubscribe = true;
                }
            }
        }

        if (shouldUnsubscribe)
        {
            await TrySendFrameAsync(new ClientFrame
            {
                Unsubscribe = new Unsubscribe { Topic = topic },
            }, CancellationToken.None).ConfigureAwait(false);
        }
    }

    public Task SendPresenceAsync(string threadId, PresenceState state, CancellationToken ct = default)
        => TrySendFrameAsync(new ClientFrame
        {
            Presence = new Presence { ThreadId = threadId, State = state },
        }, ct);

    public Task SendTypingAsync(string threadId, CancellationToken ct = default)
        => TrySendFrameAsync(new ClientFrame
        {
            Typing = new Typing { ThreadId = threadId },
        }, ct);

    public Task SendActivityPingAsync(bool focused, bool hadInputLast5Min, CancellationToken ct = default)
        => TrySendFrameAsync(new ClientFrame
        {
            ActivityPing = new ActivityPing { Focused = focused, HadInputLast5Min = hadInputLast5Min },
        }, ct);

    private async Task RunLoopAsync(CancellationToken ct)
    {
        var attempt = 0;
        long? disconnectedSinceMs = null;

        while (!ct.IsCancellationRequested)
        {
            lock (_stateLock)
            {
                if (_suspended || _connectionState.Status == StreamConnectionStatus.Revoked)
                {
                    return;
                }
            }

            IWebSocketTransport? transport = null;
            try
            {
                SetConnectionState(attempt == 0
                    ? new StreamConnectionState(StreamConnectionStatus.Connecting)
                    : new StreamConnectionState(StreamConnectionStatus.Reconnecting, attempt, disconnectedSinceMs));

                transport = _options.TransportFactory();
                lock (_stateLock)
                {
                    _activeTransport = transport;
                }

                await transport.ConnectAsync(_streamUri, ct).ConfigureAwait(false);

                var token = await _options.AccessTokenProvider(ct).ConfigureAwait(false);
                await SendOnTransportAsync(transport, new ClientFrame
                {
                    Hello = new Hello
                    {
                        AccessToken = token,
                        DeviceId = _options.DeviceId,
                        AppVersion = _options.AppVersion,
                        ProtocolVersion = _options.ProtocolVersion,
                        Language = _options.Language,
                    },
                }, ct).ConfigureAwait(false);

                using var pingCts = CancellationTokenSource.CreateLinkedTokenSource(ct);
                var pingTask = RunPingLoopAsync(transport, pingCts.Token);

                try
                {
                    await ReceiveLoopAsync(transport, () =>
                    {
                        attempt = 0;
                        disconnectedSinceMs = null;
                        SetConnectionState(new StreamConnectionState(StreamConnectionStatus.Connected));
                    }, ct).ConfigureAwait(false);
                }
                finally
                {
                    await pingCts.CancelAsync().ConfigureAwait(false);
                    try
                    {
                        await pingTask.ConfigureAwait(false);
                    }
                    catch (OperationCanceledException)
                    {
                        // Expected.
                    }
                }

                if (transport.RawCloseCode == DeviceRevokedCloseCode)
                {
                    HandleDeviceRevoked(transport.CloseStatusDescription ?? GuildErrorReason.DeviceRevoked);
                    return;
                }
            }
            catch (OperationCanceledException) when (ct.IsCancellationRequested)
            {
                return;
            }
            catch (Exception ex)
            {
                if (ConnectionState.Status == StreamConnectionStatus.Revoked)
                {
                    return;
                }

                disconnectedSinceMs ??= _options.Clock.UtcNowMs();
                attempt++;
                SetConnectionState(new StreamConnectionState(
                    StreamConnectionStatus.Reconnecting,
                    attempt,
                    disconnectedSinceMs,
                    ex.Message));
            }
            finally
            {
                if (transport is not null)
                {
                    lock (_stateLock)
                    {
                        if (ReferenceEquals(_activeTransport, transport))
                        {
                            _activeTransport = null;
                        }
                    }

                    await transport.DisposeAsync().ConfigureAwait(false);
                }
            }

            if (ConnectionState.Status == StreamConnectionStatus.Revoked || ct.IsCancellationRequested)
            {
                return;
            }

            if (attempt == 0)
            {
                disconnectedSinceMs ??= _options.Clock.UtcNowMs();
                attempt = 1;
                SetConnectionState(new StreamConnectionState(
                    StreamConnectionStatus.Reconnecting,
                    attempt,
                    disconnectedSinceMs));
            }

            var delay = ComputeBackoffDelay(attempt);
            await _options.DelayAsync(delay, ct).ConfigureAwait(false);
        }
    }

    private async Task ReceiveLoopAsync(
        IWebSocketTransport transport,
        Action onConnected,
        CancellationToken ct)
    {
        while (!ct.IsCancellationRequested && transport.State == WebSocketState.Open)
        {
            var (msgType, payload, _) = await transport.ReceiveMessageAsync(ct).ConfigureAwait(false);
            if (msgType == WebSocketMessageType.Close)
            {
                return;
            }

            if (payload.Length == 0)
            {
                continue;
            }

            var frame = ServerFrame.Parser.ParseFrom(payload);
            var shouldStop = await HandleIncomingFrameAsync(transport, frame, onConnected, ct).ConfigureAwait(false);
            if (shouldStop)
            {
                return;
            }
        }
    }

    private async Task<bool> HandleIncomingFrameAsync(
        IWebSocketTransport transport,
        ServerFrame frame,
        Action onConnected,
        CancellationToken ct)
    {
        switch (frame.FrameCase)
        {
            case ServerFrame.FrameOneofCase.Welcome:
                onConnected();
                WelcomeReceived?.Invoke(this, frame.Welcome);
                FrameReceived?.Invoke(this, frame);
                await ResubscribeAllAsync(transport, ct).ConfigureAwait(false);
                return false;

            case ServerFrame.FrameOneofCase.Error:
                FrameReceived?.Invoke(this, frame);
                if (GuildErrorReason.Normalize(frame.Error.Reason) == GuildErrorReason.DeviceRevoked)
                {
                    HandleDeviceRevoked(frame.Error.Message);
                    return true;
                }

                return false;

            case ServerFrame.FrameOneofCase.Snapshot:
                OnSnapshotAccepted(frame.Snapshot.Topic, frame.Snapshot.Seq);
                FrameReceived?.Invoke(this, frame);
                return false;

            case ServerFrame.FrameOneofCase.Resync:
                OnServerResync(frame.Resync.Topic);
                FrameReceived?.Invoke(this, frame);
                await SendOnTransportAsync(transport, new ClientFrame
                {
                    Subscribe = new Subscribe { Topic = frame.Resync.Topic, FromSeq = 0 },
                }, ct).ConfigureAwait(false);
                return false;

            case ServerFrame.FrameOneofCase.Event:
                await HandleSequencedEventAsync(transport, frame, frame.Event, ct).ConfigureAwait(false);
                return false;

            case ServerFrame.FrameOneofCase.Batch:
                await HandleBatchAsync(transport, frame, ct).ConfigureAwait(false);
                return false;

            default:
                FrameReceived?.Invoke(this, frame);
                return false;
        }
    }

    private async Task HandleSequencedEventAsync(
        IWebSocketTransport transport,
        ServerFrame originalFrame,
        Event ev,
        CancellationToken ct)
    {
        var decision = EvaluateEventSequence(ev.Topic, ev.Seq, out var resubscribeFromSeq);
        switch (decision)
        {
            case SequenceDecision.Accept:
                FrameReceived?.Invoke(this, originalFrame);
                break;

            case SequenceDecision.Gap:
                // Dev Plan §2.4 Gap rule: discard frame and re-subscribe from last good seq.
                await SendOnTransportAsync(transport, new ClientFrame
                {
                    Subscribe = new Subscribe { Topic = ev.Topic, FromSeq = resubscribeFromSeq },
                }, ct).ConfigureAwait(false);
                break;

            case SequenceDecision.Discard:
                break;
        }
    }

    private async Task HandleBatchAsync(IWebSocketTransport transport, ServerFrame frame, CancellationToken ct)
    {
        var accepted = new List<Event>(frame.Batch.Events.Count);
        foreach (var ev in frame.Batch.Events)
        {
            var decision = EvaluateEventSequence(ev.Topic, ev.Seq, out var resubscribeFromSeq);
            if (decision == SequenceDecision.Accept)
            {
                accepted.Add(ev);
            }
            else if (decision == SequenceDecision.Gap)
            {
                if (accepted.Count > 0)
                {
                    var partial = new ServerFrame { Batch = new Batch() };
                    partial.Batch.Events.AddRange(accepted);
                    FrameReceived?.Invoke(this, partial);
                }

                await SendOnTransportAsync(transport, new ClientFrame
                {
                    Subscribe = new Subscribe { Topic = ev.Topic, FromSeq = resubscribeFromSeq },
                }, ct).ConfigureAwait(false);
                return;
            }
            else
            {
                // Duplicate or awaiting resync: ignore this inner event.
            }
        }

        if (accepted.Count > 0)
        {
            var outFrame = new ServerFrame { Batch = new Batch() };
            outFrame.Batch.Events.AddRange(accepted);
            FrameReceived?.Invoke(this, outFrame);
        }
    }

    private enum SequenceDecision
    {
        Accept,
        Discard,
        Gap,
    }

    private SequenceDecision EvaluateEventSequence(string topic, long seq, out long resubscribeFromSeq)
    {
        resubscribeFromSeq = 0;
        if (string.IsNullOrEmpty(topic) || seq <= 0)
        {
            return SequenceDecision.Discard;
        }

        lock (_stateLock)
        {
            if (!_topics.TryGetValue(topic, out var tracker))
            {
                // Topic not actively tracked by this client; forward to let reducers decide.
                return SequenceDecision.Accept;
            }

            if (tracker.AwaitingSnapshot)
            {
                return SequenceDecision.Discard;
            }

            if (seq <= tracker.LastSeq)
            {
                return SequenceDecision.Discard;
            }

            if (seq != tracker.LastSeq + 1)
            {
                resubscribeFromSeq = tracker.LastSeq;
                tracker.GapRecoveryInFlight = true;
                return SequenceDecision.Gap;
            }

            tracker.LastSeq = seq;
            tracker.GapRecoveryInFlight = false;
            return SequenceDecision.Accept;
        }
    }

    private void OnSnapshotAccepted(string topic, long seq)
    {
        lock (_stateLock)
        {
            if (_topics.TryGetValue(topic, out var tracker))
            {
                tracker.LastSeq = seq;
                tracker.AwaitingSnapshot = false;
                tracker.GapRecoveryInFlight = false;
            }
        }
    }

    private void OnServerResync(string topic)
    {
        lock (_stateLock)
        {
            if (_topics.TryGetValue(topic, out var tracker))
            {
                tracker.AwaitingSnapshot = true;
                tracker.GapRecoveryInFlight = false;
            }
        }
    }

    private async Task ResubscribeAllAsync(IWebSocketTransport transport, CancellationToken ct)
    {
        List<(string Topic, long FromSeq)> toSubscribe;
        lock (_stateLock)
        {
            toSubscribe = new List<(string, long)>(_topics.Count);
            foreach (var (topic, tracker) in _topics)
            {
                var from = tracker.AwaitingSnapshot ? 0L : tracker.LastSeq;
                toSubscribe.Add((topic, from));
            }
        }

        foreach (var (topic, fromSeq) in toSubscribe)
        {
            await SendOnTransportAsync(transport, new ClientFrame
            {
                Subscribe = new Subscribe { Topic = topic, FromSeq = fromSeq },
            }, ct).ConfigureAwait(false);
        }
    }

    private async Task RunPingLoopAsync(IWebSocketTransport transport, CancellationToken ct)
    {
        await Task.Yield();
        while (!ct.IsCancellationRequested)
        {
            await _options.DelayAsync(_options.PingInterval, ct).ConfigureAwait(false);
            if (ct.IsCancellationRequested || transport.State != WebSocketState.Open)
            {
                return;
            }

            var nonce = GuildUlid.Generate("png_");
            await SendOnTransportAsync(transport, new ClientFrame
            {
                Ping = new Ping { Nonce = nonce },
            }, ct).ConfigureAwait(false);
        }
    }

    private async Task TrySendFrameAsync(ClientFrame frame, CancellationToken ct)
    {
        IWebSocketTransport? transport;
        lock (_stateLock)
        {
            transport = _activeTransport;
        }

        if (transport is null || transport.State != WebSocketState.Open)
        {
            return;
        }

        try
        {
            await SendOnTransportAsync(transport, frame, ct).ConfigureAwait(false);
        }
        catch (Exception)
        {
            // Transient send error will be handled by the receive/reconnect loop.
        }
    }

    private async Task SendOnTransportAsync(IWebSocketTransport transport, ClientFrame frame, CancellationToken ct)
    {
        await _sendLock.WaitAsync(ct).ConfigureAwait(false);
        try
        {
            if (transport.State == WebSocketState.Open)
            {
                await transport.SendBinaryAsync(frame.ToByteArray(), ct).ConfigureAwait(false);
            }
        }
        finally
        {
            _sendLock.Release();
        }
    }

    private void HandleDeviceRevoked(string reason)
    {
        SetConnectionState(new StreamConnectionState(StreamConnectionStatus.Revoked, LastError: reason));
        DeviceRevoked?.Invoke(this, reason);
    }

    private void SetConnectionState(StreamConnectionState state)
    {
        lock (_stateLock)
        {
            _connectionState = state;
        }

        ConnectionStateChanged?.Invoke(this, state);
    }

    public async ValueTask DisposeAsync()
    {
        if (_disposed)
        {
            return;
        }

        _disposed = true;
        await StopAsync().ConfigureAwait(false);
        _sendLock.Dispose();
    }
}
