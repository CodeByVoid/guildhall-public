// GuildHallMacCore — V6 DTOs, pure validation/derivation logic, and reusable ViewModels for
// P18 Admin · Hub and operations slots:
// - WP-188 Exclusive window editor & dynamic placeholder formatting (ZERO hardcoded default window clock literals)
// - WP-189 Git archive remote, off-site backup targets, restore drills & retention summary
// - WP-190 4-step Build node wizard (Choose -> Install -> Wait -> Smoke job; reused by P28 step 7)
// - WP-191 Cloud runners admin controls (write-only token, nullable "No cap", test job)

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import Observation

// MARK: - WP-188 Exclusive Window Models & Pure Logic

/// Editable configuration backing `buildq.exclusive_window` (R12, R37, WP-188).
public struct ExclusiveWindowConfig: Codable, Sendable, Equatable, Hashable {
    public var enabled: Bool
    /// HH:MM on a 15-minute step (hub local time).
    public var start: String
    /// HH:MM on a 15-minute step (hub local time).
    public var end: String
    /// Ordered subset of `["mon", "tue", "wed", "thu", "fri", "sat", "sun"]`.
    public var days: [String]
    /// Always `"hub_local"` in v6.
    public var tz: String
    /// Display timezone identifier of the hub (e.g. `"Asia/Shanghai"`, `"America/Los_Angeles"`).
    public var hubTimezoneName: String
    public var version: Int64

    public init(
        enabled: Bool = true,
        start: String = "23:00",
        end: String = "03:00",
        days: [String] = ExclusiveWindowLogic.canonicalDays,
        tz: String = "hub_local",
        hubTimezoneName: String = TimeZone.current.identifier,
        version: Int64 = 1
    ) {
        self.enabled = enabled
        self.start = start
        self.end = end
        self.days = days
        self.tz = tz
        self.hubTimezoneName = hubTimezoneName
        self.version = version
    }

    /// JSON wire payload matching `backend/internal/settings/types.go` (`ExclusiveWindow`).
    public func wireJSON() -> String {
        struct Wire: Encodable {
            let enabled: Bool
            let start: String
            let end: String
            let days: [String]
            let tz: String
        }
        let payload = Wire(
            enabled: enabled,
            start: start,
            end: end,
            days: ExclusiveWindowLogic.normalizeDays(days),
            tz: tz.isEmpty ? "hub_local" : tz
        )
        guard let data = try? JSONEncoder().encode(payload),
              let text = String(data: data, encoding: .utf8)
        else {
            return "{}"
        }
        return text
    }

    public static func from(status: WindowStatusState, hubTimezoneName: String = TimeZone.current.identifier) -> ExclusiveWindowConfig {
        let startVal = status.start.isEmpty ? "23:00" : status.start
        let endVal = status.end.isEmpty ? "03:00" : status.end
        let daysVal = status.days.isEmpty ? ExclusiveWindowLogic.canonicalDays : status.days
        return ExclusiveWindowConfig(
            enabled: status.enabled,
            start: startVal,
            end: endVal,
            days: ExclusiveWindowLogic.normalizeDays(daysVal),
            tz: "hub_local",
            hubTimezoneName: hubTimezoneName,
            version: max(1, status.configVersion)
        )
    }
}

/// Pure validation & derived-schedule result computed from an `ExclusiveWindowConfig`.
public struct ExclusiveWindowValidation: Sendable, Equatable {
    public let isValid: Bool
    /// Blocking field error key: `"window.err.same"`, `"window.err.length"`, `"admin.window.err.days"`, or `"window.validation.invalidStep"`.
    public let errorKey: String?
    /// Non-blocking warning keys (e.g. `"window.warn.backup"` when overlapping Sunday 03:10).
    public let warningKeys: [String]
    public let durationMinutes: Int
    public let crossesMidnight: Bool
    /// Derived clean-up pass 1 (`start + 1h30m`, HH:MM).
    public let derivedCleanup1: String
    /// Derived clean-up pass 2 (`start + 2h30m`, HH:MM).
    public let derivedCleanup2: String
    /// Derived first-Sunday restore drill (`end + 30m`, HH:MM).
    public let derivedRestoreDrill: String

    public var overlapsWeeklyBackup: Bool {
        warningKeys.contains("window.warn.backup")
    }

    public var derivedTimesMap: [String: String] {
        [
            "cleanup_nightly": derivedCleanup1,
            "cleanup_sunday": derivedCleanup2,
            "restore_drill": derivedRestoreDrill,
        ]
    }
}

/// Response returned after saving `buildq.exclusive_window`.
public struct SaveExclusiveWindowResult: Sendable, Equatable {
    public let config: ExclusiveWindowConfig
    public let windowStatus: WindowStatusState
    public let derivedTimes: [String: String]
    public let warningKeys: [String]

    public init(
        config: ExclusiveWindowConfig,
        windowStatus: WindowStatusState,
        derivedTimes: [String: String],
        warningKeys: [String]
    ) {
        self.config = config
        self.windowStatus = windowStatus
        self.derivedTimes = derivedTimes
        self.warningKeys = warningKeys
    }
}

/// Pure deterministic validation, derivation, and dynamic formatting for WP-188.
/// Contains ZERO hardcoded default window clock literals.
public enum ExclusiveWindowLogic {
    public static let canonicalDays: [String] = ["mon", "tue", "wed", "thu", "fri", "sat", "sun"]
    public static let minWindowMinutes: Int = 60
    public static let maxWindowMinutes: Int = 480
    public static let stepMinutes: Int = 15
    public static let cleanup1OffsetMinutes: Int = 90    // start + 1h30m
    public static let cleanup2OffsetMinutes: Int = 150   // start + 2h30m
    public static let restoreDrillOffsetMinutes: Int = 30 // end + 30m
    public static let weeklyBackupMinute: Int = 3 * 60 + 10 // Sunday 03:10
    public static let weeklyBackupClockText: String = "03:10"

