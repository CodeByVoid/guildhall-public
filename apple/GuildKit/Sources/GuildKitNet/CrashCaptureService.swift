// GuildKitNet — macOS/Apple Crash Capture & Privacy-Safe Diagnostics Transport (WP-186, R39, ADR 0280).
// Rules:
// - Strictly allowlisted payload fields ONLY:
//   app_version, build, platform, os_version, device_class, stack_trace, error_code, time.
// - NEVER captures or transmits message text, prompts, file contents, tokens, or credentials.
// - Enforces <= 256 KiB payload limit matching backend `POST /crash`.
// - On by default (`me.crash_reports == true` && admin master switch on).
// - When member opt-out OR admin switch is off: discards payload locally, deletes local crash files,
//   and makes ZERO network requests.

import Foundation
import GuildKitCore
import Observation
#if canImport(MetricKit)
import MetricKit
#endif
#if canImport(Darwin)
import Darwin
#endif

/// Strictly allowlisted JSON payload for `POST /crash` (WP-186, R39, ADR 0280).
/// Every property corresponds 1:1 with `backend/internal/diagnostics/http.go` `crashJSONPayload`.
/// No other fields exist on this struct so `JSONEncoder` can NEVER emit message text, prompts,
/// file contents, tokens, credentials, or member identity.
public struct CrashReportPayload: Codable, Sendable, Equatable {
    public static let maxPayloadBytes = 256 * 1024

    public let appVersion: String
    public let build: String
    public let platform: String
    public let osVersion: String
    public let deviceClass: String
    public let stackTrace: String
    public let errorCode: String
    public let time: Int64

    enum CodingKeys: String, CodingKey {
        case appVersion = "app_version"
        case build
        case platform
        case osVersion = "os_version"
        case deviceClass = "device_class"
        case stackTrace = "stack_trace"
        case errorCode = "error_code"
        case time
    }

    public init(
        appVersion: String,
        build: String,
        platform: String = "macos",
        osVersion: String,
        deviceClass: String,
        stackTrace: String,
        errorCode: String,
        time: Int64
    ) {
        self.appVersion = appVersion
        self.build = build
        self.platform = platform
        self.osVersion = osVersion
        self.deviceClass = deviceClass
        self.stackTrace = Self.clampStack(stackTrace)
        self.errorCode = errorCode
        self.time = time
    }

    /// Builds a strictly allowlisted payload for the current Apple runtime.
    public static func makeCurrent(
        stackTrace: String,
        errorCode: String,
        appVersion: String? = nil,
        build: String? = nil,
        platform: String = "macos",
        osVersion: String? = nil,
        deviceClass: String? = nil,
        timeMs: Int64? = nil
    ) -> CrashReportPayload {
        let bundle = Bundle.main
        let resolvedVersion = appVersion
            ?? (bundle.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String)
            ?? "0.1.0"
        let resolvedBuild = build
            ?? (bundle.object(forInfoDictionaryKey: "CFBundleVersion") as? String)
            ?? "1"
        let resolvedOS = osVersion ?? ProcessInfo.processInfo.operatingSystemVersionString
        let resolvedDevice = deviceClass ?? Self.detectDeviceClass()
        let resolvedTime = timeMs ?? Int64(Date().timeIntervalSince1970 * 1000)

        return CrashReportPayload(
            appVersion: resolvedVersion,
            build: resolvedBuild,
            platform: platform,
            osVersion: resolvedOS,
            deviceClass: resolvedDevice,
            stackTrace: stackTrace,
            errorCode: errorCode,
            time: resolvedTime
        )
    }

