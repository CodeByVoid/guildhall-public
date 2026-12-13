// GuildHallIOSCore — WP-206 Views:
// P14 Team dashboard · Today, P15 Team dashboard · Drill-down,
// P17 Settings (role-gated Signing link card -> P19 Signing R; Privacy & diagnostics w/ WhatIsRecordedCard,
//   crash toggle calling SetMyCrashReporting, My diagnostics view/delete one/delete all confirmation),
// P23 Morning brief, P24 Usage & activity ledger (permanent WhatIsRecordedCard, fair-use notice, Unlimited default, ZERO Q17 banner),
// P25 Daily log & daily updates.
// Spec: Dev Plan §7.16, §9.1, §9.14, §14.1, WP-185, WP-186, WP-199, WP-206; Master Plan R34, R38, R39, R50.

import Foundation
import GuildKitDesign
import GuildKitL10n
import SwiftUI

// MARK: - P14 Team Dashboard · Today

public struct IOSTeamTodayView: View {
    public let coordinator: IOSAppCoordinator
    public let onNavigate: (IOSRoute) -> Void

    public init(coordinator: IOSAppCoordinator, onNavigate: @escaping (IOSRoute) -> Void) {
        self.coordinator = coordinator
        self.onNavigate = onNavigate
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    statCard(title: locale == .zhHans ? "活跃成员" : "Active", value: "\(coordinator.teamToday.activeMembers)")
                    statCard(title: locale == .zhHans ? "共享线程" : "Shared", value: "\(coordinator.teamToday.sharedThreadsActive)")
                    statCard(title: locale == .zhHans ? "今日构建" : "Builds", value: "\(coordinator.teamToday.buildsSucceededToday)")
                }

                ForEach(coordinator.teamToday.memberDrilldowns) { member in
                    Button {
                        onNavigate(.teamDrilldown(subjectID: member.id))
                    } label: {
                        HStack {
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                Text(member.name)
                                    .font(.ghHeadline)
                                    .foregroundStyle(Color.ghTextPrimary)
                                Text("\(member.department) · \(member.sharedThreadsCount) threads · \(member.completedRunsCount) runs")
                                    .font(.ghCaption)
                                    .foregroundStyle(Color.ghTextSecondary)
                            }
                            Spacer()
                            GuildStatusBadge("\(member.activeMinutesToday)m", tone: .info)
                        }
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .guildCardStyle()
                    }
                    .buttonStyle(.plain)
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p14.title", locale: locale))
    }

    private func statCard(title: String, value: String) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
            Text(title).font(.ghCaption).foregroundStyle(Color.ghTextSecondary)
            Text(value).font(.ghTitleLarge).foregroundStyle(Color.ghTextPrimary)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .guildCardStyle()
    }
}

// MARK: - P15 Team Dashboard · Drill-down

public struct IOSTeamDrilldownView: View {
    public let subjectID: String?
    public let coordinator: IOSAppCoordinator

    public init(subjectID: String?, coordinator: IOSAppCoordinator) {
        self.subjectID = subjectID
        self.coordinator = coordinator
    }

    private var locale: GuildLocale { coordinator.locale }
    private var subject: IOSTeamMemberDrilldown? {
        if let subjectID, let match = coordinator.teamToday.memberDrilldowns.first(where: { $0.id == subjectID }) {
            return match
        }
        return coordinator.teamToday.memberDrilldowns.first
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                if let subject {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        Text(subject.name).font(.ghTitleLarge).foregroundStyle(Color.ghTextPrimary)
                        Text(subject.department).font(.ghBodyCompact).foregroundStyle(Color.ghTextSecondary)
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            GuildStatusBadge("\(subject.sharedThreadsCount) shared threads", tone: .info)
                            GuildStatusBadge("\(subject.completedRunsCount) runs", tone: .success)
                            GuildStatusBadge("\(subject.activeMinutesToday) min today", tone: .neutral)
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p15.title", locale: locale))
    }
}

// MARK: - P17 Settings (Signing link card + Privacy & Diagnostics + My Diagnostics)

public struct IOSSettingsView: View {
    public let initialSection: IOSSettingsSection
    public let coordinator: IOSAppCoordinator
    public let onNavigate: (IOSRoute) -> Void