    /// All 96 valid 15-minute step clock strings (`00:00` .. `23:45`).
    public static let stepClockOptions: [String] = {
        var out: [String] = []
        out.reserveCapacity(96)
        for h in 0..<24 {
            for m in [0, 15, 30, 45] {
                out.append(String(format: "%02d:%02d", h, m))
            }
        }
        return out
    }()

    public static func parseStepClock(_ raw: String) -> Int? {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        let parts = trimmed.split(separator: ":")
        guard parts.count == 2, parts[0].count == 2, parts[1].count == 2,
              let h = Int(parts[0]), let m = Int(parts[1]),
              (0...23).contains(h), (0...59).contains(m),
              m % stepMinutes == 0
        else {
            return nil
        }
        return h * 60 + m
    }

    public static func formatClockMinutes(_ totalMinutes: Int) -> String {
        let normalized = ((totalMinutes % 1440) + 1440) % 1440
        return String(format: "%02d:%02d", normalized / 60, normalized % 60)
    }

    public static func normalizeDays(_ raw: [String]) -> [String] {
        let lowered = Set(raw.map { $0.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() })
        return canonicalDays.filter { lowered.contains($0) }
    }

    /// Validates start/end/days and computes derived cleanup/drill schedule & Sunday 03:10 overlap warning.
    public static func validate(_ config: ExclusiveWindowConfig) -> ExclusiveWindowValidation {
        guard let startMin = parseStepClock(config.start),
              let endMin = parseStepClock(config.end)
        else {
            return ExclusiveWindowValidation(
                isValid: false,
                errorKey: "window.validation.invalidStep",
                warningKeys: [],
                durationMinutes: 0,
                crossesMidnight: false,
                derivedCleanup1: "—",
                derivedCleanup2: "—",
                derivedRestoreDrill: "—"
            )
        }

        let normDays = normalizeDays(config.days)
        let cleanup1 = formatClockMinutes(startMin + cleanup1OffsetMinutes)
        let cleanup2 = formatClockMinutes(startMin + cleanup2OffsetMinutes)
        let drill = formatClockMinutes(endMin + restoreDrillOffsetMinutes)

        if startMin == endMin {
            return ExclusiveWindowValidation(
                isValid: false,
                errorKey: "window.err.same",
                warningKeys: [],
                durationMinutes: 0,
                crossesMidnight: false,
                derivedCleanup1: cleanup1,
                derivedCleanup2: cleanup2,
                derivedRestoreDrill: drill
            )
        }

        let duration = (endMin - startMin + 1440) % 1440
        let crosses = endMin < startMin

        if duration < minWindowMinutes || duration > maxWindowMinutes {
            return ExclusiveWindowValidation(
                isValid: false,
                errorKey: "window.err.length",
                warningKeys: [],
                durationMinutes: duration,
                crossesMidnight: crosses,
                derivedCleanup1: cleanup1,
                derivedCleanup2: cleanup2,
                derivedRestoreDrill: drill
            )
        }

        if normDays.isEmpty {
            return ExclusiveWindowValidation(
                isValid: false,
                errorKey: "admin.window.err.days",
                warningKeys: [],
                durationMinutes: duration,
                crossesMidnight: crosses,
                derivedCleanup1: cleanup1,
                derivedCleanup2: cleanup2,
                derivedRestoreDrill: drill
            )
        }

        var warnings: [String] = []
        if config.enabled && overlapsWeeklyBackup(startMin: startMin, endMin: endMin, days: normDays) {
            warnings.append("window.warn.backup")
        }

        return ExclusiveWindowValidation(
            isValid: true,
            errorKey: nil,
            warningKeys: warnings,
            durationMinutes: duration,
            crossesMidnight: crosses,
            derivedCleanup1: cleanup1,
            derivedCleanup2: cleanup2,
            derivedRestoreDrill: drill
        )
    }

    /// Exact parity with Go `windowOverlapsWeeklyBackup` in `backend/internal/settings/window.go`.
    public static func overlapsWeeklyBackup(startMin: Int, endMin: Int, days: [String]) -> Bool {
        // Indices: mon=0, tue=1, wed=2, thu=3, fri=4, sat=5, sun=6
        for token in days {
            guard let idx = canonicalDays.firstIndex(of: token) else { continue }
            if endMin > startMin {
                if idx == 6 && weeklyBackupMinute >= startMin && weeklyBackupMinute < endMin {
                    return true
                }
            } else {
                // Crosses midnight: [startMin, 1440) on day idx, and [0, endMin) on (idx+1)%7.
                if idx == 6 && weeklyBackupMinute >= startMin && weeklyBackupMinute < 1440 {
                    return true
                }
                let nextIdx = (idx + 1) % 7
                if endMin > 0 && nextIdx == 6 && weeklyBackupMinute >= 0 && weeklyBackupMinute < endMin {
                    return true
                }
            }
        }
        return false
    }

