// GuildHallMacCore — WP-197 P28 First-run setup V6 steps 6–13 Codable draft models & helpers.
// Persisted safely in GRDB (`kv` table) for quit-and-resume; write-only secrets are NEVER persisted.

import Foundation
import GuildKitCore
import GuildKitL10n

// MARK: - Step 6: Roles & On-duty

public struct SetupMemberOption: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var name: String
    public var feishuAccount: String

    public init(id: String, name: String, feishuAccount: String) {
        self.id = id
        self.name = name
        self.feishuAccount = feishuAccount
    }
}

public struct SetupRolesOnDutyDraft: Codable, Sendable, Equatable, Hashable {
    public var availableMembers: [SetupMemberOption]
    public var ownerMemberID: String
    public var ownerConfirmed: Bool
    public var superAdminIDs: [String]
    public var adminIDs: [String]
    /// Dedicated WP-197 fields creating `executive` role grants.
    public var chairmanFeishuAccount: String
    public var ctoFeishuAccount: String
    public var extraExecutiveAccounts: [String]
    /// Release managers default to empty (WP-197 step 1).
    public var releaseManagerIDs: [String]
    public var onDutyPrimaryID: String
    public var onDutyBackupID: String
    public var isSoloMode: Bool

    public init(
        availableMembers: [SetupMemberOption] = [],
        ownerMemberID: String = "",
        ownerConfirmed: Bool = false,
        superAdminIDs: [String] = [],
        adminIDs: [String] = [],
        chairmanFeishuAccount: String = "",
        ctoFeishuAccount: String = "",
        extraExecutiveAccounts: [String] = [],
        releaseManagerIDs: [String] = [],
        onDutyPrimaryID: String = "",
        onDutyBackupID: String = "",
        isSoloMode: Bool = false
    ) {
        self.availableMembers = availableMembers
        self.ownerMemberID = ownerMemberID
        self.ownerConfirmed = ownerConfirmed
        self.superAdminIDs = superAdminIDs
        self.adminIDs = adminIDs
        self.chairmanFeishuAccount = chairmanFeishuAccount
        self.ctoFeishuAccount = ctoFeishuAccount
        self.extraExecutiveAccounts = extraExecutiveAccounts
        self.releaseManagerIDs = releaseManagerIDs
        self.onDutyPrimaryID = onDutyPrimaryID
        self.onDutyBackupID = onDutyBackupID
        self.isSoloMode = isSoloMode
    }

    /// Pre-fills the single account for every required role in a 1-person company (WP-197 step 1 / Acceptance c).
    public mutating func applySoloPrefillIfSingleAccount() {
        guard availableMembers.count == 1, let solo = availableMembers.first else {
            isSoloMode = false
            return
        }
        isSoloMode = true
        ownerMemberID = solo.id
        ownerConfirmed = true
        if !superAdminIDs.contains(solo.id) { superAdminIDs = [solo.id] }
        if !adminIDs.contains(solo.id) { adminIDs = [solo.id] }
        if onDutyPrimaryID.isEmpty { onDutyPrimaryID = solo.id }
    }

    /// All non-empty executive Feishu accounts to grant `executive` role to.
    public var allExecutiveAccounts: [String] {
        var result: [String] = []
        let candidates = [chairmanFeishuAccount, ctoFeishuAccount] + extraExecutiveAccounts
        for raw in candidates {
            let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
            if !trimmed.isEmpty && !result.contains(trimmed) {
                result.append(trimmed)
            }
        }
        return result
    }
}

// MARK: - Step 7: Build Node (skippable, launches WP-190 wizard)

public struct SetupBuildNodeDraft: Codable, Sendable, Equatable, Hashable {
    public var enrolledNodeIDs: [String]
    public var enrolledNodeNames: [String]

    public init(enrolledNodeIDs: [String] = [], enrolledNodeNames: [String] = []) {
        self.enrolledNodeIDs = enrolledNodeIDs
        self.enrolledNodeNames = enrolledNodeNames
    }
}

// MARK: - Step 8: Git Archive Remote (Test connection MUST pass!)

public struct SetupArchiveRemoteDraft: Codable, Sendable, Equatable, Hashable {
    public var url: String
    /// `"ssh_deploy_key"` or `"https_token"`
    public var authKind: String
    /// `"single_repo"` or `"repo_per_project"`
    public var layout: String
    public var urlTemplate: String
    public var branchTemplate: String
    public var sshPublicKey: String
    public var hostKeyFingerprint: String
    /// Write-only flag; secret itself is NEVER stored here.
    public var secretSaved: Bool
    public var lastTest: SetupTestRunResult?

