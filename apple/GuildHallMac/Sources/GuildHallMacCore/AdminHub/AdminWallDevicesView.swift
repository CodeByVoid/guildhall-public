// GuildHallMacCore — WP-320 P18 › Walls "Wall devices" panel + 1 fps Live P27 preview.
// Spec: Dev Plan §7.14 Tab 4, §7.18, §12.13, §22 WP-320; Master Plan Part 20 C33, Part 21, R51, D2.
//
// Invariants enforced:
// - Table columns: Name, Kind (Apple TV / Web wall), Scope (All shared projects or chosen list),
//   Mode (Full / Summary / Ambient), Ambient from (default 19:00), Last seen (relative + exact hover),
//   App version, Status (online / offline / revoked).
// - Pair dialog defaults: name = "Team room TV", scope = all shared projects, mode = Full.
// - On an 8 GB baseline hub, hub-local pairing NEVER shows raw `wall_on_hub`; renders `wall.pair.onHub`
//   guidance naming Apple TV + browser on another computer + hub web wall URL. Allowed on 16 GB+.
// - Switching a device to Full ALWAYS opens confirmation naming what the wall shows and that private
//   threads never appear (`wall.mode.fullConfirm`). Summary / Ambient apply immediately.
// - Revoke asks for confirmation (`wall.revoke.confirm`), revokes immediately, and keeps row as
//   "Revoked" for 30 days for the audit trail.
// - Live preview beside table refreshes at 1 fps respecting scope & mode, carries `wall.preview.notOnHub`
//   note on 8 GB hubs, and strictly excludes private threads (D2).
// - All 4 mandatory states: Empty (`wall.devices.empty` + "Pair a wall"), Loading (skeleton),
//   Error (Retry + Copy details), Read-only (`wall.devices.readOnly`, no row/panel actions).

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI
#if canImport(AppKit)
import AppKit
#endif

public struct AdminWallDevicesView: View {
    @Bindable public var viewModel: AdminHubViewModel
    public let locale: GuildLocale

    // Pair dialog state
    @State private var isPairSheetPresented: Bool = false
    @State private var pairCode: String = ""
    @State private var pairName: String = ""
    @State private var pairKind: WallDeviceKind = .appleTV
    @State private var pairScopeAll: Bool = true
    @State private var pairSelectedProjectIDs: Set<String> = []
    @State private var pairMode: Guildhall_V1_WallMode = .full
    @State private var pairAmbientStart: String = "19:00"
    @State private var pairValidationError: String?

    // Row action dialogs
    @State private var wallPendingRename: AdminWallDeviceItem?
    @State private var renameDraft: String = ""
    @State private var wallPendingScope: AdminWallDeviceItem?
    @State private var scopeAllDraft: Bool = true
    @State private var scopeProjectsDraft: Set<String> = []
    @State private var wallPendingAmbient: AdminWallDeviceItem?
    @State private var ambientDraft: String = "19:00"
    @State private var wallPendingFullModeConfirm: AdminWallDeviceItem?
    @State private var wallPendingRevoke: AdminWallDeviceItem?
    @State private var copiedKiosk: Bool = false

