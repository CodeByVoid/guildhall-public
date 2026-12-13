// GuildHallMacCore — Virtualized AppKit `NSTableView` timeline (`NSViewRepresentable`) for P05 Thread.
// Enforces strict `makeView(withIdentifier:owner:)` cell reuse, incremental surgical diff updates
// (zero full reloads on streaming deltas), `scrollToSeq` deep-link jump + highlight, and pinned
// auto-scroll-to-bottom. Pure AppKit cells styled strictly with `GuildTokens` (zero hardcoded colors/sizes).
// Spec: Dev Plan §7.4, §7.8, §16.7, §22 WP-142; Master Plan 7.1, 7.9, R6.

import AppKit
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

/// Callbacks dispatched from interactive controls inside virtualized `NSTableView` timeline cells.
public struct ThreadTimelineCellActions: Sendable {
    public let onReact: @MainActor @Sendable (String, String) -> Void
    public let onComment: @MainActor @Sendable (MessageRecord) -> Void
    public let onPinDecision: @MainActor @Sendable (MessageRecord) -> Void
    public let onTag: @MainActor @Sendable (MessageRecord) -> Void
    public let onBranch: @MainActor @Sendable (Int64) -> Void
    public let onSignOff: @MainActor @Sendable (String, Guildhall_V1_SignOffDecision) -> Void

    public init(
        onReact: @escaping @MainActor @Sendable (String, String) -> Void = { _, _ in },
        onComment: @escaping @MainActor @Sendable (MessageRecord) -> Void = { _ in },
        onPinDecision: @escaping @MainActor @Sendable (MessageRecord) -> Void = { _ in },
        onTag: @escaping @MainActor @Sendable (MessageRecord) -> Void = { _ in },
        onBranch: @escaping @MainActor @Sendable (Int64) -> Void = { _ in },
        onSignOff: @escaping @MainActor @Sendable (String, Guildhall_V1_SignOffDecision) -> Void = { _, _ in }
    ) {
        self.onReact = onReact
        self.onComment = onComment
        self.onPinDecision = onPinDecision
        self.onTag = onTag
        self.onBranch = onBranch
        self.onSignOff = onSignOff
    }
}

/// SwiftUI `NSViewRepresentable` bridging the high-performance virtualized AppKit `NSTableView`.
public struct ThreadTimelineTableView: NSViewRepresentable {
    public let items: [ThreadTimelineItem]
    public let diff: ThreadTimelineDiffResult?
    public let revision: Int
    public let scrollToSeq: Int64?
    public let locale: GuildLocale
    public let actions: ThreadTimelineCellActions
    public let onPinnedStateChanged: ((Bool) -> Void)?

    public init(
        items: [ThreadTimelineItem],
        diff: ThreadTimelineDiffResult? = nil,
        revision: Int,
        scrollToSeq: Int64? = nil,
        locale: GuildLocale,
        actions: ThreadTimelineCellActions = ThreadTimelineCellActions(),
        onPinnedStateChanged: ((Bool) -> Void)? = nil
    ) {
        self.items = items
        self.diff = diff
        self.revision = revision
        self.scrollToSeq = scrollToSeq
        self.locale = locale
        self.actions = actions
        self.onPinnedStateChanged = onPinnedStateChanged
    }

    public func makeCoordinator() -> ThreadTimelineTableCoordinator {
        ThreadTimelineTableCoordinator(
            locale: locale,
            actions: actions,
            onPinnedStateChanged: onPinnedStateChanged
        )
    }

    public func makeNSView(context: Context) -> NSScrollView {
        let scrollView = context.coordinator.makeScrollView()
        context.coordinator.applyUpdate(
            items: items,
            diff: nil,
            revision: revision,
            locale: locale,
            actions: actions,
            scrollToSeq: scrollToSeq
        )
        return scrollView
    }

    public func updateNSView(_ nsView: NSScrollView, context: Context) {
        _ = nsView
        context.coordinator.applyUpdate(
            items: items,
            diff: diff,
            revision: revision,
            locale: locale,
            actions: actions,
            scrollToSeq: scrollToSeq
        )
    }
}

/// AppKit `NSTableViewDataSource` & `NSTableViewDelegate` managing cell reuse, incremental diffing,
/// `scrollToSeq` jumps, and pinned auto-scroll-to-bottom. Publicly instantiable for unit/benchmark tests.
@MainActor
public final class ThreadTimelineTableCoordinator: NSObject, NSTableViewDataSource, NSTableViewDelegate {
    public private(set) var scrollView: NSScrollView?
    public private(set) var tableView: NSTableView?

    public private(set) var items: [ThreadTimelineItem] = []
    public private(set) var isPinnedToBottom: Bool = true
    public private(set) var lastHighlightedSeq: Int64?
    public private(set) var lastScrolledRow: Int?

    // Diagnostics counters verifying strict view reuse & zero full reloads on streaming deltas.
    public private(set) var fullReloadCount: Int = 0
    public private(set) var incrementalUpdateCount: Int = 0
    public private(set) var cellAllocationCount: Int = 0
    public private(set) var cellReuseCount: Int = 0

