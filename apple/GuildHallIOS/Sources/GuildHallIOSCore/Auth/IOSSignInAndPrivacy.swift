// GuildHallIOSCore — P01 Sign in (ASWebAuthenticationSession + PKCE + Keychain),
// P01 Privacy Notice Gate (blocking until AcceptPrivacyNotice), and P28 First-run setup (read-only).
// Spec: Dev Plan §7.16, §7.18, §9.1, §9.14, WP-203, WP-185, WP-197; Master Plan R35, R38.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation
import SwiftUI

/// Recorded acknowledgement row written on `AcceptPrivacyNotice` / `AckPrivacyNotice` (WP-185, WP-203).
public struct IOSPrivacyAckReceipt: Sendable, Equatable, Codable {
    public let version: Int32
    public let ackedAtMs: Int64
    public let client: String
    public let deviceID: String

    public init(version: Int32, ackedAtMs: Int64, client: String, deviceID: String) {
        self.version = version
        self.ackedAtMs = ackedAtMs
        self.client = client
        self.deviceID = deviceID
    }
}

/// Abstract RPC seam for Privacy Notice fetch and acknowledgement (`GetPrivacyNotice` / `AckPrivacyNotice`).
public protocol IOSPrivacyNoticeGateway: Sendable {
    func fetchPrivacyNotice() async throws -> (version: Int32, textEn: String, textZh: String, contactAdminName: String)
    func acceptPrivacyNotice(version: Int32, client: String, deviceID: String) async throws -> IOSPrivacyAckReceipt
}

/// Live `RPCClient`-backed privacy notice gateway.
public final class RPCPrivacyNoticeGateway: IOSPrivacyNoticeGateway, Sendable {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func fetchPrivacyNotice() async throws -> (version: Int32, textEn: String, textZh: String, contactAdminName: String) {
        let resp = try await rpc.getPrivacyNotice()
        return (
            version: resp.notice.version,
            textEn: resp.notice.textEn,
            textZh: resp.notice.textZh,
            contactAdminName: resp.contactAdminName
        )
    }

    public func acceptPrivacyNotice(version: Int32, client: String, deviceID: String) async throws -> IOSPrivacyAckReceipt {
        let resp = try await rpc.ackPrivacyNotice(version: version, client: client, deviceID: deviceID)
        let ackedVersion = resp.hasPrivacy ? resp.privacy.ackedVersion : version
        return IOSPrivacyAckReceipt(
            version: ackedVersion,
            ackedAtMs: Int64(Date().timeIntervalSince1970 * 1000),
            client: client,
            deviceID: deviceID
        )
    }
}

/// Stateful controller governing the non-dismissible P01 Privacy Notice Gate (WP-203, WP-185).
/// Blocks Home until `acceptPrivacyNotice()` succeeds whenever `currentVersion > ackedVersion`.
@Observable
@MainActor
public final class IOSPrivacyGateController {
    public private(set) var currentVersion: Int32
    public private(set) var ackedVersion: Int32
    public private(set) var ackedAtMs: Int64?
    public private(set) var noticeTextEn: String
    public private(set) var noticeTextZh: String
    public private(set) var contactAdminName: String
    public private(set) var isSubmitting: Bool = false
    public private(set) var errorMessage: String?
    public private(set) var receipts: [IOSPrivacyAckReceipt] = []

    public var clientKind: String
    public var deviceID: String
    private var gateway: (any IOSPrivacyNoticeGateway)?

    public var isBlockingHome: Bool {
        currentVersion > 0 && ackedVersion < currentVersion
    }