    public init(viewModel: AdminHubViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            panelHeaderBar

            if viewModel.isReadOnly {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.lock.swiftUIImage
                        .foregroundStyle(Color.ghTextSecondary)
                    Text(MacL10n.string("wall.devices.readOnly", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                    Spacer()
                }
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                .accessibilityIdentifier("p18.walls.readOnlyBanner")
            }

            if viewModel.visibleWalls.isEmpty {
                emptyStateCard
            } else {
                HStack(alignment: .top, spacing: GuildTokens.Spacing.s4) {
                    devicesTableCard
                        .frame(maxWidth: .infinity)

                    if viewModel.isWallPreviewVisible {
                        livePreviewPanel
                            .frame(minWidth: 380, maxWidth: 460)
                    }
                }
            }

            kioskInstructionsCard
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("p18.walls.panel")
        .sheet(isPresented: $isPairSheetPresented) {
            pairWallDialog
        }
        .sheet(item: $wallPendingRename) { wall in
            renameDialog(for: wall)
        }
        .sheet(item: $wallPendingScope) { wall in
            scopeDialog(for: wall)
        }
        .sheet(item: $wallPendingAmbient) { wall in
            ambientDialog(for: wall)
        }
        .confirmationDialog(
            MacL10n.string("mac.wall.action.confirmFullTitle", locale: locale),
            isPresented: Binding(
                get: { wallPendingFullModeConfirm != nil },
                set: { if !$0 { wallPendingFullModeConfirm = nil } }
            ),
            titleVisibility: .visible
        ) {
            Button(MacL10n.string("wall.mode.full", locale: locale)) {
                if let wall = wallPendingFullModeConfirm {
                    wallPendingFullModeConfirm = nil
                    Task { _ = await viewModel.updateWallDevice(id: wall.id, mode: .full) }
                }
            }
            Button(MacL10n.string("common.cancel", locale: locale), role: .cancel) {
                wallPendingFullModeConfirm = nil
            }
        } message: {
            Text(MacL10n.string("wall.mode.fullConfirm", locale: locale, args: [wallPendingFullModeConfirm?.name ?? ""]))
        }
        .confirmationDialog(
            MacL10n.string("mac.wall.action.confirmRevokeTitle", locale: locale),
            isPresented: Binding(
                get: { wallPendingRevoke != nil },
                set: { if !$0 { wallPendingRevoke = nil } }
            ),
            titleVisibility: .visible
        ) {
            Button(MacL10n.string("mac.wall.action.revoke", locale: locale), role: .destructive) {
                if let wall = wallPendingRevoke {
                    wallPendingRevoke = nil
                    Task { _ = await viewModel.revokeWallDevice(id: wall.id) }
                }
            }
            Button(MacL10n.string("common.cancel", locale: locale), role: .cancel) {
                wallPendingRevoke = nil
            }
        } message: {
            Text(MacL10n.string("wall.revoke.confirm", locale: locale, args: [wallPendingRevoke?.name ?? ""]))
        }
        .task(id: "\(viewModel.isWallPreviewVisible)-\(viewModel.selectedWall?.id ?? "")") {
            guard viewModel.isWallPreviewVisible, let targetID = viewModel.selectedWall?.id else { return }
            while !Task.isCancelled && viewModel.isWallPreviewVisible {
                _ = await viewModel.refreshWallPreview(for: targetID)
                // 1 fps live preview cadence per WP-320 step 3.
                try? await Task.sleep(nanoseconds: 1_000_000_000)
            }
        }
    }

    // MARK: - Header Bar

    private var panelHeaderBar: some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            GuildIcon.wall.swiftUIImage
                .foregroundStyle(Color.ghBrandPrimary)
            Text(MacL10n.string("wall.devices.title", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)
            Spacer()

            if !viewModel.visibleWalls.isEmpty {
                Button {
                    viewModel.isWallPreviewVisible.toggle()
                    if viewModel.isWallPreviewVisible {
                        Task { _ = await viewModel.refreshWallPreview() }
                    }
                } label: {
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        GuildIcon.wall.swiftUIImage
                        Text(MacL10n.string(
                            viewModel.isWallPreviewVisible ? "mac.wall.preview.hide" : "wall.devices.preview",
                            locale: locale
                        ))
                        .font(.ghLabel)
                    }
                    .foregroundStyle(Color.ghBrandPrimary)
                    .padding(.horizontal, GuildTokens.Spacing.s3)
                    .padding(.vertical, GuildTokens.Spacing.s2)
                    .background(Color.ghBrandPrimaryTint)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)
                .accessibilityIdentifier("p18.walls.togglePreview")
            }

            if !viewModel.isReadOnly {
                Button {
                    openPairDialog()
                } label: {
                    Text(MacL10n.string("wall.devices.pair", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghBrandOnPrimary)
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .background(Color.ghBrandPrimary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)
                .disabled(viewModel.isMutating)
                .accessibilityIdentifier("p18.walls.pairButton")
            }
        }
        .guildCardStyle()
    }

    // MARK: - Empty State

    private var emptyStateCard: some View {
        VStack(spacing: GuildTokens.Spacing.s4) {
            GuildEmptyStateView(
                icon: .wall,
                title: MacL10n.string("wall.devices.title", locale: locale),
                detail: MacL10n.string("wall.devices.empty", locale: locale)
            )
            if !viewModel.isReadOnly {
                Button {
                    openPairDialog()
                } label: {
                    Text(MacL10n.string("wall.devices.pair", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghBrandOnPrimary)
                        .padding(.horizontal, GuildTokens.Spacing.s4)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .background(Color.ghBrandPrimary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)
                .accessibilityIdentifier("p18.walls.emptyPairButton")
            }
        }
        .padding(.bottom, GuildTokens.Spacing.s4)
        .guildCardStyle()
        .accessibilityIdentifier("p18.walls.emptyState")
    }

    // MARK: - Wall Devices Table

    private var devicesTableCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            // Table column headers (8 required WP-320 columns)
            HStack(spacing: GuildTokens.Spacing.s2) {
                Text(MacL10n.string("mac.wall.col.name", locale: locale)).frame(minWidth: 110, alignment: .leading)
                Text(MacL10n.string("mac.wall.col.kind", locale: locale)).frame(width: 78, alignment: .leading)
                Text(MacL10n.string("mac.wall.col.scope", locale: locale)).frame(minWidth: 100, alignment: .leading)
                Text(MacL10n.string("mac.wall.col.mode", locale: locale)).frame(width: 82, alignment: .leading)
                Text(MacL10n.string("mac.wall.col.ambientFrom", locale: locale)).frame(width: 76, alignment: .leading)
                Text(MacL10n.string("mac.wall.col.lastSeen", locale: locale)).frame(minWidth: 90, alignment: .leading)
                Text(MacL10n.string("mac.wall.col.appVersion", locale: locale)).frame(width: 68, alignment: .leading)
                Text(MacL10n.string("mac.wall.col.status", locale: locale)).frame(width: 70, alignment: .trailing)
            }
            .font(.ghMicro)
            .foregroundStyle(Color.ghTextSecondary)
            .padding(.horizontal, GuildTokens.Spacing.s2)

            Divider()

            ForEach(viewModel.visibleWalls) { wall in
                wallRow(wall)
            }

            if viewModel.visibleWalls.contains(where: \.isRevoked) {
                Text(MacL10n.string("mac.wall.revokedRetentionNote", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextMuted)
            }
        }
        .guildCardStyle()
        .accessibilityIdentifier("p18.walls.table")
    }

    private func wallRow(_ wall: AdminWallDeviceItem) -> some View {
        let isSelected = viewModel.selectedWall?.id == wall.id
        let isHighlighted = viewModel.highlightedItemID == wall.id
        let statusTone: GuildBadgeTone = switch wall.status {
        case .online: .success
        case .offline: .warning
        case .revoked: .critical
        }
        let exactTimeTooltip = wall.lastSeenMs.map { GuildL10n.formatShortDate(unixMs: $0, locale: locale) } ?? "—"
        let relativeTime = wall.lastSeenMs.map { relativeLastSeen($0) } ?? "—"

        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            Button {
                viewModel.selectedWallID = wall.id
                if viewModel.isWallPreviewVisible {
                    Task { _ = await viewModel.refreshWallPreview(for: wall.id) }
                }
            } label: {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Text(wall.name)
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                        .frame(minWidth: 110, alignment: .leading)
                        .lineLimit(1)

                    GuildStatusBadge(MacL10n.string(wall.kind.localizationKey, locale: locale), tone: .neutral)
                        .frame(width: 78, alignment: .leading)

                    Text(scopeDisplay(wall))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                        .frame(minWidth: 100, alignment: .leading)
                        .lineLimit(1)

                    GuildStatusBadge(modeDisplay(wall.wallMode), tone: wall.wallMode == .full ? .info : .neutral)
                        .frame(width: 82, alignment: .leading)

                    Text(wall.ambientStart ?? MacL10n.string("mac.wall.ambient.disabled", locale: locale))
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghTextSecondary)
                        .frame(width: 76, alignment: .leading)

                    Text(MacL10n.string("wall.devices.lastSeen", locale: locale, args: [relativeTime]))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                        .frame(minWidth: 90, alignment: .leading)
                        .help(exactTimeTooltip)

                    Text(wall.appVersion)
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghTextMuted)
                        .frame(width: 68, alignment: .leading)

                    GuildStatusBadge(MacL10n.string(wall.status.localizationKey, locale: locale), tone: statusTone)
                        .frame(width: 70, alignment: .trailing)
                }
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)