    private var locale: GuildLocale
    private var actions: ThreadTimelineCellActions
    private let onPinnedStateChanged: ((Bool) -> Void)?
    private var lastAppliedRevision: Int = -1
    private var lastAppliedLocale: GuildLocale
    private var lastHandledScrollToSeq: Int64?

    public init(
        locale: GuildLocale = .en,
        actions: ThreadTimelineCellActions = ThreadTimelineCellActions(),
        onPinnedStateChanged: ((Bool) -> Void)? = nil
    ) {
        self.locale = locale
        self.lastAppliedLocale = locale
        self.actions = actions
        self.onPinnedStateChanged = onPinnedStateChanged
        super.init()
    }

    deinit {
        NotificationCenter.default.removeObserver(self)
    }

    /// Creates and configures the `NSScrollView` + single-column virtualized `NSTableView`.
    public func makeScrollView() -> NSScrollView {
        if let existing = scrollView {
            return existing
        }

        let sv = NSScrollView()
        sv.hasVerticalScroller = true
        sv.hasHorizontalScroller = false
        sv.autohidesScrollers = true
        sv.drawsBackground = true
        sv.backgroundColor = GuildTokens.Colors.surfaceCanvas.nsColor
        sv.borderType = .noBorder

        let tv = NSTableView()
        tv.headerView = nil
        tv.style = .plain
        tv.usesAutomaticRowHeights = true
        tv.rowSizeStyle = .custom
        tv.selectionHighlightStyle = .none
        tv.backgroundColor = GuildTokens.Colors.surfaceCanvas.nsColor
        tv.intercellSpacing = NSSize(width: GuildTokens.Spacing.s0, height: GuildTokens.Spacing.s2)
        tv.columnAutoresizingStyle = .uniformColumnAutoresizingStyle

        let column = NSTableColumn(identifier: NSUserInterfaceItemIdentifier("gh.timeline.column"))
        column.resizingMask = .autoresizingMask
        column.isEditable = false
        tv.addTableColumn(column)

        tv.dataSource = self
        tv.delegate = self
        sv.documentView = tv

        sv.contentView.postsBoundsChangedNotifications = true
        NotificationCenter.default.addObserver(
            self,
            selector: #selector(handleContentBoundsDidChange(_:)),
            name: NSView.boundsDidChangeNotification,
            object: sv.contentView
        )

        self.scrollView = sv
        self.tableView = tv
        return sv
    }

    @objc private func handleContentBoundsDidChange(_ notification: Notification) {
        _ = notification
        updatePinnedToBottomFlag()
    }

    /// Applies an incremental update from `ThreadViewModel`, avoiding full reloads during streaming deltas.
    public func applyUpdate(
        items newItems: [ThreadTimelineItem],
        diff providedDiff: ThreadTimelineDiffResult?,
        revision: Int,
        locale newLocale: GuildLocale,
        actions newActions: ThreadTimelineCellActions,
        scrollToSeq: Int64?
    ) {
        self.actions = newActions
        let localeChanged = (newLocale != lastAppliedLocale)
        self.locale = newLocale
        self.lastAppliedLocale = newLocale

        let highlightChanged = (scrollToSeq != lastHighlightedSeq)
        self.lastHighlightedSeq = scrollToSeq

        guard let tv = tableView else {
            self.items = newItems
            return
        }

        let shouldMutateData = (revision != lastAppliedRevision) || localeChanged || highlightChanged
        if shouldMutateData {
            lastAppliedRevision = revision
            let oldItems = self.items
            let effectiveDiff: ThreadTimelineDiffResult
            if localeChanged {
                effectiveDiff = ThreadTimelineDiffResult(requiresFullReload: true, removedIndexes: [], insertedIndexes: [], updatedIndexes: [])
            } else if let providedDiff, oldItems.count + providedDiff.insertedIndexes.count - providedDiff.removedIndexes.count == newItems.count {
                effectiveDiff = providedDiff
            } else {
                effectiveDiff = ThreadTimelineDiffResult.compute(old: oldItems, new: newItems)
            }

            self.items = newItems

            if effectiveDiff.requiresFullReload {
                fullReloadCount += 1
                tv.reloadData()
            } else if !effectiveDiff.isEmpty {
                incrementalUpdateCount += 1
                if effectiveDiff.removedIndexes.isEmpty && effectiveDiff.insertedIndexes.isEmpty {
                    // Ultra-fast in-place cell reconfiguration path (e.g. live streaming deltas at 60 fps).
                    var resizedRows = IndexSet()
                    for row in effectiveDiff.updatedIndexes where row < newItems.count {
                        if let cell = tv.view(atColumn: 0, row: row, makeIfNecessary: false) as? ThreadTimelineCardCellView {
                            cell.configure(
                                item: newItems[row],
                                isHighlighted: isRowHighlighted(newItems[row]),
                                locale: locale,
                                actions: actions
                            )
                            resizedRows.insert(row)
                        } else {
                            tv.reloadData(forRowIndexes: IndexSet(integer: row), columnIndexes: IndexSet(integer: 0))
                        }
                    }
                    if !resizedRows.isEmpty {
                        NSAnimationContext.beginGrouping()
                        NSAnimationContext.current.duration = GuildTokens.Motion.instant
                        tv.noteHeightOfRows(withIndexesChanged: resizedRows)
                        NSAnimationContext.endGrouping()
                    }
                } else {
                    tv.beginUpdates()
                    if !effectiveDiff.removedIndexes.isEmpty {
                        tv.removeRows(at: effectiveDiff.removedIndexes, withAnimation: [])
                    }
                    if !effectiveDiff.insertedIndexes.isEmpty {
                        tv.insertRows(at: effectiveDiff.insertedIndexes, withAnimation: [])
                    }
                    tv.endUpdates()

                    if !effectiveDiff.updatedIndexes.isEmpty {
                        let validUpdated = effectiveDiff.updatedIndexes.filteredIndexSet { $0 < newItems.count }
                        if !validUpdated.isEmpty {
                            tv.reloadData(forRowIndexes: validUpdated, columnIndexes: IndexSet(integer: 0))
                        }
                    }
                }
            }
        }

        // Handle explicit `scrollToSeq` target (e.g. `guildhall://thread/<id>?seq=42` deep links).
        if let targetSeq = scrollToSeq, targetSeq != lastHandledScrollToSeq {
            if scrollToSequence(targetSeq) {
                lastHandledScrollToSeq = targetSeq
            }
        } else if scrollToSeq == nil {
            lastHandledScrollToSeq = nil
            if isPinnedToBottom && !newItems.isEmpty {
                scrollToBottom()
            }
        }
    }

