// GuildHallMac — Native macOS SwiftUI @main app entry point (WP-140).
// Wires single shared `WorkspaceCoordinator` (`AppStore` + ONE `StreamClient` WebSocket) across:
// - Main `WindowGroup`
// - Secondary `WindowGroup(for: SecondaryWindowDescriptor.self)` (`⌘⇧O`)
// - `⌘K` Command Palette & `⌘⇧O` menu commands
// - `guildhall://` custom URL handler (P21 Feishu touchpoints)
// - Foreground privacy-notice version check (§7.16)

import GuildHallMacCore
import GuildKitCore
import GuildKitData
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import SwiftUI

@main
struct GuildHallMacApp: App {
    @State private var coordinator: WorkspaceCoordinator
    @Environment(\.openWindow) private var openWindow

    init() {
        let envHub = ProcessInfo.processInfo.environment["GUILDHALL_HUB_URL"] ?? "http://127.0.0.1:8480"
        let presenter = ASWebAuthenticationSessionPresenter()
        let store = AppStore(
            hubURLString: envHub,
            tokenStore: KeychainTokenStore(),
            webAuthPresenter: presenter
        )
        let cacheDB = try? GuildCacheDatabase(path: GuildCacheDatabase.defaultCachePath())
        let coord = WorkspaceCoordinator(appStore: store, cacheDatabase: cacheDB)
        coord.crashCaptureService.installHandlers(installProcessHooks: true)
        _coordinator = State(initialValue: coord)
    }

    var body: some Scene {
        WindowGroup(id: "main") {
            RootRouterView(coordinator: coordinator)
                .frame(minWidth: 960, minHeight: 640)
                .background(Color.ghSurfaceCanvas)
                .onAppear {
                    coordinator.onRequestOpenSecondaryWindow = { descriptor in
                        openWindow(value: descriptor)
                    }
                }
                .onOpenURL { url in
                    Task { _ = await coordinator.handleDeepLink(url) }
                }
                .onReceive(NotificationCenter.default.publisher(for: NSApplication.didBecomeActiveNotification)) { _ in
                    Task { await coordinator.appStore.refreshPrivacyNoticeIfNeeded() }
                }
        }
        .windowToolbarStyle(.unified)
        .commands {
            CommandGroup(after: .textEditing) {
                Button(MacL10n.string("mac.shell.commandPalette", locale: coordinator.locale)) {
                    coordinator.toggleCommandPalette()
                }
                .keyboardShortcut("k", modifiers: [.command])

                Button(MacL10n.string("mac.shell.openNewWindow", locale: coordinator.locale)) {
                    Task { _ = await coordinator.openInNewWindow(route: coordinator.activeWindow.route) }
                }
                .keyboardShortcut("o", modifiers: [.command, .shift])
            }
        }

        WindowGroup(for: SecondaryWindowDescriptor.self) { $descriptor in
            if let descriptor {
                SecondaryWindowView(coordinator: coordinator, descriptor: descriptor)
                    .frame(minWidth: 840, minHeight: 580)
                    .background(Color.ghSurfaceCanvas)
                    .onOpenURL { url in
                        Task { _ = await coordinator.handleDeepLink(url) }
                    }
            }
        }
        .windowToolbarStyle(.unified)
    }
}

struct RootRouterView: View {
    @Bindable var coordinator: WorkspaceCoordinator

    var body: some View {
        Group {
            if !coordinator.appStore.isSignedIn {
                SignInView(coordinator: coordinator)
            } else if coordinator.isWorkspaceBlockedByPrivacyGate {
                PrivacyNoticeGateView(coordinator: coordinator)
            } else {
                MacShellView(coordinator: coordinator, window: coordinator.mainWindow)
            }
        }
    }
}