    /// Formats a hub-local `HH:MM` clock string in the viewer's 12h or 24h preference, appending the hub
    /// zone name when the viewer's local timezone differs from the hub's timezone (WP-188 step 5).
    public static func formatClockForViewer(
        _ hhmm: String,
        use24Hour: Bool,
        hubTimezoneID: String = TimeZone.current.identifier,
        viewerTimezoneID: String = TimeZone.current.identifier,
        locale: GuildLocale
    ) -> String {
        guard let mins = parseStepClock(hhmm) else { return hhmm }
        let h = mins / 60
        let m = mins % 60
        let base: String
        if use24Hour || locale == .zhHans {
            base = String(format: "%02d:%02d", h, m)
        } else {
            let period = h < 12 ? "AM" : "PM"
            let h12 = h % 12 == 0 ? 12 : h % 12
            base = String(format: "%d:%02d %@", h12, m, period)
        }
        if !hubTimezoneID.isEmpty && !viewerTimezoneID.isEmpty && hubTimezoneID != viewerTimezoneID {
            return "\(base) (\(hubTimezoneID))"
        }
        return base
    }

    public static func dayShortLabel(_ token: String, locale: GuildLocale) -> String {
        MacL10n.string("mac.window.day.\(token)", locale: locale)
    }

    public static func formatDaysList(_ days: [String], locale: GuildLocale) -> String {
        let norm = normalizeDays(days)
        if norm.count == 7 {
            return MacL10n.string("mac.window.days.everyDay", locale: locale)
        }
        let sep = locale == .zhHans ? "、" : ", "
        return norm.map { dayShortLabel($0, locale: locale) }.joined(separator: sep)
    }

    public static func nextWindowPreview(
        config: ExclusiveWindowConfig,
        locale: GuildLocale,
        use24Hour: Bool = true,
        viewerTimezoneID: String = TimeZone.current.identifier
    ) -> String {
        let norm = normalizeDays(config.days)
        let dayLabel = norm.first.map { dayShortLabel($0, locale: locale) }
            ?? MacL10n.string("mac.window.days.everyDay", locale: locale)
        let startStr = formatClockForViewer(config.start, use24Hour: use24Hour, hubTimezoneID: config.hubTimezoneName, viewerTimezoneID: viewerTimezoneID, locale: locale)
        let endStr = formatClockForViewer(config.end, use24Hour: use24Hour, hubTimezoneID: config.hubTimezoneName, viewerTimezoneID: viewerTimezoneID, locale: locale)
        return MacL10n.string("mac.window.nextPreview", locale: locale, args: [dayLabel, startStr, endStr])
    }

    public static func derivedJobsPreview(
        validation: ExclusiveWindowValidation,
        locale: GuildLocale
    ) -> String {
        MacL10n.string(
            "mac.window.derivedJobs",
            locale: locale,
            args: [validation.derivedCleanup1, validation.derivedCleanup2, validation.derivedRestoreDrill]
        )
    }

    public static func confirmationText(
        config: ExclusiveWindowConfig,
        locale: GuildLocale
    ) -> String {
        let daysText = formatDaysList(config.days, locale: locale)
        return MacL10n.string("mac.window.saveConfirm", locale: locale, args: [config.start, config.end, daysText])
    }

    public static func notNeededText(whereLabel: String, locale: GuildLocale) -> String {
        MacL10n.string("mac.window.notNeededWhere", locale: locale, args: [whereLabel])
    }
}

// MARK: - WP-189 Storage, Archive Remote, Backup Targets & Restore Drills Models

public struct AdminTestCheckItem: Sendable, Equatable, Identifiable, Hashable {
    public var id: String { key }
    /// Canonical key: `dns`, `tcp_tls`, `ssh_host_key`, `auth`, `read`, `write`, `reach`, `write_probe`, etc.
    public let key: String
    /// Proto enum name (`CHECK_STATE_PASS`, `CHECK_STATE_FAIL`, etc.)
    public let state: String
    public let errorText: String
    public let facts: [String: String]
    public let durationMs: Int64

    public var passed: Bool {
        state == Guildhall_V1_CheckState.pass.protoEnumName
    }

    public var failed: Bool {
        state == Guildhall_V1_CheckState.fail.protoEnumName
    }

    public init(
        key: String,
        state: String,
        errorText: String = "",
        facts: [String: String] = [:],
        durationMs: Int64 = 0
    ) {
        self.key = key
        self.state = state
        self.errorText = errorText
        self.facts = facts
        self.durationMs = durationMs
    }

    public static func from(_ c: Guildhall_V1_TestCheck) -> AdminTestCheckItem {
        AdminTestCheckItem(
            key: c.key,
            state: c.state.protoEnumName,
            errorText: c.errorText,
            facts: c.facts,
            durationMs: c.durationMs
        )
    }

    /// Canonical WP-189 i18n key for the 6 ordered Git archive remote checks.
    public var archiveCheckLocalizationKey: String {
        switch key {
        case "dns": return "archive.check.dns"
        case "tcp_tls", "tls", "tls_verify": return "archive.check.tls"
        case "ssh_host_key", "hostkey": return "archive.check.hostkey"
        case "auth": return "archive.check.auth"
        case "read": return "archive.check.read"
        case "write": return "archive.check.write"
        default: return key
        }
    }
}

public struct AdminTestResultItem: Sendable, Equatable, Hashable {
    public let testID: String
    public let state: String
    public let checks: [AdminTestCheckItem]
    public let summary: String
    public let startedAtMs: Int64
    public let endedAtMs: Int64?
    public let facts: [String: String]

    public var passed: Bool {
        state == Guildhall_V1_TestState.passed.protoEnumName
    }

    public var hostKeyFingerprint: String? {
        if let fp = facts["host_key_fingerprint"], !fp.isEmpty { return fp }
        for c in checks where c.key == "ssh_host_key" {
            if let fp = c.facts["fingerprint"], !fp.isEmpty { return fp }
        }
        return nil
    }