    /// Scrolls the table view directly to the row matching `seq`. Returns `true` if the row exists.
    @discardableResult
    public func scrollToSequence(_ seq: Int64) -> Bool {
        guard let tv = tableView,
              let row = items.firstIndex(where: { $0.seq == seq })
        else {
            return false
        }
        lastHighlightedSeq = seq
        lastScrolledRow = row
        tv.scrollRowToVisible(row)
        if let cell = tv.view(atColumn: 0, row: row, makeIfNecessary: false) as? ThreadTimelineCardCellView {
            cell.configure(item: items[row], isHighlighted: true, locale: locale, actions: actions)
        }
        return true
    }

    /// Scrolls smoothly to the latest row and re-enables pinned auto-scroll.
    public func scrollToBottom() {
        guard let tv = tableView, !items.isEmpty else { return }
        let lastRow = items.count - 1
        lastScrolledRow = lastRow
        tv.scrollRowToVisible(lastRow)
        if !isPinnedToBottom {
            isPinnedToBottom = true
            onPinnedStateChanged?(true)
        }
    }

    private func updatePinnedToBottomFlag() {
        guard let sv = scrollView, let docView = sv.documentView else { return }
        let visibleMaxY = sv.contentView.bounds.maxY
        let docMaxY = docView.bounds.maxY
        let threshold = GuildTokens.Spacing.s12
        let pinned = docMaxY <= sv.contentView.bounds.height || (docMaxY - visibleMaxY) <= threshold
        if pinned != isPinnedToBottom {
            isPinnedToBottom = pinned
            onPinnedStateChanged?(pinned)
        }
    }

    private func isRowHighlighted(_ item: ThreadTimelineItem) -> Bool {
        guard let target = lastHighlightedSeq, let seq = item.seq else { return false }
        return seq == target
    }

    // MARK: - NSTableViewDataSource

    public func numberOfRows(in tableView: NSTableView) -> Int {
        _ = tableView
        return items.count
    }

    // MARK: - NSTableViewDelegate (strict `makeView(withIdentifier:owner:)` reuse)

    public func tableView(_ tableView: NSTableView, viewFor tableColumn: NSTableColumn?, row: Int) -> NSView? {
        _ = tableColumn
        guard row >= 0, row < items.count else { return nil }
        let item = items[row]
        let identifier = NSUserInterfaceItemIdentifier(item.reuseIdentifierKey)

        let cell: ThreadTimelineCardCellView
        if let reused = tableView.makeView(withIdentifier: identifier, owner: self) as? ThreadTimelineCardCellView {
            cellReuseCount += 1
            cell = reused
        } else {
            cellAllocationCount += 1
            cell = ThreadTimelineCardCellView(reuseIdentifier: identifier)
        }

        cell.configure(
            item: item,
            isHighlighted: isRowHighlighted(item),
            locale: locale,
            actions: actions
        )
        return cell
    }
}

// MARK: - Reusable Pure-AppKit Timeline Cell View (Zero Hardcoded Colors / Sizes / Radii)

@MainActor
internal final class ThreadTimelineCardCellView: NSTableCellView {
    private let cardBox = NSView()
    private let rootStack = NSStackView()
    private let headerRow = NSStackView()
    private let authorLabel = NSTextField(labelWithString: "")
    private let chipLabel = NSTextField(labelWithString: "")
    private let secondaryChipLabel = NSTextField(labelWithString: "")
    private let metaLabel = NSTextField(labelWithString: "")