    @State private var selectedDiagnostic: IOSDiagnosticReport?
    @State private var showDeleteAllConfirmation = false

    public init(
        initialSection: IOSSettingsSection = .general,
        coordinator: IOSAppCoordinator,
        onNavigate: @escaping (IOSRoute) -> Void
    ) {
        self.initialSection = initialSection
        self.coordinator = coordinator
        self.onNavigate = onNavigate
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                // Language & display
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                    Text(IOSL10n.string("ios.shell.language", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    Picker(
                        IOSL10n.string("ios.shell.language", locale: locale),
                        selection: Binding(
                            get: { coordinator.locale },
                            set: { coordinator.locale = $0 }
                        )
                    ) {
                        Text("English").tag(GuildLocale.en)
                        Text("简体中文").tag(GuildLocale.zhHans)
                    }
                    .pickerStyle(.segmented)
                }
                .guildCardStyle()

                // Role-gated read-only "Signing" link card (release_manager / admin / super_admin ONLY, WP-206)
                if coordinator.roles.canViewSigningCard {
                    let winBadge = IOSBuildPresentation.windowsSigningBadge(
                        provider: coordinator.windowsSigningProvider,
                        locale: locale
                    )
                    Button {
                        onNavigate(.adminPeople(tab: .signing))
                    } label: {
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                            HStack {
                                GuildIcon.signing.swiftUIImage
                                    .foregroundStyle(Color.ghBrandPrimary)
                                Text(IOSL10n.string("ios.settings.signingCardTitle", locale: locale))
                                    .font(.ghHeadline)
                                    .foregroundStyle(Color.ghTextPrimary)
                                Spacer()
                                if let winBadge {
                                    GuildStatusBadge(winBadge.label, tone: winBadge.tone)
                                }
                            }
                            Text(IOSL10n.string("ios.settings.signingCardAction", locale: locale))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghBrandPrimary)
                        }
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .guildCardStyle()
                    }
                    .buttonStyle(.plain)
                }

                // Privacy and diagnostics section (WP-185, WP-186, WP-206)
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                    Text(IOSL10n.string("ios.settings.privacySection", locale: locale))
                        .font(.ghTitle)
                        .foregroundStyle(Color.ghTextPrimary)

                    // Permanent "What is recorded / never recorded" card
                    WhatIsRecordedCardView(
                        snapshot: coordinator.whatIsRecordedSnapshot,
                        locale: locale,
                        compact: false
                    )

                    // Crash reports switch (member opt-out, default on, calls SetMyCrashReporting)
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        Toggle(
                            IOSL10n.string("ios.settings.crashToggle", locale: locale),
                            isOn: Binding(
                                get: { coordinator.crashReporter.memberEnabled },
                                set: { nextVal in
                                    Task { await coordinator.setMyCrashReporting(enabled: nextVal) }
                                }
                            )
                        )
                        .disabled(!coordinator.crashReporter.adminEnabled)
                        .font(.ghHeadline)

                        if !coordinator.crashReporter.adminEnabled {
                            Text(IOSL10n.string("diagnostics.crash.adminOff", locale: locale))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghStatusWarning)
                        } else {
                            Text(IOSL10n.string("ios.settings.crashAllowlist", locale: locale))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                    }
                    .guildCardStyle()

