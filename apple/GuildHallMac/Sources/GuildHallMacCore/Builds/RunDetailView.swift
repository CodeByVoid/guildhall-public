// GuildHallMacCore — P07 Run detail SwiftUI view: full run summary, test summary, steps, side effects,
// build job history with ran_on, exit code, "Signed with: <app> · <method> · devinfo <sha7>",
// V6 Windows provider labels, artifact downloads, Retry/Cancel, and Feishu-only Held release link (R6).
// Spec: Dev Plan §4.7, §7.4, §14.1, §22 WP-143; Master Plan R6, R17, R22, R45, Part 22.16.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct RunDetailView: View {
    @Bindable public var viewModel: RunDetailViewModel
    public let locale: GuildLocale
    public let onNavigate: (MacRoute) -> Void

    public init(
        viewModel: RunDetailViewModel,
        locale: GuildLocale,
        onNavigate: @escaping (MacRoute) -> Void
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onNavigate = onNavigate
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s5) {
                headerSection

                if let error = viewModel.errorMessage {
                    errorBanner(error)
                }

                if let feedback = viewModel.statusFeedback {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.checkCircle.swiftUIImage
                            .foregroundStyle(Color.ghStatusSuccess)
                        Text(feedback)
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextPrimary)
                        Spacer()
                    }
                    .padding(GuildTokens.Spacing.s3)
                    .background(Color.ghStatusSuccessTint)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                            .strokeBorder(Color.ghStatusSuccessBorder, lineWidth: 1)
                    )
                }

                if viewModel.isLoading && viewModel.run == nil {
                    loadingPlaceholder
                } else if viewModel.run == nil {
                    GuildEmptyStateView(
                        icon: .runs,
                        title: MacL10n.string("mac.builds.runDetail.notFound", locale: locale),
                        detail: MacL10n.string("mac.builds.runDetail.notFoundDetail", locale: locale)
                    )
                    .guildCardStyle()
                } else {
                    summaryCard
                    if let tests = viewModel.testSummary {
                        testSummaryCard(tests)
                    }
                    jobsHistorySection
                    stepsSection
                    if !viewModel.sideEffects.isEmpty {
                        sideEffectsSection
                    }
                }
            }
            .padding(GuildTokens.Spacing.s6)
        }
        .background(Color.ghSurfaceCanvas)
        .task(id: viewModel.runID) {
            await viewModel.load()
        }
    }

    // MARK: - Header

    private var headerSection: some View {
        HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string("page.p07.title", locale: locale))
                        .font(.ghTitleLarge)
                        .foregroundStyle(Color.ghTextPrimary)
                    Text(viewModel.runID)
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghTextSecondary)
                        .padding(.horizontal, GuildTokens.Spacing.s2)
                        .padding(.vertical, GuildTokens.Spacing.s1)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                }
                Text(MacL10n.string("mac.builds.runDetail.subtitle", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            Spacer()

            if let threadID = viewModel.linkedThreadID {
                Button {
                    onNavigate(.thread(threadID: threadID, scrollToSeq: nil))
                } label: {
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        GuildIcon.thread.swiftUIImage
                            .font(.ghCaption)
                        Text(MacL10n.string("mac.builds.runDetail.linkedThread", locale: locale))
                            .font(.ghLabel)
                    }
                    .foregroundStyle(Color.ghBrandPrimary)
                    .padding(.horizontal, GuildTokens.Spacing.s3)
                    .padding(.vertical, GuildTokens.Spacing.s2)
                    .background(Color.ghBrandPrimaryTint)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                            .strokeBorder(Color.ghBrandPrimaryBorder, lineWidth: 1)
                    )
                }
                .buttonStyle(.plain)
            }

            Button {
                Task { await viewModel.load() }
            } label: {
                Text(MacL10n.string("common.refresh", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                    .padding(.horizontal, GuildTokens.Spacing.s3)
                    .padding(.vertical, GuildTokens.Spacing.s2)
                    .background(Color.ghSurfacePrimary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                            .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                    )
            }
            .buttonStyle(.plain)
        }
    }

    // MARK: - Run Summary Card

    private var summaryCard: some View {
        let stateMeta = viewModel.runStateMetadata(locale: locale)
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildStatusBadge(stateMeta.label, tone: stateMeta.tone, icon: stateMeta.icon)
                GuildStatusBadge(viewModel.runKindLabel(locale: locale), tone: .neutral, icon: .runs)
                GuildStatusBadge(viewModel.projectName, tone: .info, icon: .projects)
                if let pr = viewModel.linkedPR {
                    GuildStatusBadge(
                        "\(MacL10n.string("mac.builds.runDetail.linkedPR", locale: locale)): \(pr.target)",
                        tone: .ai,
                        icon: .checkCircle
                    )
                }
                Spacer()
            }

            if let summary = viewModel.run?.summary, !summary.isEmpty {
                Text(summary)
                    .font(.ghBody)
                    .foregroundStyle(Color.ghTextPrimary)
            }

            Divider()

            HStack(alignment: .top, spacing: GuildTokens.Spacing.s6) {
                metricBlock(
                    labelKey: "mac.builds.runDetail.initiator",
                    value: viewModel.run?.initiatorID.isEmpty == false ? viewModel.run!.initiatorID : "—"
                )
                metricBlock(
                    labelKey: "mac.builds.runDetail.backendModel",
                    value: viewModel.backendAndModelText
                )
                metricBlock(
                    labelKey: "mac.builds.runDetail.duration",
                    value: viewModel.durationText(locale: locale)
                )
                metricBlock(
                    labelKey: "mac.builds.runDetail.costTokens",
                    value: viewModel.costText,
                    subvalue: viewModel.tokensText(locale: locale)
                )
                Spacer()
            }
        }
        .guildCardStyle()
    }

    private func metricBlock(labelKey: String, value: String, subvalue: String? = nil) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
            Text(MacL10n.string(labelKey, locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)
            Text(value)
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextPrimary)
            if let subvalue, !subvalue.isEmpty {
                Text(subvalue)
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTextSecondary)
            }
        }
    }

    // MARK: - Test Summary Card

    private func testSummaryCard(_ tests: RunTestSummary) -> some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.builds.runDetail.testsTitle", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)
            Spacer()
            GuildStatusBadge(
                MacL10n.string("mac.builds.runDetail.testsPassed", locale: locale, args: [String(tests.passed)]),
                tone: .success,
                icon: .checkCircle
            )
            GuildStatusBadge(
                MacL10n.string("mac.builds.runDetail.testsFailed", locale: locale, args: [String(tests.failed)]),
                tone: tests.failed > 0 ? .critical : .neutral,
                icon: tests.failed > 0 ? .alertCritical : .checkCircle
            )
            GuildStatusBadge(
                MacL10n.string("mac.builds.runDetail.testsSkipped", locale: locale, args: [String(tests.skipped)]),
                tone: .neutral
            )
        }
        .guildCardStyle()
    }

    // MARK: - Build Job History List (ran_on, exit code, Signed with, V6 Windows labels, Held Feishu link)

    private var jobsHistorySection: some View {
        let rows = viewModel.jobRows(locale: locale)
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.builds.runDetail.jobsTitle", locale: locale, args: [String(rows.count)]))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            if rows.isEmpty {
                Text(MacL10n.string("mac.builds.runDetail.jobsEmpty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()
            } else {
                ForEach(rows) { row in
                    jobRowCard(row)
                }
            }
        }
    }

    private func jobRowCard(_ row: RunDetailJobRowModel) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(alignment: .center, spacing: GuildTokens.Spacing.s2) {
                GuildStatusBadge(row.stateLabel, tone: row.stateTone, icon: row.stateIcon)
                Text(row.title)
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                GuildStatusBadge(row.kindLabel, tone: .neutral, icon: .buildQueue)
                Spacer()
                Text(row.durationText)
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTextSecondary)
                if let exitLabel = row.exitCodeLabel, let exitTone = row.exitCodeTone {
                    GuildStatusBadge(exitLabel, tone: exitTone)
                }
            }

            // Where it ran + Signing provenance + V6 Windows provider label
            HStack(spacing: GuildTokens.Spacing.s2) {
                Text("\(MacL10n.string("run.detail.ranOn", locale: locale)):")
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                GuildStatusBadge(row.ranOnLabel, tone: row.ranOnTone, icon: row.ranOnIcon)

                if let signedLine = row.signing.signedWithLine {
                    GuildStatusBadge(signedLine, tone: .success, icon: .signing)
                }
                if let winLabel = row.signing.windowsProviderLabel, let winTone = row.signing.windowsBadgeTone {
                    GuildStatusBadge(winLabel, tone: winTone, icon: .alertWarning)
                }
                Spacer()
            }

            if let smartScreen = row.signing.smartScreenNote {
                Text(smartScreen)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghStatusWarning)
            }

            // Held release sign-off status (R6: Feishu approval status + "Open in Feishu" ONLY, zero Approve button!)
            if row.isHeldRelease, let approval = row.feishuApproval, let statusText = row.feishuStatusText, let openLabel = row.feishuActionLabel {
                HStack(spacing: GuildTokens.Spacing.s3) {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        HStack(spacing: GuildTokens.Spacing.s1) {
                            GuildIcon.signing.swiftUIImage
                                .foregroundStyle(Color.ghStatusWarning)
                            Text(MacL10n.string("mac.builds.feishuSignoff.title", locale: locale))
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghStatusWarning)
                        }
                        Text(statusText)
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextPrimary)
                        Text(MacL10n.string("mac.builds.feishuSignoff.readOnlyNote", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                    Spacer()
                    Button {
                        viewModel.openInFeishu(approval)
                    } label: {
                        Text(openLabel)
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghBrandOnPrimary)
                            .padding(.horizontal, GuildTokens.Spacing.s3)
                            .padding(.vertical, GuildTokens.Spacing.s2)
                            .background(Color.ghBrandPrimary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                }
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghStatusWarningTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                        .strokeBorder(Color.ghStatusWarningBorder, lineWidth: 1)
                )
            }

            // Artifacts list
            if !row.artifacts.isEmpty {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string("run.detail.artifacts", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextSecondary)
                    ForEach(row.artifacts) { art in
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            GuildIcon.archive.swiftUIImage
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                            Text(art.name)
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghTextPrimary)
                            Text(art.formattedSize)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                            if !art.retentionClass.isEmpty {
                                GuildStatusBadge(art.retentionClass, tone: .neutral)
                            }
                            Spacer()
                            Button {
                                Task { _ = await viewModel.downloadArtifact(art.artifact, jobID: row.id, locale: locale) }
                            } label: {
                                Text(MacL10n.string("mac.builds.runDetail.downloadArtifact", locale: locale))
                                    .font(.ghCaption)
                                    .foregroundStyle(Color.ghBrandPrimary)
                                    .padding(.horizontal, GuildTokens.Spacing.s2)
                                    .padding(.vertical, GuildTokens.Spacing.s1)
                                    .background(Color.ghBrandPrimaryTint)
                                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                            }
                            .buttonStyle(.plain)
                        }
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                }
            }

            // Row actions: Retry / Cancel / Open in Build workspace
            HStack(spacing: GuildTokens.Spacing.s2) {
                if row.canRetry {
                    Button {
                        Task { _ = await viewModel.retryJob(row.id) }
                    } label: {
                        Text(MacL10n.string("mac.builds.runDetail.retryJob", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)
                            .padding(.horizontal, GuildTokens.Spacing.s3)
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

                if row.canCancel {
                    Button {
                        Task { _ = await viewModel.cancelJob(row.id) }
                    } label: {
                        Text(MacL10n.string("mac.builds.runDetail.cancelJob", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghStatusCritical)
                            .padding(.horizontal, GuildTokens.Spacing.s3)
                            .padding(.vertical, GuildTokens.Spacing.s1)
                            .background(Color.ghStatusCriticalTint)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                            .overlay(
                                RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                    .strokeBorder(Color.ghStatusCriticalBorder, lineWidth: 1)
                            )
                    }
                    .buttonStyle(.plain)
                }

                Spacer()

                Button {
                    onNavigate(.buildWorkspace(jobID: row.id))
                } label: {
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        GuildIcon.terminal.swiftUIImage
                            .font(.ghCaption)
                        Text(MacL10n.string("mac.builds.runDetail.openWorkspace", locale: locale))
                            .font(.ghLabel)
                    }
                    .foregroundStyle(Color.ghBrandPrimary)
                }
                .buttonStyle(.plain)
            }
        }
        .guildCardStyle()
    }

    // MARK: - Run Steps & Side Effects

    private var stepsSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.builds.runDetail.stepsTitle", locale: locale, args: [String(viewModel.steps.count)]))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            if viewModel.steps.isEmpty {
                Text(MacL10n.string("mac.builds.runDetail.stepsEmpty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()
            } else {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    ForEach(viewModel.steps) { step in
                        HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
                            Text("#\(step.index)")
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghTextMuted)
                                .frame(width: 28, alignment: .leading)
                            GuildStatusBadge(step.kind, tone: .neutral)
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                Text(step.title)
                                    .font(.ghLabel)
                                    .foregroundStyle(Color.ghTextPrimary)
                                if !step.detail.isEmpty {
                                    Text(step.detail)
                                        .font(.ghCaption)
                                        .foregroundStyle(Color.ghTextSecondary)
                                }
                            }
                            Spacer()
                            GuildStatusBadge(step.state, tone: stepTone(step.state))
                            if step.kind == "build_job", !step.refID.isEmpty {
                                Button {
                                    onNavigate(.buildWorkspace(jobID: step.refID))
                                } label: {
                                    GuildIcon.terminal.swiftUIImage
                                        .foregroundStyle(Color.ghBrandPrimary)
                                }
                                .buttonStyle(.plain)
                            }
                        }
                        .padding(.vertical, GuildTokens.Spacing.s1)
                        if step.id != viewModel.steps.last?.id {
                            Divider()
                        }
                    }
                }
                .guildCardStyle()
            }
        }
    }

    private var sideEffectsSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.builds.runDetail.sideEffectsTitle", locale: locale, args: [String(viewModel.sideEffects.count)]))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                ForEach(viewModel.sideEffects) { se in
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildStatusBadge(se.kind, tone: .info)
                        Text(se.target)
                            .font(.ghMonoSmall)
                            .foregroundStyle(Color.ghTextPrimary)
                        Spacer()
                        GuildStatusBadge(
                            se.state.replacingOccurrences(of: "SIDE_EFFECT_STATE_", with: "").lowercased(),
                            tone: se.state == Guildhall_V1_SideEffectState.confirmed.protoEnumName ? .success : .warning
                        )
                    }
                }
            }
            .guildCardStyle()
        }
    }

    private var loadingPlaceholder: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            ProgressView()
                .controlSize(.small)
            Text(MacL10n.string("common.loading", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .guildCardStyle()
    }

    private func errorBanner(_ message: String) -> some View {
        HStack(spacing: GuildTokens.Spacing.s2) {
            GuildIcon.alertCritical.swiftUIImage
                .foregroundStyle(Color.ghStatusCritical)
            Text(message)
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghStatusCritical)
            Spacer()
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghStatusCriticalTint)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(Color.ghStatusCriticalBorder, lineWidth: 1)
        )
    }

    private func stepTone(_ state: String) -> GuildBadgeTone {
        switch state.lowercased() {
        case "succeeded", "completed", "done": return .success
        case "failed": return .critical
        case "running", "in_progress": return .ai
        case "held", "waiting": return .warning
        default: return .neutral
        }
    }
}