    /// Encodes the payload as strict allowlisted JSON guaranteed to stay within `<= 256 KiB`.
    public func encodedAllowlistJSON() throws -> Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
        var data = try encoder.encode(self)
        if data.count <= Self.maxPayloadBytes {
            return data
        }
        let overhead = max(0, data.count - stackTrace.utf8.count)
        let allowedStackBytes = max(1024, Self.maxPayloadBytes - overhead - 128)
        let truncatedStack = String(decoding: stackTrace.utf8.prefix(allowedStackBytes), as: UTF8.self)
        let trimmed = CrashReportPayload(
            appVersion: appVersion,
            build: build,
            platform: platform,
            osVersion: osVersion,
            deviceClass: deviceClass,
            stackTrace: truncatedStack,
            errorCode: errorCode,
            time: time
        )
        data = try encoder.encode(trimmed)
        return data
    }

    private static func clampStack(_ raw: String) -> String {
        let maxStackChars = 192 * 1024
        if raw.utf8.count <= maxStackChars {
            return raw
        }
        return String(raw.prefix(maxStackChars))
    }

    private static func detectDeviceClass() -> String {
        #if os(macOS)
        var size = 0
        sysctlbyname("hw.model", nil, &size, nil, 0)
        if size > 1 {
            var buf = [CChar](repeating: 0, count: size)
            if sysctlbyname("hw.model", &buf, &size, nil, 0) == 0 {
                let bytes = buf.prefix(while: { $0 != 0 }).map { UInt8(bitPattern: $0) }
                let model = String(decoding: bytes, as: UTF8.self)
                if !model.isEmpty {
                    return model
                }
            }
        }
        return "Mac"
        #elseif os(iOS)
        return "iOS"
        #elseif os(tvOS)
        return "AppleTV"
        #else
        return "Apple"
        #endif
    }
}

/// Response decoded from `POST /crash` (HTTP 201).
public struct CrashUploadResponse: Codable, Sendable, Equatable {
    public let id: String
    public let stackHash: String
    public let symbolicated: Bool

    enum CodingKeys: String, CodingKey {
        case id
        case stackHash = "stack_hash"
        case symbolicated
    }

    public init(id: String, stackHash: String = "", symbolicated: Bool = false) {
        self.id = id
        self.stackHash = stackHash
        self.symbolicated = symbolicated
    }
}

/// Result of attempting to handle or flush a crash report.
public enum CrashHandleOutcome: Sendable, Equatable {
    case uploaded(CrashUploadResponse)
    case queuedLocally(URL)
    case discardedDisabled
    case rejectedByHubCrashReportsOff
    case failed(String)
}

/// Injectable network transport for `POST /crash` (enables deterministic unit tests without live sockets).
public protocol CrashTransport: Sendable {
    func postCrash(
        payload: CrashReportPayload,
        hubBaseURL: URL,
        accessToken: String,
        clientKind: String
    ) async throws -> CrashUploadResponse
}

/// Live `URLSession` transport calling `POST <hubBaseURL>/crash` with Bearer auth and strict allowlisted JSON.
public final class URLSessionCrashTransport: CrashTransport, Sendable {
    private let session: URLSession

    public init(session: URLSession = .shared) {
        self.session = session
    }

    public func postCrash(
        payload: CrashReportPayload,
        hubBaseURL: URL,
        accessToken: String,
        clientKind: String = "macos"
    ) async throws -> CrashUploadResponse {
        let body = try payload.encodedAllowlistJSON()
        guard body.count <= CrashReportPayload.maxPayloadBytes else {
            throw GuildError(code: .invalidArgument, reason: .bodyTooLarge, message: "Crash payload exceeds 256 KiB")
        }

        let endpoint = hubBaseURL.appendingPathComponent("crash")
        var request = URLRequest(url: endpoint)
        request.httpMethod = "POST"
        request.httpBody = body
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        request.setValue(clientKind, forHTTPHeaderField: "x-client-kind")
        if !accessToken.isEmpty {
            request.setValue("Bearer \(accessToken)", forHTTPHeaderField: "Authorization")
        }

        let (data, response) = try await session.data(for: request)
        guard let http = response as? HTTPURLResponse else {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Invalid HTTP response from POST /crash")
        }
        if (200..<300).contains(http.statusCode) {
            if let decoded = try? JSONDecoder().decode(CrashUploadResponse.self, from: data) {
                return decoded
            }
            return CrashUploadResponse(id: GuildULID.generate(prefix: "err_"))
        }
        if http.statusCode == 412 {
            throw GuildError(code: .failedPrecondition, reason: .crashReportsOff, message: "crash_reports_off")
        }
        if http.statusCode == 401 {
            throw GuildError(code: .unauthenticated, reason: .tokenExpired, message: "Unauthenticated POST /crash")
        }
        if http.statusCode == 400 || http.statusCode == 413 {
            throw GuildError(
                code: .invalidArgument,
                reason: http.statusCode == 413 ? .bodyTooLarge : .unknown("invalid_argument"),
                message: "Invalid crash report payload"
            )
        }
        throw GuildError(code: .unavailable, reason: .backendDown, message: "POST /crash failed with HTTP \(http.statusCode)")
    }
}