    public init(
        currentVersion: Int32 = 1,
        ackedVersion: Int32 = 0,
        noticeTextEn: String = "Guild Hall records foreground app active time, prompts/messages (retained 180 days), and opt-out crash reports.",
        noticeTextZh: String = "百工坊仅记录前台应用活跃时间、提示词与消息（默认保留 180 天）以及可自行关闭的崩溃报告。",
        contactAdminName: String = "Hub Owner",
        clientKind: String = "ios",
        deviceID: String = GuildULID.generate(prefix: "dev_"),
        gateway: (any IOSPrivacyNoticeGateway)? = nil
    ) {
        self.currentVersion = currentVersion
        self.ackedVersion = ackedVersion
        self.noticeTextEn = noticeTextEn
        self.noticeTextZh = noticeTextZh
        self.contactAdminName = contactAdminName
        self.clientKind = clientKind
        self.deviceID = deviceID
        self.gateway = gateway
    }

    public func attachGateway(_ gateway: any IOSPrivacyNoticeGateway) {
        self.gateway = gateway
    }

    /// Checks for a newly published notice version (called after sign-in and on foreground resume).
    public func refreshNotice() async {
        guard let gateway else { return }
        do {
            let fetched = try await gateway.fetchPrivacyNotice()
            currentVersion = fetched.version
            if !fetched.textEn.isEmpty { noticeTextEn = fetched.textEn }
            if !fetched.textZh.isEmpty { noticeTextZh = fetched.textZh }
            if !fetched.contactAdminName.isEmpty { contactAdminName = fetched.contactAdminName }
            errorMessage = nil
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    /// Simulates or applies a newly published privacy notice version from the hub stream.
    public func applyPublishedNotice(version: Int32, textEn: String, textZh: String) {
        currentVersion = version
        noticeTextEn = textEn
        noticeTextZh = textZh
    }

    /// Submits `AcceptPrivacyNotice` / `AckPrivacyNotice`, storing `privacy_ack` and unblocking Home.
    @discardableResult
    public func acceptPrivacyNotice() async -> Bool {
        guard currentVersion > 0 else { return true }
        isSubmitting = true
        errorMessage = nil
        defer { isSubmitting = false }

        do {
            let receipt: IOSPrivacyAckReceipt
            if let gateway {
                receipt = try await gateway.acceptPrivacyNotice(
                    version: currentVersion,
                    client: clientKind,
                    deviceID: deviceID
                )
            } else {
                receipt = IOSPrivacyAckReceipt(
                    version: currentVersion,
                    ackedAtMs: Int64(Date().timeIntervalSince1970 * 1000),
                    client: clientKind,
                    deviceID: deviceID
                )
            }
            ackedVersion = receipt.version
            ackedAtMs = receipt.ackedAtMs
            receipts.append(receipt)
            return true
        } catch {
            errorMessage = error.localizedDescription
            return false
        }
    }
}

/// P01 Sign in with Feishu view (ASWebAuthenticationSession + PKCE + Keychain).
public struct IOSSignInView: View {
    @Binding public var hubURLString: String
    public let locale: GuildLocale
    public let isAuthenticating: Bool
    public let errorMessage: String?
    public let onSignInFeishu: () -> Void
    public let onSignInDevToken: (_ token: String, _ deviceID: String) -> Void
    public let onToggleLocale: () -> Void

    @State private var showDevSection = false
    @State private var devToken = ""
    @State private var devDeviceID = "dev_ios_local"

    public init(
        hubURLString: Binding<String>,
        locale: GuildLocale,
        isAuthenticating: Bool,
        errorMessage: String?,
        onSignInFeishu: @escaping () -> Void,
        onSignInDevToken: @escaping (_ token: String, _ deviceID: String) -> Void,
        onToggleLocale: @escaping () -> Void
    ) {
        self._hubURLString = hubURLString
        self.locale = locale
        self.isAuthenticating = isAuthenticating
        self.errorMessage = errorMessage
        self.onSignInFeishu = onSignInFeishu
        self.onSignInDevToken = onSignInDevToken
        self.onToggleLocale = onToggleLocale
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s5) {
                HStack {
                    GuildIcon.guildMark.swiftUIImage
                        .font(.ghDisplay)
                        .foregroundStyle(Color.ghBrandPrimary)
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(IOSL10n.string("ios.signin.title", locale: locale))
                            .font(.ghTitleLarge)
                            .foregroundStyle(Color.ghTextPrimary)
                        Text(IOSL10n.string("ios.signin.subtitle", locale: locale))
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                    Spacer()
                    Button(action: onToggleLocale) {
                        GuildStatusBadge(locale == .en ? "中文" : "EN", tone: .neutral)
                    }
                    .buttonStyle(.plain)
                }

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                    Text(IOSL10n.string("ios.signin.hubURL", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextSecondary)
                    TextField("https://hub.tailnet.ts.net", text: $hubURLString)
                        .font(.ghBody)
                        .padding(GuildTokens.Spacing.s3)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
                        .overlay(
                            RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous)
                                .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                        )

                    if let errorMessage, !errorMessage.isEmpty {
                        Text(errorMessage)
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghStatusFailed)
                    }

                    Button(action: onSignInFeishu) {
                        HStack {
                            if isAuthenticating {
                                ProgressView()
                            }
                            Text(IOSL10n.string("ios.signin.feishuButton", locale: locale))
                                .font(.ghHeadline)
                        }
                        .frame(maxWidth: .infinity)
                        .padding(.vertical, GuildTokens.Spacing.s3)
                        .background(Color.ghBrandPrimary)
                        .foregroundStyle(Color.ghBrandOnPrimary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                    .disabled(isAuthenticating)
                }
                .guildCardStyle()

                DisclosureGroup(
                    IOSL10n.string("ios.signin.devTokenToggle", locale: locale),
                    isExpanded: $showDevSection
                ) {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                        TextField("gh_dev_token", text: $devToken)
                            .font(.ghMonoSmall)
                            .padding(GuildTokens.Spacing.s2)
                            .background(Color.ghSurfaceSecondary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
                        TextField("dev_ios_local", text: $devDeviceID)
                            .font(.ghMonoSmall)
                            .padding(GuildTokens.Spacing.s2)
                            .background(Color.ghSurfaceSecondary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
                        Button {
                            onSignInDevToken(devToken, devDeviceID)
                        } label: {
                            Text(IOSL10n.string("ios.signin.devTokenButton", locale: locale))
                                .font(.ghLabel)
                                .frame(maxWidth: .infinity)
                                .padding(.vertical, GuildTokens.Spacing.s2)
                                .background(Color.ghBrandPrimaryTint)
                                .foregroundStyle(Color.ghBrandPrimary)
                                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        }
                        .buttonStyle(.plain)
                    }
                    .padding(.top, GuildTokens.Spacing.s2)
                }
                .guildCardStyle()
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
    }
}

/// Full-screen non-dismissible P01 Privacy Notice Gate (WP-203, WP-185, §7.16, §9.14).
/// Displays one button ("I have read this") and "Questions? Contact {admin}" — NO decline/close button.
public struct IOSPrivacyNoticeGateView: View {
    public let controller: IOSPrivacyGateController
    public let snapshot: WhatIsRecordedSnapshot
    @Binding public var locale: GuildLocale
    public let onAccepted: () -> Void

    public init(
        controller: IOSPrivacyGateController,
        snapshot: WhatIsRecordedSnapshot,
        locale: Binding<GuildLocale>,
        onAccepted: @escaping () -> Void = {}
    ) {
        self.controller = controller
        self.snapshot = snapshot
        self._locale = locale
        self.onAccepted = onAccepted
    }

    public var body: some View {
        VStack(spacing: 0) {
            ScrollView {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                    HStack {
                        GuildIcon.privacy.swiftUIImage
                            .font(.ghTitleLarge)
                            .foregroundStyle(Color.ghBrandPrimary)
                        Text(IOSL10n.string("privacy.notice.title", locale: locale))
                            .font(.ghTitleLarge)
                            .foregroundStyle(Color.ghTextPrimary)
                        Spacer()
                        Button {
                            locale = (locale == .en) ? .zhHans : .en
                        } label: {
                            let label = locale == .en
                                ? IOSL10n.string("ios.signin.privacy.switchToZh", locale: locale)
                                : IOSL10n.string("ios.signin.privacy.switchToEn", locale: locale)
                            GuildStatusBadge(label, tone: .info)
                        }
                        .buttonStyle(.plain)
                    }

                    Text("v\(controller.currentVersion)")
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextMuted)

                    WhatIsRecordedCardView(snapshot: snapshot, locale: locale, compact: false)

                    Text(
                        IOSL10n.string(
                            "ios.signin.privacy.contactLink",
                            locale: locale,
                            args: [controller.contactAdminName]
                        )
                    )
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghBrandPrimary)

                    if let err = controller.errorMessage {
                        Text(err)
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghStatusFailed)
                    }
                }
                .padding(GuildTokens.Spacing.s4)
            }

            VStack(spacing: GuildTokens.Spacing.s2) {
                Button {
                    Task {
                        if await controller.acceptPrivacyNotice() {
                            onAccepted()
                        }
                    }
                } label: {
                    HStack {
                        if controller.isSubmitting {
                            ProgressView()
                        }
                        Text(IOSL10n.string("privacy.notice.ack", locale: locale))
                            .font(.ghHeadline)
                    }
                    .frame(maxWidth: .infinity)
                    .padding(.vertical, GuildTokens.Spacing.s3)
                    .background(Color.ghBrandPrimary)
                    .foregroundStyle(Color.ghBrandOnPrimary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)
                .disabled(controller.isSubmitting)
            }
            .padding(GuildTokens.Spacing.s4)
            .background(Color.ghSurfaceElevated)
        }
        .background(Color.ghSurfaceCanvas)
        .interactiveDismissDisabled(true)
    }
}