    private let bodyLabel = NSTextField(wrappingLabelWithString: "")
    private let detailLabel = NSTextField(wrappingLabelWithString: "")
    private let codeBox = NSView()
    private let codeLabel = NSTextField(wrappingLabelWithString: "")

    private let footerRow = NSStackView()
    private let reactionsLabel = NSTextField(labelWithString: "")
    private let actionsRow = NSStackView()

    private let reactButton = NSButton(title: "", target: nil, action: nil)
    private let commentButton = NSButton(title: "", target: nil, action: nil)
    private let pinButton = NSButton(title: "", target: nil, action: nil)
    private let tagButton = NSButton(title: "", target: nil, action: nil)
    private let branchButton = NSButton(title: "", target: nil, action: nil)
    private let signOffButton = NSButton(title: "", target: nil, action: nil)
    private let declineButton = NSButton(title: "", target: nil, action: nil)

    private var currentItem: ThreadTimelineItem?
    private var currentActions = ThreadTimelineCellActions()

    init(reuseIdentifier: NSUserInterfaceItemIdentifier) {
        super.init(frame: .zero)
        self.identifier = reuseIdentifier
        setupHierarchy()
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) {
        fatalError("init(coder:) has not been implemented")
    }

    private func setupHierarchy() {
        wantsLayer = true

        cardBox.wantsLayer = true
        cardBox.translatesAutoresizingMaskIntoConstraints = false
        cardBox.layer?.cornerRadius = GuildTokens.Radii.card
        cardBox.layer?.borderWidth = 1
        addSubview(cardBox)

        rootStack.orientation = .vertical
        rootStack.alignment = .leading
        rootStack.spacing = GuildTokens.Spacing.s2
        rootStack.translatesAutoresizingMaskIntoConstraints = false
        cardBox.addSubview(rootStack)

        headerRow.orientation = .horizontal
        headerRow.alignment = .centerY
        headerRow.spacing = GuildTokens.Spacing.s2
        headerRow.translatesAutoresizingMaskIntoConstraints = false

        authorLabel.font = GuildTokens.Typography.Desktop.label.nsFont
        authorLabel.textColor = GuildTokens.Colors.textPrimary.nsColor
        authorLabel.lineBreakMode = .byTruncatingTail

        configurePill(chipLabel, tone: .neutral)
        configurePill(secondaryChipLabel, tone: .info)

        metaLabel.font = GuildTokens.Typography.Desktop.monoSmall.nsFont
        metaLabel.textColor = GuildTokens.Colors.textMuted.nsColor
        metaLabel.setContentHuggingPriority(.required, for: .horizontal)

        let spacer = NSView()
        spacer.setContentHuggingPriority(.defaultLow, for: .horizontal)
        spacer.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)

        headerRow.addArrangedSubview(authorLabel)
        headerRow.addArrangedSubview(chipLabel)
        headerRow.addArrangedSubview(secondaryChipLabel)
        headerRow.addArrangedSubview(spacer)
        headerRow.addArrangedSubview(metaLabel)

