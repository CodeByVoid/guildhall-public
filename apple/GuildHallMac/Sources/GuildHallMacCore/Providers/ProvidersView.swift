// GuildHallMacCore — P19 › Providers and models view (WP-145) + P19 › Developer info and signing
// read-only destination card (ready for WP-192).

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct ProvidersView: View {
    @Bindable public var viewModel: ProvidersViewModel
    public let locale: GuildLocale

    public init(viewModel: ProvidersViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                if let error = viewModel.errorMessage {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.alertCritical.swiftUIImage
                            .foregroundStyle(Color.ghStatusCritical)
                        Text(error)
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghStatusCritical)
                        Spacer()
                    }
                    .padding(GuildTokens.Spacing.s3)
                    .background(Color.ghStatusCriticalTint)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
                }

                accountsListCard
                if let session = viewModel.activeLoginSession {
                    loginStreamCard(session)
                }
                addAccountCard
                modelBindingsCard
            }
        }
        .task {
            await viewModel.load()
        }
        .sheet(item: $viewModel.termsTargetAccount) { account in
            termsCheckSheet(account)
        }
    }

    private var accountsListCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.providers.accountsTitle", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                Button(MacL10n.string("common.refresh", locale: locale)) {
                    Task { await viewModel.load() }
                }
                .disabled(viewModel.isLoading)
            }

            if viewModel.accounts.isEmpty {
                Text(MacL10n.string("mac.providers.accountsEmpty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.accounts) { account in
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            Text(account.label)
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                            GuildStatusBadge(account.vendor, tone: .neutral)
                            GuildStatusBadge(
                                account.mode == .subscription
                                    ? MacL10n.string("mac.setup.s3.mode.subscription", locale: locale)
                                    : MacL10n.string("mac.setup.s3.mode.apiKey", locale: locale),
                                tone: .info
                            )
                            GuildStatusBadge(
                                account.status,
                                tone: account.status == "ok" ? .success : (account.status == "failing" ? .critical : .warning)
                            )
                            if account.secretSet {
                                GuildStatusBadge(MacL10n.string("admin.secret.saved", locale: locale), tone: .neutral)
                            }
                            Spacer()
                        }

                        if let terms = account.termsCheck {
                            Text(MacL10n.string("mac.providers.termsVerified", locale: locale, args: [terms.plan, terms.checkedOn]))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghStatusSuccess)
                        } else if account.mode == .subscription {
                            Text(MacL10n.string("mac.providers.termsRequiredHint", locale: locale))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghStatusWarning)
                        }

                        if let testSummary = viewModel.lastTestOutcomeByAccountID[account.id]?.summary ?? account.lastTestSummary {
                            Text(testSummary)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }

                        HStack(spacing: GuildTokens.Spacing.s2) {
                            if account.mode == .subscription {
                                Button(MacL10n.string("mac.providers.startLogin", locale: locale)) {
                                    Task { _ = await viewModel.startSubscriptionLogin(accountID: account.id) }
                                }
                                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                            }

                            Button(MacL10n.string("mac.providers.recordTerms", locale: locale)) {
                                viewModel.termsPlan = account.termsCheck?.plan ?? ""
                                viewModel.termsUse = account.termsCheck?.use ?? ""
                                viewModel.termsLink = account.termsCheck?.link ?? ""
                                viewModel.termsTargetAccount = account
                            }
                            .disabled(viewModel.isReadOnly || viewModel.isMutating)

                            Button(MacL10n.string("mac.setup.runTest", locale: locale)) {
                                Task { _ = await viewModel.testAccount(accountID: account.id) }
                            }
                            .disabled(viewModel.isReadOnly || viewModel.isMutating)
                        }
                    }
                    .padding(GuildTokens.Spacing.s3)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
            }
        }
        .guildCardStyle()
    }

    private func loginStreamCard(_ session: ProviderLoginSession) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack {
                Text(MacL10n.string("mac.providers.loginStreamTitle", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                GuildStatusBadge(session.userCode, tone: session.isCompleted ? .success : .info)
            }
            Text(session.loginURL)
                .font(.ghMonoSmall)
                .foregroundStyle(Color.ghBrandPrimary)
                .textSelection(.enabled)
            ForEach(session.streamEvents, id: \.self) { line in
                Text("• \(line)")
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            }
        }
        .guildCardStyle()
    }

    private var addAccountCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.setup.s3.saveAccount", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)
            HStack(spacing: GuildTokens.Spacing.s2) {
                Picker("", selection: $viewModel.draftVendor) {
                    Text("Anthropic").tag("anthropic")
                    Text("OpenAI").tag("openai")
                    Text("Google").tag("google")
                }
                .frame(maxWidth: 160)
                Picker("", selection: $viewModel.draftMode) {
                    Text(MacL10n.string("mac.setup.s3.mode.apiKey", locale: locale)).tag(Guildhall_V1_ProviderMode.apiKey)
                    Text(MacL10n.string("mac.setup.s3.mode.subscription", locale: locale)).tag(Guildhall_V1_ProviderMode.subscription)
                }
                .frame(maxWidth: 180)
                TextField(MacL10n.string("mac.setup.s3.label", locale: locale), text: $viewModel.draftLabel)
                    .textFieldStyle(.roundedBorder)
            }
            if viewModel.draftMode == .apiKey {
                SecureField(MacL10n.string("mac.setup.s3.apiKey", locale: locale), text: $viewModel.draftAPIKey)
                    .textFieldStyle(.roundedBorder)
            }
            Button(MacL10n.string("mac.setup.s3.saveAccount", locale: locale)) {
                Task { _ = await viewModel.saveNewAccount() }
            }
            .disabled(viewModel.isReadOnly || viewModel.isMutating)
        }
        .guildCardStyle()
    }

    private var modelBindingsCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.setup.s3.bindingsHeading", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            if viewModel.bindings.isEmpty {
                Text(MacL10n.string("mac.providers.bindingsEmpty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.bindings) { binding in
                    HStack {
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            Text("\(binding.role) · \(binding.backend) / \(binding.model)")
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                            Text("\(binding.scopeKind):\(binding.scopeID) · \(binding.effort) · \(binding.accountIDs.joined(separator: ", "))")
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        Spacer()
                    }
                    .padding(GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                Picker("", selection: $viewModel.bindingRole) {
                    Text(MacL10n.string("mac.setup.s3.role.coordinator", locale: locale)).tag("coordinator")
                    Text(MacL10n.string("mac.setup.s3.role.coder", locale: locale)).tag("coder")
                    Text(MacL10n.string("mac.setup.s3.role.reporter", locale: locale)).tag("reporter")
                }
                .frame(maxWidth: 160)
                TextField("Model", text: $viewModel.bindingModel)
                    .textFieldStyle(.roundedBorder)
                Picker("", selection: $viewModel.bindingAccountID) {
                    ForEach(viewModel.accounts) { acc in
                        Text(acc.label).tag(acc.id)
                    }
                }
                .frame(maxWidth: 200)
                Button(MacL10n.string("common.save", locale: locale)) {
                    Task { _ = await viewModel.saveBinding() }
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
            }
        }
        .guildCardStyle()
    }

    private func termsCheckSheet(_ account: ProviderAccountItem) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.setup.s3.termsHeading", locale: locale))
                .font(.ghTitle)
            Text(account.label)
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextSecondary)
            TextField(MacL10n.string("mac.setup.s3.termsPlan", locale: locale), text: $viewModel.termsPlan)
                .textFieldStyle(.roundedBorder)
            TextField(MacL10n.string("mac.setup.s3.termsUse", locale: locale), text: $viewModel.termsUse)
                .textFieldStyle(.roundedBorder)
            TextField(MacL10n.string("mac.setup.s3.termsLink", locale: locale), text: $viewModel.termsLink)
                .textFieldStyle(.roundedBorder)
            HStack {
                Spacer()
                Button(MacL10n.string("common.cancel", locale: locale)) {
                    viewModel.termsTargetAccount = nil
                }
                Button(MacL10n.string("common.save", locale: locale)) {
                    Task {
                        _ = await viewModel.recordTermsCheck(
                            accountID: account.id,
                            vendor: account.vendor,
                            plan: viewModel.termsPlan,
                            use: viewModel.termsUse,
                            link: viewModel.termsLink
                        )
                    }
                }
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 460)
    }
}