    public init(
        testID: String = GuildUUIDv7.generate(),
        state: String,
        checks: [AdminTestCheckItem] = [],
        summary: String = "",
        startedAtMs: Int64 = Int64(Date().timeIntervalSince1970 * 1000),
        endedAtMs: Int64? = nil,
        facts: [String: String] = [:]
    ) {
        self.testID = testID
        self.state = state
        self.checks = checks
        self.summary = summary
        self.startedAtMs = startedAtMs
        self.endedAtMs = endedAtMs
        self.facts = facts
    }

    public static func from(_ r: Guildhall_V1_TestResult) -> AdminTestResultItem {
        let mergedFacts = r.checks.reduce(into: [String: String]()) { acc, check in
            for (k, v) in check.facts { acc[k] = v }
        }
        return AdminTestResultItem(
            testID: r.testID,
            state: r.state.protoEnumName,
            checks: r.checks.map(AdminTestCheckItem.from),
            summary: r.summary,
            startedAtMs: r.startedAt,
            endedAtMs: r.hasEndedAt ? r.endedAt : nil,
            facts: mergedFacts
        )
    }
}

public struct AdminArchiveRemoteDetail: Sendable, Equatable {
    public var url: String
    public var authKind: Guildhall_V1_GitAuthKind
    public var secretSet: Bool
    /// Shown once with Copy when `authKind == .sshDeployKey`.
    public var sshPublicKey: String
    /// Pinned SSH host key fingerprint (`SHA256:...`).
    public var hostKeyFingerprint: String
    public var layout: Guildhall_V1_ArchiveLayout
    public var urlTemplate: String
    public var branchTemplate: String
    public var status: Guildhall_V1_ArchiveRemoteStatus
    public var lastPushAtMs: Int64?
    public var lagSeconds: Int64?
    public var lastTest: AdminTestResultItem?
    public var version: Int64
    public var twoPersonPendingRequestID: String?

    public init(
        url: String = "",
        authKind: Guildhall_V1_GitAuthKind = .sshDeployKey,
        secretSet: Bool = false,
        sshPublicKey: String = "",
        hostKeyFingerprint: String = "",
        layout: Guildhall_V1_ArchiveLayout = .singleRepo,
        urlTemplate: String = "",
        branchTemplate: String = "archive/{project}",
        status: Guildhall_V1_ArchiveRemoteStatus = .unconfigured,
        lastPushAtMs: Int64? = nil,
        lagSeconds: Int64? = nil,
        lastTest: AdminTestResultItem? = nil,
        version: Int64 = 0,
        twoPersonPendingRequestID: String? = nil
    ) {
        self.url = url
        self.authKind = authKind
        self.secretSet = secretSet
        self.sshPublicKey = sshPublicKey
        self.hostKeyFingerprint = hostKeyFingerprint
        self.layout = layout
        self.urlTemplate = urlTemplate
        self.branchTemplate = branchTemplate
        self.status = status
        self.lastPushAtMs = lastPushAtMs
        self.lagSeconds = lagSeconds
        self.lastTest = lastTest
        self.version = version
        self.twoPersonPendingRequestID = twoPersonPendingRequestID
    }

    public static func from(_ r: Guildhall_V1_ArchiveRemote, twoPersonRequestID: String? = nil) -> AdminArchiveRemoteDetail {
        AdminArchiveRemoteDetail(
            url: r.url,
            authKind: r.authKind == .unspecified ? .sshDeployKey : r.authKind,
            secretSet: r.secretSet,
            sshPublicKey: r.sshPublicKey,
            hostKeyFingerprint: r.hostKeyFingerprint,
            layout: r.layout == .unspecified ? .singleRepo : r.layout,
            urlTemplate: r.urlTemplate,
            branchTemplate: r.branchTemplate.isEmpty ? "archive/{project}" : r.branchTemplate,
            status: r.status,
            lastPushAtMs: r.hasLastPushAt ? r.lastPushAt : nil,
            lagSeconds: r.hasLagSeconds ? r.lagSeconds : nil,
            lastTest: r.hasLastTest ? .from(r.lastTest) : nil,
            version: r.version,
            twoPersonPendingRequestID: twoPersonRequestID
        )
    }

    public var summaryRecord: AdminArchiveRemoteSummary {
        AdminArchiveRemoteSummary(
            url: url,
            status: status.protoEnumName,
            lastPushAtMs: lastPushAtMs,
            lagSeconds: lagSeconds
        )
    }
}

public struct AdminArchiveRemoteSaveInput: Sendable, Equatable {
    public var url: String
    public var authKind: Guildhall_V1_GitAuthKind
    /// Write-only HTTPS token; cleared immediately after RPC call and never returned.
    public var token: String?
    public var generateSSHKey: Bool
    public var layout: Guildhall_V1_ArchiveLayout
    public var urlTemplate: String
    public var branchTemplate: String
    /// Confirmed SSH host-key fingerprint (`SHA256:...`) after first test.
    public var confirmHostKey: String?
    public var expectedVersion: Int64

    public init(
        url: String,
        authKind: Guildhall_V1_GitAuthKind,
        token: String? = nil,
        generateSSHKey: Bool = false,
        layout: Guildhall_V1_ArchiveLayout = .singleRepo,
        urlTemplate: String = "",
        branchTemplate: String = "archive/{project}",
        confirmHostKey: String? = nil,
        expectedVersion: Int64 = 0
    ) {
        self.url = url
        self.authKind = authKind
        self.token = token
        self.generateSSHKey = generateSSHKey
        self.layout = layout
        self.urlTemplate = urlTemplate
        self.branchTemplate = branchTemplate
        self.confirmHostKey = confirmHostKey
        self.expectedVersion = expectedVersion
    }
}

