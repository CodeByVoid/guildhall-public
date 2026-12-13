// GuildHallMacCore — WP-191 Cloud Runners Admin Controls for P18 › Queue and nodes.
// Features:
// - Runner list (name, provider, repository, enabled switch w/ confirm, spend this month, spend cap / "No cap", last test)
// - Add / Edit dialog (write-only token "Saved · Replace", cost-per-minute note, nullable Spend cap empty="No cap"/"不设上限")
// - "Run test job" showing "Started after {seconds} s · {result}" / "{seconds} 秒后开始 · {result}"
// - Enable / Disable / Delete with confirmations (Delete refused while a job runs on it)
// - Empty state per WP-191 step 4.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct AdminCloudRunnersSectionView: View {
    @Bindable public var viewModel: AdminHubViewModel
    public let locale: GuildLocale

    @State private var showEditorSheet: Bool = false
    @State private var editingRunner: CloudRunnerRecord?

    // Editor form drafts
    @State private var draftName: String = ""
    @State private var draftProvider: Guildhall_V1_CloudRunnerProvider = .githubActions
    @State private var draftRepo: String = ""
    @State private var draftLabels: String = "windows, heavy"
    @State private var draftToken: String = ""
    @State private var draftCostNote: String = ""
    @State private var draftSpendCapText: String = ""

    // Confirmations
    @State private var runnerPendingToggle: (runner: CloudRunnerRecord, nextEnabled: Bool)?
    @State private var runnerPendingDelete: CloudRunnerRecord?
    @State private var deleteConfirmName: String = ""

    public init(viewModel: AdminHubViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    private var readOnlyTip: String { viewModel.readOnlyTooltip(locale: locale) }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Spacer()
                Button(MacL10n.string("admin.cloud.add", locale: locale)) {
                    openCreateSheet()
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")
            }

            if viewModel.cloudRunners.isEmpty {
                Text(MacL10n.string("mac.admin.cloud.emptyV6", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.cloudRunners) { runner in
                    runnerRow(runner)
                }
            }
        }
        .sheet(isPresented: $showEditorSheet) {
            editorSheet
        }
        .confirmationDialog(
            MacL10n.string(
                runnerPendingToggle?.nextEnabled == true ? "mac.admin.cloud.enableConfirmTitle" : "mac.admin.cloud.disableConfirmTitle",
                locale: locale
            ),
            isPresented: Binding(
                get: { runnerPendingToggle != nil },
                set: { if !$0 { runnerPendingToggle = nil } }
            ),
            titleVisibility: .visible
        ) {
            if let pending = runnerPendingToggle {
                Button(MacL10n.string("common.confirm", locale: locale)) {
                    runnerPendingToggle = nil
                    Task { _ = await viewModel.setCloudRunnerEnabled(id: pending.runner.id, enabled: pending.nextEnabled) }
                }
            }
            Button(MacL10n.string("common.cancel", locale: locale), role: .cancel) {
                runnerPendingToggle = nil
            }
        } message: {
            if let pending = runnerPendingToggle {
                Text(MacL10n.string(
                    pending.nextEnabled ? "mac.admin.cloud.enableConfirmBody" : "mac.admin.cloud.disableConfirmBody",
                    locale: locale,
                    args: [pending.runner.name]
                ))
            }
        }
        .sheet(item: $runnerPendingDelete) { runner in
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                Text(MacL10n.string("mac.admin.cloud.deleteConfirmTitle", locale: locale, args: [runner.name]))
                    .font(.ghTitle)
                Text(MacL10n.string("mac.admin.cloud.deleteConfirmBody", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
                TextField(runner.name, text: $deleteConfirmName)
                    .textFieldStyle(.roundedBorder)
                HStack {
                    Spacer()
                    Button(MacL10n.string("common.cancel", locale: locale)) {
                        runnerPendingDelete = nil
                    }
                    Button(MacL10n.string("common.delete", locale: locale), role: .destructive) {
                        let id = runner.id
                        let confirm = deleteConfirmName
                        runnerPendingDelete = nil
                        deleteConfirmName = ""
                        Task { _ = await viewModel.deleteCloudRunner(id: id, confirmName: confirm) }
                    }
                    .disabled(deleteConfirmName != runner.name)
                }
            }
            .padding(GuildTokens.Spacing.s6)
            .frame(minWidth: 420)
        }
    }

    private func runnerRow(_ runner: CloudRunnerRecord) -> some View {
        let liveTest = viewModel.cloudRunnerTestResultByID[runner.id]
        let spendUSD = String(format: "$%.2f", Double(runner.spendMonthMicro) / 1_000_000.0)
        let capDisplay: String
        if let cap = runner.spendCapMicro {
            capDisplay = String(format: "$%.2f", Double(cap) / 1_000_000.0)
        } else {
            capDisplay = MacL10n.string("mac.admin.cloud.noCap", locale: locale)
        }

        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        Text(runner.name)
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)
                        GuildStatusBadge(providerDisplayName(runner.provider), tone: .neutral)
                        GuildStatusBadge(capDisplay, tone: .neutral)
                    }
                    Text("\(runner.repository) · \(MacL10n.string("admin.cloud.spendMonth", locale: locale, args: [spendUSD]))")
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                Spacer()
                Toggle(
                    "",
                    isOn: Binding(
                        get: { runner.enabled },
                        set: { next in
                            runnerPendingToggle = (runner: runner, nextEnabled: next)
                        }
                    )
                )
                .labelsHidden()
                .toggleStyle(.switch)
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")
            }

            if let liveTest {
                GuildStatusBadge(
                    liveTest.formattedLine(locale: locale),
                    tone: liveTest.passed ? .success : .critical,
                    icon: liveTest.passed ? .checkCircle : .alertCritical
                )
            } else if let last = runner.lastTest, !last.summary.isEmpty {
                let elapsedSec = max(0, Int(((last.endedAt ?? last.startedAt) - last.startedAt) / 1000))
                let passed = last.state == Guildhall_V1_TestState.passed.protoEnumName
                let resultWord = MacL10n.string(passed ? "mac.admin.cloud.result.passed" : "mac.admin.cloud.result.failed", locale: locale)
                GuildStatusBadge(
                    MacL10n.string("mac.admin.cloud.testResultLine", locale: locale, args: ["\(elapsedSec)", resultWord]),
                    tone: passed ? .success : .critical
                )
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                Button(MacL10n.string("admin.cloud.runTest", locale: locale)) {
                    Task { _ = await viewModel.testCloudRunner(id: runner.id) }
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")

                Button(MacL10n.string("mac.p19.members.action.edit", locale: locale)) {
                    openEditSheet(runner)
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")

                Spacer()

                Button(MacL10n.string("common.delete", locale: locale), role: .destructive) {
                    deleteConfirmName = ""
                    runnerPendingDelete = runner
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background(viewModel.highlightedItemID == runner.id ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
    }

    private var editorSheet: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string(editingRunner == nil ? "admin.cloud.add" : "mac.admin.cloud.editTitle", locale: locale))
                .font(.ghTitle)

            TextField(MacL10n.string("mac.admin.cloud.name", locale: locale), text: $draftName)
                .textFieldStyle(.roundedBorder)

            Picker(MacL10n.string("mac.admin.cloud.provider", locale: locale), selection: $draftProvider) {
                Text("GitHub Actions").tag(Guildhall_V1_CloudRunnerProvider.githubActions)
                Text(MacL10n.string("mac.admin.cloud.provider.other", locale: locale)).tag(Guildhall_V1_CloudRunnerProvider.other)
            }
            .pickerStyle(.segmented)

            TextField(MacL10n.string("mac.admin.cloud.repository", locale: locale), text: $draftRepo)
                .textFieldStyle(.roundedBorder)
                .font(.ghMonoSmall)

            TextField(MacL10n.string("mac.admin.cloud.labels", locale: locale), text: $draftLabels)
                .textFieldStyle(.roundedBorder)

            SecureField(
                editingRunner?.secretSet == true
                    ? MacL10n.string("mac.p19.signing.repo.tokenSavedReplace", locale: locale)
                    : MacL10n.string("mac.admin.cloud.token", locale: locale),
                text: $draftToken
            )
            .textFieldStyle(.roundedBorder)
            .font(.ghMonoSmall)

            TextField(MacL10n.string("mac.admin.cloud.costNote", locale: locale), text: $draftCostNote)
                .textFieldStyle(.roundedBorder)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("mac.admin.cloud.spendCap", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                TextField(MacL10n.string("mac.admin.cloud.noCap", locale: locale), text: $draftSpendCapText)
                    .textFieldStyle(.roundedBorder)
            }

            HStack {
                Spacer()
                Button(MacL10n.string("common.cancel", locale: locale)) {
                    showEditorSheet = false
                }
                Button(MacL10n.string("common.save", locale: locale)) {
                    let labels = draftLabels
                        .split(separator: ",")
                        .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
                        .filter { !$0.isEmpty }
                    let trimmedCap = draftSpendCapText.trimmingCharacters(in: .whitespacesAndNewlines)
                    let spendCapMicro: Int64? = trimmedCap.isEmpty
                        ? nil
                        : Double(trimmedCap).flatMap { $0 > 0 ? Int64(($0 * 1_000_000.0).rounded()) : nil }
                    let input = AdminCloudRunnerSaveInput(
                        id: editingRunner?.id,
                        name: draftName,
                        provider: draftProvider,
                        repository: draftRepo,
                        labels: labels,
                        token: draftToken.isEmpty ? nil : draftToken,
                        costPerMinuteNote: draftCostNote,
                        spendCapMicro: spendCapMicro,
                        expectedVersion: editingRunner?.version ?? 0
                    )
                    draftToken = ""
                    showEditorSheet = false
                    Task { _ = await viewModel.saveCloudRunner(input) }
                }
                .disabled(draftName.trimmingCharacters(in: .whitespaces).isEmpty)
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 480)
    }

    private func openCreateSheet() {
        editingRunner = nil
        draftName = ""
        draftProvider = .githubActions
        draftRepo = ""
        draftLabels = "windows, heavy"
        draftToken = ""
        draftCostNote = "$0.008/min"
        draftSpendCapText = ""
        showEditorSheet = true
    }

    private func openEditSheet(_ runner: CloudRunnerRecord) {
        editingRunner = runner
        draftName = runner.name
        draftProvider = runner.provider == Guildhall_V1_CloudRunnerProvider.other.protoEnumName ? .other : .githubActions
        draftRepo = runner.repository
        draftLabels = runner.labels.joined(separator: ", ")
        draftToken = ""
        draftCostNote = runner.costPerMinuteNote
        if let cap = runner.spendCapMicro {
            draftSpendCapText = String(format: "%.2f", Double(cap) / 1_000_000.0)
        } else {
            draftSpendCapText = ""
        }
        showEditorSheet = true
    }

    private func providerDisplayName(_ raw: String) -> String {
        if raw == Guildhall_V1_CloudRunnerProvider.githubActions.protoEnumName {
            return "GitHub Actions"
        }
        return MacL10n.string("mac.admin.cloud.provider.other", locale: locale)
    }
}
