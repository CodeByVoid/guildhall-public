// GuildHallMacCore — WP-189 Storage, Archive Remote, Off-site Backup Targets, Restore Drills
// & Retention Summary views for P18 › Storage, archive and backups (reusable in P28 steps 8 & 9).

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI
#if canImport(AppKit)
import AppKit
#endif

// MARK: - Git Archive Remote Section (WP-189 step 5)

public struct AdminArchiveRemoteEditorView: View {
    @Bindable public var viewModel: AdminHubViewModel
    public let locale: GuildLocale

    @State private var urlDraft: String = ""
    @State private var authKind: Guildhall_V1_GitAuthKind = .sshDeployKey
    @State private var tokenDraft: String = ""
    @State private var layout: Guildhall_V1_ArchiveLayout = .singleRepo
    @State private var urlTemplateDraft: String = ""
    @State private var branchTemplateDraft: String = "archive/{project}"
    @State private var copiedPubKey: Bool = false

    public init(viewModel: AdminHubViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    private var readOnlyTip: String { viewModel.readOnlyTooltip(locale: locale) }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            if let remote = viewModel.archiveRemoteDetail {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildStatusBadge(
                        remote.status.protoEnumName,
                        tone: remote.status == .ok ? .success : (remote.status == .failing ? .critical : .neutral)
                    )
                    if let lastPush = remote.lastPushAtMs {
                        Text(MacL10n.string(
                            "mac.storage.archive.lastPush",
                            locale: locale,
                            args: [GuildL10n.formatShortDate(unixMs: lastPush, locale: locale)]
                        ))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    }
                    if let lag = remote.lagSeconds {
                        Text(MacL10n.string("mac.storage.archive.lag", locale: locale, args: [String(lag)]))
                            .font(.ghCaption)
                            .foregroundStyle(lag > 86_400 ? Color.ghStatusWarning : Color.ghTextSecondary)
                    }
                    Spacer()
                }
            } else {
                Text(MacL10n.string("mac.storage.archive.emptyV6", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            // URL & Auth kind
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                TextField(MacL10n.string("mac.storage.archive.urlPlaceholder", locale: locale), text: $urlDraft)
                    .textFieldStyle(.roundedBorder)
                    .font(.ghMonoSmall)
                    .disabled(viewModel.isReadOnly)

                HStack(spacing: GuildTokens.Spacing.s3) {
                    Picker(MacL10n.string("mac.p19.signing.repo.authKind", locale: locale), selection: $authKind) {
                        Text(MacL10n.string("mac.p19.signing.repo.authSSH", locale: locale)).tag(Guildhall_V1_GitAuthKind.sshDeployKey)
                        Text(MacL10n.string("mac.p19.signing.repo.authHTTPS", locale: locale)).tag(Guildhall_V1_GitAuthKind.httpsToken)
                    }
                    .frame(maxWidth: 260)
                    .disabled(viewModel.isReadOnly)

                    Picker(MacL10n.string("mac.storage.archive.layout", locale: locale), selection: $layout) {
                        Text(MacL10n.string("mac.storage.archive.layout.single", locale: locale)).tag(Guildhall_V1_ArchiveLayout.singleRepo)
                        Text(MacL10n.string("mac.storage.archive.layout.perProject", locale: locale)).tag(Guildhall_V1_ArchiveLayout.repoPerProject)
                    }
                    .frame(maxWidth: 260)
                    .disabled(viewModel.isReadOnly)
                }

                if authKind == .httpsToken {
                    let hasSaved = viewModel.archiveRemoteDetail?.secretSet == true && viewModel.archiveRemoteDetail?.authKind == .httpsToken
                    SecureField(
                        hasSaved
                            ? MacL10n.string("mac.p19.signing.repo.tokenSavedReplace", locale: locale)
                            : MacL10n.string("mac.p19.signing.repo.authHTTPS", locale: locale),
                        text: $tokenDraft
                    )
                    .textFieldStyle(.roundedBorder)
                    .font(.ghMonoSmall)
                    .disabled(viewModel.isReadOnly)
                } else if let pubKey = viewModel.archiveRemoteDetail?.sshPublicKey, !pubKey.isEmpty {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(MacL10n.string("mac.storage.archive.sshPubKeyTitle", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            Text(pubKey)
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghTextPrimary)
                                .lineLimit(2)
                                .textSelection(.enabled)
                            Spacer()
                            Button(MacL10n.string(copiedPubKey ? "common.copied" : "common.copy", locale: locale)) {
                                #if canImport(AppKit)
                                NSPasteboard.general.clearContents()
                                NSPasteboard.general.setString(pubKey, forType: .string)
                                #endif
                                copiedPubKey = true
                            }
                        }
                        .padding(GuildTokens.Spacing.s2)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                    }
                }

                if layout == .repoPerProject {
                    TextField(MacL10n.string("mac.storage.archive.urlTemplate", locale: locale), text: $urlTemplateDraft)
                        .textFieldStyle(.roundedBorder)
                        .font(.ghMonoSmall)
                        .disabled(viewModel.isReadOnly)
                } else {
                    TextField(MacL10n.string("mac.storage.archive.branchTemplate", locale: locale), text: $branchTemplateDraft)
                        .textFieldStyle(.roundedBorder)
                        .font(.ghMonoSmall)
                        .disabled(viewModel.isReadOnly)
                }
            }

            // SSH host-key fingerprint confirmation banner
            if let fp = viewModel.pendingArchiveHostKeyFingerprint, !fp.isEmpty {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.lock.swiftUIImage
                        .foregroundStyle(Color.ghStatusWarning)
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(MacL10n.string("mac.storage.archive.confirmHostKeyTitle", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)
                        Text(fp)
                            .font(.ghMonoSmall)
                            .foregroundStyle(Color.ghTextSecondary)
                            .textSelection(.enabled)
                    }
                    Spacer()
                    Button(MacL10n.string("mac.storage.archive.confirmHostKeyAction", locale: locale)) {
                        Task { _ = await viewModel.confirmArchiveHostKeyFingerprint(fp) }
                    }
                    .disabled(viewModel.isReadOnly || viewModel.isMutating)
                }
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghStatusWarningTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            } else if let pinned = viewModel.archiveRemoteDetail?.hostKeyFingerprint, !pinned.isEmpty {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.checkCircle.swiftUIImage
                        .foregroundStyle(Color.ghStatusSuccess)
                    Text(MacL10n.string("mac.storage.archive.pinnedHostKey", locale: locale, args: [pinned]))
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghTextSecondary)
                }
            }

            // Actions
            HStack(spacing: GuildTokens.Spacing.s2) {
                Button(MacL10n.string("common.save", locale: locale)) {
                    let input = AdminArchiveRemoteSaveInput(
                        url: urlDraft,
                        authKind: authKind,
                        token: tokenDraft.isEmpty ? nil : tokenDraft,
                        generateSSHKey: authKind == .sshDeployKey && (viewModel.archiveRemoteDetail?.sshPublicKey.isEmpty ?? true),
                        layout: layout,
                        urlTemplate: urlTemplateDraft,
                        branchTemplate: branchTemplateDraft,
                        expectedVersion: viewModel.archiveRemoteDetail?.version ?? 0
                    )
                    tokenDraft = "" // clear write-only secret from memory
                    Task { _ = await viewModel.saveArchiveRemote(input) }
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating || urlDraft.trimmingCharacters(in: .whitespaces).isEmpty)
                .help(viewModel.isReadOnly ? readOnlyTip : "")

                Button(MacL10n.string("mac.p19.signing.repo.testConnection", locale: locale)) {
                    let draft = AdminArchiveRemoteTestInput(url: urlDraft, authKind: authKind, token: tokenDraft)
                    Task { _ = await viewModel.testArchiveRemote(useSaved: viewModel.archiveRemoteDetail != nil && tokenDraft.isEmpty, draft: draft) }
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")
            }

            // Ordered 6-check Test Connection results list
            if let testResult = viewModel.archiveTestResult ?? viewModel.archiveRemoteDetail?.lastTest {
                ArchiveConnectivityChecksView(result: testResult, locale: locale)
            }
        }
        .onAppear {
            syncFromModel()
        }
    }

    private func syncFromModel() {
        guard let remote = viewModel.archiveRemoteDetail else { return }
        if urlDraft.isEmpty { urlDraft = remote.url }
        authKind = remote.authKind
        layout = remote.layout
        if urlTemplateDraft.isEmpty { urlTemplateDraft = remote.urlTemplate }
        if !remote.branchTemplate.isEmpty { branchTemplateDraft = remote.branchTemplate }
    }
}