/// Read-only status of one P28 first-run setup step (13 v6 steps, WP-197, WP-203).
public struct IOSSetupStepProgress: Identifiable, Sendable, Equatable, Hashable {
    public enum Status: String, Sendable, Equatable, Hashable {
        case notStarted
        case inProgress
        case passed
        case failed
        case skipped

        public var tone: GuildBadgeTone {
            switch self {
            case .passed: return .success
            case .inProgress: return .info
            case .failed: return .critical
            case .skipped: return .warning
            case .notStarted: return .neutral
            }
        }

        public func label(locale: GuildLocale) -> String {
            switch self {
            case .passed: return locale == .zhHans ? "已完成" : "Passed"
            case .inProgress: return locale == .zhHans ? "进行中" : "In progress"
            case .failed: return locale == .zhHans ? "失败" : "Failed"
            case .skipped: return locale == .zhHans ? "已跳过" : "Skipped"
            case .notStarted: return locale == .zhHans ? "未开始" : "Not started"
            }
        }
    }

    public let id: Int
    public let key: String
    public let titleEn: String
    public let titleZh: String
    public let status: Status
    public let skippable: Bool
    public let detail: String

    public init(
        id: Int,
        key: String = "",
        titleEn: String,
        titleZh: String,
        status: Status,
        skippable: Bool = false,
        detail: String = ""
    ) {
        self.id = id
        self.key = key
        self.titleEn = titleEn
        self.titleZh = titleZh
        self.status = status
        self.skippable = skippable
        self.detail = detail
    }

