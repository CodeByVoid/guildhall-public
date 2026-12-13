// GuildKitNet — WebSocket `/stream` client (`guildhall.v1` subprotocol).
// Implements Hello/Welcome handshake, gap detection -> re-subscribe, Resync -> from_seq 0,
// Ping/Pong keepalive (25 s), jittered exponential back-off (1 s..30 s), and 4003 device revocation.
// Spec: Dev Plan §2.4, §2.7, §7.3; ADR 0070.

import Foundation
import GuildKitCore

/// Stream wire frame encoding (ADR 0070: binary protobuf default, proto3 JSON supported).
public enum StreamWireEncoding: Sendable, Hashable {
    case binary
    case json
}

/// Connection lifecycle state observed by `HubStatusStore` and UI chrome.
public enum StreamConnectionState: Sendable, Equatable {
    case disconnected
    case connecting
    case connected(bootID: String, serverTimeMs: Int64)
    case reconnecting(attempt: Int, disconnectedSinceMs: Int64)
    case revoked
}

/// Jittered exponential back-off policy bounded strictly to `1 s ... 30 s` (Dev Plan §7.3).
public struct BackoffPolicy: Sendable {
    public let baseSeconds: TimeInterval
    public let maxSeconds: TimeInterval
    public let jitterFraction: Double

    public init(
        baseSeconds: TimeInterval = 1.0,
        maxSeconds: TimeInterval = 30.0,
        jitterFraction: Double = 0.2
    ) {
        self.baseSeconds = baseSeconds
        self.maxSeconds = maxSeconds
        self.jitterFraction = max(0.0, min(jitterFraction, 0.5))
    }

    /// Computes delay for zero-based attempt (`0` -> ~1 s, `1` -> ~2 s, ..., capped at `30 s`).
    /// `unitRandom` must be in `[0.0, 1.0]`.
    public func delay(forAttempt attempt: Int, unitRandom: Double = Double.random(in: 0...1)) -> TimeInterval {
        let clampedAttempt = max(0, min(attempt, 20))
        let exp = min(maxSeconds, baseSeconds * pow(2.0, Double(clampedAttempt)))
        let clampedRand = max(0.0, min(1.0, unitRandom))
        let offset = (clampedRand * 2.0 - 1.0) * jitterFraction * exp
        return min(maxSeconds, max(baseSeconds, exp + offset))
    }
}

/// WebSocket message abstraction for production `URLSessionWebSocketTask` and deterministic mocks.
public enum WebSocketMessage: Sendable, Equatable {
    case binary(Data)
    case text(String)
}

public enum WebSocketCloseError: Error, Sendable, Equatable {
    case closed(code: Int, reason: String)
    case transportError(String)
}

/// Active WebSocket connection abstraction.
public protocol WebSocketConnection: Sendable {
    func send(_ message: WebSocketMessage) async throws
    func receive() async throws -> WebSocketMessage
    func close(code: Int, reason: String) async
}

/// Factory opening WebSocket connections with required subprotocol negotiation.
public protocol WebSocketTransport: Sendable {
    func connect(url: URL, subprotocol: String) async throws -> any WebSocketConnection
}

/// Production `URLSessionWebSocketTask` transport negotiating `guildhall.v1` subprotocol.
public final class URLSessionWebSocketTransport: WebSocketTransport, Sendable {
    private let configuration: URLSessionConfiguration

    public init(configuration: URLSessionConfiguration = .ephemeral) {
        self.configuration = configuration
    }

    public func connect(url: URL, subprotocol: String) async throws -> any WebSocketConnection {
        let session = URLSession(configuration: configuration)
        let task = session.webSocketTask(with: url, protocols: [subprotocol])
        task.maximumMessageSize = 16 * 1024 * 1024 // 16 MiB
        task.resume()
        return URLSessionWebSocketConnection(session: session, task: task)
    }
}

private final class URLSessionWebSocketConnection: WebSocketConnection, @unchecked Sendable {
    private let session: URLSession
    private let task: URLSessionWebSocketTask

    init(session: URLSession, task: URLSessionWebSocketTask) {
        self.session = session
        self.task = task
    }

    func send(_ message: WebSocketMessage) async throws {
        let native: URLSessionWebSocketTask.Message
        switch message {
        case .binary(let data): native = .data(data)
        case .text(let text): native = .string(text)
        }
        try await task.send(native)
    }

    func receive() async throws -> WebSocketMessage {
        do {
            let msg = try await task.receive()
            switch msg {
            case .data(let data): return .binary(data)
            case .string(let text): return .text(text)
            @unknown default:
                throw WebSocketCloseError.transportError("Unknown WebSocket message frame")
            }
        } catch {
            let closeCode = task.closeCode
            if closeCode != .invalid {
                let reasonStr = task.closeReason.flatMap { String(data: $0, encoding: .utf8) } ?? ""
                throw WebSocketCloseError.closed(code: closeCode.rawValue, reason: reasonStr)
            }
            throw WebSocketCloseError.transportError(error.localizedDescription)
        }
    }