/// Ordered 6-check connectivity list (`archive.check.{dns,tls,hostkey,auth,read,write}`) with green/red marks.
public struct ArchiveConnectivityChecksView: View {
    public let result: AdminTestResultItem
    public let locale: GuildLocale

    public init(result: AdminTestResultItem, locale: GuildLocale) {
        self.result = result
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildStatusBadge(
                    result.passed
                        ? MacL10n.string("admin.test.passed", locale: locale)
                        : MacL10n.string("admin.test.failed", locale: locale, args: [result.summary]),
                    tone: result.passed ? .success : .critical,
                    icon: result.passed ? .checkCircle : .alertCritical
                )
                Spacer()
            }

            ForEach(result.checks) { check in
                HStack(alignment: .top, spacing: GuildTokens.Spacing.s2) {
                    (check.passed ? GuildIcon.checkCircle : GuildIcon.alertCritical).swiftUIImage
                        .foregroundStyle(check.passed ? Color.ghStatusSuccess : Color.ghStatusCritical)
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(MacL10n.string(check.archiveCheckLocalizationKey, locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)
                        if !check.errorText.isEmpty {
                            Text(check.errorText)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghStatusCritical)
                        }
                    }
                    Spacer()
                    if check.durationMs > 0 {
                        Text("\(check.durationMs) ms")
                            .font(.ghMonoSmall)
                            .foregroundStyle(Color.ghTextMuted)
                    }
                }
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                .strokeBorder(result.passed ? Color.ghStatusSuccessBorder : Color.ghStatusCriticalBorder, lineWidth: 1)
        )
    }
}

