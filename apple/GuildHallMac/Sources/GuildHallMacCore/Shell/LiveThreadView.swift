// GuildHallMacCore — Production P05 Thread (live shared session) replacing the WP-025 read-only spike.
// Composes the virtualized AppKit NSTableView timeline, Queue/Steer composer + queued strip + offline
// FIFO outbox, 6-tab Right Inspector Panel, Interrupted Banner + side-effect resolution, collapsible
// Catch-up Card, and Esc-dismissible collaboration sheets.
// Spec: Dev Plan §7.4, §7.8, §7.11, §16.7, §22 WP-142; Master Plan 7.1, 7.6, 7.9, R6, R13, R48, R50.

import GuildKitCore
import GuildKitData
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import SwiftUI

/// Entry point for P05 Thread embedded in `ShellRouteContentView` and secondary windows (`⌘⇧O`).
public struct LiveThreadView: View {
    public let appStore: AppStore
    public let threadID: String?
    public let scrollToSeq: Int64?
    public let locale: GuildLocale
    public let cacheDatabase: GuildCacheDatabase?
    public let service: (any ThreadServiceClient)?
    public let onNavigate: ((MacRoute) -> Void)?
    public let onOpenInNewWindow: ((String) -> Void)?

    public init(
        appStore: AppStore,
        threadID: String?,
        scrollToSeq: Int64? = nil,
        locale: GuildLocale,
        cacheDatabase: GuildCacheDatabase? = nil,
        service: (any ThreadServiceClient)? = nil,
        onNavigate: ((MacRoute) -> Void)? = nil,
        onOpenInNewWindow: ((String) -> Void)? = nil
    ) {
        self.appStore = appStore
        self.threadID = threadID
        self.scrollToSeq = scrollToSeq
        self.locale = locale
        self.cacheDatabase = cacheDatabase
        self.service = service
        self.onNavigate = onNavigate
        self.onOpenInNewWindow = onOpenInNewWindow
    }

    private var resolvedThreadID: String? {
        threadID ?? appStore.threadStore.activeThreadID
    }

    public var body: some View {
        if let activeID = resolvedThreadID {
            LiveThreadHostView(
                appStore: appStore,
                threadID: activeID,
                scrollToSeq: scrollToSeq,
                locale: locale,
                cacheDatabase: cacheDatabase,
                service: service,
                onNavigate: onNavigate,
                onOpenInNewWindow: onOpenInNewWindow
            )
            .id(activeID)
        } else {
            GuildEmptyStateView(
                icon: .thread,
                title: MacL10n.string("mac.shell.selectThread", locale: locale),
                detail: MacL10n.string("mac.shell.selectThreadDetail", locale: locale)
            )
            .background(Color.ghSurfaceCanvas)
        }
    }
}

/// Stateful host owning one `ThreadViewModel` per open thread window.
private struct LiveThreadHostView: View {
    let appStore: AppStore
    let threadID: String
    let scrollToSeq: Int64?
    let locale: GuildLocale
    let onNavigate: ((MacRoute) -> Void)?
    let onOpenInNewWindow: ((String) -> Void)?

    @State private var viewModel: ThreadViewModel

    init(
        appStore: AppStore,
        threadID: String,
        scrollToSeq: Int64?,
        locale: GuildLocale,
        cacheDatabase: GuildCacheDatabase?,
        service: (any ThreadServiceClient)?,
        onNavigate: ((MacRoute) -> Void)?,
        onOpenInNewWindow: ((String) -> Void)?
    ) {
        self.appStore = appStore
        self.threadID = threadID
        self.scrollToSeq = scrollToSeq
        self.locale = locale
        self.onNavigate = onNavigate
        self.onOpenInNewWindow = onOpenInNewWindow
        self._viewModel = State(initialValue: ThreadViewModel(
            threadID: threadID,
            appStore: appStore,
            cacheDatabase: cacheDatabase,
            service: service,
            locale: locale,
            onOpenThread: { newID in
                onNavigate?(.thread(threadID: newID, scrollToSeq: nil))
            }
        ))
    }

    var body: some View {
        let storeState = appStore.threadStore.state(for: threadID)
        ThreadScreenView(
            viewModel: viewModel,
            scrollToSeq: scrollToSeq,
            locale: locale,
            onNavigate: onNavigate,
            onOpenInNewWindow: onOpenInNewWindow
        )
        .task(id: threadID) {
            _ = await viewModel.openFromCache()
            viewModel.syncFromAppStore()
            if viewModel.isOnline {
                await viewModel.flushOutboxOnReconnect()
                await viewModel.refreshSupplementalData()
            }
        }
        .onChange(of: storeState) { _, _ in
            viewModel.syncFromAppStore()
        }
        .onChange(of: appStore.hubStatusStore.connectionState) { _, newConn in
            if case .connected = newConn {
                Task { await viewModel.flushOutboxOnReconnect() }
            }
        }
        .onChange(of: locale) { _, newLocale in
            viewModel.locale = newLocale
            viewModel.rebuildTimelineItems()
        }
    }
}