    func close(code: Int, reason: String) async {
        let wsCode = URLSessionWebSocketTask.CloseCode(rawValue: code) ?? .normalClosure
        task.cancel(with: wsCode, reason: Data(reason.utf8))
        session.finishTasksAndInvalidate()
    }
}

/// Configuration for `StreamClient`.
public struct StreamClientConfig: Sendable {
    public var streamURL: URL
    public var subprotocol: String
    public var encoding: StreamWireEncoding
    public var appVersion: String
    public var protocolVersion: Int32
    public var language: String
    public var pingIntervalSeconds: TimeInterval
    public var backoff: BackoffPolicy

    public init(
        streamURL: URL,
        subprotocol: String = "guildhall.v1",
        encoding: StreamWireEncoding = .binary,
        appVersion: String = "0.1.0",
        protocolVersion: Int32 = 1,
        language: String = "en",
        pingIntervalSeconds: TimeInterval = 25.0,
        backoff: BackoffPolicy = BackoffPolicy()
    ) {
        self.streamURL = streamURL
        self.subprotocol = subprotocol
        self.encoding = encoding
        self.appVersion = appVersion
        self.protocolVersion = protocolVersion
        self.language = language
        self.pingIntervalSeconds = pingIntervalSeconds
        self.backoff = backoff
    }

    public static func streamURL(fromHubURL hubURL: URL) -> URL {
        var comps = URLComponents(url: hubURL, resolvingAgainstBaseURL: false) ?? URLComponents()
        comps.scheme = (comps.scheme == "https" || comps.scheme == "wss") ? "wss" : "ws"
        var path = comps.path
        if path.hasSuffix("/") { path.removeLast() }
        if !path.hasSuffix("/stream") { path += "/stream" }
        comps.path = path
        return comps.url ?? hubURL
    }
}