// MARK: - Off-site Backup Targets, Restore Drills & Retention Summary (WP-189 step 5)

public struct AdminBackupTargetsSectionView: View {
    @Bindable public var viewModel: AdminHubViewModel
    public let locale: GuildLocale

    @State private var showAddSheet: Bool = false
    @State private var targetPendingDelete: AdminBackupTargetDetail?
    @State private var deleteConfirmName: String = ""

    // Add target form state
    @State private var draftName: String = ""
    @State private var draftKind: Guildhall_V1_BackupTargetKind = .externalDisk
    @State private var draftMountPath: String = "/Volumes/GuildHallBackup"
    @State private var draftVolumeUUID: String = ""
    @State private var draftNasProtocol: String = "smb"
    @State private var draftNasPath: String = ""
    @State private var draftNasUsername: String = ""
    @State private var draftS3Endpoint: String = ""
    @State private var draftS3Bucket: String = ""
    @State private var draftS3Prefix: String = "guildhall/"
    @State private var draftS3Region: String = "us-east-1"
    @State private var draftS3AccessKey: String = ""
    @State private var draftGitURL: String = ""
    @State private var draftGitAuth: Guildhall_V1_GitAuthKind = .httpsToken
    @State private var draftSecret: String = ""

    public init(viewModel: AdminHubViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    private var readOnlyTip: String { viewModel.readOnlyTooltip(locale: locale) }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            // Backup targets card
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                HStack {
                    GuildIcon.backup.swiftUIImage
                        .foregroundStyle(Color.ghBrandPrimary)
                    Text(MacL10n.string("admin.storage.backup.title", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    Spacer()
                    Button(MacL10n.string("mac.storage.backup.addTarget", locale: locale)) {
                        resetDraft()
                        showAddSheet = true
                    }
                    .disabled(viewModel.isReadOnly || viewModel.isMutating)
                    .help(viewModel.isReadOnly ? readOnlyTip : "")
                }

                if viewModel.backupTargetDetails.isEmpty {
                    let isWarn = viewModel.isDiskSmall
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        if isWarn {
                            GuildIcon.alertWarning.swiftUIImage
                                .foregroundStyle(Color.ghStatusWarning)
                        }
                        Text(MacL10n.string("mac.storage.backup.emptyV6", locale: locale))
                            .font(.ghBodyCompact)
                            .foregroundStyle(isWarn ? Color.ghStatusWarning : Color.ghTextSecondary)
                    }
                    .padding(isWarn ? GuildTokens.Spacing.s3 : GuildTokens.Spacing.s1)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(isWarn ? Color.ghStatusWarningTint : Color.clear)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                } else {
                    ForEach(viewModel.backupTargetDetails) { target in
                        targetRow(target)
                    }
                }
            }

            Divider()

            // Restore drills history & Run now
            restoreDrillsSection

            Divider()

            // Retention summary & capacity line
            retentionSummarySection
        }
        .sheet(isPresented: $showAddSheet) {
            addTargetSheet
        }
        .sheet(item: $targetPendingDelete) { target in
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                Text(MacL10n.string("mac.storage.backup.deleteConfirmTitle", locale: locale, args: [target.name]))
                    .font(.ghTitle)
                Text(MacL10n.string("mac.storage.backup.deleteConfirmBody", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
                TextField(target.name, text: $deleteConfirmName)
                    .textFieldStyle(.roundedBorder)
                HStack {
                    Spacer()
                    Button(MacL10n.string("common.cancel", locale: locale)) {
                        targetPendingDelete = nil
                    }
                    Button(MacL10n.string("common.delete", locale: locale), role: .destructive) {
                        let id = target.id
                        let confirm = deleteConfirmName
                        targetPendingDelete = nil
                        deleteConfirmName = ""
                        Task { await viewModel.deleteBackupTarget(id: id, confirmName: confirm) }
                    }
                    .disabled(deleteConfirmName != target.name)
                }
            }
            .padding(GuildTokens.Spacing.s6)
            .frame(minWidth: 420)
        }
    }

