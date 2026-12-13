// GuildHallTVCore — Token-backed SpriteKit and SwiftUI palette for the tvOS wall.
// Spec: Dev Plan §14.2, WP-310; Master Plan C33; ADR 0060, ADR 0455.
//
// ZERO hardcoded hex colors, raw point sizes, or corner radii appear anywhere in this file.
// Every visual token derives directly from `GuildKitDesign.GuildTokens`.

import CoreGraphics
import GuildKitDesign
import SpriteKit
import SwiftUI

#if canImport(UIKit)
import UIKit
#elseif canImport(AppKit)
import AppKit
#endif

public extension GuildTokens.ColorToken {
    /// Converts a generated `GuildTokens.ColorToken` into an `SKColor` (`UIColor` on tvOS,
    /// `NSColor` on macOS) for the given color scheme with zero hardcoded hex values.
    func skColor(scheme: WallColorScheme = .dark) -> SKColor {
        #if canImport(UIKit)
        return UIColor(scheme == .dark ? dark : light)
        #elseif canImport(AppKit)
        return NSColor(scheme == .dark ? dark : light)
        #endif
    }
}

/// Complete SpriteKit and typography palette resolved strictly from `GuildTokens`.
public struct WallPalette: Sendable {
    public let scheme: WallColorScheme

    // Semantic color tokens (resolved on demand to SKColor or SwiftUI Color).
    public let surfaceCanvas: GuildTokens.ColorToken
    public let surfacePrimary: GuildTokens.ColorToken
    public let surfaceSecondary: GuildTokens.ColorToken
    public let surfaceElevated: GuildTokens.ColorToken
    public let surfaceScrim: GuildTokens.ColorToken
    public let borderDefault: GuildTokens.ColorToken
    public let borderSubtle: GuildTokens.ColorToken
    public let borderStrong: GuildTokens.ColorToken
    public let textPrimary: GuildTokens.ColorToken
    public let textSecondary: GuildTokens.ColorToken
    public let textMuted: GuildTokens.ColorToken
    public let textInverse: GuildTokens.ColorToken
    public let brandPrimary: GuildTokens.ColorToken
    public let brandOnPrimary: GuildTokens.ColorToken
    public let brandTint: GuildTokens.ColorToken
    public let brandBorder: GuildTokens.ColorToken
    public let statusSuccess: GuildTokens.ColorToken
    public let statusSuccessTint: GuildTokens.ColorToken
    public let statusWarning: GuildTokens.ColorToken
    public let statusWarningTint: GuildTokens.ColorToken
    public let statusWaiting: GuildTokens.ColorToken
    public let statusWaitingTint: GuildTokens.ColorToken
    public let statusCritical: GuildTokens.ColorToken
    public let statusCriticalTint: GuildTokens.ColorToken
    public let statusFailed: GuildTokens.ColorToken
    public let statusInfo: GuildTokens.ColorToken
    public let statusInfoTint: GuildTokens.ColorToken
    public let accentAi: GuildTokens.ColorToken
    public let accentAiTint: GuildTokens.ColorToken
    public let accentComment: GuildTokens.ColorToken
    public let terminalBackground: GuildTokens.ColorToken
    public let terminalSurface: GuildTokens.ColorToken
    public let terminalBorder: GuildTokens.ColorToken
    public let terminalText: GuildTokens.ColorToken
    public let terminalMuted: GuildTokens.ColorToken
    public let terminalAccent: GuildTokens.ColorToken
    public let projectAccents: [GuildTokens.ColorToken]

    // Typography scales from generated `GuildTokens.Typography.Desktop`.
    public let displaySize: CGFloat
    public let titleLargeSize: CGFloat
    public let titleSize: CGFloat
    public let headlineSize: CGFloat
    public let bodySize: CGFloat
    public let labelSize: CGFloat
    public let captionSize: CGFloat
    public let microSize: CGFloat
    public let monoSmallSize: CGFloat

    // Spacing and radii from generated `GuildTokens.Spacing` and `GuildTokens.Radii`.
    public let cardRadius: CGFloat
    public let tagRadius: CGFloat
    public let modalRadius: CGFloat
    public let spaceXS: CGFloat
    public let spaceSM: CGFloat
    public let spaceMD: CGFloat
    public let spaceLG: CGFloat
    public let spaceXL: CGFloat

    public let sansFontName: String
    public let sansBoldFontName: String
    public let monoFontName: String