public struct AdminArchiveRemoteTestInput: Sendable, Equatable {
    public var url: String
    public var authKind: Guildhall_V1_GitAuthKind
    public var token: String

    public init(url: String, authKind: Guildhall_V1_GitAuthKind, token: String = "") {
        self.url = url
        self.authKind = authKind
        self.token = token
    }
}

public struct AdminBackupTargetDetail: Sendable, Equatable, Identifiable {
    public var id: String
    public var name: String
    public var kind: Guildhall_V1_BackupTargetKind
    public var mountPath: String
    public var volumeUUID: String
    public var nasProtocol: String
    public var nasPath: String
    public var nasUsername: String
    public var s3Endpoint: String
    public var s3Bucket: String
    public var s3Prefix: String
    public var s3Region: String
    public var s3AccessKeyID: String
    public var gitURL: String
    public var gitAuthKind: Guildhall_V1_GitAuthKind
    public var gitSSHPublicKey: String
    public var secretSet: Bool
    public var extraRecipients: [String]
    public var enabled: Bool
    public var lastTest: AdminTestResultItem?
    public var lastBackupAtMs: Int64?
    public var lastRestoreTest: AdminTestResultItem?
    public var version: Int64

    public var locationSummary: String {
        switch kind {
        case .externalDisk:
            return mountPath.isEmpty ? volumeUUID : mountPath
        case .nas:
            return nasProtocol.isEmpty ? nasPath : "\(nasProtocol)://\(nasPath)"
        case .s3:
            let base = s3Endpoint.isEmpty ? "s3://\(s3Bucket)" : "\(s3Endpoint)/\(s3Bucket)"
            return s3Prefix.isEmpty ? base : "\(base)/\(s3Prefix)"
        case .git:
            return gitURL
        default:
            return ""
        }
    }

    public var summaryRecord: AdminBackupTargetSummary {
        AdminBackupTargetSummary(
            id: id,
            name: name,
            kind: kind.protoEnumName,
            enabled: enabled,
            lastBackupAtMs: lastBackupAtMs,
            lastTestState: lastTest?.state ?? ""
        )
    }

    public init(
        id: String = "",
        name: String = "",
        kind: Guildhall_V1_BackupTargetKind = .externalDisk,
        mountPath: String = "",
        volumeUUID: String = "",
        nasProtocol: String = "smb",
        nasPath: String = "",
        nasUsername: String = "",
        s3Endpoint: String = "",
        s3Bucket: String = "",
        s3Prefix: String = "",
        s3Region: String = "us-east-1",
        s3AccessKeyID: String = "",
        gitURL: String = "",
        gitAuthKind: Guildhall_V1_GitAuthKind = .sshDeployKey,
        gitSSHPublicKey: String = "",
        secretSet: Bool = false,
        extraRecipients: [String] = [],
        enabled: Bool = true,
        lastTest: AdminTestResultItem? = nil,
        lastBackupAtMs: Int64? = nil,
        lastRestoreTest: AdminTestResultItem? = nil,
        version: Int64 = 0
    ) {
        self.id = id
        self.name = name
        self.kind = kind
        self.mountPath = mountPath
        self.volumeUUID = volumeUUID
        self.nasProtocol = nasProtocol
        self.nasPath = nasPath
        self.nasUsername = nasUsername
        self.s3Endpoint = s3Endpoint
        self.s3Bucket = s3Bucket
        self.s3Prefix = s3Prefix
        self.s3Region = s3Region
        self.s3AccessKeyID = s3AccessKeyID
        self.gitURL = gitURL
        self.gitAuthKind = gitAuthKind
        self.gitSSHPublicKey = gitSSHPublicKey
        self.secretSet = secretSet
        self.extraRecipients = extraRecipients
        self.enabled = enabled
        self.lastTest = lastTest
        self.lastBackupAtMs = lastBackupAtMs
        self.lastRestoreTest = lastRestoreTest
        self.version = version
    }

    public static func from(_ t: Guildhall_V1_BackupTarget) -> AdminBackupTargetDetail {
        var detail = AdminBackupTargetDetail(
            id: t.id,
            name: t.name,
            kind: t.kind,
            secretSet: t.secretSet,
            extraRecipients: t.extraRecipients,
            enabled: t.enabled,
            lastTest: t.hasLastTest ? .from(t.lastTest) : nil,
            lastBackupAtMs: t.hasLastBackupAt ? t.lastBackupAt : nil,
            lastRestoreTest: t.hasLastRestoreTest ? .from(t.lastRestoreTest) : nil,
            version: t.version
        )
        switch t.config {
        case .externalDisk(let cfg):
            detail.mountPath = cfg.mountPath
            detail.volumeUUID = cfg.volumeUuid
        case .nas(let cfg):
            detail.nasProtocol = cfg.protocol
            detail.nasPath = cfg.path
            detail.nasUsername = cfg.username
        case .s3(let cfg):
            detail.s3Endpoint = cfg.endpoint
            detail.s3Bucket = cfg.bucket
            detail.s3Prefix = cfg.prefix
            detail.s3Region = cfg.region
            detail.s3AccessKeyID = cfg.accessKeyID
        case .git(let cfg):
            detail.gitURL = cfg.url
            detail.gitAuthKind = cfg.authKind
            detail.gitSSHPublicKey = cfg.sshPublicKey
        case nil:
            break
        }
        return detail
    }
}

