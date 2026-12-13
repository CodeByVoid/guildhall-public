// GuildHallMacCore — P01 Sign in with Feishu (`ASWebAuthenticationSession` PKCE + FakeHub dev-token mode).
// Spec: Dev Plan §2.2, §7.4, §7.16, §14.1, WP-140; Master Plan CR6, C28.

import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct SignInView: View {
    @Bindable public var coordinator: WorkspaceCoordinator

    @State private var devToken: String = ""
    @State private var devDeviceID: String = ""
    @State private var showManualToken: Bool = false

    public init(coordinator: WorkspaceCoordinator) {
        self.coordinator = coordinator
    }

    private var locale: GuildLocale { coordinator.locale }
    private var appStore: AppStore { coordinator.appStore }

    public var body: some View {
        VStack(spacing: GuildTokens.Spacing.s6) {
            HStack {
                Spacer()
                Picker("", selection: $coordinator.locale) {
                    Text(MacL10n.string("settings.language.en", locale: locale)).tag(GuildLocale.en)
                    Text(MacL10n.string("settings.language.zhHans", locale: locale)).tag(GuildLocale.zhHans)
                }
                .pickerStyle(.segmented)
                .frame(maxWidth: 220)
            }

            Spacer()

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                HStack(spacing: GuildTokens.Spacing.s3) {
                    GuildIcon.guildMark.swiftUIImage
                        .font(.ghTitleLarge)
                        .foregroundStyle(Color.ghBrandPrimary)
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(MacL10n.string("common.appName", locale: locale))
                            .font(.ghTitleLarge)
                            .foregroundStyle(Color.ghTextPrimary)
                        Text(MacL10n.string("mac.signin.subtitle", locale: locale))
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                }

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("signin.hubAddress", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextSecondary)
                    TextField(
                        "https://guildhall.tailnet.ts.net",
                        text: Binding(
                            get: { appStore.hubURLString },
                            set: { appStore.hubURLString = $0 }
                        )
                    )
                    .textFieldStyle(.roundedBorder)
                    .font(.ghMono)
                }

                Button {
                    Task {
                        await appStore.signInWithFeishu()
                        await coordinator.flushPendingDeepLinkIfUnlocked()
                    }
                } label: {
                    HStack {
                        Spacer()
                        Text(MacL10n.string("signin.button", locale: locale))
                            .font(.ghHeadline)
                        Spacer()
                    }
                    .padding(.vertical, GuildTokens.Spacing.s2)
                    .foregroundStyle(Color.ghBrandOnPrimary)
                    .background(Color.ghBrandPrimary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)
                .disabled(appStore.isAuthenticating)

                Divider()

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string("mac.signin.devSection", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextSecondary)

                    HStack(spacing: GuildTokens.Spacing.s2) {
                        ForEach(["owner", "dev", "member"], id: \.self) { role in
                            Button {
                                Task {
                                    await appStore.signInWithFakeHub(role: role)
                                    await coordinator.flushPendingDeepLinkIfUnlocked()
                                }
                            } label: {
                                Text(MacL10n.string("mac.signin.fakehubRole", locale: locale, args: [role]))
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
                            .disabled(appStore.isAuthenticating)
                        }
                    }

                    DisclosureGroup(
                        MacL10n.string("mac.signin.manualToken", locale: locale),
                        isExpanded: $showManualToken
                    ) {
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                            SecureField(MacL10n.string("mac.signin.accessToken", locale: locale), text: $devToken)
                                .textFieldStyle(.roundedBorder)
                                .font(.ghMonoSmall)
                            TextField(MacL10n.string("mac.signin.deviceID", locale: locale), text: $devDeviceID)
                                .textFieldStyle(.roundedBorder)
                                .font(.ghMonoSmall)
                            Button(MacL10n.string("mac.signin.connectToken", locale: locale)) {
                                Task {
                                    await appStore.signInWithDevToken(accessToken: devToken, deviceID: devDeviceID)
                                    await coordinator.flushPendingDeepLinkIfUnlocked()
                                }
                            }
                            .disabled(devToken.isEmpty || devDeviceID.isEmpty || appStore.isAuthenticating)
                        }
                        .padding(.top, GuildTokens.Spacing.s2)
                    }
                    .font(.ghBodyCompact)
                }

                if appStore.isAuthenticating {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        ProgressView().controlSize(.small)
                        Text(MacL10n.string("signin.connecting", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                }

                if let err = appStore.authError {
                    GuildStatusBadge(err, tone: .critical, icon: .alertCritical)
                }
            }
            .guildCardStyle(elevated: true)
            .frame(maxWidth: 480)

            Spacer()
        }
        .padding(GuildTokens.Spacing.s6)
        .background(Color.ghSurfaceCanvas)
    }
}