    private func targetRow(_ target: AdminBackupTargetDetail) -> some View {
        let lastTest = viewModel.backupTestResultByTargetID[target.id] ?? target.lastTest
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                Text(target.name)
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                GuildStatusBadge(backupKindLabel(target.kind), tone: .neutral)
                GuildStatusBadge(
                    target.enabled
                        ? MacL10n.string("common.enable", locale: locale)
                        : MacL10n.string("common.disable", locale: locale),
                    tone: target.enabled ? .success : .neutral
                )
                Spacer()
                if let lastBackup = target.lastBackupAtMs {
                    Text(GuildL10n.formatShortDate(unixMs: lastBackup, locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
            }

            if !target.locationSummary.isEmpty {
                Text(target.locationSummary)
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            if let lastTest {
                GuildStatusBadge(
                    lastTest.summary.isEmpty ? lastTest.state : lastTest.summary,
                    tone: lastTest.passed ? .success : .critical,
                    icon: lastTest.passed ? .checkCircle : .alertCritical
                )
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                Button(MacL10n.string("mac.p19.signing.repo.testConnection", locale: locale)) {
                    Task { _ = await viewModel.testBackupTargetConnection(id: target.id) }
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")

                Button(MacL10n.string("mac.storage.backup.testBackupNow", locale: locale)) {
                    Task { _ = await viewModel.runBackupTestNow(targetID: target.id) }
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")

                Button(MacL10n.string("mac.storage.backup.testRestoreLatest", locale: locale)) {
                    Task { _ = await viewModel.runRestoreDrill(targetID: target.id) }
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")

                Spacer()

                Button(MacL10n.string("common.delete", locale: locale), role: .destructive) {
                    deleteConfirmName = ""
                    targetPendingDelete = target
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
    }

    private var restoreDrillsSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack {
                Text(MacL10n.string("mac.storage.drills.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                if let firstTarget = viewModel.backupTargetDetails.first {
                    Button(MacL10n.string("mac.admin.missed.runNow", locale: locale)) {
                        Task { _ = await viewModel.runRestoreDrill(targetID: firstTarget.id) }
                    }
                    .disabled(viewModel.isReadOnly || viewModel.isMutating)
                    .help(viewModel.isReadOnly ? readOnlyTip : "")
                }
            }

            if viewModel.restoreDrills.isEmpty {
                Text(MacL10n.string("mac.storage.drills.empty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.restoreDrills) { drill in
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        (drill.passed ? GuildIcon.checkCircle : GuildIcon.alertCritical).swiftUIImage
                            .foregroundStyle(drill.passed ? Color.ghStatusSuccess : Color.ghStatusCritical)
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            Text("\(drill.targetName) · \(GuildL10n.formatShortDate(unixMs: drill.startedAtMs, locale: locale))")
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                            Text(drill.summary)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        Spacer()
                    }
                    .padding(GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                }
            }
        }
    }

    private var retentionSummarySection: some View {
        let retention = viewModel.retentionSummary
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            Text(MacL10n.string("mac.storage.retention.title", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)
            Text(MacL10n.string("storage.retention.archive", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextPrimary)
            Text(MacL10n.string(
                "mac.storage.retention.backupCounts",
                locale: locale,
                args: [String(retention.hourlyCount), String(retention.dailyCount), String(retention.weeklyCount)]
            ))
            .font(.ghCaption)
            .foregroundStyle(Color.ghTextSecondary)
            Text(MacL10n.string("storage.capacity.archive", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextMuted)
        }
    }

    private var addTargetSheet: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.storage.backup.addTarget", locale: locale))
                .font(.ghTitle)

            TextField(MacL10n.string("mac.storage.backup.targetName", locale: locale), text: $draftName)
                .textFieldStyle(.roundedBorder)

            Picker(MacL10n.string("mac.storage.backup.targetKind", locale: locale), selection: $draftKind) {
                Text(backupKindLabel(.externalDisk)).tag(Guildhall_V1_BackupTargetKind.externalDisk)
                Text(backupKindLabel(.nas)).tag(Guildhall_V1_BackupTargetKind.nas)
                Text(backupKindLabel(.s3)).tag(Guildhall_V1_BackupTargetKind.s3)
                Text(backupKindLabel(.git)).tag(Guildhall_V1_BackupTargetKind.git)
            }
            .pickerStyle(.segmented)

            switch draftKind {
            case .externalDisk:
                TextField(MacL10n.string("mac.storage.backup.mountPath", locale: locale), text: $draftMountPath)
                    .textFieldStyle(.roundedBorder)
                TextField(MacL10n.string("mac.storage.backup.volumeUUID", locale: locale), text: $draftVolumeUUID)
                    .textFieldStyle(.roundedBorder)
            case .nas:
                Picker("Protocol", selection: $draftNasProtocol) {
                    Text("SMB").tag("smb")
                    Text("NFS").tag("nfs")
                }
                .pickerStyle(.segmented)
                TextField(MacL10n.string("mac.storage.backup.nasPath", locale: locale), text: $draftNasPath)
                    .textFieldStyle(.roundedBorder)
                TextField(MacL10n.string("mac.storage.backup.nasUsername", locale: locale), text: $draftNasUsername)
                    .textFieldStyle(.roundedBorder)
                SecureField(MacL10n.string("mac.storage.backup.secretPlaceholder", locale: locale), text: $draftSecret)
                    .textFieldStyle(.roundedBorder)
            case .s3:
                TextField(MacL10n.string("mac.storage.backup.s3Endpoint", locale: locale), text: $draftS3Endpoint)
                    .textFieldStyle(.roundedBorder)
                TextField(MacL10n.string("mac.storage.backup.s3Bucket", locale: locale), text: $draftS3Bucket)
                    .textFieldStyle(.roundedBorder)
                TextField(MacL10n.string("mac.storage.backup.s3Region", locale: locale), text: $draftS3Region)
                    .textFieldStyle(.roundedBorder)
                TextField(MacL10n.string("mac.storage.backup.s3AccessKey", locale: locale), text: $draftS3AccessKey)
                    .textFieldStyle(.roundedBorder)
                SecureField(MacL10n.string("mac.storage.backup.secretPlaceholder", locale: locale), text: $draftSecret)
                    .textFieldStyle(.roundedBorder)
            case .git:
                TextField(MacL10n.string("mac.storage.archive.urlPlaceholder", locale: locale), text: $draftGitURL)
                    .textFieldStyle(.roundedBorder)
                SecureField(MacL10n.string("mac.p19.signing.repo.authHTTPS", locale: locale), text: $draftSecret)
                    .textFieldStyle(.roundedBorder)
            default:
                EmptyView()
            }

            HStack {
                Spacer()
                Button(MacL10n.string("common.cancel", locale: locale)) {
                    showAddSheet = false
                }
                Button(MacL10n.string("common.save", locale: locale)) {
                    let input = AdminBackupTargetSaveInput(
                        name: draftName,
                        kind: draftKind,
                        mountPath: draftMountPath,
                        volumeUUID: draftVolumeUUID,
                        nasProtocol: draftNasProtocol,
                        nasPath: draftNasPath,
                        nasUsername: draftNasUsername,
                        s3Endpoint: draftS3Endpoint,
                        s3Bucket: draftS3Bucket,
                        s3Prefix: draftS3Prefix,
                        s3Region: draftS3Region,
                        s3AccessKeyID: draftS3AccessKey,
                        gitURL: draftGitURL,
                        gitAuthKind: draftGitAuth,
                        secret: draftSecret.isEmpty ? nil : draftSecret,
                        enabled: true
                    )
                    draftSecret = ""
                    showAddSheet = false
                    Task { _ = await viewModel.saveBackupTarget(input) }
                }
                .disabled(draftName.trimmingCharacters(in: .whitespaces).isEmpty)
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 480)
    }

    private func resetDraft() {
        draftName = ""
        draftKind = .externalDisk
        draftMountPath = "/Volumes/GuildHallBackup"
        draftVolumeUUID = ""
        draftSecret = ""
    }

    private func backupKindLabel(_ kind: Guildhall_V1_BackupTargetKind) -> String {
        switch kind {
        case .externalDisk: return MacL10n.string("mac.storage.backup.kind.externalDisk", locale: locale)
        case .nas: return MacL10n.string("mac.storage.backup.kind.nas", locale: locale)
        case .s3: return MacL10n.string("mac.storage.backup.kind.s3", locale: locale)
        case .git: return MacL10n.string("mac.storage.backup.kind.git", locale: locale)
        default: return kind.protoEnumName
        }
    }
}