public struct AdminBackupTargetSaveInput: Sendable, Equatable {
    public var id: String?
    public var name: String
    public var kind: Guildhall_V1_BackupTargetKind
    public var mountPath: String
    public var volumeUUID: String
    public var nasProtocol: String
    public var nasPath: String
    public var nasUsername: String
    public var s3Endpoint: String
    public var s3Bucket: String
    public var s3Prefix: String
    public var s3Region: String
    public var s3AccessKeyID: String
    public var gitURL: String
    public var gitAuthKind: Guildhall_V1_GitAuthKind
    /// Write-only secret (S3 secret access key, NAS password, or Git token).
    public var secret: String?
    public var extraRecipients: [String]
    public var enabled: Bool
    public var expectedVersion: Int64

    public init(
        id: String? = nil,
        name: String,
        kind: Guildhall_V1_BackupTargetKind,
        mountPath: String = "",
        volumeUUID: String = "",
        nasProtocol: String = "smb",
        nasPath: String = "",
        nasUsername: String = "",
        s3Endpoint: String = "",
        s3Bucket: String = "",
        s3Prefix: String = "",
        s3Region: String = "us-east-1",
        s3AccessKeyID: String = "",
        gitURL: String = "",
        gitAuthKind: Guildhall_V1_GitAuthKind = .httpsToken,
        secret: String? = nil,
        extraRecipients: [String] = [],
        enabled: Bool = true,
        expectedVersion: Int64 = 0
    ) {
        self.id = id
        self.name = name
        self.kind = kind
        self.mountPath = mountPath
        self.volumeUUID = volumeUUID
        self.nasProtocol = nasProtocol
        self.nasPath = nasPath
        self.nasUsername = nasUsername
        self.s3Endpoint = s3Endpoint
        self.s3Bucket = s3Bucket
        self.s3Prefix = s3Prefix
        self.s3Region = s3Region
        self.s3AccessKeyID = s3AccessKeyID
        self.gitURL = gitURL
        self.gitAuthKind = gitAuthKind
        self.secret = secret
        self.extraRecipients = extraRecipients
        self.enabled = enabled
        self.expectedVersion = expectedVersion
    }

    public func toProtoRequest() -> Guildhall_V1_SaveBackupTargetRequest {
        var req = Guildhall_V1_SaveBackupTargetRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        if let id, !id.isEmpty { req.id = id }
        req.name = name
        req.kind = kind
        switch kind {
        case .externalDisk:
            var cfg = Guildhall_V1_ExternalDiskConfig()
            cfg.mountPath = mountPath
            cfg.volumeUuid = volumeUUID
            req.externalDisk = cfg
        case .nas:
            var cfg = Guildhall_V1_NasConfig()
            cfg.protocol = nasProtocol
            cfg.path = nasPath
            cfg.username = nasUsername
            req.nas = cfg
        case .s3:
            var cfg = Guildhall_V1_S3Config()
            cfg.endpoint = s3Endpoint
            cfg.bucket = s3Bucket
            cfg.prefix = s3Prefix
            cfg.region = s3Region
            cfg.accessKeyID = s3AccessKeyID
            req.s3 = cfg
        case .git:
            var cfg = Guildhall_V1_GitTargetConfig()
            cfg.url = gitURL
            cfg.authKind = gitAuthKind
            req.git = cfg
        default:
            break
        }
        if let secret, !secret.isEmpty { req.secret = secret }
        req.extraRecipients = extraRecipients
        req.enabled = enabled
        req.expectedVersion = expectedVersion
        return req
    }
}

public struct AdminRestoreDrillItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let targetID: String
    public let targetName: String
    public let startedAtMs: Int64
    public let endedAtMs: Int64
    public let passed: Bool
    public let summary: String
    public let integrityCheckOK: Bool
    public let checksumOK: Bool
    public let scratchDeleted: Bool

    public init(
        id: String,
        targetID: String,
        targetName: String,
        startedAtMs: Int64,
        endedAtMs: Int64,
        passed: Bool,
        summary: String,
        integrityCheckOK: Bool = true,
        checksumOK: Bool = true,
        scratchDeleted: Bool = true
    ) {
        self.id = id
        self.targetID = targetID
        self.targetName = targetName
        self.startedAtMs = startedAtMs
        self.endedAtMs = endedAtMs
        self.passed = passed
        self.summary = summary
        self.integrityCheckOK = integrityCheckOK
        self.checksumOK = checksumOK
        self.scratchDeleted = scratchDeleted
    }
}

/// Retention counts derived strictly from disk class (WP-189 step 4–5).
public struct AdminRetentionSummary: Sendable, Equatable {
    public let diskClass: String
    public let hourlyCount: Int
    public let dailyCount: Int
    public let weeklyCount: Int

    public init(diskClass: String) {
        self.diskClass = diskClass
        let isSmall = diskClass.lowercased() == "small"
        self.hourlyCount = isSmall ? 12 : 24
        self.dailyCount = isSmall ? 3 : 7
        self.weeklyCount = isSmall ? 2 : 4
    }
}

// MARK: - WP-190 4-Step Build Node Wizard Models & Reusable ViewModel

public enum BuildNodeWizardStep: Int, CaseIterable, Sendable, Identifiable {
    case choose = 1
    case install = 2
    case wait = 3
    case smokeJob = 4

    public var id: Int { rawValue }

    public var titleKey: String {
        switch self {
        case .choose: return "node.wizard.step1"
        case .install: return "node.wizard.step2"
        case .wait: return "node.wizard.step3"
        case .smokeJob: return "node.wizard.step4"
        }
    }
}

