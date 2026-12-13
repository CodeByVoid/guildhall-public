// GuildHallTV — Native Apple TV 4K (tvOS) / macOS host entry point for P27 TV Wall.
// Spec: Dev Plan §12.1–§12.13, WP-310; Master Plan Part 20 C33; ADR 0455.

import GuildHallTVCore
import GuildKitL10n
import SwiftUI

#if os(tvOS)
import UIKit
#endif

@main
public struct GuildHallTVApp: App {
    @State private var store: TVWallStore
    @State private var pairing: WallPairingController
    @State private var scene: WallScene
    @State private var nightlyReload: NightlyReloadScheduler

    public init() {
        let wallStore = TVWallStore(initialLocale: GuildLocale.systemDefault)
        let wallPairing = WallPairingController(
            locale: GuildLocale.systemDefault,
            credentialStore: KeychainWallCredentialStore()
        )
        let wallScene = WallScene(
            size: CGSize(width: WallConstants.referenceWidth, height: WallConstants.referenceHeight),
            colorScheme: .dark
        )
        let reloadScheduler = NightlyReloadScheduler()

        _store = State(initialValue: wallStore)
        _pairing = State(initialValue: wallPairing)
        _scene = State(initialValue: wallScene)
        _nightlyReload = State(initialValue: reloadScheduler)
    }

    public var body: some Scene {
        WindowGroup {
            WallRootView(store: store, pairing: pairing, scene: scene)
                .onAppear {
                    #if os(tvOS)
                    UIApplication.shared.isIdleTimerDisabled = true
                    #endif
                    pairing.boot(into: store)
                    scene.applySnapshot(store.makeRenderSnapshot())
                    nightlyReload.arm {
                        store.evaluateAmbientClock()
                        scene.applySnapshot(store.makeRenderSnapshot(), forceUpdate: true)
                    }
                }
        }
    }
}