    public func title(locale: GuildLocale) -> String {
        locale == .zhHans ? titleZh : titleEn
    }

    public static var defaultV6Steps: [IOSSetupStepProgress] {
        [
            IOSSetupStepProgress(id: 1, key: "organization", titleEn: "Organization & initial projects", titleZh: "组织与初始项目", status: .passed, skippable: false),
            IOSSetupStepProgress(id: 2, key: "hub_profile", titleEn: "Hub profile detection", titleZh: "中枢硬件档位检测", status: .passed, skippable: false, detail: "8 GB baseline"),
            IOSSetupStepProgress(id: 3, key: "provider_accounts", titleEn: "Provider accounts & terms check", titleZh: "服务商账号与条款核查", status: .passed, skippable: false),
            IOSSetupStepProgress(id: 4, key: "toolchains", titleEn: "Toolchain checks", titleZh: "工具链检查", status: .passed, skippable: false),
            IOSSetupStepProgress(id: 5, key: "cleanup_policy", titleEn: "Clean-up policy", titleZh: "磁盘清理策略", status: .passed, skippable: false),
            IOSSetupStepProgress(id: 6, key: "roles_on_duty", titleEn: "Roles & on-duty roster", titleZh: "角色与值班表", status: .passed, skippable: false),
            IOSSetupStepProgress(id: 7, key: "build_node", titleEn: "Build node (optional)", titleZh: "构建节点（可选）", status: .skipped, skippable: true),
            IOSSetupStepProgress(id: 8, key: "archive_remote", titleEn: "Git archive remote", titleZh: "Git 归档远端仓库", status: .passed, skippable: false),
            IOSSetupStepProgress(id: 9, key: "backup_target", titleEn: "Off-site backup target", titleZh: "异地备份目标", status: .passed, skippable: false),
            IOSSetupStepProgress(id: 10, key: "developer_accounts", titleEn: "Developer accounts confirmed", titleZh: "开发者账号确认", status: .inProgress, skippable: true),
            IOSSetupStepProgress(id: 11, key: "ups", titleEn: "UPS detection", titleZh: "UPS 电源检测", status: .passed, skippable: true),
            IOSSetupStepProgress(id: 12, key: "privacy_diagnostics", titleEn: "Privacy notice & diagnostics defaults", titleZh: "隐私告知与诊断默认项", status: .passed, skippable: false),
            IOSSetupStepProgress(id: 13, key: "budgets", titleEn: "Budgets (Unlimited default)", titleZh: "预算设置（默认不限）", status: .skipped, skippable: true, detail: "Unlimited"),
        ]
    }
}