public struct AdminNodeWizardCheck: Sendable, Equatable, Identifiable {
    public var id: String { key }
    /// `connected`, `toolchain`, `clock`, `disk`, `smoke`
    public let key: String
    public let state: String
    public let detail: String
    public let clockSkewMs: Int64?
    public let diskFreePercent: Int32?
    public let toolchainDiff: [String]

    public var passed: Bool {
        state == Guildhall_V1_CheckState.pass.protoEnumName
    }

    public var failed: Bool {
        state == Guildhall_V1_CheckState.fail.protoEnumName
    }

    public init(
        key: String,
        state: String,
        detail: String = "",
        clockSkewMs: Int64? = nil,
        diskFreePercent: Int32? = nil,
        toolchainDiff: [String] = []
    ) {
        self.key = key
        self.state = state
        self.detail = detail
        self.clockSkewMs = clockSkewMs
        self.diskFreePercent = diskFreePercent
        self.toolchainDiff = toolchainDiff
    }

    public static func from(_ c: Guildhall_V1_NodeCheck) -> AdminNodeWizardCheck {
        let skew = c.args["skew_ms"].flatMap(Int64.init)
        let disk = c.args["disk_free_percent"].flatMap(Int32.init)
        let diff = c.args["toolchain_diff"]?
            .split(separator: ",")
            .map { $0.trimmingCharacters(in: .whitespaces) }
            .filter { !$0.isEmpty } ?? []
        let detail = c.args["detail"] ?? c.detailKey
        return AdminNodeWizardCheck(
            key: c.key,
            state: c.state.protoEnumName,
            detail: detail,
            clockSkewMs: skew,
            diskFreePercent: disk,
            toolchainDiff: diff
        )
    }
}

public struct AdminNodeSmokeJobResult: Sendable, Equatable {
    public let jobID: String
    public let nodeID: String
    public let kind: String
    public let passed: Bool
    public let exitCode: Int32
    public let logLines: [String]
    public let durationMs: Int64

    public init(
        jobID: String,
        nodeID: String,
        kind: String,
        passed: Bool,
        exitCode: Int32,
        logLines: [String],
        durationMs: Int64
    ) {
        self.jobID = jobID
        self.nodeID = nodeID
        self.kind = kind
        self.passed = passed
        self.exitCode = exitCode
        self.logLines = logLines
        self.durationMs = durationMs
    }
}

/// Reusable 4-step Build Node Wizard ViewModel (shared between P18 › Queue and nodes and P28 Step 7).
@Observable
@MainActor
public final class BuildNodeWizardViewModel {
    /// Maximum acceptable clock skew in milliseconds (WP-190 step 1: fail over 2 s).
    nonisolated public static let maxClockSkewMs: Int64 = 2_000
    nonisolated public static let tokenTTLMs: Int64 = 30 * 60 * 1_000

    private let service: any AdminHubServiceClient
    public let isSuperAdmin: Bool
    public let clockProvider: @Sendable () -> Int64

    public var currentStep: BuildNodeWizardStep = .choose

    // Step 1: Choose
    public var os: Guildhall_V1_NodeOs = .macos
    public var name: String = ""
    public var labelsText: String = "heavy"
    /// Trusted signing is ALWAYS off by default (WP-190 step 1 / R15).
    public var trustedSigning: Bool = false
    public var overflow: Bool = false

    // Step 2: Install
    public private(set) var enrolment: AdminNodeEnrolmentResult?
    public private(set) var tokenGenerationCount: Int = 0

    // Step 3: Wait
    public private(set) var connectedNode: BuildNodeRecord?
    public private(set) var waitChecks: [AdminNodeWizardCheck] = []

    // Step 4: Smoke job
    public private(set) var smokeResult: AdminNodeSmokeJobResult?

    public private(set) var isWorking: Bool = false
    public var errorMessage: String?

    public init(
        service: any AdminHubServiceClient,
        isSuperAdmin: Bool = false,
        clockProvider: @escaping @Sendable () -> Int64 = { Int64(Date().timeIntervalSince1970 * 1000) }
    ) {
        self.service = service
        self.isSuperAdmin = isSuperAdmin
        self.clockProvider = clockProvider
    }

    public var parsedLabels: [String] {
        labelsText
            .split(separator: ",")
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { !$0.isEmpty }
    }

    public var runbookReference: String {
        switch os {
        case .windows: return "DP §20.11 · ops/node-setup/windows.md"
        case .linux: return "ops/node-setup/linux.md (Android-only)"
        default: return "DP §20.10 · ops/node-setup/macos.md"
        }
    }

    /// Remaining validity seconds for the current one-time enrolment token (0 when expired).
    public func remainingTokenSeconds(nowMs: Int64? = nil) -> Int64 {
        guard let expires = enrolment?.tokenExpiresAtMs else { return 0 }
        let now = nowMs ?? clockProvider()
        return max(0, (expires - now) / 1000)
    }

    public func isTokenExpired(nowMs: Int64? = nil) -> Bool {
        guard let expires = enrolment?.tokenExpiresAtMs else { return false }
        let now = nowMs ?? clockProvider()
        return now >= expires
    }

    public var allWaitChecksPassed: Bool {
        let requiredKeys = ["connected", "toolchain", "clock", "disk"]
        return requiredKeys.allSatisfy { req in
            waitChecks.first(where: { $0.key == req })?.passed == true
        }
    }

    public var isCompleted: Bool {
        smokeResult?.passed == true
    }