                    // "My diagnostics" list: view one, delete one, delete all with confirmation
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        HStack {
                            Text(IOSL10n.string("ios.settings.myDiagnostics", locale: locale))
                                .font(.ghHeadline)
                                .foregroundStyle(Color.ghTextPrimary)
                            Spacer()
                            if !coordinator.myDiagnostics.isEmpty {
                                Button(IOSL10n.string("ios.settings.deleteAll", locale: locale)) {
                                    showDeleteAllConfirmation = true
                                }
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghStatusFailed)
                            }
                        }

                        if coordinator.myDiagnostics.isEmpty {
                            Text(IOSL10n.string("diagnostics.mine.empty", locale: locale))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        } else {
                            ForEach(coordinator.myDiagnostics) { report in
                                HStack(alignment: .top, spacing: GuildTokens.Spacing.s2) {
                                    Button {
                                        selectedDiagnostic = report
                                    } label: {
                                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                            Text("\(report.platform) · \(report.appVersion) (\(report.build)) · \(report.errorCode)")
                                                .font(.ghLabel)
                                                .foregroundStyle(Color.ghTextPrimary)
                                            Text(report.topFrame)
                                                .font(.ghMonoSmall)
                                                .foregroundStyle(Color.ghTextSecondary)
                                                .lineLimit(1)
                                        }
                                        .frame(maxWidth: .infinity, alignment: .leading)
                                    }
                                    .buttonStyle(.plain)

                                    Button(IOSL10n.string("ios.settings.deleteOne", locale: locale)) {
                                        Task { await coordinator.deleteMyDiagnostic(id: report.id) }
                                    }
                                    .font(.ghCaption)
                                    .foregroundStyle(Color.ghStatusFailed)
                                }
                                .padding(.vertical, GuildTokens.Spacing.s1)
                            }
                        }
                    }
                    .guildCardStyle()
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p17.title", locale: locale))
        .confirmationDialog(
            IOSL10n.string(
                "ios.settings.deleteAllConfirm",
                locale: locale,
                args: [String(coordinator.myDiagnostics.count)]
            ),
            isPresented: $showDeleteAllConfirmation,
            titleVisibility: .visible
        ) {
            Button(IOSL10n.string("ios.settings.deleteAll", locale: locale), role: .destructive) {
                Task { await coordinator.deleteAllMyDiagnostics() }
            }
            Button(IOSL10n.string("ios.shell.cancel", locale: locale), role: .cancel) {}
        }
        .sheet(item: $selectedDiagnostic) { report in
            NavigationStack {
                ScrollView {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        Text("ID: \(report.id)").font(.ghMonoSmall)
                        Text("Platform: \(report.platform) · \(report.deviceClass) · \(report.osVersion)").font(.ghCaption)
                        Text("App: \(report.appVersion) (build \(report.build))").font(.ghCaption)
                        Text("Error: \(report.errorCode)").font(.ghLabel)
                        Text(report.stackTrace)
                            .font(.ghMonoSmall)
                            .padding(GuildTokens.Spacing.s3)
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .background(Color.ghSurfaceSecondary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .padding(GuildTokens.Spacing.s4)
                }
                .navigationTitle(IOSL10n.string("ios.settings.myDiagnostics", locale: locale))
                .toolbar {
                    ToolbarItem(placement: .confirmationAction) {
                        Button(IOSL10n.string("ios.shell.close", locale: locale)) {
                            selectedDiagnostic = nil
                        }
                    }
                }
            }
        }
    }
}

// MARK: - P23 Morning Brief

public struct IOSMorningBriefView: View {
    public let date: String?
    public let coordinator: IOSAppCoordinator