/// P28 First-run setup on iOS/iPadOS (strictly read-only desktop-only message + 13-step progress, WP-203 / WP-197).
public struct IOSSetupReadOnlyView: View {
    public let steps: [IOSSetupStepProgress]
    public let locale: GuildLocale

    public init(steps: [IOSSetupStepProgress] = IOSSetupStepProgress.defaultV6Steps, locale: GuildLocale) {
        self.steps = steps
        self.locale = locale
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.checkCircle.swiftUIImage
                            .font(.ghTitle)
                            .foregroundStyle(Color.ghBrandPrimary)
                        Text(IOSL10n.string("ios.setup.desktopOnlyTitle", locale: locale))
                            .font(.ghHeadline)
                            .foregroundStyle(Color.ghTextPrimary)
                    }
                    Text(IOSL10n.string("ios.setup.desktopOnlyDetail", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                    let passedCount = steps.filter { $0.status == .passed }.count
                    GuildStatusBadge(
                        IOSL10n.string(
                            "ios.setup.progressSummary",
                            locale: locale,
                            args: [String(passedCount), String(steps.count)]
                        ),
                        tone: .info
                    )
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .guildCardStyle()

                ForEach(steps) { step in
                    HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
                        Text("\(step.id)")
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextMuted)
                            .frame(width: GuildTokens.Spacing.s6, alignment: .leading)
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            Text(step.title(locale: locale))
                                .font(.ghBody)
                                .foregroundStyle(Color.ghTextPrimary)
                            if !step.detail.isEmpty {
                                Text(step.detail)
                                    .font(.ghCaption)
                                    .foregroundStyle(Color.ghTextSecondary)
                            }
                        }
                        Spacer()
                        GuildStatusBadge(step.status.label(locale: locale), tone: step.status.tone)
                    }
                    .guildCardStyle()
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p28.title", locale: locale))
    }
}