/// Local file-backed pending crash report store (writes allowlisted JSON on crash, deletes after send or opt-out).
public final class LocalCrashReportStore: Sendable {
    public let directoryURL: URL

    public init(directoryURL: URL? = nil) {
        if let directoryURL {
            self.directoryURL = directoryURL
        } else {
            let base = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
                ?? URL(fileURLWithPath: NSTemporaryDirectory(), isDirectory: true)
            self.directoryURL = base
                .appendingPathComponent("GuildHall", isDirectory: true)
                .appendingPathComponent("PendingCrashes", isDirectory: true)
        }
    }

    public func ensureDirectory() throws {
        try FileManager.default.createDirectory(at: directoryURL, withIntermediateDirectories: true)
    }

    @discardableResult
    public func write(_ payload: CrashReportPayload) throws -> URL {
        try ensureDirectory()
        let fileURL = directoryURL.appendingPathComponent("crash-\(payload.time)-\(UUID().uuidString).json")
        let data = try payload.encodedAllowlistJSON()
        try data.write(to: fileURL, options: .atomic)
        return fileURL
    }

    public func listPendingFiles() -> [URL] {
        guard let urls = try? FileManager.default.contentsOfDirectory(
            at: directoryURL,
            includingPropertiesForKeys: [.creationDateKey],
            options: [.skipsHiddenFiles]
        ) else {
            return []
        }
        return urls
            .filter { $0.pathExtension.lowercased() == "json" }
            .sorted { $0.lastPathComponent < $1.lastPathComponent }
    }

    public func readPayload(at url: URL) throws -> CrashReportPayload {
        let data = try Data(contentsOf: url)
        return try JSONDecoder().decode(CrashReportPayload.self, from: data)
    }

    public func deleteFile(at url: URL) {
        try? FileManager.default.removeItem(at: url)
    }

    public func deleteAllFiles() {
        for url in listPendingFiles() {
            try? FileManager.default.removeItem(at: url)
        }
    }
}

// MARK: - Process Signal & Uncaught Exception Hook Support

/// Thread-safe global box for process-level crash hook context (written only when installed).
private final class ProcessCrashHookState: @unchecked Sendable {
    static let shared = ProcessCrashHookState()
    private let lock = NSLock()
    var enabled: Bool = true
    var pendingDirPath: String = ""
    var appVersion: String = "0.1.0"
    var build: String = "1"
    var osVersion: String = ""
    var deviceClass: String = "Mac"

    func configure(enabled: Bool, directoryURL: URL, appVersion: String, build: String, osVersion: String, deviceClass: String) {
        lock.lock()
        self.enabled = enabled
        self.pendingDirPath = directoryURL.path
        self.appVersion = appVersion
        self.build = build
        self.osVersion = osVersion
        self.deviceClass = deviceClass
        lock.unlock()
    }

    func updateEnabled(_ enabled: Bool) {
        lock.lock()
        self.enabled = enabled
        lock.unlock()
    }

    func snapshot() -> (enabled: Bool, dir: String, appVersion: String, build: String, osVersion: String, deviceClass: String) {
        lock.lock()
        defer { lock.unlock() }
        return (enabled, pendingDirPath, appVersion, build, osVersion, deviceClass)
    }
}

