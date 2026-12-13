// GuildPlatformDevice — platform-correct `ClientKind` and device name for `DeviceInfo` at sign-in.
// Spec: Dev Plan §7.2 (GuildKit shared across macOS, iOS/iPadOS, tvOS), WP-025, WP-203, WP-310.
// AppKit `Host` is macOS-only, so the device name comes from the platform's own API.

import Foundation
import GuildKitCore
#if canImport(UIKit)
import UIKit
#endif

public enum GuildPlatformDevice {
    /// The `ClientKind` this build reports to guildd.
    @MainActor
    public static var clientKind: Guildhall_V1_ClientKind {
        #if os(macOS)
        return .macos
        #elseif os(tvOS)
        return .tvos
        #elseif os(iOS)
        return UIDevice.current.userInterfaceIdiom == .pad ? .ipados : .ios
        #else
        return .unspecified
        #endif
    }

    /// A human-readable device name for the Devices list (never sent to an agent).
    @MainActor
    public static var deviceName: String {
        #if os(macOS)
        return Host.current().localizedName ?? ProcessInfo.processInfo.hostName
        #elseif canImport(UIKit)
        return UIDevice.current.name
        #else
        return ProcessInfo.processInfo.hostName
        #endif
    }
}