    public init(date: String? = nil, coordinator: IOSAppCoordinator) {
        self.date = date
        self.coordinator = coordinator
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    HStack {
                        GuildIcon.brief.swiftUIImage.foregroundStyle(Color.ghBrandPrimary)
                        Text(date ?? coordinator.morningBrief.date)
                            .font(.ghHeadline)
                            .foregroundStyle(Color.ghTextPrimary)
                        Spacer()
                        if coordinator.morningBrief.missedSchedule {
                            Button(IOSL10n.string("ios.brief.runNow", locale: locale)) {
                                coordinator.morningBrief = IOSMorningBrief(
                                    date: coordinator.morningBrief.date,
                                    highlights: coordinator.morningBrief.highlights,
                                    blockers: coordinator.morningBrief.blockers,
                                    buildSummary: coordinator.morningBrief.buildSummary,
                                    missedSchedule: false
                                )
                            }
                            .font(.ghLabel)
                        }
                    }
                    Text(coordinator.morningBrief.buildSummary)
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .guildCardStyle()

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    Text(locale == .zhHans ? "今日重点" : "Highlights")
                        .font(.ghHeadline)
                    ForEach(coordinator.morningBrief.highlights, id: \.self) { line in
                        Text("• \(line)").font(.ghBodyCompact).foregroundStyle(Color.ghTextPrimary)
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .guildCardStyle()

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    Text(locale == .zhHans ? "阻塞项" : "Blockers")
                        .font(.ghHeadline)
                    ForEach(coordinator.morningBrief.blockers, id: \.self) { line in
                        Text("• \(line)").font(.ghBodyCompact).foregroundStyle(Color.ghStatusWarning)
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .guildCardStyle()
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p23.title", locale: locale))
    }
}

// MARK: - P24 Usage & Activity Ledger (Permanent WhatIsRecordedCard, Fair-use notice, Unlimited default, ZERO Q17 banner)

public struct IOSLedgerView: View {
    public let coordinator: IOSAppCoordinator

    public init(coordinator: IOSAppCoordinator) {
        self.coordinator = coordinator
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                // Permanent "What is recorded / never recorded" card (ZERO Q17 pending banner!)
                WhatIsRecordedCardView(
                    snapshot: coordinator.whatIsRecordedSnapshot,
                    locale: locale,
                    compact: false
                )

                // Fair-use notice on ledger pages (WP-206 step 5)
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(IOSL10n.string("ios.ledger.fairUseTitle", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    Text(IOSL10n.string("ios.ledger.fairUseBody", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .guildCardStyle()

                // Usage & nullable Unlimited budgets (R50: ZERO budget banners/warnings when nil!)
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    HStack {
                        Text(locale == .zhHans ? "本月活跃时间" : "Active time this month")
                            .font(.ghBodyCompact)
                        Spacer()
                        Text("\(coordinator.ledger.activeMinutesMonth) min")
                            .font(.ghMonoSmall)
                    }
                    HStack {
                        Text(locale == .zhHans ? "本月令牌用量" : "Tokens (in / out)")
                            .font(.ghBodyCompact)
                        Spacer()
                        Text("\(coordinator.ledger.tokensInMonth) / \(coordinator.ledger.tokensOutMonth)")
                            .font(.ghMonoSmall)
                    }
                    HStack {
                        Text(locale == .zhHans ? "组织预算" : "Organization budget")
                            .font(.ghBodyCompact)
                        Spacer()
                        UnlimitedValueView(microAmount: coordinator.ledger.organizationBudgetCapMicro, locale: locale)
                    }
                    HStack {
                        Text(locale == .zhHans ? "项目预算" : "Project budget")
                            .font(.ghBodyCompact)
                        Spacer()
                        UnlimitedValueView(microAmount: coordinator.ledger.projectBudgetCapMicro, locale: locale)
                    }
                    HStack {
                        Text(locale == .zhHans ? "个人预算" : "Member budget")
                            .font(.ghBodyCompact)
                        Spacer()
                        UnlimitedValueView(microAmount: coordinator.ledger.memberBudgetCapMicro, locale: locale)
                    }
                }
                .guildCardStyle()
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p24.title", locale: locale))
    }
}

// MARK: - P25 Daily Log & Daily Updates

public struct IOSDailyLogView: View {
    public let coordinator: IOSAppCoordinator

    public init(coordinator: IOSAppCoordinator) {
        self.coordinator = coordinator
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    HStack {
                        Text(locale == .zhHans ? "08:05 每日汇报草稿" : "08:05 Daily Update Draft")
                            .font(.ghHeadline)
                        Spacer()
                        if coordinator.dailyUpdateConfirmed {
                            GuildStatusBadge(locale == .zhHans ? "已确认" : "Confirmed", tone: .success)
                        }
                    }
                    TextField(
                        "",
                        text: Binding(
                            get: { coordinator.dailyUpdateDraft },
                            set: { coordinator.dailyUpdateDraft = $0 }
                        ),
                        axis: .vertical
                    )
                    .font(.ghBodyCompact)
                    .padding(GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))

                    Button {
                        coordinator.dailyUpdateConfirmed = true
                    } label: {
                        Text(IOSL10n.string("ios.daily.confirmUpdate", locale: locale))
                            .font(.ghHeadline)
                            .frame(maxWidth: .infinity)
                            .padding(.vertical, GuildTokens.Spacing.s2)
                            .background(Color.ghBrandPrimary)
                            .foregroundStyle(Color.ghBrandOnPrimary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                }
                .guildCardStyle()

                ForEach(coordinator.dailyLogEntries) { entry in
                    HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
                        Text(entry.timeLabel)
                            .font(.ghMonoSmall)
                            .foregroundStyle(Color.ghTextMuted)
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            Text(entry.summary)
                                .font(.ghBody)
                                .foregroundStyle(Color.ghTextPrimary)
                            Text(entry.projectName)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        Spacer()
                    }
                    .guildCardStyle()
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p25.title", locale: locale))
    }
}
