// GuildHallMacCore — P08 Build workspace SwiftUI view:
// Three-pane engineering workspace: File Tree | Unified Diff + Live Terminal with Branch-Lock Takeover | Live Queue Panel.
// Spec: Dev Plan §4.7, §7.4, §14.1, §22 WP-143; Master Plan §0.2 item 11, R13, R14, R42, R48, Part 22.16.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct BuildWorkspaceView: View {
    @Bindable public var viewModel: BuildWorkspaceViewModel
    public let locale: GuildLocale
    public let onNavigate: (MacRoute) -> Void

    public init(
        viewModel: BuildWorkspaceViewModel,
        locale: GuildLocale,
        onNavigate: @escaping (MacRoute) -> Void
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onNavigate = onNavigate
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
            workspaceHeader
            Divider()

            TimelineView(.periodic(from: .now, by: 60)) { context in
                let tickMs = Int64(context.date.timeIntervalSince1970 * 1000)
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
                    if let banner = viewModel.windowBanner(locale: locale, nowMs: tickMs) {
                        windowBannerStrip(banner)
                        Divider()
                    }
                    if let err = viewModel.errorMessage {
                        errorStrip(err)
                        Divider()
                    }
                    HStack(alignment: .top, spacing: GuildTokens.Spacing.s0) {
                        fileTreePane
                            .frame(minWidth: 210, idealWidth: 245, maxWidth: 290)
                        Divider()
                        centerDiffAndTerminalPane
                            .frame(maxWidth: .infinity, maxHeight: .infinity)
                        Divider()
                        liveQueuePane(nowMs: tickMs)
                            .frame(minWidth: 300, idealWidth: 345, maxWidth: 400)
                    }
                }
            }
        }
        .background(Color.ghSurfaceCanvas)
        .task {
            await viewModel.loadWorkspace()
        }
        .onDisappear {
            Task { await viewModel.detachSubscriptions() }
        }
    }

    // MARK: - Header Bar

    private var workspaceHeader: some View {
        HStack(alignment: .center, spacing: GuildTokens.Spacing.s3) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string("page.p08.title", locale: locale))
                        .font(.ghTitle)
                        .foregroundStyle(Color.ghTextPrimary)
                    if let job = viewModel.selectedJob {
                        GuildStatusBadge(job.id, tone: .neutral, icon: .buildQueue)
                    }
                    lockStatusBadge
                }
                Text(MacL10n.string("mac.builds.workspace.subtitle", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                    .lineLimit(1)
            }

            Spacer()

            Picker("", selection: $viewModel.centerMode) {
                ForEach(BuildWorkspaceCenterMode.allCases) { mode in
                    Text(MacL10n.string(mode.titleKey, locale: locale)).tag(mode)
                }
            }
            .pickerStyle(.segmented)
            .frame(maxWidth: 220)

            if viewModel.canPauseResumeQueue {
                Button {
                    Task {
                        if viewModel.isQueuePaused {
                            _ = await viewModel.resumeQueue()
                        } else {
                            _ = await viewModel.pauseQueue()
                        }
                    }
                } label: {
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        (viewModel.isQueuePaused ? GuildIcon.runs : GuildIcon.killSwitch).swiftUIImage
                            .font(.ghCaption)
                        Text(MacL10n.string(
                            viewModel.isQueuePaused ? "mac.builds.workspace.resumeQueue" : "mac.builds.workspace.pauseQueue",
                            locale: locale
                        ))
                        .font(.ghLabel)
                    }
                    .foregroundStyle(viewModel.isQueuePaused ? Color.ghStatusSuccess : Color.ghStatusWarning)
                    .padding(.horizontal, GuildTokens.Spacing.s3)
                    .padding(.vertical, GuildTokens.Spacing.s2)
                    .background(viewModel.isQueuePaused ? Color.ghStatusSuccessTint : Color.ghStatusWarningTint)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                            .strokeBorder(viewModel.isQueuePaused ? Color.ghStatusSuccessBorder : Color.ghStatusWarningBorder, lineWidth: 1)
                    )
                }
                .buttonStyle(.plain)
            }
        }
        .padding(.horizontal, GuildTokens.Spacing.s5)
        .padding(.vertical, GuildTokens.Spacing.s3)
        .background(Color.ghSurfacePrimary)
    }

    private var lockStatusBadge: some View {
        Group {
            if let lease = viewModel.activeTakeoverLease {
                GuildStatusBadge(
                    MacL10n.string("mac.builds.workspace.takeover.activeBadge", locale: locale, args: [String(lease.fencingToken)]),
                    tone: .ai,
                    icon: .lock
                )
            } else if let lock = viewModel.currentResourceLock {
                let holder = !lock.holderMemberName.isEmpty
                    ? lock.holderMemberName
                    : (!lock.holderTurnID.isEmpty ? lock.holderTurnID : lock.holderMemberID)
                GuildStatusBadge(
                    MacL10n.string("mac.builds.workspace.lockHeldBy", locale: locale, args: [holder, String(lock.fencingToken)]),
                    tone: .warning,
                    icon: .lock
                )
            } else {
                GuildStatusBadge(
                    MacL10n.string("mac.builds.workspace.lockFree", locale: locale),
                    tone: .success,
                    icon: .lock
                )
            }
        }
    }

    // MARK: - Dynamic Exclusive-Window Banner

    private func windowBannerStrip(_ banner: HomeWindowBannerModel) -> some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            GuildIcon.exclusiveWindow.swiftUIImage
                .foregroundStyle(banner.tone.foreground)
            Text(banner.headlineText)
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextPrimary)
            if let range = banner.scheduleRangeText {
                GuildStatusBadge(range, tone: banner.tone)
            }
            if let countdown = banner.countdownBadgeText {
                GuildStatusBadge(countdown, tone: .info, icon: .clockEta)
            }
            if let manual = banner.startedByAttribution {
                Text(manual)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            Spacer()
        }
        .padding(.horizontal, GuildTokens.Spacing.s5)
        .padding(.vertical, GuildTokens.Spacing.s2)
        .background(banner.tone.background)
    }

    private func errorStrip(_ message: String) -> some View {
        HStack(spacing: GuildTokens.Spacing.s2) {
            GuildIcon.alertCritical.swiftUIImage
                .foregroundStyle(Color.ghStatusCritical)
            Text(message)
                .font(.ghCaption)
                .foregroundStyle(Color.ghStatusCritical)
            Spacer()
        }
        .padding(.horizontal, GuildTokens.Spacing.s5)
        .padding(.vertical, GuildTokens.Spacing.s2)
        .background(Color.ghStatusCriticalTint)
    }

    // MARK: - Left Pane: Interactive Workspace File Tree

    private var fileTreePane: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack {
                Text(MacL10n.string("mac.builds.workspace.fileTreeTitle", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                if !viewModel.allWorkspaceFiles.isEmpty {
                    Text(MacL10n.string(
                        "mac.builds.workspace.fileSummary",
                        locale: locale,
                        args: [
                            String(viewModel.allWorkspaceFiles.count),
                            String(viewModel.totalFileAdditions),
                            String(viewModel.totalFileDeletions),
                        ]
                    ))
                    .font(.ghMicro)
                    .foregroundStyle(Color.ghTextSecondary)
                }
            }
            .padding(.horizontal, GuildTokens.Spacing.s3)
            .padding(.top, GuildTokens.Spacing.s3)

            HStack(spacing: GuildTokens.Spacing.s1) {
                GuildIcon.search.swiftUIImage
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextMuted)
                TextField(
                    MacL10n.string("mac.builds.workspace.fileTreeSearch", locale: locale),
                    text: $viewModel.fileFilterQuery
                )
                .textFieldStyle(.plain)
                .font(.ghCaption)
            }
            .padding(.horizontal, GuildTokens.Spacing.s2)
            .padding(.vertical, GuildTokens.Spacing.s1)
            .background(Color.ghSurfaceSecondary)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
            .padding(.horizontal, GuildTokens.Spacing.s3)

            Divider()

            if viewModel.fileTreeNodes.isEmpty {
                GuildEmptyStateView(
                    icon: .projects,
                    title: MacL10n.string("mac.builds.workspace.fileTreeTitle", locale: locale),
                    detail: MacL10n.string("mac.builds.workspace.fileTreeEmpty", locale: locale)
                )
            } else {
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        ForEach(viewModel.fileTreeNodes) { node in
                            fileTreeNodeView(node, depth: 0)
                        }
                    }
                    .padding(GuildTokens.Spacing.s2)
                }
            }
        }
        .background(Color.ghSurfacePrimary)
    }

    private func fileTreeNodeView(_ node: WorkspaceFileTreeNode, depth: Int) -> AnyView {
        let indent = CGFloat(depth) * GuildTokens.Spacing.s3
        if node.isDirectory {
            let isExpanded = viewModel.expandedDirectories.contains(node.fullPath)
            return AnyView(
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Button {
                        viewModel.toggleDirectory(node.fullPath)
                    } label: {
                        HStack(spacing: GuildTokens.Spacing.s1) {
                            Image(systemName: isExpanded ? "chevron.down" : "chevron.right")
                                .font(.ghMicro)
                                .foregroundStyle(Color.ghTextMuted)
                                .frame(width: GuildTokens.Spacing.s3)
                            GuildIcon.projects.swiftUIImage
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                            Text(node.name)
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                                .lineLimit(1)
                            Spacer()
                        }
                        .padding(.leading, indent)
                        .padding(.horizontal, GuildTokens.Spacing.s2)
                        .padding(.vertical, GuildTokens.Spacing.s1)
                    }
                    .buttonStyle(.plain)

                    if isExpanded {
                        ForEach(node.children) { child in
                            fileTreeNodeView(child, depth: depth + 1)
                        }
                    }
                }
            )
        } else {
            let isSelected = viewModel.selectedFileEntry?.path == node.fullPath
            let entry = node.fileEntry
            return AnyView(
                Button {
                    viewModel.selectedFilePath = node.fullPath
                } label: {
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        if let entry {
                            GuildStatusBadge(entry.change.badgeLetter, tone: entry.change.badgeTone)
                        }
                        Text(node.name)
                            .font(.ghMonoSmall)
                            .foregroundStyle(isSelected ? Color.ghBrandPrimary : Color.ghTextPrimary)
                            .lineLimit(1)
                        Spacer()
                        if let entry {
                            Text("+\(entry.additions)")
                                .font(.ghMicro)
                                .foregroundStyle(Color.ghStatusSuccess)
                            Text("-\(entry.deletions)")
                                .font(.ghMicro)
                                .foregroundStyle(Color.ghStatusCritical)
                        }
                    }
                    .padding(.leading, indent + GuildTokens.Spacing.s2)
                    .padding(.trailing, GuildTokens.Spacing.s2)
                    .padding(.vertical, GuildTokens.Spacing.s1)
                    .background(isSelected ? Color.ghBrandPrimaryTint : Color.clear)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)
            )
        }
    }

    // MARK: - Center Pane: Unified Diff + Live Terminal Stream with Takeover

    private var centerDiffAndTerminalPane: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
            if viewModel.centerMode != .terminalOnly {
                diffViewerPane
                    .frame(maxWidth: .infinity, maxHeight: .infinity)
            }
            if viewModel.centerMode == .split {
                Divider()
            }
            if viewModel.centerMode != .diffOnly {
                terminalStreamPane
                    .frame(maxWidth: .infinity, maxHeight: .infinity)
            }
        }
    }

    private var diffViewerPane: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                Text(MacL10n.string("mac.builds.workspace.diffTitle", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                if let diff = viewModel.selectedFileDiff {
                    Text(diff.path)
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghTextSecondary)
                        .lineLimit(1)
                    GuildStatusBadge(diff.change.badgeLetter, tone: diff.change.badgeTone)
                    Spacer()
                    Text("+\(diff.additions)")
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghStatusSuccess)
                    Text("-\(diff.deletions)")
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghStatusCritical)
                } else {
                    Spacer()
                }
            }
            .padding(.horizontal, GuildTokens.Spacing.s4)
            .padding(.vertical, GuildTokens.Spacing.s2)
            .background(Color.ghSurfacePrimary)

            Divider()

            if let diff = viewModel.selectedFileDiff, !diff.lines.isEmpty {
                ScrollView([.vertical, .horizontal]) {
                    LazyVStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
                        ForEach(diff.lines) { line in
                            diffLineRow(line)
                        }
                    }
                    .padding(.vertical, GuildTokens.Spacing.s2)
                }
                .background(Color.ghSurfacePrimary)
            } else {
                GuildEmptyStateView(
                    icon: .comment,
                    title: MacL10n.string("mac.builds.workspace.diffTitle", locale: locale),
                    detail: MacL10n.string("mac.builds.workspace.diffEmpty", locale: locale)
                )
                .background(Color.ghSurfaceCanvas)
            }
        }
    }

    private func diffLineRow(_ line: UnifiedDiffLine) -> some View {
        let bg: Color
        let fg: Color
        switch line.kind {
        case .addition:
            bg = .ghStatusSuccessTint
            fg = .ghStatusSuccess
        case .deletion:
            bg = .ghStatusCriticalTint
            fg = .ghStatusCritical
        case .hunkHeader:
            bg = .ghAccentAiTint
            fg = .ghAccentAi
        case .header:
            bg = .ghSurfaceSecondary
            fg = .ghTextSecondary
        case .context:
            bg = .clear
            fg = .ghTextPrimary
        }

        return HStack(spacing: GuildTokens.Spacing.s2) {
            Text(line.oldLineNumber.map(String.init) ?? "")
                .font(.ghMonoSmall)
                .foregroundStyle(Color.ghTextMuted)
                .frame(width: 40, alignment: .trailing)
            Text(line.newLineNumber.map(String.init) ?? "")
                .font(.ghMonoSmall)
                .foregroundStyle(Color.ghTextMuted)
                .frame(width: 40, alignment: .trailing)
            Text(line.text)
                .font(.ghMonoSmall)
                .foregroundStyle(fg)
                .textSelection(.enabled)
            Spacer(minLength: 0)
        }
        .padding(.horizontal, GuildTokens.Spacing.s3)
        .padding(.vertical, GuildTokens.Spacing.s0)
        .background(bg)
    }

    private var terminalStreamPane: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
            // Terminal toolbar with explicit Takeover control under branch lock
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.terminal.swiftUIImage
                    .foregroundStyle(Color.ghTerminalAccent)
                Text(MacL10n.string("mac.builds.workspace.terminalTitle", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTerminalText)

                if let lease = viewModel.activeTakeoverLease {
                    GuildStatusBadge(
                        MacL10n.string("mac.builds.workspace.takeover.activeBadge", locale: locale, args: [String(lease.fencingToken)]),
                        tone: .ai,
                        icon: .lock
                    )
                } else {
                    GuildStatusBadge(
                        MacL10n.string("mac.builds.workspace.terminalReadOnly", locale: locale),
                        tone: .neutral
                    )
                }

                Spacer()

                if viewModel.canLoadEarlierLog {
                    Button {
                        Task { await viewModel.loadEarlierLog() }
                    } label: {
                        Text(MacL10n.string("mac.builds.workspace.loadEarlierLog", locale: locale))
                            .font(.ghMicro)
                            .foregroundStyle(Color.ghTerminalAccent)
                    }
                    .buttonStyle(.plain)
                }

                if !viewModel.takeoverAuditEntries.isEmpty {
                    Button {
                        viewModel.showTakeoverAuditDrawer.toggle()
                    } label: {
                        GuildStatusBadge(
                            MacL10n.string(
                                "mac.builds.workspace.takeover.auditHeading",
                                locale: locale,
                                args: [String(viewModel.takeoverAuditEntries.count)]
                            ),
                            tone: .info
                        )
                    }
                    .buttonStyle(.plain)
                }

                if viewModel.activeTakeoverLease != nil {
                    Button {
                        Task { await viewModel.releaseTakeover() }
                    } label: {
                        Text(MacL10n.string("mac.builds.workspace.takeover.release", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghStatusWarning)
                            .padding(.horizontal, GuildTokens.Spacing.s3)
                            .padding(.vertical, GuildTokens.Spacing.s1)
                            .background(Color.ghStatusWarningTint)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                } else if viewModel.canInitiateTakeover {
                    Button {
                        Task { _ = await viewModel.requestTakeover(locale: locale) }
                    } label: {
                        HStack(spacing: GuildTokens.Spacing.s1) {
                            GuildIcon.lock.swiftUIImage
                                .font(.ghMicro)
                            Text(MacL10n.string("mac.builds.workspace.takeover.start", locale: locale))
                                .font(.ghLabel)
                        }
                        .foregroundStyle(Color.ghBrandOnPrimary)
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s1)
                        .background(Color.ghBrandPrimary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                } else {
                    Text(MacL10n.string("mac.builds.workspace.takeover.requiresDeveloper", locale: locale))
                        .font(.ghMicro)
                        .foregroundStyle(Color.ghTerminalMuted)
                }
            }
            .padding(.horizontal, GuildTokens.Spacing.s4)
            .padding(.vertical, GuildTokens.Spacing.s2)
            .background(Color.ghTerminalSurface)

            if let err = viewModel.takeoverErrorMessage {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.alertCritical.swiftUIImage
                        .foregroundStyle(Color.ghTerminalError)
                    Text(err)
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTerminalError)
                    Spacer()
                }
                .padding(.horizontal, GuildTokens.Spacing.s4)
                .padding(.vertical, GuildTokens.Spacing.s2)
                .background(Color.ghStatusCriticalTint)
            }

            if let lease = viewModel.activeTakeoverLease {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.lock.swiftUIImage
                        .font(.ghMicro)
                        .foregroundStyle(Color.ghTerminalSuccess)
                    Text(MacL10n.string(
                        "mac.builds.workspace.takeover.leaseMeta",
                        locale: locale,
                        args: [lease.holderMemberName, String(lease.leaseSeconds), String(lease.heartbeatSeconds)]
                    ))
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTerminalSuccess)
                    Spacer()
                }
                .padding(.horizontal, GuildTokens.Spacing.s4)
                .padding(.vertical, GuildTokens.Spacing.s1)
                .background(Color.ghTerminalSurface)
            }

            if viewModel.showTakeoverAuditDrawer && !viewModel.takeoverAuditEntries.isEmpty {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    ForEach(viewModel.takeoverAuditEntries.suffix(6)) { entry in
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            Text(entry.action)
                                .font(.ghMicro)
                                .foregroundStyle(Color.ghTerminalAccent)
                            Text(entry.actorMemberName.isEmpty ? entry.actorMemberID : entry.actorMemberName)
                                .font(.ghMicro)
                                .foregroundStyle(Color.ghTerminalSuccess)
                            if !entry.command.isEmpty {
                                Text("$ \(entry.command)")
                                    .font(.ghMonoSmall)
                                    .foregroundStyle(Color.ghTerminalText)
                                    .lineLimit(1)
                            }
                            Spacer()
                            Text("#\(entry.fencingToken)")
                                .font(.ghMicro)
                                .foregroundStyle(Color.ghTerminalMuted)
                        }
                    }
                }
                .padding(.horizontal, GuildTokens.Spacing.s4)
                .padding(.vertical, GuildTokens.Spacing.s2)
                .background(Color.ghTerminalSurface)
            }

            Divider()
                .overlay(Color.ghTerminalBorder)

            ScrollViewReader { proxy in
                ScrollView {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
                        let text = viewModel.terminalOutputText
                        if text.isEmpty {
                            Text(MacL10n.string("mac.builds.workspace.terminalEmpty", locale: locale))
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghTerminalMuted)
                                .padding(GuildTokens.Spacing.s3)
                        } else {
                            Text(text)
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghTerminalText)
                                .textSelection(.enabled)
                                .frame(maxWidth: .infinity, alignment: .leading)
                                .padding(GuildTokens.Spacing.s3)
                        }
                        Color.clear
                            .frame(height: 1)
                            .id("_terminal_tail")
                    }
                }
                .background(Color.ghTerminalBackground)
                .onChange(of: viewModel.terminalOutputText) { _, _ in
                    if viewModel.followTerminalTail {
                        proxy.scrollTo("_terminal_tail", anchor: .bottom)
                    }
                }
            }

            // Interactive command input line — enabled ONLY while developer holds the branch lock.
            if let lease = viewModel.activeTakeoverLease {
                Divider()
                    .overlay(Color.ghTerminalBorder)
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Text("$")
                        .font(.ghMono)
                        .foregroundStyle(Color.ghTerminalSuccess)
                    TextField(
                        MacL10n.string(
                            "mac.builds.workspace.takeover.commandPlaceholder",
                            locale: locale,
                            args: [lease.holderMemberName]
                        ),
                        text: $viewModel.takeoverCommandInput
                    )
                    .textFieldStyle(.plain)
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTerminalText)
                    .onSubmit {
                        Task { _ = await viewModel.sendTakeoverCommand(locale: locale) }
                    }

                    Button {
                        Task { _ = await viewModel.sendTakeoverCommand(locale: locale) }
                    } label: {
                        Text(MacL10n.string("mac.builds.workspace.takeover.runCommand", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghBrandOnPrimary)
                            .padding(.horizontal, GuildTokens.Spacing.s3)
                            .padding(.vertical, GuildTokens.Spacing.s1)
                            .background(Color.ghBrandPrimary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                    .disabled(viewModel.takeoverCommandInput.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || viewModel.isExecutingTakeover)
                }
                .padding(.horizontal, GuildTokens.Spacing.s4)
                .padding(.vertical, GuildTokens.Spacing.s2)
                .background(Color.ghTerminalSurface)
            }
        }
    }

    // MARK: - Right Pane: Live Queue Panel

    private func liveQueuePane(nowMs: Int64) -> some View {
        let rows = viewModel.liveQueueRows(locale: locale, nowMs: nowMs)
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.buildQueue.swiftUIImage
                    .foregroundStyle(Color.ghBrandPrimary)
                Text(MacL10n.string("mac.builds.workspace.queueTitle", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                GuildStatusBadge("\(rows.count)", tone: .info)
                Spacer()
                if viewModel.isQueuePaused {
                    let by = viewModel.queueStatus?.pausedBy ?? ""
                    GuildStatusBadge(
                        MacL10n.string("mac.builds.workspace.queuePausedBy", locale: locale, args: [by.isEmpty ? "Admin" : by]),
                        tone: .warning,
                        icon: .alertWarning
                    )
                }
            }
            .padding(.horizontal, GuildTokens.Spacing.s4)
            .padding(.vertical, GuildTokens.Spacing.s3)
            .background(Color.ghSurfacePrimary)

            Divider()

            if rows.isEmpty {
                GuildEmptyStateView(
                    icon: .buildQueue,
                    title: MacL10n.string("mac.builds.workspace.queueTitle", locale: locale),
                    detail: MacL10n.string("mac.builds.workspace.queueEmpty", locale: locale)
                )
                .background(Color.ghSurfaceCanvas)
            } else {
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        ForEach(rows) { row in
                            queueRowCard(row)
                        }
                    }
                    .padding(GuildTokens.Spacing.s3)
                }
                .background(Color.ghSurfaceCanvas)
            }
        }
    }

    private func queueRowCard(_ row: BuildQueuePanelRowModel) -> some View {
        let isSelected = viewModel.selectedJob?.id == row.id
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                if let badge = row.positionBadge {
                    Text(badge)
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghBrandPrimary)
                        .padding(.horizontal, GuildTokens.Spacing.s2)
                        .padding(.vertical, GuildTokens.Spacing.s0)
                        .background(Color.ghBrandPrimaryTint)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                }
                GuildStatusBadge(row.stateLabel, tone: row.stateTone, icon: row.stateIcon)
                if row.needsSigning {
                    GuildIcon.lock.swiftUIImage
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghStatusWarning)
                        .help(MacL10n.string("mac.builds.workspace.signingJobBadge", locale: locale))
                }
                Spacer()
                Text(row.kindLabel)
                    .font(.ghMicro)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            Button {
                Task { await viewModel.selectJob(row.id) }
            } label: {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(row.title)
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                        .lineLimit(2)
                    Text("\(row.projectName) · \(row.threadDisplayLabel) · \(row.initiatorLabel)")
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                        .lineLimit(1)
                }
                .frame(maxWidth: .infinity, alignment: .leading)
            }
            .buttonStyle(.plain)

            // Dynamic route badge (`hub`, `node: <name>`, `cloud: <runner>`, `waiting for heavy-job window ({start})`)
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildStatusBadge(row.routeLabel, tone: row.routeTone, icon: row.routeIcon)
                GuildStatusBadge(row.priorityLabel, tone: .neutral)
                Spacer()
            }

            if let eta = row.etaText {
                HStack(spacing: GuildTokens.Spacing.s1) {
                    GuildIcon.clockEta.swiftUIImage
                        .font(.ghMicro)
                        .foregroundStyle(Color.ghTextSecondary)
                    Text(eta)
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
            }

            if let manual = row.manualWindowAttribution {
                Text(manual)
                    .font(.ghMicro)
                    .foregroundStyle(Color.ghAccentAi)
            }

            if let percent = row.progressPercent {
                ProgressView(value: Double(max(0, min(100, percent))), total: 100.0)
                    .controlSize(.small)
            }

            // Priority (lead/admin) & Cancel / Retry controls
            HStack(spacing: GuildTokens.Spacing.s2) {
                if row.canAdjustPriority {
                    Menu {
                        Button(MacL10n.string("mac.builds.workspace.priority.p0", locale: locale)) {
                            Task { _ = await viewModel.setPriority(jobID: row.id, priority: .p0) }
                        }
                        Button(MacL10n.string("mac.builds.workspace.priority.maintenance", locale: locale)) {
                            Task { _ = await viewModel.setPriority(jobID: row.id, priority: .maintenance) }
                        }
                        Button(MacL10n.string("mac.builds.workspace.priority.normal", locale: locale)) {
                            Task { _ = await viewModel.setPriority(jobID: row.id, priority: .normal) }
                        }
                        Button(MacL10n.string("mac.builds.workspace.priority.background", locale: locale)) {
                            Task { _ = await viewModel.setPriority(jobID: row.id, priority: .background) }
                        }
                    } label: {
                        Text(MacL10n.string("mac.builds.workspace.priority", locale: locale))
                            .font(.ghMicro)
                            .foregroundStyle(Color.ghBrandPrimary)
                    }
                    .menuStyle(.borderlessButton)
                    .fixedSize()
                }

                Spacer()

                if row.canCancel {
                    Button {
                        Task { _ = await viewModel.cancelJob(row.id) }
                    } label: {
                        Text(MacL10n.string("mac.builds.runDetail.cancelJob", locale: locale))
                            .font(.ghMicro)
                            .foregroundStyle(Color.ghStatusCritical)
                    }
                    .buttonStyle(.plain)
                }

                if row.canRetry {
                    Button {
                        Task { _ = await viewModel.retryJob(row.id) }
                    } label: {
                        Text(MacL10n.string("mac.builds.runDetail.retryJob", locale: locale))
                            .font(.ghMicro)
                            .foregroundStyle(Color.ghBrandPrimary)
                    }
                    .buttonStyle(.plain)
                }

                if !row.job.turnID.isEmpty {
                    Button {
                        onNavigate(.runDetail(runID: row.job.turnID))
                    } label: {
                        Text(MacL10n.string("mac.builds.history.openRun", locale: locale))
                            .font(.ghMicro)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                    .buttonStyle(.plain)
                }
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background(isSelected ? Color.ghBrandPrimaryTint : Color.ghSurfacePrimary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(isSelected ? Color.ghBrandPrimaryBorder : Color.ghBorderDefault, lineWidth: 1)
        )
    }
}
