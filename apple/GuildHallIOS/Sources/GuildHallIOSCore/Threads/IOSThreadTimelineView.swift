// GuildHallIOSCore — WP-204 P05 Thread View:
// - 60 fps (16 ms) coalesced streaming updates + diffable timeline data source (`UICollectionView` on iOS)
// - Shared message queue with Edit / Withdraw / Steer / Stop + `merge_same_sender` display grouping (WP-198)
// - Dynamic `{start}/{end}/{countdown}` heavy-job wait banner & 8 GB lean memory pressure banner (WP-196)
// - Fixed bottom Continue / Restart card & uncertain side-effect resolution (§9.1)
// - D2 Private thread badge + bottom-sheet Inspector.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import Observation
import SwiftUI
#if os(iOS) && canImport(UIKit)
import UIKit
#endif

/// Diffable timeline row model used by both iOS `UICollectionViewDiffableDataSource` and SwiftUI rendering.
public struct IOSThreadTimelineRow: Identifiable, Sendable, Hashable {
    public enum Kind: Sendable, Hashable {
        case message(MessageRecord)
        case streaming(turnID: String, text: String)
    }

    public let id: String
    public let kind: Kind

    public init(id: String, kind: Kind) {
        self.id = id
        self.kind = kind
    }
}

/// Pure grouping helper for `turn.queue.merge_same_sender` display (WP-198, R49, WP-204).
public struct IOSQueuedMessageBatch: Identifiable, Sendable, Equatable {
    public let id: String
    public let senderID: String
    public let messages: [MessageRecord]
    public let isMergedIntoSingleTurn: Bool

    public init(senderID: String, messages: [MessageRecord], isMergedIntoSingleTurn: Bool) {
        self.id = messages.map(\.id).joined(separator: "+")
        self.senderID = senderID
        self.messages = messages
        self.isMergedIntoSingleTurn = isMergedIntoSingleTurn
    }

    /// Groups consecutive queued messages from the same sender when `mergeSameSender == true`,
    /// preserving each individual message for Edit / Withdraw while keeping co-senders separate.
    public static func group(
        queued: [MessageRecord],
        mergeSameSender: Bool
    ) -> [IOSQueuedMessageBatch] {
        guard !queued.isEmpty else { return [] }
        guard mergeSameSender else {
            return queued.map { IOSQueuedMessageBatch(senderID: $0.senderID, messages: [$0], isMergedIntoSingleTurn: false) }
        }
        var batches: [IOSQueuedMessageBatch] = []
        var buffer: [MessageRecord] = []
        for msg in queued {
            if let last = buffer.last, last.senderID == msg.senderID {
                buffer.append(msg)
            } else {
                if !buffer.isEmpty {
                    batches.append(IOSQueuedMessageBatch(senderID: buffer[0].senderID, messages: buffer, isMergedIntoSingleTurn: buffer.count > 1))
                }
                buffer = [msg]
            }
        }
        if !buffer.isEmpty {
            batches.append(IOSQueuedMessageBatch(senderID: buffer[0].senderID, messages: buffer, isMergedIntoSingleTurn: buffer.count > 1))
        }
        return batches
    }
}

/// Coalesces high-frequency streaming text deltas at <= 60 fps (16 ms window) for smooth mobile scroll (§9.8).
@Observable
@MainActor
public final class IOSStreamingCoalescer {
    public static let frameIntervalMs: Int64 = 16 // 60 fps

    public private(set) var renderedText: String = ""
    public private(set) var flushCount: Int = 0
    private var pendingBuffer: String = ""
    private var lastFlushMs: Int64 = 0

    public init() {}

    /// Appends a streaming delta; only publishes to UI once `frameIntervalMs` (16 ms) has elapsed or `force == true`.
    public func append(delta: String, nowMs: Int64, force: Bool = false) {
        pendingBuffer.append(delta)
        if force || lastFlushMs == 0 || (nowMs - lastFlushMs) >= Self.frameIntervalMs {
            flush(nowMs: nowMs)
        }
    }

    public func flush(nowMs: Int64) {
        guard !pendingBuffer.isEmpty else { return }
        renderedText.append(pendingBuffer)
        pendingBuffer.removeAll(keepingCapacity: true)
        lastFlushMs = nowMs
        flushCount += 1
    }

    public func reset() {
        renderedText = ""
        pendingBuffer = ""
        lastFlushMs = 0
        flushCount = 0
    }
}

#if os(iOS) && canImport(UIKit)
/// Native `UICollectionView` + `UICollectionViewDiffableDataSource` timeline wrapper for smooth 60fps iOS scroll (§9.2, WP-204).
public struct IOSDiffableTimelineCollectionView: UIViewRepresentable {
    public let rows: [IOSThreadTimelineRow]

    public init(rows: [IOSThreadTimelineRow]) {
        self.rows = rows
    }

