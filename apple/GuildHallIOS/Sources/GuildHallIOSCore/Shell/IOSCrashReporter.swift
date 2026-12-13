// GuildHallIOSCore — iOS/iPadOS Crash Capture & My Diagnostics controller (WP-203, WP-206, WP-186, §9.14).
// Rules:
// - Default ON (`me.crash_reports = true`), member opt-out via `SetMyCrashReporting`.
// - Strictly allowlisted fields ONLY (`app_version`, `build`, `platform`, `os_version`, `device_class`,
//   `stack_trace`, `error_code`, `time`). NEVER message text, prompts, file contents, tokens, or credentials.
// - When member opt-out OR admin master switch is off: discards payload in memory and sends ZERO requests.
// - Deleting a report in P17 › My diagnostics removes it from P18 › Diagnostics too.

import Foundation
import GuildKitCore
import GuildKitNet
import Observation
#if os(iOS) && canImport(MetricKit)
import MetricKit
#endif
#if os(iOS) && canImport(UIKit)
import UIKit
#endif

/// One stored diagnostic report visible in P17 › My diagnostics and P18 › Diagnostics.
public struct IOSDiagnosticReport: Identifiable, Sendable, Equatable, Hashable, Codable {
    public let id: String
    public let memberID: String
    public let platform: String
    public let appVersion: String
    public let build: String
    public let osVersion: String
    public let deviceClass: String
    public let errorCode: String
    public let stackHash: String
    public let stackTrace: String
    public let createdAtMs: Int64

    public init(
        id: String,
        memberID: String,
        platform: String = "ios",
        appVersion: String,
        build: String,
        osVersion: String,
        deviceClass: String,
        errorCode: String,
        stackHash: String,
        stackTrace: String,
        createdAtMs: Int64
    ) {
        self.id = id
        self.memberID = memberID
        self.platform = platform
        self.appVersion = appVersion
        self.build = build
        self.osVersion = osVersion
        self.deviceClass = deviceClass
        self.errorCode = errorCode
        self.stackHash = stackHash
        self.stackTrace = stackTrace
        self.createdAtMs = createdAtMs
    }

    public var topFrame: String {
        stackTrace
            .split(separator: "\n")
            .map { $0.trimmingCharacters(in: .whitespaces) }
            .first(where: { !$0.isEmpty }) ?? errorCode
    }
}

#if os(iOS) && canImport(MetricKit)
private final class IOSMetricKitSubscriber: NSObject, MXMetricManagerSubscriber, @unchecked Sendable {
    private let onDiagnostic: @Sendable (String, String, Int64) -> Void

    init(onDiagnostic: @escaping @Sendable (String, String, Int64) -> Void) {
        self.onDiagnostic = onDiagnostic
        super.init()
    }

    func didReceive(_ payloads: [MXDiagnosticPayload]) {
        for payload in payloads {
            let ts = Int64(payload.timeStampEnd.timeIntervalSince1970 * 1000)
            if let crashes = payload.crashDiagnostics {
                for diag in crashes {
                    let stack = String(decoding: diag.callStackTree.jsonRepresentation(), as: UTF8.self)
                    onDiagnostic(stack, diag.terminationReason ?? "MXCrashDiagnostic", ts)
                }
            }
            if let hangs = payload.hangDiagnostics {
                for diag in hangs {
                    let stack = String(decoding: diag.callStackTree.jsonRepresentation(), as: UTF8.self)
                    onDiagnostic(stack, "MXHangDiagnostic", ts)
                }
            }
        }
    }
}
#endif

/// iOS / iPadOS crash reporter wrapping `GuildKitNet.CrashCaptureService` with MetricKit + P17/P18 sync.
@Observable
@MainActor
public final class IOSCrashReporter {
    public let service: CrashCaptureService
    public let platformKind: String
    public private(set) var isMetricKitSubscribed: Bool = false

    #if os(iOS) && canImport(MetricKit)
    private var metricKitSubscriber: IOSMetricKitSubscriber?
    #endif

    public var memberEnabled: Bool { service.memberCrashReportsEnabled }
    public var adminEnabled: Bool { service.adminCrashReportsEnabled }
    public var effectiveEnabled: Bool { service.effectiveEnabled }
    public var uploadedCount: Int { service.uploadedCount }
    public var discardedCount: Int { service.discardedCount }
    public var lastOutcome: CrashHandleOutcome? { service.lastOutcome }

    public init(
        localStore: LocalCrashReportStore = LocalCrashReportStore(),
        transport: any CrashTransport = URLSessionCrashTransport(),
        memberEnabled: Bool = true,
        adminEnabled: Bool = true,
        platformKind: String = IOSCrashReporter.detectPlatformKind(),
        appVersion: String = "0.1.0",
        buildNumber: String = "1",
        osVersion: String = "iOS 18.0",
        deviceClass: String = IOSCrashReporter.detectDeviceClass()
    ) {
        self.platformKind = platformKind
        self.service = CrashCaptureService(
            localStore: localStore,
            transport: transport,
            memberEnabled: memberEnabled,
            adminEnabled: adminEnabled,
            appVersion: appVersion,
            buildNumber: buildNumber,
            osVersion: osVersion,
            deviceClass: deviceClass,
            platform: platformKind
        )
    }

    public func install(installProcessHooks: Bool = false) {
        service.installHandlers(installProcessHooks: installProcessHooks)
        #if os(iOS) && canImport(MetricKit)
        if !isMetricKitSubscribed {
            let sub = IOSMetricKitSubscriber { [weak self] stack, code, ts in
                Task { @MainActor [weak self] in
                    _ = await self?.service.recordLocalOrDiscard(stackTrace: stack, errorCode: code, timeMs: ts)
                }
            }
            metricKitSubscriber = sub
            if installProcessHooks {
                MXMetricManager.shared.add(sub)
            }
            isMetricKitSubscribed = true
        }
        #else
        isMetricKitSubscribed = true
        #endif
    }

    public func updatePolicy(memberEnabled: Bool? = nil, adminEnabled: Bool? = nil) {
        service.updatePolicy(memberEnabled: memberEnabled, adminEnabled: adminEnabled)
    }

    /// Captures a crash report (MetricKit, uncaught exception, or forced test crash).
    /// Discards locally with ZERO network requests when either member or admin switch is off.
    @discardableResult
    public func captureCrash(
        stackTrace: String,
        errorCode: String,
        timeMs: Int64? = nil,
        hubBaseURL: URL?,
        accessToken: String?
    ) async -> CrashHandleOutcome {
        await service.handleCapturedCrash(
            stackTrace: stackTrace,
            errorCode: errorCode,
            timeMs: timeMs,
            hubBaseURL: hubBaseURL,
            accessToken: accessToken
        )
    }

    @discardableResult
    public func flushPending(hubBaseURL: URL, accessToken: String) async -> Int {
        await service.flushPendingReports(hubBaseURL: hubBaseURL, accessToken: accessToken)
    }

    public static func detectPlatformKind() -> String {
        #if os(iOS) && canImport(UIKit)
        return UIDevice.current.userInterfaceIdiom == .pad ? "ipados" : "ios"
        #else
        return "ios"
        #endif
    }

    public static func detectDeviceClass() -> String {
        #if os(iOS) && canImport(UIKit)
        return UIDevice.current.userInterfaceIdiom == .pad ? "iPad" : "iPhone"
        #else
        return "iPhone"
        #endif
    }
}