    public init(
        url: String = "",
        authKind: String = "ssh_deploy_key",
        layout: String = "single_repo",
        urlTemplate: String = "",
        branchTemplate: String = "archive/{project}",
        sshPublicKey: String = "",
        hostKeyFingerprint: String = "",
        secretSaved: Bool = false,
        lastTest: SetupTestRunResult? = nil
    ) {
        self.url = url
        self.authKind = authKind
        self.layout = layout
        self.urlTemplate = urlTemplate
        self.branchTemplate = branchTemplate
        self.sshPublicKey = sshPublicKey
        self.hostKeyFingerprint = hostKeyFingerprint
        self.secretSaved = secretSaved
        self.lastTest = lastTest
    }
}

// MARK: - Step 9: Backup Target ("Test backup now" MUST pass!)

public struct SetupBackupTargetDraft: Codable, Sendable, Equatable, Hashable {
    public var targetID: String
    public var name: String
    /// `"external_disk"`, `"nas"`, `"s3"`, `"git"`
    public var kind: String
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
    public var secretSaved: Bool
    public var lastConnectionTest: SetupTestRunResult?
    public var lastBackupTest: SetupTestRunResult?

    public init(
        targetID: String = "",
        name: String = "",
        kind: String = "external_disk",
        mountPath: String = "/Volumes/GuildHallBackup",
        volumeUUID: String = "",
        nasProtocol: String = "smb",
        nasPath: String = "",
        nasUsername: String = "",
        s3Endpoint: String = "",
        s3Bucket: String = "",
        s3Prefix: String = "guildhall/",
        s3Region: String = "us-east-1",
        s3AccessKeyID: String = "",
        gitURL: String = "",
        secretSaved: Bool = false,
        lastConnectionTest: SetupTestRunResult? = nil,
        lastBackupTest: SetupTestRunResult? = nil
    ) {
        self.targetID = targetID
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
        self.secretSaved = secretSaved
        self.lastConnectionTest = lastConnectionTest
        self.lastBackupTest = lastBackupTest
    }
}

// MARK: - Step 10: Developer Accounts (skippable; `confirmed` gate for shipped platforms)

public struct SetupDeveloperAccountsDraft: Codable, Sendable, Equatable, Hashable {
    public var shipsApple: Bool
    public var shipsAndroid: Bool

    public var appleTeamID: String
    public var appleHolderName: String
    public var appleHolderEmail: String
    public var appleASCKeyPath: String
    /// `"unconfigured"`, `"configured"`, `"confirmed"`, `"failed"`
    public var appleStatus: String
    public var appleLastError: String

    public var playAccountID: String
    public var playOwner: String
    public var playServiceAccountPath: String
    public var playStatus: String
    public var playLastError: String

    public var devinfoRepoURL: String
    public var devinfoLastTest: SetupTestRunResult?

    public init(
        shipsApple: Bool = true,
        shipsAndroid: Bool = true,
        appleTeamID: String = "",
        appleHolderName: String = "",
        appleHolderEmail: String = "",
        appleASCKeyPath: String = "apple/asc/ci-app-manager.p8.sops",
        appleStatus: String = "unconfigured",
        appleLastError: String = "",
        playAccountID: String = "",
        playOwner: String = "",
        playServiceAccountPath: String = "android/play/service-account.json.sops",
        playStatus: String = "unconfigured",
        playLastError: String = "",
        devinfoRepoURL: String = "",
        devinfoLastTest: SetupTestRunResult? = nil
    ) {
        self.shipsApple = shipsApple
        self.shipsAndroid = shipsAndroid
        self.appleTeamID = appleTeamID
        self.appleHolderName = appleHolderName
        self.appleHolderEmail = appleHolderEmail
        self.appleASCKeyPath = appleASCKeyPath
        self.appleStatus = appleStatus
        self.appleLastError = appleLastError
        self.playAccountID = playAccountID
        self.playOwner = playOwner
        self.playServiceAccountPath = playServiceAccountPath
        self.playStatus = playStatus
        self.playLastError = playLastError
        self.devinfoRepoURL = devinfoRepoURL
        self.devinfoLastTest = devinfoLastTest
    }

    /// WP-197 step 1: "Developer accounts confirmed" checklist item is done ONLY when every platform the team ships is `confirmed`.
    public var isAllShippedPlatformsConfirmed: Bool {
        let appleOK = !shipsApple || appleStatus == "confirmed"
        let androidOK = !shipsAndroid || playStatus == "confirmed"
        return (shipsApple || shipsAndroid) && appleOK && androidOK
    }
}

// MARK: - Step 11: UPS Detection (skippable, leaving P18 warning)

public struct SetupUPSCheckResult: Codable, Sendable, Equatable, Hashable {
    public var detected: Bool
    public var onBattery: Bool
    public var percent: Int32
    public var minutesLeft: Int32
    public var modelSummary: String