    public func makeCoordinator() -> Coordinator {
        Coordinator()
    }

    public func makeUIView(context: Context) -> UICollectionView {
        var listConfig = UICollectionLayoutListConfiguration(appearance: .plain)
        listConfig.showsSeparators = false
        let layout = UICollectionViewCompositionalLayout.list(using: listConfig)
        let collectionView = UICollectionView(frame: .zero, collectionViewLayout: layout)
        collectionView.backgroundColor = .clear

        let cellReg = UICollectionView.CellRegistration<UICollectionViewListCell, IOSThreadTimelineRow> { cell, _, row in
            var content = cell.defaultContentConfiguration()
            switch row.kind {
            case .message(let m):
                content.text = m.text
                content.secondaryText = m.senderID
            case .streaming(_, let text):
                content.text = text
                content.secondaryText = "Streaming…"
            }
            cell.contentConfiguration = content
        }

        let dataSource = UICollectionViewDiffableDataSource<Int, IOSThreadTimelineRow>(collectionView: collectionView) { cv, indexPath, item in
            cv.dequeueConfiguredReusableCell(using: cellReg, for: indexPath, item: item)
        }
        context.coordinator.dataSource = dataSource
        apply(rows: rows, to: dataSource)
        return collectionView
    }

    public func updateUIView(_ uiView: UICollectionView, context: Context) {
        guard let ds = context.coordinator.dataSource else { return }
        apply(rows: rows, to: ds)
    }

    private func apply(rows: [IOSThreadTimelineRow], to ds: UICollectionViewDiffableDataSource<Int, IOSThreadTimelineRow>) {
        var snapshot = NSDiffableDataSourceSnapshot<Int, IOSThreadTimelineRow>()
        snapshot.appendSections([0])
        snapshot.appendItems(rows, toSection: 0)
        ds.apply(snapshot, animatingDifferences: false)
    }

    public final class Coordinator {
        var dataSource: UICollectionViewDiffableDataSource<Int, IOSThreadTimelineRow>?
    }
}
#endif

/// P05 Thread screen (live shared or D2 private session, WP-204).
public struct IOSThreadView: View {
    public let threadID: String
    public let scrollToSeq: Int64?
    public let coordinator: IOSAppCoordinator

    @State private var composerText: String = ""
    @State private var composerMode: String = "MESSAGE_MODE_QUEUE"
    @State private var editingMessageID: String?
    @State private var editingDraft: String = ""
    @State private var showInspectorSheet: Bool = false

    public init(threadID: String, scrollToSeq: Int64? = nil, coordinator: IOSAppCoordinator) {
        self.threadID = threadID
        self.scrollToSeq = scrollToSeq
        self.coordinator = coordinator
    }

    private var locale: GuildLocale { coordinator.locale }
    private var thread: ThreadRecord? { coordinator.threadsByID[threadID] }
    private var messages: [MessageRecord] { coordinator.messagesByThread[threadID] ?? [] }
    private var queued: [MessageRecord] { coordinator.queuedMessagesByThread[threadID] ?? [] }
    private var isPrivate: Bool {
        thread?.visibility == Guildhall_V1_ThreadVisibility.private.protoEnumName
    }

    public var timelineRows: [IOSThreadTimelineRow] {
        var rows = messages.map { IOSThreadTimelineRow(id: $0.id, kind: .message($0)) }
        if let streaming = coordinator.streamingDeltaByThread[threadID], !streaming.isEmpty {
            let tid = coordinator.runningTurnIDByThread[threadID] ?? "live"
            rows.append(IOSThreadTimelineRow(id: "stream_\(tid)", kind: .streaming(turnID: tid, text: streaming)))
        }
        return rows
    }

    public var body: some View {
        VStack(spacing: 0) {
            // Top banners: D2 private badge, dynamic heavy-job window wait banner, 8 GB memory wait banner
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                if isPrivate {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildStatusBadge(
                            IOSL10n.string("ios.thread.privateBadge", locale: locale),
                            tone: .ai,
                            icon: .lock
                        )
                        Text(IOSL10n.string("ios.thread.d2Explanation", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                            .lineLimit(2)
                    }
                }

                if coordinator.appStore.hubStatusStore.shouldShowWindowBanner(),
                   let window = coordinator.appStore.hubStatusStore.hubState.status?.window
                {
                    let remaining = coordinator.appStore.hubStatusStore.windowCountdownSeconds() ?? 0
                    let text = IOSBuildPresentation.windowBannerText(
                        window: window,
                        isActive: window.active,
                        remainingSeconds: remaining,
                        locale: locale
                    )
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.exclusiveWindow.swiftUIImage
                            .foregroundStyle(Color.ghStatusInfo)
                        Text(text)
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextPrimary)
                    }
                    .padding(GuildTokens.Spacing.s2)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(Color.ghStatusInfoTint)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                }

                if isMemoryPressured {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.alertWarning.swiftUIImage
                            .foregroundStyle(Color.ghStatusWarning)
                        Text(IOSL10n.string("ios.home.memoryBanner.body", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextPrimary)
                    }
                    .padding(GuildTokens.Spacing.s2)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(Color.ghStatusWarningTint)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                }
            }
            .padding(.horizontal, GuildTokens.Spacing.s4)
            .padding(.vertical, GuildTokens.Spacing.s2)