/// Full P05 Thread screen backed by an explicit `ThreadViewModel` (reusable in multi-window & tests).
public struct ThreadScreenView: View {
    @Bindable public var viewModel: ThreadViewModel
    public let scrollToSeq: Int64?
    public let locale: GuildLocale
    public let onNavigate: ((MacRoute) -> Void)?
    public let onOpenInNewWindow: ((String) -> Void)?

    public init(
        viewModel: ThreadViewModel,
        scrollToSeq: Int64? = nil,
        locale: GuildLocale,
        onNavigate: ((MacRoute) -> Void)? = nil,
        onOpenInNewWindow: ((String) -> Void)? = nil
    ) {
        self.viewModel = viewModel
        self.scrollToSeq = scrollToSeq
        self.locale = locale
        self.onNavigate = onNavigate
        self.onOpenInNewWindow = onOpenInNewWindow
    }

    public var body: some View {
        VStack(spacing: GuildTokens.Spacing.s0) {
            threadHeader
            Divider()

            HStack(spacing: GuildTokens.Spacing.s0) {
                mainThreadColumn
                    .frame(maxWidth: .infinity, maxHeight: .infinity)

                if viewModel.isInspectorVisible {
                    Divider()
                    ThreadInspectorPanel(
                        viewModel: viewModel,
                        locale: locale,
                        onNavigate: onNavigate
                    )
                    .frame(minWidth: 280, idealWidth: 328, maxWidth: 380)
                }
            }
        }
        .background(Color.ghSurfaceCanvas)
        .sheet(item: $viewModel.activeSheet) { action in
            ThreadCollaborationSheetView(viewModel: viewModel, action: action, locale: locale)
        }
    }

    // MARK: - Header Bar