private func guildHallUncaughtExceptionHandler(_ exception: NSException) {
    let snap = ProcessCrashHookState.shared.snapshot()
    guard snap.enabled, !snap.dir.isEmpty else { return }
    let symbols = exception.callStackSymbols.joined(separator: "\n")
    let payload = CrashReportPayload(
        appVersion: snap.appVersion,
        build: snap.build,
        platform: "macos",
        osVersion: snap.osVersion,
        deviceClass: snap.deviceClass,
        stackTrace: symbols.isEmpty ? exception.name.rawValue : symbols,
        errorCode: "NSException:\(exception.name.rawValue)",
        time: Int64(Date().timeIntervalSince1970 * 1000)
    )
    let store = LocalCrashReportStore(directoryURL: URL(fileURLWithPath: snap.dir, isDirectory: true))
    _ = try? store.write(payload)
}

private func guildHallCrashSignalHandler(_ sig: Int32) {
    let snap = ProcessCrashHookState.shared.snapshot()
    if snap.enabled, !snap.dir.isEmpty {
        let symbols = Thread.callStackSymbols.joined(separator: "\n")
        let payload = CrashReportPayload(
            appVersion: snap.appVersion,
            build: snap.build,
            platform: "macos",
            osVersion: snap.osVersion,
            deviceClass: snap.deviceClass,
            stackTrace: symbols.isEmpty ? "signal:\(sig)" : symbols,
            errorCode: "SIGNAL_\(sig)",
            time: Int64(Date().timeIntervalSince1970 * 1000)
        )
        let store = LocalCrashReportStore(directoryURL: URL(fileURLWithPath: snap.dir, isDirectory: true))
        _ = try? store.write(payload)
    }
    signal(sig, SIG_DFL)
    raise(sig)
}

#if canImport(MetricKit) && os(macOS)
private final class MetricKitCrashSubscriber: NSObject, MXMetricManagerSubscriber, @unchecked Sendable {
    private let onCrash: @Sendable (String, String, Int64) -> Void

    init(onCrash: @escaping @Sendable (String, String, Int64) -> Void) {
        self.onCrash = onCrash
        super.init()
    }

    func didReceive(_ payloads: [MXDiagnosticPayload]) {
        for payload in payloads {
            let timestampMs = Int64(payload.timeStampEnd.timeIntervalSince1970 * 1000)
            if let crashes = payload.crashDiagnostics {
                for diag in crashes {
                    let stackData = diag.callStackTree.jsonRepresentation()
                    let stackText = String(decoding: stackData, as: UTF8.self)
                    let code = diag.terminationReason ?? "MXCrashDiagnostic"
                    onCrash(stackText, code, timestampMs)
                }
            }
        }
    }
}
#endif

/// macOS / Apple Crash Capture Service (WP-186, R39).
/// Integrates MetricKit diagnostic payloads plus uncaught-exception and POSIX signal local report writers.
/// Honors both `me.crash_reports` (member switch) and `diagnostics.crash_reports.enabled` (admin master switch).
@Observable
@MainActor
public final class CrashCaptureService {
    public private(set) var memberCrashReportsEnabled: Bool
    public private(set) var adminCrashReportsEnabled: Bool
    public private(set) var isHandlersInstalled: Bool = false
    public private(set) var lastOutcome: CrashHandleOutcome?
    public private(set) var uploadedCount: Int = 0
    public private(set) var discardedCount: Int = 0

    public let localStore: LocalCrashReportStore
    private let transport: any CrashTransport
    private let appVersion: String
    private let buildNumber: String
    private let osVersion: String
    private let deviceClass: String
    private let platform: String

    #if canImport(MetricKit) && os(macOS)
    private var metricKitSubscriber: MetricKitCrashSubscriber?
    #endif

    public var effectiveEnabled: Bool {
        memberCrashReportsEnabled && adminCrashReportsEnabled
    }