            // Diffable live timeline
            ScrollView {
                LazyVStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                    ForEach(timelineRows) { row in
                        switch row.kind {
                        case .message(let msg):
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                HStack {
                                    Text(msg.senderID)
                                        .font(.ghLabel)
                                        .foregroundStyle(Color.ghTextSecondary)
                                    Spacer()
                                    Text("#\(msg.seq)")
                                        .font(.ghMicro)
                                        .foregroundStyle(Color.ghTextMuted)
                                }
                                Text(msg.text)
                                    .font(.ghBody)
                                    .foregroundStyle(Color.ghTextPrimary)
                            }
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .guildCardStyle()

                        case .streaming(_, let text):
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                GuildStatusBadge("Streaming", tone: .ai, icon: .aiSparkle)
                                Text(text)
                                    .font(.ghBody)
                                    .foregroundStyle(Color.ghTextPrimary)
                            }
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .guildCardStyle(elevated: true)
                        }
                    }

                    // Shared message queue strip with merge_same_sender display + Edit / Withdraw
                    let batches = IOSQueuedMessageBatch.group(
                        queued: queued,
                        mergeSameSender: coordinator.mergeSameSenderEnabled
                    )
                    if !batches.isEmpty {
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                            Text(
                                IOSL10n.string(
                                    "ios.thread.queued.header",
                                    locale: locale,
                                    args: [String(queued.count)]
                                )
                            )
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextSecondary)

                            ForEach(batches) { batch in
                                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                                    if batch.isMergedIntoSingleTurn {
                                        GuildStatusBadge(
                                            IOSL10n.string(
                                                "ios.thread.queued.mergedBadge",
                                                locale: locale,
                                                args: [String(batch.messages.count)]
                                            ),
                                            tone: .info
                                        )
                                    }
                                    ForEach(batch.messages) { msg in
                                        HStack(alignment: .top, spacing: GuildTokens.Spacing.s2) {
                                            if editingMessageID == msg.id {
                                                TextField("", text: $editingDraft)
                                                    .font(.ghBodyCompact)
                                                Button(IOSL10n.string("ios.shell.save", locale: locale)) {
                                                    coordinator.editQueuedMessage(threadID: threadID, messageID: msg.id, newText: editingDraft)
                                                    editingMessageID = nil
                                                }
                                            } else {
                                                Text(msg.text)
                                                    .font(.ghBodyCompact)
                                                    .foregroundStyle(Color.ghTextPrimary)
                                                Spacer()
                                                Button(IOSL10n.string("ios.thread.queued.edit", locale: locale)) {
                                                    editingMessageID = msg.id
                                                    editingDraft = msg.text
                                                }
                                                .font(.ghCaption)
                                                Button(IOSL10n.string("ios.thread.queued.withdraw", locale: locale)) {
                                                    coordinator.withdrawQueuedMessage(threadID: threadID, messageID: msg.id)
                                                }
                                                .font(.ghCaption)
                                                .foregroundStyle(Color.ghStatusFailed)
                                            }
                                        }
                                    }
                                }
                                .guildCardStyle()
                            }
                        }
                    }
                }
                .padding(GuildTokens.Spacing.s4)
            }

            // Fixed bottom Continue / Restart card for interrupted threads (§9.1, WP-204)
            if let interrupted = coordinator.interruptedByThread[threadID] {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    Text(IOSL10n.string("ios.thread.interruptedTitle", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghStatusWarning)
                    Text(IOSL10n.string("ios.thread.interruptedDetail", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)

                    ForEach(interrupted.uncertain, id: \.self) { effect in
                        HStack {
                            Text(effect)
                                .font(.ghBodyCompact)
                            Spacer()
                            Button(IOSL10n.string("ios.thread.sideEffect.checkDone", locale: locale)) {
                                coordinator.resolveSideEffect(threadID: threadID, effectID: effect, resolution: "done")
                            }
                            .font(.ghCaption)
                            Button(IOSL10n.string("ios.thread.sideEffect.discard", locale: locale)) {
                                coordinator.resolveSideEffect(threadID: threadID, effectID: effect, resolution: "discard")
                            }
                            .font(.ghCaption)
                        }
                    }

                    HStack(spacing: GuildTokens.Spacing.s2) {
                        Button {
                            coordinator.continueInterruptedThread(threadID: threadID)
                        } label: {
                            Text(IOSL10n.string("ios.thread.continue", locale: locale))
                                .font(.ghHeadline)
                                .frame(maxWidth: .infinity)
                                .padding(.vertical, GuildTokens.Spacing.s2)
                                .background(Color.ghBrandPrimary)
                                .foregroundStyle(Color.ghBrandOnPrimary)
                                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        }
                        .buttonStyle(.plain)

                        Button {
                            coordinator.restartInterruptedThread(threadID: threadID)
                        } label: {
                            Text(IOSL10n.string("ios.thread.restart", locale: locale))
                                .font(.ghLabel)
                                .padding(.horizontal, GuildTokens.Spacing.s3)
                                .padding(.vertical, GuildTokens.Spacing.s2)
                                .background(Color.ghSurfaceSecondary)
                                .foregroundStyle(Color.ghTextPrimary)
                                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        }
                        .buttonStyle(.plain)
                    }
                }
                .padding(GuildTokens.Spacing.s4)
                .background(Color.ghStatusWarningTint)
            }

            // Composer bar (Queue / Steer / Comment + Stop running turn)
            VStack(spacing: GuildTokens.Spacing.s2) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Picker("Mode", selection: $composerMode) {
                        Text(IOSL10n.string("ios.thread.mode.queue", locale: locale)).tag("MESSAGE_MODE_QUEUE")
                        Text(IOSL10n.string("ios.thread.mode.steer", locale: locale)).tag("MESSAGE_MODE_STEER")
                        Text(IOSL10n.string("ios.thread.mode.comment", locale: locale)).tag("MESSAGE_MODE_COMMENT")
                    }
                    .pickerStyle(.segmented)

                    if coordinator.runningTurnIDByThread[threadID] != nil {
                        Button {
                            coordinator.stopRunningTurn(threadID: threadID)
                        } label: {
                            Text(IOSL10n.string("ios.thread.stopTurn", locale: locale))
                                .font(.ghLabel)
                                .padding(.horizontal, GuildTokens.Spacing.s2)
                                .padding(.vertical, GuildTokens.Spacing.s1)
                                .background(Color.ghStatusCriticalTint)
                                .foregroundStyle(Color.ghStatusCritical)
                                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        }
                        .buttonStyle(.plain)
                    }
                }

                HStack(spacing: GuildTokens.Spacing.s2) {
                    TextField(
                        IOSL10n.string(
                            composerMode == "MESSAGE_MODE_COMMENT"
                                ? "ios.thread.composer.commentPlaceholder"
                                : "ios.thread.composer.placeholder",
                            locale: locale
                        ),
                        text: $composerText
                    )
                    .font(.ghBody)
                    .padding(GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))

                    Button {
                        coordinator.sendMessage(threadID: threadID, text: composerText, mode: composerMode)
                        composerText = ""
                    } label: {
                        Text(IOSL10n.string("ios.thread.send", locale: locale))
                            .font(.ghLabel)
                            .padding(.horizontal, GuildTokens.Spacing.s3)
                            .padding(.vertical, GuildTokens.Spacing.s2)
                            .background(Color.ghBrandPrimary)
                            .foregroundStyle(Color.ghBrandOnPrimary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                }
            }
            .padding(GuildTokens.Spacing.s3)
            .background(Color.ghSurfaceElevated)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(thread?.title ?? IOSL10n.string("page.p05.title", locale: locale))
        .toolbar {
            ToolbarItem(placement: .primaryAction) {
                Button(IOSL10n.string("ios.thread.inspector", locale: locale)) {
                    showInspectorSheet = true
                }
            }
        }
        .sheet(isPresented: $showInspectorSheet) {
            NavigationStack {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                    Text(thread?.title ?? threadID)
                        .font(.ghHeadline)
                    Text("Branch: \(thread?.branch ?? "main")")
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghTextSecondary)
                    HStack {
                        Text(IOSL10n.string("ios.project.budget", locale: locale))
                            .font(.ghLabel)
                        UnlimitedValueView(microAmount: thread?.budgetCapMicro, locale: locale)
                    }
                    Spacer()
                }
                .padding(GuildTokens.Spacing.s4)
                .navigationTitle(IOSL10n.string("ios.thread.inspector", locale: locale))
                .toolbar {
                    ToolbarItem(placement: .confirmationAction) {
                        Button(IOSL10n.string("ios.shell.close", locale: locale)) {
                            showInspectorSheet = false
                        }
                    }
                }
            }
        }
    }

    private var isMemoryPressured: Bool {
        let degraded = coordinator.appStore.hubStatusStore.hubState.status?.degraded ?? []
        return degraded.contains { $0.kind == Guildhall_V1_DegradedKind.memoryPressure.protoEnumName }
    }
}