    private var threadHeader: some View {
        let state = viewModel.threadState
        return HStack(spacing: GuildTokens.Spacing.s3) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    if viewModel.isPrivateThread {
                        GuildIcon.lock.swiftUIImage
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                    Text(state.thread?.title.isEmpty == false ? state.thread!.title : viewModel.threadID)
                        .font(.ghTitle)
                        .foregroundStyle(Color.ghTextPrimary)
                        .lineLimit(1)
                }

                HStack(spacing: GuildTokens.Spacing.s2) {
                    if let status = state.thread?.status, !status.isEmpty {
                        GuildStatusBadge(
                            status.replacingOccurrences(of: "THREAD_STATUS_", with: "").lowercased(),
                            tone: toneForThreadStatus(status)
                        )
                    }
                    if viewModel.isPrivateThread {
                        GuildStatusBadge(MacL10n.string("thread.visibility.private", locale: locale), tone: .neutral, icon: .lock)
                    }
                    if let branch = state.thread?.branch, !branch.isEmpty {
                        GuildStatusBadge(branch, tone: .neutral, icon: .terminal)
                    }
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        Text(MacL10n.string("budget.scope.thread", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                        UnlimitedValueView(microAmount: state.thread?.budgetCapMicro, locale: locale)
                    }
                    if !state.presence.isEmpty {
                        Text(MacL10n.string("mac.thread.presence.viewing", locale: locale, args: [String(state.presence.count)]))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextMuted)
                    }
                    if !state.typingMemberIDs.isEmpty {
                        Text(MacL10n.string("mac.thread.presence.typing", locale: locale, args: [state.typingMemberIDs.joined(separator: ", ")]))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghBrandPrimary)
                    }
                }
            }

            Spacer()

            if let scrollToSeq {
                GuildStatusBadge(
                    MacL10n.string("mac.shell.jumpedToSeq", locale: locale, args: [String(scrollToSeq)]),
                    tone: .info
                )
            }

            // Collaboration toolbar actions (Tag, Branch, Toggle Inspector, Open in New Window).
            headerActionButton(
                titleKey: "mac.thread.action.tag",
                icon: .bell
            ) {
                viewModel.activeSheet = .tagMembers(messageID: state.messages.last?.id ?? "")
            }

            headerActionButton(
                titleKey: "mac.thread.action.branch",
                icon: .thread
            ) {
                viewModel.activeSheet = .branchThread(fromSeq: max(1, state.base.lastSeq))
            }

            headerActionButton(
                titleKey: viewModel.isInspectorVisible ? "mac.thread.inspector.hide" : "mac.thread.inspector.show",
                icon: .board
            ) {
                viewModel.isInspectorVisible.toggle()
            }

            if let onOpenInNewWindow {
                headerActionButton(
                    titleKey: "mac.shell.openNewWindow",
                    icon: .thread
                ) {
                    onOpenInNewWindow(viewModel.threadID)
                }
            }
        }
        .padding(.horizontal, GuildTokens.Spacing.s4)
        .padding(.vertical, GuildTokens.Spacing.s3)
        .background(Color.ghSurfacePrimary)
    }

    private func headerActionButton(titleKey: String, icon: GuildIcon, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            HStack(spacing: GuildTokens.Spacing.s1) {
                icon.swiftUIImage
                    .font(.ghCaption)
                Text(MacL10n.string(titleKey, locale: locale))
                    .font(.ghCaption)
            }
            .foregroundStyle(Color.ghTextPrimary)
            .padding(.horizontal, GuildTokens.Spacing.s2)
            .padding(.vertical, GuildTokens.Spacing.s1)
            .background(Color.ghSurfaceSecondary)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                    .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
            )
        }
        .buttonStyle(.plain)
    }

    // MARK: - Main Column (Banners + Catch-up + Virtualized NSTableView Timeline + Composer)

    private var mainThreadColumn: some View {
        VStack(spacing: GuildTokens.Spacing.s0) {
            bannersAndCatchUpSection

            if viewModel.timelineItems.isEmpty {
                GuildEmptyStateView(
                    icon: .thread,
                    title: MacL10n.string("mac.thread.emptyTimeline", locale: locale),
                    detail: MacL10n.string("mac.thread.emptyTimelineDetail", locale: locale)
                )
            } else {
                ThreadTimelineTableView(
                    items: viewModel.timelineItems,
                    diff: viewModel.lastTimelineDiff,
                    revision: viewModel.timelineRevision,
                    scrollToSeq: scrollToSeq ?? viewModel.highlightedSeq,
                    locale: locale,
                    actions: ThreadTimelineCellActions(
                        onReact: { msgID, emoji in
                            Task { _ = await viewModel.toggleReaction(messageID: msgID, emoji: emoji) }
                        },
                        onComment: { msg in
                            viewModel.activeSheet = .addComment(replyToID: msg.id, replyToSeq: msg.seq > 0 ? msg.seq : nil)
                        },
                        onPinDecision: { msg in
                            let preview = String(msg.text.prefix(120))
                            viewModel.activeSheet = .pinDecision(messageID: msg.id, suggestedWhat: preview)
                        },
                        onTag: { msg in
                            viewModel.activeSheet = .tagMembers(messageID: msg.id)
                        },
                        onBranch: { seq in
                            viewModel.activeSheet = .branchThread(fromSeq: seq)
                        },
                        onSignOff: { reqID, decision in
                            Task { _ = await viewModel.signOffRelease(requestID: reqID, decision: decision) }
                        }
                    )
                )
                .frame(maxWidth: .infinity, maxHeight: .infinity)
            }

            if let error = viewModel.lastError, !error.isEmpty {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.alertCritical.swiftUIImage
                        .foregroundStyle(Color.ghStatusCritical)
                    Text(error)
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghStatusCritical)
                        .lineLimit(2)
                    Spacer()
                }
                .padding(.horizontal, GuildTokens.Spacing.s4)
                .padding(.vertical, GuildTokens.Spacing.s2)
                .background(Color.ghStatusCriticalTint)
            }

            Divider()
            ThreadComposerView(viewModel: viewModel, locale: locale)
        }
    }

    @ViewBuilder
    private var bannersAndCatchUpSection: some View {
        let windowBanner = viewModel.windowBanner(locale: locale)
        let waitSummary = viewModel.liveRunWaitSummary(locale: locale)
        let hasCatchUp = viewModel.catchUpSections != nil

        if windowBanner != nil || waitSummary != nil || viewModel.isInterrupted || hasCatchUp {
            VStack(spacing: GuildTokens.Spacing.s2) {
                if let banner = windowBanner {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.exclusiveWindow.swiftUIImage
                            .foregroundStyle(banner.tone.foreground)
                        Text(banner.headlineText)
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextPrimary)
                        Spacer()
                        if let cd = banner.countdownBadgeText {
                            GuildStatusBadge(cd, tone: banner.tone, icon: .clockEta)
                        }
                    }
                    .padding(GuildTokens.Spacing.s3)
                    .background(banner.tone.background)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                            .strokeBorder(banner.tone.border, lineWidth: 1)
                    )
                }

                if let wait = waitSummary {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        wait.icon.swiftUIImage
                            .foregroundStyle(wait.tone.foreground)
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
                            Text(wait.title)
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                            if !wait.detail.isEmpty {
                                Text(wait.detail)
                                    .font(.ghCaption)
                                    .foregroundStyle(Color.ghTextSecondary)
                            }
                        }
                        Spacer()
                    }
                    .padding(GuildTokens.Spacing.s3)
                    .background(wait.tone.background)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
                }

                if viewModel.isInterrupted {
                    InterruptedBannerView(viewModel: viewModel, locale: locale)
                }

                if hasCatchUp {
                    CatchUpCardView(viewModel: viewModel, locale: locale)
                }
            }
            .padding(.horizontal, GuildTokens.Spacing.s4)
            .padding(.top, GuildTokens.Spacing.s3)
            .padding(.bottom, GuildTokens.Spacing.s2)
        }
    }

    private func toneForThreadStatus(_ status: String) -> GuildBadgeTone {
        switch status {
        case Guildhall_V1_ThreadStatus.running.protoEnumName: return .ai
        case Guildhall_V1_ThreadStatus.waiting.protoEnumName: return .warning
        case Guildhall_V1_ThreadStatus.interrupted.protoEnumName,
             Guildhall_V1_ThreadStatus.stopped.protoEnumName: return .critical
        case Guildhall_V1_ThreadStatus.done.protoEnumName: return .success
        default: return .neutral
        }
    }
}