        bodyLabel.font = GuildTokens.Typography.Desktop.body.nsFont
        bodyLabel.textColor = GuildTokens.Colors.textPrimary.nsColor
        bodyLabel.isSelectable = true
        bodyLabel.maximumNumberOfLines = 0
        bodyLabel.lineBreakMode = .byWordWrapping
        bodyLabel.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)

        detailLabel.font = GuildTokens.Typography.Desktop.bodyCompact.nsFont
        detailLabel.textColor = GuildTokens.Colors.textSecondary.nsColor
        detailLabel.isSelectable = true
        detailLabel.maximumNumberOfLines = 0
        detailLabel.lineBreakMode = .byWordWrapping
        detailLabel.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)

        codeBox.wantsLayer = true
        codeBox.layer?.cornerRadius = GuildTokens.Radii.tag
        codeBox.layer?.backgroundColor = GuildTokens.Colors.terminalBackground.nsColor.cgColor
        codeBox.translatesAutoresizingMaskIntoConstraints = false

        codeLabel.font = GuildTokens.Typography.Desktop.monoSmall.nsFont
        codeLabel.textColor = GuildTokens.Colors.terminalText.nsColor
        codeLabel.isSelectable = true
        codeLabel.maximumNumberOfLines = 12
        codeLabel.lineBreakMode = .byWordWrapping
        codeLabel.translatesAutoresizingMaskIntoConstraints = false
        codeBox.addSubview(codeLabel)

        footerRow.orientation = .horizontal
        footerRow.alignment = .centerY
        footerRow.spacing = GuildTokens.Spacing.s2
        footerRow.translatesAutoresizingMaskIntoConstraints = false

        reactionsLabel.font = GuildTokens.Typography.Desktop.caption.nsFont
        reactionsLabel.textColor = GuildTokens.Colors.textSecondary.nsColor

        actionsRow.orientation = .horizontal
        actionsRow.alignment = .centerY
        actionsRow.spacing = GuildTokens.Spacing.s2

        configureActionButton(reactButton, action: #selector(handleReact))
        configureActionButton(commentButton, action: #selector(handleComment))
        configureActionButton(pinButton, action: #selector(handlePinDecision))
        configureActionButton(tagButton, action: #selector(handleTag))
        configureActionButton(branchButton, action: #selector(handleBranch))
        configureActionButton(signOffButton, action: #selector(handleSignOff))
        configureActionButton(declineButton, action: #selector(handleDecline))

        for btn in [reactButton, commentButton, pinButton, tagButton, branchButton, signOffButton, declineButton] {
            actionsRow.addArrangedSubview(btn)
        }

        let footerSpacer = NSView()
        footerSpacer.setContentHuggingPriority(.defaultLow, for: .horizontal)
        footerRow.addArrangedSubview(reactionsLabel)
        footerRow.addArrangedSubview(footerSpacer)
        footerRow.addArrangedSubview(actionsRow)

        rootStack.addArrangedSubview(headerRow)
        rootStack.addArrangedSubview(bodyLabel)
        rootStack.addArrangedSubview(detailLabel)
        rootStack.addArrangedSubview(codeBox)
        rootStack.addArrangedSubview(footerRow)

        NSLayoutConstraint.activate([
            cardBox.leadingAnchor.constraint(equalTo: leadingAnchor, constant: GuildTokens.Spacing.s4),
            cardBox.trailingAnchor.constraint(equalTo: trailingAnchor, constant: -GuildTokens.Spacing.s4),
            cardBox.topAnchor.constraint(equalTo: topAnchor, constant: GuildTokens.Spacing.s1),
            cardBox.bottomAnchor.constraint(equalTo: bottomAnchor, constant: -GuildTokens.Spacing.s1),

            rootStack.leadingAnchor.constraint(equalTo: cardBox.leadingAnchor, constant: GuildTokens.Spacing.s4),
            rootStack.trailingAnchor.constraint(equalTo: cardBox.trailingAnchor, constant: -GuildTokens.Spacing.s4),
            rootStack.topAnchor.constraint(equalTo: cardBox.topAnchor, constant: GuildTokens.Spacing.s3),
            rootStack.bottomAnchor.constraint(equalTo: cardBox.bottomAnchor, constant: -GuildTokens.Spacing.s3),

            headerRow.widthAnchor.constraint(equalTo: rootStack.widthAnchor),
            bodyLabel.widthAnchor.constraint(equalTo: rootStack.widthAnchor),
            detailLabel.widthAnchor.constraint(equalTo: rootStack.widthAnchor),
            codeBox.widthAnchor.constraint(equalTo: rootStack.widthAnchor),
            footerRow.widthAnchor.constraint(equalTo: rootStack.widthAnchor),

            codeLabel.leadingAnchor.constraint(equalTo: codeBox.leadingAnchor, constant: GuildTokens.Spacing.s3),
            codeLabel.trailingAnchor.constraint(equalTo: codeBox.trailingAnchor, constant: -GuildTokens.Spacing.s3),
            codeLabel.topAnchor.constraint(equalTo: codeBox.topAnchor, constant: GuildTokens.Spacing.s2),
            codeLabel.bottomAnchor.constraint(equalTo: codeBox.bottomAnchor, constant: -GuildTokens.Spacing.s2),
        ])
    }

    private func configurePill(_ label: NSTextField, tone: GuildBadgeTone) {
        label.font = GuildTokens.Typography.Desktop.micro.nsFont
        label.textColor = tone.nsForeground
        label.drawsBackground = true
        label.backgroundColor = tone.nsBackground
        label.wantsLayer = true
        label.layer?.cornerRadius = GuildTokens.Radii.tag
        label.layer?.borderWidth = 1
        label.layer?.borderColor = tone.nsBorder.cgColor
        label.setContentHuggingPriority(.required, for: .horizontal)
    }

    private func configureActionButton(_ button: NSButton, action: Selector) {
        button.bezelStyle = .recessed
        button.isBordered = true
        button.font = GuildTokens.Typography.Desktop.micro.nsFont
        button.controlSize = .small
        button.target = self
        button.action = action
    }

    private func setPill(_ label: NSTextField, text: String?, tone: GuildBadgeTone) {
        if let text, !text.isEmpty {
            label.stringValue = " \(text) "
            label.isHidden = false
            label.textColor = tone.nsForeground
            label.backgroundColor = tone.nsBackground
            label.layer?.borderColor = tone.nsBorder.cgColor
        } else {
            label.stringValue = ""
            label.isHidden = true
        }
    }

    func configure(
        item: ThreadTimelineItem,
        isHighlighted: Bool,
        locale: GuildLocale,
        actions: ThreadTimelineCellActions
    ) {
        self.currentItem = item
        self.currentActions = actions

        // Reset defaults before specialization.
        cardBox.layer?.backgroundColor = (isHighlighted ? GuildTokens.Colors.surfaceElevated : GuildTokens.Colors.surfacePrimary).nsColor.cgColor
        cardBox.layer?.borderColor = (isHighlighted ? GuildTokens.Colors.borderFocus : GuildTokens.Colors.borderDefault).nsColor.cgColor
        cardBox.layer?.borderWidth = isHighlighted ? 2 : 1

        authorLabel.textColor = GuildTokens.Colors.textPrimary.nsColor
        bodyLabel.font = GuildTokens.Typography.Desktop.body.nsFont
        bodyLabel.textColor = GuildTokens.Colors.textPrimary.nsColor
        bodyLabel.isHidden = false
        detailLabel.isHidden = true
        codeBox.isHidden = true
        setPill(chipLabel, text: nil, tone: .neutral)
        setPill(secondaryChipLabel, text: nil, tone: .neutral)
        reactionsLabel.stringValue = ""
        reactionsLabel.isHidden = true
        footerRow.isHidden = true
        for btn in [reactButton, commentButton, pinButton, tagButton, branchButton, signOffButton, declineButton] {
            btn.isHidden = true
        }

        // Localize action button titles.
        reactButton.title = "👍"
        commentButton.title = MacL10n.string("mac.thread.action.comment", locale: locale)
        pinButton.title = MacL10n.string("mac.thread.action.pinDecision", locale: locale)
        tagButton.title = MacL10n.string("mac.thread.action.tag", locale: locale)
        branchButton.title = MacL10n.string("mac.thread.action.branch", locale: locale)
        signOffButton.title = MacL10n.string("thread.signoff.action", locale: locale)
        declineButton.title = MacL10n.string("thread.signoff.decline", locale: locale)

        switch item.kind {
        case .branchOrigin(let parentThreadID, let parentSeq):
            cardBox.layer?.backgroundColor = GuildTokens.Colors.statusInfoTint.nsColor.cgColor
            cardBox.layer?.borderColor = GuildTokens.Colors.statusInfoBorder.nsColor.cgColor
            authorLabel.stringValue = MacL10n.string("mac.thread.branchedFrom", locale: locale, args: [String(parentSeq)])
            authorLabel.textColor = GuildTokens.Colors.statusInfo.nsColor
            metaLabel.stringValue = parentThreadID
            bodyLabel.isHidden = true

        case .userMessage(let msg, let isOfflinePending):
            authorLabel.stringValue = msg.senderID.isEmpty ? MacL10n.string("role.member", locale: locale) : msg.senderID
            if isOfflinePending {
                setPill(chipLabel, text: MacL10n.string("mac.thread.msgState.offlinePending", locale: locale), tone: .warning)
            } else if msg.state == Guildhall_V1_MessageState.queued.protoEnumName {
                setPill(chipLabel, text: MacL10n.string("mac.thread.msgState.queued", locale: locale), tone: .info)
            } else if msg.state == Guildhall_V1_MessageState.withdrawn.protoEnumName {
                setPill(chipLabel, text: MacL10n.string("mac.thread.msgState.withdrawn", locale: locale), tone: .neutral)
            }
            if msg.mode == Guildhall_V1_MessageMode.steer.protoEnumName {
                setPill(secondaryChipLabel, text: MacL10n.string("thread.composer.steer", locale: locale), tone: .ai)
            }
            metaLabel.stringValue = formatMeta(seq: msg.seq, createdAt: msg.createdAt, locale: locale)
            bodyLabel.stringValue = msg.text
            if !msg.replyToID.isEmpty {
                detailLabel.stringValue = MacL10n.string("mac.thread.replyTo", locale: locale, args: [msg.replyToID])
                detailLabel.isHidden = false
            }
            configureReactionsAndActions(for: msg, showActions: !isOfflinePending)

        case .agentMessage(let msg, let backendLabel, let isCoderDispatch):
            authorLabel.stringValue = backendLabel
            authorLabel.textColor = GuildTokens.Colors.accentAi.nsColor
            if isCoderDispatch {
                setPill(chipLabel, text: MacL10n.string("mac.thread.coderChip", locale: locale), tone: .ai)
            }
            metaLabel.stringValue = formatMeta(seq: msg.seq, createdAt: msg.createdAt, locale: locale)
            bodyLabel.stringValue = msg.text
            configureReactionsAndActions(for: msg, showActions: true)

        case .streamingResponse(let stream, let backendLabel, let isCoderDispatch):
            cardBox.layer?.backgroundColor = GuildTokens.Colors.accentAiTint.nsColor.cgColor
            cardBox.layer?.borderColor = GuildTokens.Colors.accentAiBorder.nsColor.cgColor
            let isReasoning = stream.kind == "reasoning"
            authorLabel.stringValue = isReasoning
                ? "\(backendLabel) · \(MacL10n.string("mac.thread.reasoningLabel", locale: locale))"
                : backendLabel
            authorLabel.textColor = GuildTokens.Colors.accentAi.nsColor
            if isCoderDispatch {
                setPill(chipLabel, text: MacL10n.string("mac.thread.coderChip", locale: locale), tone: .ai)
            }
            setPill(secondaryChipLabel, text: MacL10n.string("thread.status.running", locale: locale), tone: .ai)
            metaLabel.stringValue = stream.itemID
            bodyLabel.font = isReasoning ? GuildTokens.Typography.Desktop.bodyCompact.nsFont : GuildTokens.Typography.Desktop.body.nsFont
            bodyLabel.textColor = (isReasoning ? GuildTokens.Colors.textSecondary : GuildTokens.Colors.textPrimary).nsColor
            bodyLabel.stringValue = stream.text

        case .comment(let msg):
            cardBox.layer?.backgroundColor = GuildTokens.Colors.accentCommentTint.nsColor.cgColor
            cardBox.layer?.borderColor = GuildTokens.Colors.accentCommentBorder.nsColor.cgColor
            authorLabel.stringValue = msg.senderID.isEmpty ? MacL10n.string("role.member", locale: locale) : msg.senderID
            authorLabel.textColor = GuildTokens.Colors.accentComment.nsColor
            setPill(chipLabel, text: MacL10n.string("mac.thread.commentChip", locale: locale), tone: .neutral)
            metaLabel.stringValue = formatMeta(seq: msg.seq, createdAt: msg.createdAt, locale: locale)
            bodyLabel.stringValue = msg.text
            if !msg.replyToID.isEmpty {
                detailLabel.stringValue = MacL10n.string("mac.thread.replyTo", locale: locale, args: [msg.replyToID])
                detailLabel.isHidden = false
            }
            configureReactionsAndActions(for: msg, showActions: true)

        case .planCard(let steps):
            authorLabel.stringValue = MacL10n.string("mac.thread.planTitle", locale: locale)
            setPill(chipLabel, text: "\(steps.count)", tone: .info)
            metaLabel.stringValue = ""
            bodyLabel.stringValue = steps.map { "[\($0.state)] \($0.title)" }.joined(separator: "\n")
            bodyLabel.font = GuildTokens.Typography.Desktop.bodyCompact.nsFont

        case .toolCall(let tool):
            authorLabel.stringValue = tool.title.isEmpty ? tool.tool : tool.title
            let toolTone: GuildBadgeTone = (tool.state == "succeeded" || tool.state == "done")
                ? .success
                : (tool.state == "failed" ? .critical : .info)
            setPill(chipLabel, text: tool.state, tone: toolTone)
            if let exit = tool.exitCode {
                setPill(secondaryChipLabel, text: MacL10n.string("mac.thread.tool.exitCode", locale: locale, args: [String(exit)]), tone: exit == 0 ? .success : .critical)
            }
            metaLabel.stringValue = tool.tool
            if !tool.outputSummary.isEmpty || !tool.inputSummary.isEmpty {
                bodyLabel.stringValue = tool.outputSummary.isEmpty ? tool.inputSummary : tool.outputSummary
                bodyLabel.font = GuildTokens.Typography.Desktop.bodyCompact.nsFont
                bodyLabel.textColor = GuildTokens.Colors.textSecondary.nsColor
            } else {
                bodyLabel.isHidden = true
            }
            if let data = Data(base64Encoded: tool.terminalOutputBase64),
               !data.isEmpty,
               let text = String(data: data, encoding: .utf8)
            {
                codeLabel.stringValue = text
                codeBox.isHidden = false
            }

        case .systemNotice(let title, let detail, let tone, _, let createdAt):
            cardBox.layer?.backgroundColor = tone.nsBackground.cgColor
            cardBox.layer?.borderColor = tone.nsBorder.cgColor
            authorLabel.stringValue = title
            authorLabel.textColor = tone.nsForeground
            metaLabel.stringValue = createdAt > 0 ? GuildL10n.formatClockTime(unixMs: createdAt, locale: locale) : ""
            if !detail.isEmpty {
                bodyLabel.stringValue = detail
                bodyLabel.font = GuildTokens.Typography.Desktop.bodyCompact.nsFont
                bodyLabel.textColor = GuildTokens.Colors.textSecondary.nsColor
            } else {
                bodyLabel.isHidden = true
            }

        case .prCommitCard(let card):
            cardBox.layer?.backgroundColor = GuildTokens.Colors.statusSuccessTint.nsColor.cgColor
            cardBox.layer?.borderColor = GuildTokens.Colors.statusSuccessBorder.nsColor.cgColor
            authorLabel.stringValue = card.title
            authorLabel.textColor = GuildTokens.Colors.statusSuccess.nsColor
            if !card.branch.isEmpty {
                setPill(chipLabel, text: card.branch, tone: .neutral)
            }
            setPill(
                secondaryChipLabel,
                text: MacL10n.string("mac.thread.prCard.nonAuthorCheck", locale: locale, args: [card.reviewCheckStatus]),
                tone: .info
            )
            metaLabel.stringValue = card.commitSHA
            if let url = card.prURL, !url.isEmpty {
                bodyLabel.stringValue = url
                bodyLabel.font = GuildTokens.Typography.Desktop.monoSmall.nsFont
            } else {
                bodyLabel.isHidden = true
            }

        case .pinnedDecision(let decision):
            cardBox.layer?.backgroundColor = GuildTokens.Colors.brandPrimaryTint.nsColor.cgColor
            cardBox.layer?.borderColor = GuildTokens.Colors.brandPrimaryBorder.nsColor.cgColor
            authorLabel.stringValue = MacL10n.string("mac.thread.pinnedDecision", locale: locale)
            authorLabel.textColor = GuildTokens.Colors.brandPrimary.nsColor
            setPill(chipLabel, text: decision.who, tone: .info)
            metaLabel.stringValue = decision.at > 0 ? GuildL10n.formatClockTime(unixMs: decision.at, locale: locale) : ""
            bodyLabel.stringValue = decision.what
            if !decision.why.isEmpty {
                detailLabel.stringValue = MacL10n.string("mac.thread.decision.why", locale: locale, args: [decision.why])
                detailLabel.isHidden = false
            }

        case .approvalNotice(let approval):
            // Read-only Feishu approval status card — NEVER an Approve button (Dev Plan §7.11 rule 6).
            cardBox.layer?.backgroundColor = GuildTokens.Colors.statusInfoTint.nsColor.cgColor
            cardBox.layer?.borderColor = GuildTokens.Colors.statusInfoBorder.nsColor.cgColor
            authorLabel.stringValue = MacL10n.string("mac.thread.approval.readOnly", locale: locale, args: [approval.state])
            authorLabel.textColor = GuildTokens.Colors.statusInfo.nsColor
            setPill(chipLabel, text: approval.category, tone: .info)
            metaLabel.stringValue = approval.feishuInstance
            bodyLabel.stringValue = approval.summary

        case .releaseSignOff(let signoff):
            // Release sign-off card (R6) — uses "Sign off release" / "Decline", never "Approve".
            cardBox.layer?.backgroundColor = GuildTokens.Colors.statusWarningTint.nsColor.cgColor
            cardBox.layer?.borderColor = GuildTokens.Colors.statusWarningBorder.nsColor.cgColor
            authorLabel.stringValue = MacL10n.string("thread.signoff.title", locale: locale)
            authorLabel.textColor = GuildTokens.Colors.statusWarning.nsColor
            setPill(chipLabel, text: "\(signoff.appKey) v\(signoff.version) (#\(signoff.buildNumber))", tone: .warning)
            metaLabel.stringValue = signoff.state.replacingOccurrences(of: "SIGN_OFF_STATE_", with: "").lowercased()
            bodyLabel.stringValue = MacL10n.string("thread.signoff.status.held", locale: locale)
            let isPending = signoff.state.isEmpty || signoff.state == Guildhall_V1_SignOffState.pending.protoEnumName
            if isPending {
                footerRow.isHidden = false
                signOffButton.isHidden = false
                declineButton.isHidden = false
            }
        }
    }

    private func configureReactionsAndActions(for msg: MessageRecord, showActions: Bool) {
        if !msg.reactions.isEmpty {
            reactionsLabel.stringValue = msg.reactions.map { "\($0.emoji) \($0.memberIDs.count)" }.joined(separator: "  ")
            reactionsLabel.isHidden = false
        }
        if showActions {
            footerRow.isHidden = false
            reactButton.isHidden = false
            commentButton.isHidden = false
            pinButton.isHidden = false
            tagButton.isHidden = false
            branchButton.isHidden = (msg.seq <= 0)
        } else if !msg.reactions.isEmpty {
            footerRow.isHidden = false
        }
    }

    private func formatMeta(seq: Int64, createdAt: Int64, locale: GuildLocale) -> String {
        var parts: [String] = []
        if seq > 0 { parts.append("#\(seq)") }
        if createdAt > 0 { parts.append(GuildL10n.formatClockTime(unixMs: createdAt, locale: locale)) }
        return parts.joined(separator: " · ")
    }

    // MARK: - Action Handlers

    private func currentMessage() -> MessageRecord? {
        guard let item = currentItem else { return nil }
        switch item.kind {
        case .userMessage(let m, _), .agentMessage(let m, _, _), .comment(let m):
            return m
        default:
            return nil
        }
    }

    @objc private func handleReact() {
        guard let msg = currentMessage() else { return }
        currentActions.onReact(msg.id, "👍")
    }

    @objc private func handleComment() {
        guard let msg = currentMessage() else { return }
        currentActions.onComment(msg)
    }

    @objc private func handlePinDecision() {
        guard let msg = currentMessage() else { return }
        currentActions.onPinDecision(msg)
    }

    @objc private func handleTag() {
        guard let msg = currentMessage() else { return }
        currentActions.onTag(msg)
    }

    @objc private func handleBranch() {
        guard let msg = currentMessage(), msg.seq > 0 else { return }
        currentActions.onBranch(msg.seq)
    }

    @objc private func handleSignOff() {
        guard case .releaseSignOff(let req)? = currentItem?.kind else { return }
        currentActions.onSignOff(req.requestID, .signOff)
    }

    @objc private func handleDecline() {
        guard case .releaseSignOff(let req)? = currentItem?.kind else { return }
        currentActions.onSignOff(req.requestID, .decline)
    }
}
