// GuildHallIOSApp — Native iOS & iPadOS SwiftUI App scene wiring BackgroundLifecycleManager,
// BGAppRefreshTask registration, IOSCrashReporter, and IOSAdaptiveShellView.
// Spec: Dev Plan §9.1–§9.14, WP-203..WP-207, WP-307.

import GuildHallIOSCore
import SwiftUI

/// Reusable root scene content usable by both the iOS `@main` entry point and Swift Testing harnesses.
public struct GuildHallIOSRootView: View {
    public let coordinator: IOSAppCoordinator
    public let layoutOverride: IOSLayoutMode?
    @Environment(\.scenePhase) private var scenePhase

    public init(coordinator: IOSAppCoordinator, layoutOverride: IOSLayoutMode? = nil) {
        self.coordinator = coordinator
        self.layoutOverride = layoutOverride
    }

    public var body: some View {
        IOSAdaptiveShellView(coordinator: coordinator, layoutOverride: layoutOverride)
            .task {
                coordinator.crashReporter.install(installProcessHooks: false)
                _ = coordinator.lifecycleManager.registerBackgroundRefresh()
            }
            .onChange(of: scenePhase) { _, nextPhase in
                let mapped: IOSAppPhase
                switch nextPhase {
                case .active: mapped = .active
                case .inactive: mapped = .inactive
                case .background: mapped = .background
                @unknown default: mapped = .inactive
                }
                Task {
                    await coordinator.lifecycleManager.handlePhaseChange(mapped)
                    if mapped == .active {
                        await coordinator.privacyGate.refreshNotice()
                    }
                }
            }
    }
}

#if os(iOS)
/// Native iOS & iPadOS application entry point.
public struct GuildHallIOSApp: App {
    @State private var coordinator = IOSAppCoordinator()

    public init() {}

    public var body: some Scene {
        WindowGroup {
            GuildHallIOSRootView(coordinator: coordinator)
        }
    }
}
#endif