/// Single WebSocket `/stream` client managing handshake, subscriptions, gap detection,
/// keepalive `Ping`/`Pong`, and jittered `1 s -> 30 s` reconnect.
public actor StreamClient {
    public static let closeCodeDeviceRevoked = 4003
    public static let closeCodeBadSubprotocol = 4009

    public typealias TokenProvider = @Sendable () async -> (accessToken: String, deviceID: String)?
    public typealias FrameHandler = @Sendable (Guildhall_V1_ServerFrame) async -> Void
    public typealias StateHandler = @Sendable (StreamConnectionState) async -> Void

    private let config: StreamClientConfig
    private let transport: any WebSocketTransport
    private let clock: ServerOffsetClock
    private let tokenProvider: TokenProvider
    private let onFrame: FrameHandler
    private let onState: StateHandler

    private var connection: (any WebSocketConnection)?
    private var runTask: Task<Void, Never>?
    private var pingTask: Task<Void, Never>?
    private var isStopped = false

    private var subscriptions: [String: Int64] = [:] // topic -> lastGoodSeq
    private var awaitingResync: Set<String> = []
    private var lastPongNonce: String = ""
    private var nextPingNonce: Int64 = 1
    private var currentState: StreamConnectionState = .disconnected
    private var lastWelcome: Guildhall_V1_Welcome?

    public init(
        config: StreamClientConfig,
        transport: any WebSocketTransport = URLSessionWebSocketTransport(),
        clock: ServerOffsetClock = ServerOffsetClock(),
        tokenProvider: @escaping TokenProvider,
        onFrame: @escaping FrameHandler = { _ in },
        onState: @escaping StateHandler = { _ in }
    ) {
        self.config = config
        self.transport = transport
        self.clock = clock
        self.tokenProvider = tokenProvider
        self.onFrame = onFrame
        self.onState = onState
    }

    public func connectionState() -> StreamConnectionState { currentState }
    public func welcome() -> Guildhall_V1_Welcome? { lastWelcome }
    public func lastGoodSeq(for topic: String) -> Int64? { subscriptions[topic] }
    public func lastReceivedPongNonce() -> String { lastPongNonce }

    public func start() {
        guard runTask == nil else { return }
        isStopped = false
        runTask = Task { [weak self] in
            await self?.runLoop()
        }
    }

    public func stop() async {
        isStopped = true
        pingTask?.cancel()
        pingTask = nil
        runTask?.cancel()
        runTask = nil
        if let conn = connection {
            await conn.close(code: 1000, reason: "client_stop")
            connection = nil
        }
        await updateState(.disconnected)
    }

    public func subscribe(topic: String, fromSeq: Int64 = 0) async {
        subscriptions[topic] = fromSeq
        awaitingResync.remove(topic)
        await sendSubscribe(topic: topic, fromSeq: fromSeq)
    }

    public func unsubscribe(topic: String) async {
        subscriptions.removeValue(forKey: topic)
        awaitingResync.remove(topic)
        var unsub = Guildhall_V1_Unsubscribe()
        unsub.topic = topic
        var frame = Guildhall_V1_ClientFrame()
        frame.unsubscribe = unsub
        await sendClientFrame(frame)
    }

    public func sendPresence(threadID: String, state: Guildhall_V1_PresenceState) async {
        var p = Guildhall_V1_Presence()
        p.threadID = threadID
        p.state = state
        var frame = Guildhall_V1_ClientFrame()
        frame.presence = p
        await sendClientFrame(frame)
    }

    public func sendTyping(threadID: String) async {
        var t = Guildhall_V1_Typing()
        t.threadID = threadID
        var frame = Guildhall_V1_ClientFrame()
        frame.typing = t
        await sendClientFrame(frame)
    }

    public func sendActivityPing(focused: Bool, hadInputLast5Min: Bool) async {
        var a = Guildhall_V1_ActivityPing()
        a.focused = focused
        a.hadInputLast5Min = hadInputLast5Min
        var frame = Guildhall_V1_ClientFrame()
        frame.activityPing = a
        await sendClientFrame(frame)
    }

    public func sendPingNow() async {
        let nonce = String(nextPingNonce)
        nextPingNonce += 1
        var ping = Guildhall_V1_Ping()
        ping.nonce = nonce
        var frame = Guildhall_V1_ClientFrame()
        frame.ping = ping
        await sendClientFrame(frame)
    }

    // MARK: - Internal lifecycle

    private func runLoop() async {
        var attempt = 0
        var disconnectedSinceMs: Int64?

        while !isStopped && !Task.isCancelled {
            if attempt == 0 {
                await updateState(.connecting)
            } else {
                let since = disconnectedSinceMs ?? clock.nowMs()
                disconnectedSinceMs = since
                await updateState(.reconnecting(attempt: attempt, disconnectedSinceMs: since))
            }

            guard let creds = await tokenProvider(), !creds.accessToken.isEmpty else {
                await updateState(.disconnected)
                return
            }

            do {
                let conn = try await transport.connect(url: config.streamURL, subprotocol: config.subprotocol)
                self.connection = conn

                // Send Hello first frame (Dev Plan §2.4).
                var hello = Guildhall_V1_Hello()
                hello.accessToken = creds.accessToken
                hello.deviceID = creds.deviceID
                hello.appVersion = config.appVersion
                hello.protocolVersion = config.protocolVersion
                hello.language = config.language
                var helloFrame = Guildhall_V1_ClientFrame()
                helloFrame.hello = hello
                try await sendFrame(helloFrame, over: conn)

                // Receive Welcome (or Error).
                let firstMsg = try await conn.receive()
                let firstFrame = try decodeServerFrame(firstMsg)
                switch firstFrame.frame {
                case .welcome(let w):
                    lastWelcome = w
                    if w.serverTime > 0 {
                        clock.update(serverTimeMs: w.serverTime)
                    }
                    attempt = 0
                    disconnectedSinceMs = nil
                    await updateState(.connected(bootID: w.bootID, serverTimeMs: w.serverTime))
                    await onFrame(firstFrame)

                    // Replay all active subscriptions from their last good seq.
                    for (topic, seq) in subscriptions.sorted(by: { $0.key < $1.key }) {
                        let reqSeq = awaitingResync.contains(topic) ? 0 : seq
                        await sendSubscribe(topic: topic, fromSeq: reqSeq)
                    }

                    startPingLoop()
                    try await readLoop(conn: conn)

                case .error(let err):
                    await onFrame(firstFrame)
                    await conn.close(code: 1000, reason: "handshake_error")
                    if ErrorReason(rawReason: err.reason) == .deviceRevoked {
                        await updateState(.revoked)
                        return
                    }
                    throw WebSocketCloseError.transportError("Handshake error: \(err.reason)")

                default:
                    await conn.close(code: 1002, reason: "expected_welcome")
                    throw WebSocketCloseError.transportError("Expected Welcome frame first")
                }
            } catch WebSocketCloseError.closed(let code, _) where code == Self.closeCodeDeviceRevoked {
                pingTask?.cancel()
                pingTask = nil
                connection = nil
                await updateState(.revoked)
                return
            } catch {
                pingTask?.cancel()
                pingTask = nil
                if let conn = connection {
                    await conn.close(code: 1006, reason: "reconnect")
                    connection = nil
                }
                if isStopped || Task.isCancelled {
                    break
                }
                if disconnectedSinceMs == nil {
                    disconnectedSinceMs = clock.nowMs()
                }
                let delaySec = config.backoff.delay(forAttempt: attempt)
                attempt += 1
                await updateState(.reconnecting(attempt: attempt, disconnectedSinceMs: disconnectedSinceMs ?? clock.nowMs()))
                try? await Task.sleep(nanoseconds: UInt64(delaySec * 1_000_000_000))
            }
        }
    }

    private func readLoop(conn: any WebSocketConnection) async throws {
        while !isStopped && !Task.isCancelled {
            let msg = try await conn.receive()
            let frame = try decodeServerFrame(msg)
            await handleIncomingFrame(frame)
        }
    }

    private func handleIncomingFrame(_ frame: Guildhall_V1_ServerFrame) async {
        guard let kind = frame.frame else { return }
        switch kind {
        case .pong(let pong):
            lastPongNonce = pong.nonce
            await onFrame(frame)

        case .snapshot(let snap):
            if subscriptions[snap.topic] != nil {
                subscriptions[snap.topic] = snap.seq
                awaitingResync.remove(snap.topic)
            }
            await onFrame(frame)

        case .event(let ev):
            if await validateEventSequence(ev) {
                await onFrame(frame)
            }

        case .batch(let batch):
            var accepted: [Guildhall_V1_Event] = []
            for ev in batch.events {
                if await validateEventSequence(ev) {
                    accepted.append(ev)
                } else {
                    break
                }
            }
            if !accepted.isEmpty {
                var filtered = Guildhall_V1_ServerFrame()
                var b = Guildhall_V1_Batch()
                b.events = accepted
                filtered.batch = b
                await onFrame(filtered)
            }

        case .resync(let resync):
            if subscriptions[resync.topic] != nil {
                subscriptions[resync.topic] = 0
                awaitingResync.insert(resync.topic)
                await sendSubscribe(topic: resync.topic, fromSeq: 0)
            }
            await onFrame(frame)

        default:
            await onFrame(frame)
        }
    }

    /// Enforces Dev Plan §2.4 Gap rule at the stream layer:
    /// discards out-of-order frames and immediately re-subscribes from `lastGoodSeq`.
    private func validateEventSequence(_ ev: Guildhall_V1_Event) async -> Bool {
        let topic = ev.topic
        guard let lastSeq = subscriptions[topic] else {
            return true
        }
        if awaitingResync.contains(topic) {
            return false
        }
        if ev.seq <= lastSeq {
            // Duplicate; pass through or drop harmlessly (reducer also treats <= lastSeq as duplicate).
            return true
        }
        if ev.seq != lastSeq + 1 {
            // Gap detected: discard this event and re-subscribe from last good seq.
            await sendSubscribe(topic: topic, fromSeq: lastSeq)
            return false
        }
        subscriptions[topic] = ev.seq
        return true
    }

    private func startPingLoop() {
        pingTask?.cancel()
        let interval = config.pingIntervalSeconds
        guard interval > 0 else { return }
        pingTask = Task { [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(nanoseconds: UInt64(interval * 1_000_000_000))
                if Task.isCancelled { break }
                await self?.sendPingNow()
            }
        }
    }

    private func sendSubscribe(topic: String, fromSeq: Int64) async {
        var sub = Guildhall_V1_Subscribe()
        sub.topic = topic
        sub.fromSeq = fromSeq
        var frame = Guildhall_V1_ClientFrame()
        frame.subscribe = sub
        await sendClientFrame(frame)
    }

    private func sendClientFrame(_ frame: Guildhall_V1_ClientFrame) async {
        guard let conn = connection else { return }
        try? await sendFrame(frame, over: conn)
    }

    private func sendFrame(_ frame: Guildhall_V1_ClientFrame, over conn: any WebSocketConnection) async throws {
        switch config.encoding {
        case .binary:
            let data = try GuildProtoCodec.encodeClientFrameBinary(frame)
            try await conn.send(.binary(data))
        case .json:
            let text = try GuildProtoCodec.encodeClientFrameJSON(frame)
            try await conn.send(.text(text))
        }
    }

    private func decodeServerFrame(_ message: WebSocketMessage) throws -> Guildhall_V1_ServerFrame {
        switch message {
        case .binary(let data):
            return try GuildProtoCodec.decodeServerFrame(binaryData: data)
        case .text(let text):
            return try GuildProtoCodec.decodeServerFrame(jsonData: Data(text.utf8))
        }
    }

    private func updateState(_ next: StreamConnectionState) async {
        guard currentState != next else { return }
        currentState = next
        await onState(next)
    }
}