    public init(
        localStore: LocalCrashReportStore = LocalCrashReportStore(),
        transport: any CrashTransport = URLSessionCrashTransport(),
        memberEnabled: Bool = true,
        adminEnabled: Bool = true,
        appVersion: String? = nil,
        buildNumber: String? = nil,
        osVersion: String? = nil,
        deviceClass: String? = nil,
        platform: String = "macos"
    ) {
        self.localStore = localStore
        self.transport = transport
        self.memberCrashReportsEnabled = memberEnabled
        self.adminCrashReportsEnabled = adminEnabled
        let template = CrashReportPayload.makeCurrent(
            stackTrace: "",
            errorCode: "",
            appVersion: appVersion,
            build: buildNumber,
            platform: platform,
            osVersion: osVersion,
            deviceClass: deviceClass
        )
        self.appVersion = template.appVersion
        self.buildNumber = template.build
        self.osVersion = template.osVersion
        self.deviceClass = template.deviceClass
        self.platform = platform
    }

    /// Updates member & admin crash-reporting policy; immediately deletes any local pending files when disabled (WP-186 step 6).
    public func updatePolicy(memberEnabled: Bool? = nil, adminEnabled: Bool? = nil) {
        if let memberEnabled {
            self.memberCrashReportsEnabled = memberEnabled
        }
        if let adminEnabled {
            self.adminCrashReportsEnabled = adminEnabled
        }
        ProcessCrashHookState.shared.updateEnabled(effectiveEnabled)
        if !effectiveEnabled {
            localStore.deleteAllFiles()
        }
    }

    /// Installs MetricKit subscriber plus uncaught-exception and POSIX signal handlers.
    /// Set `installProcessHooks: false` in headless unit tests to avoid altering the test runner's signal handlers.
    public func installHandlers(installProcessHooks: Bool = true) {
        guard !isHandlersInstalled else { return }
        isHandlersInstalled = true

        ProcessCrashHookState.shared.configure(
            enabled: effectiveEnabled,
            directoryURL: localStore.directoryURL,
            appVersion: appVersion,
            build: buildNumber,
            osVersion: osVersion,
            deviceClass: deviceClass
        )

        #if canImport(MetricKit) && os(macOS)
        let subscriber = MetricKitCrashSubscriber { [weak self] stack, errorCode, timeMs in
            Task { @MainActor [weak self] in
                guard let self else { return }
                _ = await self.recordLocalOrDiscard(stackTrace: stack, errorCode: errorCode, timeMs: timeMs)
            }
        }
        self.metricKitSubscriber = subscriber
        if installProcessHooks {
            MXMetricManager.shared.add(subscriber)
        }
        #endif

        if installProcessHooks {
            NSSetUncaughtExceptionHandler(guildHallUncaughtExceptionHandler)
            for sig in [SIGABRT, SIGSEGV, SIGBUS, SIGILL, SIGFPE, SIGTRAP] {
                signal(sig, guildHallCrashSignalHandler)
            }
        }
    }

    /// Constructs a strictly allowlisted payload from raw crash diagnostics (no message/prompt/token fields possible).
    public func makePayload(
        stackTrace: String,
        errorCode: String,
        timeMs: Int64? = nil
    ) -> CrashReportPayload {
        CrashReportPayload(
            appVersion: appVersion,
            build: buildNumber,
            platform: platform,
            osVersion: osVersion,
            deviceClass: deviceClass,
            stackTrace: stackTrace,
            errorCode: errorCode,
            time: timeMs ?? Int64(Date().timeIntervalSince1970 * 1000)
        )
    }

    /// Writes a crash report locally for next-launch upload, OR discards & deletes local files if reporting is disabled.
    @discardableResult
    public func recordLocalOrDiscard(
        stackTrace: String,
        errorCode: String,
        timeMs: Int64? = nil
    ) async -> CrashHandleOutcome {
        guard effectiveEnabled else {
            localStore.deleteAllFiles()
            discardedCount += 1
            lastOutcome = .discardedDisabled
            return .discardedDisabled
        }
        let payload = makePayload(stackTrace: stackTrace, errorCode: errorCode, timeMs: timeMs)
        do {
            let fileURL = try localStore.write(payload)
            lastOutcome = .queuedLocally(fileURL)
            return .queuedLocally(fileURL)
        } catch {
            let outcome = CrashHandleOutcome.failed(error.localizedDescription)
            lastOutcome = outcome
            return outcome
        }
    }