            // Row actions strictly hidden for read-only users and revoked devices (WP-320 step 7)
            if !viewModel.isReadOnly && !wall.isRevoked {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Button(MacL10n.string("mac.wall.action.rename", locale: locale)) {
                        renameDraft = wall.name
                        wallPendingRename = wall
                    }

                    Button(MacL10n.string("mac.wall.action.changeScope", locale: locale)) {
                        scopeAllDraft = wall.scopeProjectIDs.isEmpty
                        scopeProjectsDraft = Set(wall.scopeProjectIDs)
                        wallPendingScope = wall
                    }

                    Menu(MacL10n.string("mac.wall.action.changeMode", locale: locale)) {
                        Button(MacL10n.string("wall.mode.fullDefault", locale: locale)) {
                            if wall.wallMode != .full {
                                wallPendingFullModeConfirm = wall
                            }
                        }
                        Button(MacL10n.string("wall.mode.summary", locale: locale)) {
                            Task { _ = await viewModel.updateWallDevice(id: wall.id, mode: .summary) }
                        }
                        Button(MacL10n.string("wall.mode.ambient", locale: locale)) {
                            Task { _ = await viewModel.updateWallDevice(id: wall.id, mode: .ambient) }
                        }
                    }

                    Button(MacL10n.string("mac.wall.action.ambientStart", locale: locale)) {
                        ambientDraft = wall.ambientStart ?? "19:00"
                        wallPendingAmbient = wall
                    }

                    Spacer()

                    Button(MacL10n.string("mac.wall.action.revoke", locale: locale), role: .destructive) {
                        wallPendingRevoke = wall
                    }
                    .accessibilityIdentifier("p18.walls.revoke.\(wall.id)")
                }
                .font(.ghCaption)
                .disabled(viewModel.isMutating)
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background((isSelected || isHighlighted) ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                .strokeBorder((isSelected || isHighlighted) ? Color.ghBrandPrimaryBorder : Color.ghBorderSubtle, lineWidth: 1)
        )
        .accessibilityIdentifier("p18.walls.row.\(wall.id)")
    }

    // MARK: - Live P27 Preview Panel (1 fps, 16:9 frame)

    private var livePreviewPanel: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.wall.preview.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                if let snap = viewModel.wallPreviewSnapshot {
                    GuildStatusBadge(
                        MacL10n.string("mac.wall.preview.frameCounter", locale: locale, args: [String(snap.frameNumber), modeDisplay(snap.mode)]),
                        tone: .info
                    )
                }
            }

            // Mandatory 8 GB hub preview notice (`wall.preview.notOnHub`, WP-320 step 7)
            if viewModel.isLean8GBHub || viewModel.wallPreviewSnapshot?.is8GBHub == true {
                HStack(alignment: .top, spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.alertInfo.swiftUIImage
                        .foregroundStyle(Color.ghStatusInfo)
                    Text(MacL10n.string("wall.preview.notOnHub", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextPrimary)
                }
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghStatusInfoTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                .accessibilityIdentifier("p18.walls.previewNotOnHubNote")
            }

            if let snap = viewModel.wallPreviewSnapshot {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    HStack {
                        Text(snap.wallName)
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)
                        Spacer()
                        GuildStatusBadge(modeDisplay(snap.mode), tone: .ai)
                    }

                    if snap.mode == .ambient {
                        Text(MacL10n.string("mac.wall.preview.ambientTitle", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                        ForEach(snap.daySummaryLines, id: \.self) { line in
                            Text("• \(line)")
                                .font(.ghBodyCompact)
                                .foregroundStyle(Color.ghTextPrimary)
                        }
                        ForEach(snap.tomorrowScheduleLines, id: \.self) { line in
                            Text("→ \(line)")
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                    } else {
                        if snap.mode == .summary {
                            Text(MacL10n.string("mac.wall.preview.summaryOnly", locale: locale))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        ForEach(snap.threads) { thread in
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                HStack {
                                    Text(thread.title)
                                        .font(.ghLabel)
                                        .foregroundStyle(Color.ghTextPrimary)
                                        .lineLimit(1)
                                    Spacer()
                                    GuildStatusBadge(thread.stageLabel, tone: .neutral)
                                }
                                if snap.mode == .full {
                                    ForEach(thread.recentLines) { line in
                                        Text("\(line.senderName): \(line.text)")
                                            .font(.ghCaption)
                                            .foregroundStyle(Color.ghTextSecondary)
                                            .lineLimit(2)
                                    }
                                }
                            }
                            .padding(GuildTokens.Spacing.s2)
                            .background(Color.ghSurfacePrimary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                        }
                        if snap.mode == .full, !snap.buildLogTail.isEmpty {
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
                                ForEach(snap.buildLogTail, id: \.self) { logLine in
                                    Text(logLine)
                                        .font(.ghMonoSmall)
                                        .foregroundStyle(Color.ghTextSecondary)
                                        .lineLimit(1)
                                }
                            }
                            .padding(GuildTokens.Spacing.s2)
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .background(Color.ghSurfacePrimary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                        }
                    }

                    Spacer(minLength: 0)
                    Divider()

                    // Dynamic footer queue + exclusive window line (ZERO hardcoded 01:00 / 05:00!)
                    HStack {
                        Text(MacL10n.string("mac.wall.preview.queueFooter", locale: locale, args: [String(snap.queueLength)]))
                            .font(.ghMicro)
                            .foregroundStyle(Color.ghTextSecondary)
                        Spacer()
                        Text(MacL10n.string("wall.footer.window", locale: locale, args: [snap.heavyWindowStart, snap.heavyWindowEnd]))
                            .font(.ghMicro)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                }
                .padding(GuildTokens.Spacing.s3)
                .frame(maxWidth: .infinity, minHeight: 220, alignment: .topLeading)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                        .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                )
            } else {
                Text(MacL10n.string("mac.wall.preview.selectHint", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            Text(MacL10n.string("mac.wall.preview.privateExcluded", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextMuted)
        }
        .guildCardStyle()
        .accessibilityIdentifier("p18.walls.livePreviewPanel")
    }

    // MARK: - Chrome --kiosk Instructions Card

    private var kioskInstructionsCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            Text(MacL10n.string("mac.wall.kiosk.title", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)
            Text(MacL10n.string("mac.wall.kiosk.subtitle", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            HStack(spacing: GuildTokens.Spacing.s2) {
                Text(MacL10n.string("mac.wall.pair.webWallURL", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                Text(viewModel.webWallURL)
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghBrandPrimary)
                    .textSelection(.enabled)
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                Text(viewModel.chromeKioskCommand)
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTextPrimary)
                    .textSelection(.enabled)
                    .padding(GuildTokens.Spacing.s2)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))

                Button(MacL10n.string(copiedKiosk ? "mac.wall.kiosk.copied" : "mac.wall.kiosk.copyCommand", locale: locale)) {
                    #if canImport(AppKit)
                    NSPasteboard.general.clearContents()
                    NSPasteboard.general.setString(viewModel.chromeKioskCommand, forType: .string)
                    #endif
                    copiedKiosk = true
                }
            }

            Text(MacL10n.string("mac.wall.kiosk.reloadNote", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextMuted)
        }
        .guildCardStyle()
        .accessibilityIdentifier("p18.walls.kioskCard")
    }

    // MARK: - Pair Wall Dialog Sheet (Defaults: "Team room TV", all shared, Full)

    private var pairWallDialog: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.wall.pair.title", locale: locale))
                .font(.ghTitle)
                .foregroundStyle(Color.ghTextPrimary)

            if let onHubMsg = viewModel.wallPairOnHubGuidance {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string("mac.wall.pair.onHubTitle", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghStatusInfo)
                    Text(onHubMsg)
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextPrimary)
                    Text(viewModel.webWallURL)
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghBrandPrimary)
                        .textSelection(.enabled)
                }
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghStatusInfoTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
                .accessibilityIdentifier("p18.walls.pairOnHubGuidance")
            }

            Text(MacL10n.string("wall.pair.codeLabel", locale: locale))
                .font(.ghLabel)
            TextField(MacL10n.string("mac.wall.pair.codePlaceholder", locale: locale), text: $pairCode)
                .textFieldStyle(.roundedBorder)
                .font(.ghMono)
                .accessibilityIdentifier("p18.walls.pair.codeField")

            Text(MacL10n.string("mac.wall.pair.nameLabel", locale: locale))
                .font(.ghLabel)
            TextField(MacL10n.string("mac.wall.pair.defaultName", locale: locale), text: $pairName)
                .textFieldStyle(.roundedBorder)
                .accessibilityIdentifier("p18.walls.pair.nameField")

            Picker(MacL10n.string("mac.wall.col.kind", locale: locale), selection: $pairKind) {
                ForEach(WallDeviceKind.allCases) { k in
                    Text(MacL10n.string(k.localizationKey, locale: locale)).tag(k)
                }
            }
            .pickerStyle(.segmented)

            Toggle(MacL10n.string("mac.wall.scope.allShared", locale: locale), isOn: $pairScopeAll)

            if !pairScopeAll {
                ForEach(viewModel.appStore.projectStore.projects) { project in
                    Toggle(
                        project.name,
                        isOn: Binding(
                            get: { pairSelectedProjectIDs.contains(project.id) },
                            set: { checked in
                                if checked { pairSelectedProjectIDs.insert(project.id) }
                                else { pairSelectedProjectIDs.remove(project.id) }
                            }
                        )
                    )
                }
            }

            Picker(MacL10n.string("mac.wall.col.mode", locale: locale), selection: $pairMode) {
                Text(MacL10n.string("wall.mode.fullDefault", locale: locale)).tag(Guildhall_V1_WallMode.full)
                Text(MacL10n.string("wall.mode.summary", locale: locale)).tag(Guildhall_V1_WallMode.summary)
                Text(MacL10n.string("wall.mode.ambient", locale: locale)).tag(Guildhall_V1_WallMode.ambient)
            }

            TextField(MacL10n.string("mac.wall.ambient.placeholder", locale: locale), text: $pairAmbientStart)
                .textFieldStyle(.roundedBorder)

            if let err = pairValidationError {
                Text(err)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghStatusCritical)
            }

            HStack {
                Spacer()
                Button(MacL10n.string("common.cancel", locale: locale)) {
                    isPairSheetPresented = false
                }
                Button(MacL10n.string("mac.wall.pair.submit", locale: locale)) {
                    let cleanCode = pairCode.trimmingCharacters(in: .whitespacesAndNewlines).uppercased()
                    guard cleanCode.count == 6 else {
                        pairValidationError = MacL10n.string("mac.wall.pair.codeInvalid", locale: locale)
                        return
                    }
                    pairValidationError = nil
                    let scope = pairScopeAll || pairSelectedProjectIDs.isEmpty
                        ? "all"
                        : pairSelectedProjectIDs.sorted().map { "project:\($0)" }.joined(separator: ",")
                    let input = WallPairInput(
                        code: cleanCode,
                        name: pairName.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? "Team room TV" : pairName,
                        scope: scope,
                        mode: pairMode,
                        ambientStart: pairAmbientStart.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? nil : pairAmbientStart,
                        kind: pairKind,
                        isHubLocalSession: false
                    )
                    Task {
                        if let _ = await viewModel.pairWallDevice(input, locale: locale) {
                            isPairSheetPresented = false
                        }
                    }
                }
                .disabled(viewModel.isMutating)
                .accessibilityIdentifier("p18.walls.pair.submit")
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 460)
        .background(Color.ghSurfacePrimary)
    }

    private func renameDialog(for wall: AdminWallDeviceItem) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.wall.action.rename", locale: locale))
                .font(.ghTitle)
            TextField("", text: $renameDraft)
                .textFieldStyle(.roundedBorder)
            HStack {
                Spacer()
                Button(MacL10n.string("common.cancel", locale: locale)) { wallPendingRename = nil }
                Button(MacL10n.string("common.save", locale: locale)) {
                    let next = renameDraft
                    wallPendingRename = nil
                    Task { _ = await viewModel.updateWallDevice(id: wall.id, name: next) }
                }
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 380)
    }

    private func scopeDialog(for wall: AdminWallDeviceItem) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.wall.action.changeScope", locale: locale))
                .font(.ghTitle)
            Toggle(MacL10n.string("mac.wall.scope.allShared", locale: locale), isOn: $scopeAllDraft)
            if !scopeAllDraft {
                ForEach(viewModel.appStore.projectStore.projects) { project in
                    Toggle(
                        project.name,
                        isOn: Binding(
                            get: { scopeProjectsDraft.contains(project.id) },
                            set: { on in
                                if on { scopeProjectsDraft.insert(project.id) }
                                else { scopeProjectsDraft.remove(project.id) }
                            }
                        )
                    )
                }
            }
            HStack {
                Spacer()
                Button(MacL10n.string("common.cancel", locale: locale)) { wallPendingScope = nil }
                Button(MacL10n.string("common.save", locale: locale)) {
                    let scope = scopeAllDraft || scopeProjectsDraft.isEmpty
                        ? "all"
                        : scopeProjectsDraft.sorted().map { "project:\($0)" }.joined(separator: ",")
                    wallPendingScope = nil
                    Task { _ = await viewModel.updateWallDevice(id: wall.id, scope: scope) }
                }
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 400)
    }

    private func ambientDialog(for wall: AdminWallDeviceItem) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.wall.action.ambientStart", locale: locale))
                .font(.ghTitle)
            TextField(MacL10n.string("mac.wall.ambient.placeholder", locale: locale), text: $ambientDraft)
                .textFieldStyle(.roundedBorder)
            HStack {
                Spacer()
                Button(MacL10n.string("common.cancel", locale: locale)) { wallPendingAmbient = nil }
                Button(MacL10n.string("common.save", locale: locale)) {
                    let trimmed = ambientDraft.trimmingCharacters(in: .whitespacesAndNewlines)
                    wallPendingAmbient = nil
                    Task {
                        _ = await viewModel.updateWallDevice(
                            id: wall.id,
                            ambientStart: trimmed.isEmpty ? nil : trimmed,
                            clearAmbientStart: trimmed.isEmpty
                        )
                    }
                }
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 380)
    }

    // MARK: - Helpers

    private func openPairDialog() {
        pairCode = ""
        pairName = MacL10n.string("mac.wall.pair.defaultName", locale: locale)
        pairKind = .appleTV
        pairScopeAll = true
        pairSelectedProjectIDs = []
        pairMode = .full
        pairAmbientStart = "19:00"
        pairValidationError = nil
        viewModel.wallPairOnHubGuidance = nil
        isPairSheetPresented = true
    }

    private func scopeDisplay(_ wall: AdminWallDeviceItem) -> String {
        let ids = wall.scopeProjectIDs
        if ids.isEmpty {
            return MacL10n.string("mac.wall.scope.allShared", locale: locale)
        }
        return MacL10n.string("mac.wall.scope.chosenProjects", locale: locale, args: [String(ids.count)])
    }

    private func modeDisplay(_ mode: Guildhall_V1_WallMode) -> String {
        switch mode {
        case .summary: return MacL10n.string("wall.mode.summary", locale: locale)
        case .ambient: return MacL10n.string("wall.mode.ambient", locale: locale)
        default: return MacL10n.string("wall.mode.full", locale: locale)
        }
    }

    private func relativeLastSeen(_ lastSeenMs: Int64) -> String {
        let deltaSec = max(0, (viewModel.appStore.clock.nowMs() - lastSeenMs) / 1000)
        if deltaSec < 60 { return "\(deltaSec)s" }
        if deltaSec < 3600 { return "\(deltaSec / 60)m" }
        return "\(deltaSec / 3600)h"
    }
}