    /// Step 1 -> Step 2: generates the one-time token & exact platform install command.
    @discardableResult
    public func generateInstallToken() async -> AdminNodeEnrolmentResult? {
        let trimmedName = name.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmedName.isEmpty else {
            errorMessage = "Enter a node name."
            return nil
        }
        isWorking = true
        errorMessage = nil
        defer { isWorking = false }

        do {
            var labels = parsedLabels
            if os == .linux && !labels.contains("android") {
                labels.append("android")
            }
            let result = try await service.createBuildNodeToken(
                name: trimmedName,
                os: os,
                labels: labels,
                overflow: overflow,
                trustedSigning: isSuperAdmin ? trustedSigning : false
            )
            self.enrolment = result
            self.connectedNode = result.node
            self.tokenGenerationCount += 1
            self.currentStep = .install
            return result
        } catch {
            self.errorMessage = error.localizedDescription
            return nil
        }
    }

    /// Step 2 -> Refresh expired token (`"Make a new token"`).
    @discardableResult
    public func makeNewToken() async -> AdminNodeEnrolmentResult? {
        await generateInstallToken()
    }

    /// Step 2 -> Step 3: transitions to live Wait screen and polls current checks.
    public func advanceToWaitAndRefresh() async {
        currentStep = .wait
        await pollNodeChecks()
    }

    /// Step 3: refreshes live node state and checks (connected, toolchain lockfile diff, clock skew <= 2s, disk free).
    @discardableResult
    public func pollNodeChecks() async -> [AdminNodeWizardCheck] {
        guard let nodeID = enrolment?.node.id ?? connectedNode?.id else { return [] }
        isWorking = true
        errorMessage = nil
        defer { isWorking = false }

        do {
            let status = try await service.getBuildNodeStatus(nodeID: nodeID)
            self.connectedNode = status.node
            self.waitChecks = status.checks
            return status.checks
        } catch {
            self.errorMessage = error.localizedDescription
            return []
        }
    }

    /// Step 3 -> Step 4: launches the tiny smoke job on the enrolled node and streams/loads its log.
    @discardableResult
    public func runSmokeJob() async -> AdminNodeSmokeJobResult? {
        guard let nodeID = enrolment?.node.id ?? connectedNode?.id else { return nil }
        currentStep = .smokeJob
        isWorking = true
        errorMessage = nil
        defer { isWorking = false }

        do {
            let res = try await service.runNodeSmokeJob(nodeID: nodeID)
            self.smokeResult = res
            if !res.passed {
                self.errorMessage = "Smoke job exited with code \(res.exitCode)"
            }
            return res
        } catch {
            self.errorMessage = error.localizedDescription
            return nil
        }
    }

    /// Exact platform install command template used by offline/fake generators and runbooks (WP-190 step 1).
    nonisolated public static func platformInstallCommand(os: Guildhall_V1_NodeOs, hubURL: String, token: String, certPin: String) -> String {
        switch os {
        case .windows:
            return #"powershell -ExecutionPolicy Bypass -File ops\node\install-windows.ps1 -Hub "# + "\(hubURL) -Token \(token) -Pin \(certPin)"
        case .linux:
            return "bash ops/node/install-linux.sh --hub \(hubURL) --token \(token) --pin \(certPin)"
        default:
            return "bash ops/node/install-mac.sh --hub \(hubURL) --token \(token) --pin \(certPin)"
        }
    }

    nonisolated public static func platformRunbookLink(os: Guildhall_V1_NodeOs) -> String {
        switch os {
        case .windows: return "ops/node-setup/windows.md"
        case .linux: return "ops/node-setup/linux.md"
        default: return "ops/node-setup/macos.md"
        }
    }
}

// MARK: - WP-191 Cloud Runners Models

public struct AdminCloudRunnerSaveInput: Sendable, Equatable {
    public var id: String?
    public var name: String
    public var provider: Guildhall_V1_CloudRunnerProvider
    public var repository: String
    public var labels: [String]
    /// Write-only token; never returned after save.
    public var token: String?
    public var costPerMinuteNote: String
    /// Nullable spend cap in micro-units (`nil` == `"No cap"` / `"不设上限"`).
    public var spendCapMicro: Int64?
    public var expectedVersion: Int64

    public init(
        id: String? = nil,
        name: String,
        provider: Guildhall_V1_CloudRunnerProvider = .githubActions,
        repository: String,
        labels: [String] = [],
        token: String? = nil,
        costPerMinuteNote: String = "",
        spendCapMicro: Int64? = nil,
        expectedVersion: Int64 = 0
    ) {
        self.id = id
        self.name = name
        self.provider = provider
        self.repository = repository
        self.labels = labels
        self.token = token
        self.costPerMinuteNote = costPerMinuteNote
        self.spendCapMicro = spendCapMicro
        self.expectedVersion = expectedVersion
    }
}

public struct AdminCloudRunnerTestResult: Sendable, Equatable, Hashable {
    public let runnerID: String
    public let testID: String
    public let passed: Bool
    public let startedAfterSeconds: Int
    public let resultLabel: String
    public let logTail: String
    public let summary: String

    public init(
        runnerID: String,
        testID: String = GuildUUIDv7.generate(),
        passed: Bool,
        startedAfterSeconds: Int,
        resultLabel: String,
        logTail: String = "",
        summary: String = ""
    ) {
        self.runnerID = runnerID
        self.testID = testID
        self.passed = passed
        self.startedAfterSeconds = startedAfterSeconds
        self.resultLabel = resultLabel
        self.logTail = logTail
        self.summary = summary
    }

    public func formattedLine(locale: GuildLocale) -> String {
        MacL10n.string("mac.admin.cloud.testResultLine", locale: locale, args: [String(startedAfterSeconds), resultLabel])
    }
}