    /// Handles a captured crash (MetricKit, uncaught exception, or forced test crash):
    /// - When member opt-out OR admin switch is off: discards locally, deletes local files, sends ZERO requests!
    /// - When enabled and connected: writes locally, sends strictly allowlisted payload to `POST /crash`, and deletes the file on completion.
    @discardableResult
    public func handleCapturedCrash(
        stackTrace: String,
        errorCode: String,
        timeMs: Int64? = nil,
        hubBaseURL: URL?,
        accessToken: String?
    ) async -> CrashHandleOutcome {
        guard effectiveEnabled else {
            localStore.deleteAllFiles()
            discardedCount += 1
            lastOutcome = .discardedDisabled
            return .discardedDisabled
        }

        let payload = makePayload(stackTrace: stackTrace, errorCode: errorCode, timeMs: timeMs)
        let savedFile = try? localStore.write(payload)

        guard let hubBaseURL, let accessToken, !accessToken.isEmpty else {
            if let savedFile {
                lastOutcome = .queuedLocally(savedFile)
                return .queuedLocally(savedFile)
            }
            let outcome = CrashHandleOutcome.failed("Unable to save local crash report")
            lastOutcome = outcome
            return outcome
        }

        do {
            let resp = try await transport.postCrash(
                payload: payload,
                hubBaseURL: hubBaseURL,
                accessToken: accessToken,
                clientKind: platform
            )
            if let savedFile {
                localStore.deleteFile(at: savedFile)
            }
            uploadedCount += 1
            let outcome = CrashHandleOutcome.uploaded(resp)
            lastOutcome = outcome
            return outcome
        } catch let err as GuildError where err.reason == .crashReportsOff {
            if let savedFile {
                localStore.deleteFile(at: savedFile)
            }
            localStore.deleteAllFiles()
            discardedCount += 1
            lastOutcome = .rejectedByHubCrashReportsOff
            return .rejectedByHubCrashReportsOff
        } catch {
            let outcome = CrashHandleOutcome.failed(error.localizedDescription)
            lastOutcome = outcome
            return outcome
        }
    }

    /// Flushes any pending local crash report files on next launch after sign-in.
    /// When disabled (member opt-out OR admin master switch off), deletes all local files and sends ZERO requests!
    @discardableResult
    public func flushPendingReports(hubBaseURL: URL, accessToken: String) async -> Int {
        guard effectiveEnabled else {
            let count = localStore.listPendingFiles().count
            localStore.deleteAllFiles()
            if count > 0 {
                discardedCount += count
            }
            lastOutcome = .discardedDisabled
            return 0
        }

        guard !accessToken.isEmpty else { return 0 }
        let files = localStore.listPendingFiles()
        var sent = 0
        for fileURL in files {
            guard effectiveEnabled else {
                localStore.deleteAllFiles()
                break
            }
            guard let payload = try? localStore.readPayload(at: fileURL) else {
                localStore.deleteFile(at: fileURL)
                continue
            }
            do {
                let resp = try await transport.postCrash(
                    payload: payload,
                    hubBaseURL: hubBaseURL,
                    accessToken: accessToken,
                    clientKind: platform
                )
                localStore.deleteFile(at: fileURL)
                sent += 1
                uploadedCount += 1
                lastOutcome = .uploaded(resp)
            } catch let err as GuildError where err.reason == .crashReportsOff {
                localStore.deleteAllFiles()
                discardedCount += 1
                lastOutcome = .rejectedByHubCrashReportsOff
                break
            } catch {
                lastOutcome = .failed(error.localizedDescription)
            }
        }
        return sent
    }

    /// Number of local pending crash report files currently on disk.
    public var pendingReportCount: Int {
        localStore.listPendingFiles().count
    }
}