/// P19 › Developer info and signing destination card reached from P17 Signing link card (slot for WP-192).
public struct SigningOverviewDestinationView: View {
    public let appStore: AppStore
    public let locale: GuildLocale
    @State private var summary: SigningCardSummary?
    @State private var isLoading: Bool = false

    public init(appStore: AppStore, locale: GuildLocale) {
        self.appStore = appStore
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.signing.swiftUIImage
                    .font(.ghTitle)
                    .foregroundStyle(Color.ghBrandPrimary)
                Text(MacL10n.string("admin.p19.tab.signing", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
            }
            if isLoading {
                ProgressView().controlSize(.small)
            } else if let summary {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildStatusBadge(
                        MacL10n.string("mac.settings.signing.pinVerify", locale: locale, args: [summary.shortCommitSHA, summary.verifyState]),
                        tone: summary.verifyState == Guildhall_V1_TestState.passed.protoEnumName ? .success : .warning
                    )
                    GuildStatusBadge(
                        MacL10n.string("mac.settings.signing.expiries30d", locale: locale, args: [String(summary.expiriesNext30Days)]),
                        tone: summary.expiriesNext30Days > 0 ? .warning : .neutral
                    )
                    GuildStatusBadge(
                        MacL10n.string("settings.signing.windowsProvider", locale: locale, args: [MacL10n.string(summary.windowsProviderLabelKey, locale: locale)]),
                        tone: .info
                    )
                }
            }
            Text(MacL10n.string("mac.signing.destinationSlotHint", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .guildCardStyle()
        .task {
            isLoading = true
            defer { isLoading = false }
            let svc: any SettingsServiceClient = appStore.rpcClient.map(RPCSettingsServiceClient.init)
                ?? FakeSettingsServiceClient()
            summary = try? await svc.loadSigningCardSummary(nowMs: appStore.clock.nowMs())
        }
    }
}