    public init(
        detected: Bool = false,
        onBattery: Bool = false,
        percent: Int32 = 100,
        minutesLeft: Int32 = 45,
        modelSummary: String = ""
    ) {
        self.detected = detected
        self.onBattery = onBattery
        self.percent = percent
        self.minutesLeft = minutesLeft
        self.modelSummary = modelSummary
    }
}

public struct SetupUPSDraft: Codable, Sendable, Equatable, Hashable {
    public var lastCheck: SetupUPSCheckResult?
    public var skippedLeavingP18Warning: Bool

    public init(lastCheck: SetupUPSCheckResult? = nil, skippedLeavingP18Warning: Bool = false) {
        self.lastCheck = lastCheck
        self.skippedLeavingP18Warning = skippedLeavingP18Warning
    }
}

// MARK: - Step 12: Privacy Notice & Diagnostics Defaults

public struct SetupPrivacyDiagnosticsDraft: Codable, Sendable, Equatable, Hashable {
    public static let defaultNoticeEn: String =
        "Guild Hall records, for each account: the time the Guild Hall app is open and in the foreground (active time); the prompts and messages you send, kept for {days} days; and, if the app crashes, a crash report with the app version, build number, platform, OS version, device class, stack trace, error code and time. You can turn crash reports off in Settings. Guild Hall never records: keystrokes, screen content, activity outside the Guild Hall app, location, camera or microphone, or the text of private threads for ledgers and dashboards."

    public static let defaultNoticeZh: String =
        "Guild Hall 会为每个账号记录：Guild Hall 应用处于打开并在前台的时间（活跃时间）；你发送的提示词和消息，保留 {days} 天；以及应用崩溃时的崩溃报告，内容为应用版本、构建号、平台、系统版本、设备类别、堆栈、错误码和时间。你可以在设置中关闭崩溃报告。Guild Hall 从不记录：按键、屏幕内容、Guild Hall 应用以外的活动、位置、摄像头或麦克风，也不会把私有会话的文字用于台账和仪表盘。"

    public var noticeTextEn: String
    public var noticeTextZh: String
    public var activeTimeEnabled: Bool
    public var crashReportsEnabled: Bool
    public var promptRetentionDays: Int32
    public var crashRetentionDays: Int32
    public var publishedVersion: Int32?

    public init(
        noticeTextEn: String = SetupPrivacyDiagnosticsDraft.defaultNoticeEn,
        noticeTextZh: String = SetupPrivacyDiagnosticsDraft.defaultNoticeZh,
        activeTimeEnabled: Bool = true,
        crashReportsEnabled: Bool = true,
        promptRetentionDays: Int32 = 180,
        crashRetentionDays: Int32 = 90,
        publishedVersion: Int32? = nil
    ) {
        self.noticeTextEn = noticeTextEn
        self.noticeTextZh = noticeTextZh
        self.activeTimeEnabled = activeTimeEnabled
        self.crashReportsEnabled = crashReportsEnabled
        self.promptRetentionDays = promptRetentionDays
        self.crashRetentionDays = crashRetentionDays
        self.publishedVersion = publishedVersion
    }
}

// MARK: - Step 13: Budgets (skippable, Unlimited by default — WP-199)

public struct SetupBudgetsDraft: Codable, Sendable, Equatable, Hashable {
    /// Empty string == `nil` == `"Unlimited"` / `"不限"`.
    public var organizationLimitText: String
    public var projectLimitText: String
    public var memberLimitText: String
    public var threadLimitText: String

    public init(
        organizationLimitText: String = "",
        projectLimitText: String = "",
        memberLimitText: String = "",
        threadLimitText: String = ""
    ) {
        self.organizationLimitText = organizationLimitText
        self.projectLimitText = projectLimitText
        self.memberLimitText = memberLimitText
        self.threadLimitText = threadLimitText
    }

    public static func parseLimitMicro(_ raw: String) -> Int64? {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty, let val = Double(trimmed), val > 0 else { return nil }
        return Int64((val * 1_000_000.0).rounded())
    }

    public var organizationLimitMicro: Int64? { Self.parseLimitMicro(organizationLimitText) }
    public var projectLimitMicro: Int64? { Self.parseLimitMicro(projectLimitText) }
    public var memberLimitMicro: Int64? { Self.parseLimitMicro(memberLimitText) }
    public var threadLimitMicro: Int64? { Self.parseLimitMicro(threadLimitText) }

    public var allUnlimited: Bool {
        organizationLimitMicro == nil
            && projectLimitMicro == nil
            && memberLimitMicro == nil
            && threadLimitMicro == nil
    }
}

/// Summary warning item displayed on the P28 Final Summary page.
public struct SetupSummaryWarning: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String { "\(stepID.rawValue):\(messageKey)" }
    public let stepID: SetupStepID
    public let messageKey: String

    public init(stepID: SetupStepID, messageKey: String) {
        self.stepID = stepID
        self.messageKey = messageKey
    }
}