    public static func resolve(scheme: WallColorScheme = .dark) -> WallPalette {
        WallPalette(
            scheme: scheme,
            surfaceCanvas: GuildTokens.Colors.surfaceCanvas,
            surfacePrimary: GuildTokens.Colors.surfacePrimary,
            surfaceSecondary: GuildTokens.Colors.surfaceSecondary,
            surfaceElevated: GuildTokens.Colors.surfaceElevated,
            surfaceScrim: GuildTokens.Colors.surfaceScrim,
            borderDefault: GuildTokens.Colors.borderDefault,
            borderSubtle: GuildTokens.Colors.borderSubtle,
            borderStrong: GuildTokens.Colors.borderStrong,
            textPrimary: GuildTokens.Colors.textPrimary,
            textSecondary: GuildTokens.Colors.textSecondary,
            textMuted: GuildTokens.Colors.textMuted,
            textInverse: GuildTokens.Colors.textInverse,
            brandPrimary: GuildTokens.Colors.brandPrimary,
            brandOnPrimary: GuildTokens.Colors.brandOnPrimary,
            brandTint: GuildTokens.Colors.brandPrimaryTint,
            brandBorder: GuildTokens.Colors.brandPrimaryBorder,
            statusSuccess: GuildTokens.Colors.statusSuccess,
            statusSuccessTint: GuildTokens.Colors.statusSuccessTint,
            statusWarning: GuildTokens.Colors.statusWarning,
            statusWarningTint: GuildTokens.Colors.statusWarningTint,
            statusWaiting: GuildTokens.Colors.statusWaiting,
            statusWaitingTint: GuildTokens.Colors.statusWaitingTint,
            statusCritical: GuildTokens.Colors.statusCritical,
            statusCriticalTint: GuildTokens.Colors.statusCriticalTint,
            statusFailed: GuildTokens.Colors.statusFailed,
            statusInfo: GuildTokens.Colors.statusInfo,
            statusInfoTint: GuildTokens.Colors.statusInfoTint,
            accentAi: GuildTokens.Colors.accentAi,
            accentAiTint: GuildTokens.Colors.accentAiTint,
            accentComment: GuildTokens.Colors.accentComment,
            terminalBackground: GuildTokens.Colors.terminalBackground,
            terminalSurface: GuildTokens.Colors.terminalSurface,
            terminalBorder: GuildTokens.Colors.terminalBorder,
            terminalText: GuildTokens.Colors.terminalText,
            terminalMuted: GuildTokens.Colors.terminalMuted,
            terminalAccent: GuildTokens.Colors.terminalAccent,
            projectAccents: [
                GuildTokens.Colors.brandPrimary,
                GuildTokens.Colors.statusInfo,
                GuildTokens.Colors.statusSuccess,
                GuildTokens.Colors.accentAi,
                GuildTokens.Colors.accentComment,
                GuildTokens.Colors.statusWarning,
                GuildTokens.Colors.chipRoleLeadText,
                GuildTokens.Colors.chipRoleBuilderText,
            ],
            displaySize: GuildTokens.Typography.Desktop.display.size,
            titleLargeSize: GuildTokens.Typography.Desktop.titleLarge.size,
            titleSize: GuildTokens.Typography.Desktop.title.size,
            headlineSize: GuildTokens.Typography.Desktop.headline.size,
            bodySize: GuildTokens.Typography.Desktop.body.size,
            labelSize: GuildTokens.Typography.Desktop.label.size,
            captionSize: GuildTokens.Typography.Desktop.caption.size,
            microSize: GuildTokens.Typography.Desktop.micro.size,
            monoSmallSize: GuildTokens.Typography.Desktop.monoSmall.size,
            cardRadius: GuildTokens.Radii.card,
            tagRadius: GuildTokens.Radii.tag,
            modalRadius: GuildTokens.Radii.modal,
            spaceXS: GuildTokens.Spacing.s1,
            spaceSM: GuildTokens.Spacing.s2,
            spaceMD: GuildTokens.Spacing.s4,
            spaceLG: GuildTokens.Spacing.s6,
            spaceXL: GuildTokens.Spacing.s8,
            sansFontName: "HelveticaNeue",
            sansBoldFontName: "HelveticaNeue-Bold",
            monoFontName: "Menlo-Regular"
        )
    }

    public func skColor(_ token: GuildTokens.ColorToken) -> SKColor {
        token.skColor(scheme: scheme)
    }

    public func projectAccent(at index: Int) -> GuildTokens.ColorToken {
        let count = projectAccents.count
        guard count > 0 else { return brandPrimary }
        let safeIdx = ((index % count) + count) % count
        return projectAccents[safeIdx]
    }
}
