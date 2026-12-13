// GuildKitDesign — SwiftUI design-system helpers wrapping generated GuildTokens & GuildIcon.
// Spec: Dev Plan §7.3, §7.13, §14.2; Master Plan 15.1, 15.9; ADR 0060.

import GuildKitCore
import GuildKitL10n
import GuildKitState
import SwiftUI
#if canImport(AppKit)
import AppKit
#endif

#if canImport(AppKit)
public extension GuildTokens.ColorToken {
    /// Dynamic AppKit `NSColor` adapting cleanly to macOS Light and Dark Aqua appearances (zero hardcoded hex).
    var nsColor: NSColor {
        let lHex = lightHex
        let dHex = darkHex
        let lAlpha = lightAlpha
        let dAlpha = darkAlpha
        return NSColor(name: nil) { appearance in
            let isDark = appearance.bestMatch(from: [.darkAqua, .aqua]) == .darkAqua
            let hex = isDark ? dHex : lHex
            let alpha = isDark ? dAlpha : lAlpha
            let r = CGFloat((hex >> 16) & 0xFF) / 255.0
            let g = CGFloat((hex >> 8) & 0xFF) / 255.0
            let b = CGFloat(hex & 0xFF) / 255.0
            return NSColor(srgbRed: r, green: g, blue: b, alpha: alpha)
        }
    }
}

public extension GuildTokens.TextStyle {
    /// Token-backed AppKit `NSFont` using `size`, `weight`, and `design` without hardcoded point literals.
    var nsFont: NSFont {
        let nsWeight: NSFont.Weight
        switch weight {
        case .bold: nsWeight = .bold
        case .semibold: nsWeight = .semibold
        case .medium: nsWeight = .medium
        default: nsWeight = .regular
        }
        if design == .monospaced {
            return NSFont.monospacedSystemFont(ofSize: size, weight: nsWeight)
        }
        return NSFont.systemFont(ofSize: size, weight: nsWeight)
    }
}

public extension GuildBadgeTone {
    var nsForeground: NSColor {
        switch self {
        case .neutral: return GuildTokens.Colors.chipNeutralText.nsColor
        case .info: return GuildTokens.Colors.statusInfo.nsColor
        case .success: return GuildTokens.Colors.statusSuccess.nsColor
        case .warning: return GuildTokens.Colors.statusWarning.nsColor
        case .critical: return GuildTokens.Colors.statusCritical.nsColor
        case .ai: return GuildTokens.Colors.accentAi.nsColor
        }
    }

    var nsBackground: NSColor {
        switch self {
        case .neutral: return GuildTokens.Colors.chipNeutralBg.nsColor
        case .info: return GuildTokens.Colors.statusInfoTint.nsColor
        case .success: return GuildTokens.Colors.statusSuccessTint.nsColor
        case .warning: return GuildTokens.Colors.statusWarningTint.nsColor
        case .critical: return GuildTokens.Colors.statusCriticalTint.nsColor
        case .ai: return GuildTokens.Colors.accentAiTint.nsColor
        }
    }

    var nsBorder: NSColor {
        switch self {
        case .neutral: return GuildTokens.Colors.chipNeutralBorder.nsColor
        case .info: return GuildTokens.Colors.statusInfoBorder.nsColor
        case .success: return GuildTokens.Colors.statusSuccessBorder.nsColor
        case .warning: return GuildTokens.Colors.statusWarningBorder.nsColor
        case .critical: return GuildTokens.Colors.statusCriticalBorder.nsColor
        case .ai: return GuildTokens.Colors.accentAiBorder.nsColor
        }
    }
}
#endif

public extension GuildIcon {
    /// Loads either the native SF Symbol or the generated custom PDF asset from `GuildKitDesign`'s module bundle.
    var swiftUIImage: Image {
        image(bundle: Bundle.module)
    }
}

public extension View {
    /// Applies a token-backed card container with surface, border, and `GuildTokens.Radii.card`.
    func guildCardStyle(elevated: Bool = false) -> some View {
        self
            .padding(GuildTokens.Spacing.s4)
            .background(elevated ? Color.ghSurfaceElevated : Color.ghSurfacePrimary)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                    .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
            )
    }
}

/// Semantic visual style for status tags and badges (uses generated tokens only).
public enum GuildBadgeTone: Sendable, Hashable {
    case neutral
    case info
    case success
    case warning
    case critical
    case ai

    public var foreground: Color {
        switch self {
        case .neutral: return .ghChipNeutralText
        case .info: return .ghStatusInfo
        case .success: return .ghStatusSuccess
        case .warning: return .ghStatusWarning
        case .critical: return .ghStatusCritical
        case .ai: return .ghAccentAi
        }
    }

    public var background: Color {
        switch self {
        case .neutral: return .ghChipNeutralBg
        case .info: return .ghStatusInfoTint
        case .success: return .ghStatusSuccessTint
        case .warning: return .ghStatusWarningTint
        case .critical: return .ghStatusCriticalTint
        case .ai: return .ghAccentAiTint
        }
    }

    public var border: Color {
        switch self {
        case .neutral: return .ghChipNeutralBorder
        case .info: return .ghStatusInfoBorder
        case .success: return .ghStatusSuccessBorder
        case .warning: return .ghStatusWarningBorder
        case .critical: return .ghStatusCriticalBorder
        case .ai: return .ghAccentAiBorder
        }
    }
}

/// Compact token-backed status pill.
public struct GuildStatusBadge: View {
    public let title: String
    public let tone: GuildBadgeTone
    public let icon: GuildIcon?

    public init(_ title: String, tone: GuildBadgeTone = .neutral, icon: GuildIcon? = nil) {
        self.title = title
        self.tone = tone
        self.icon = icon
    }

    public var body: some View {
        HStack(spacing: GuildTokens.Spacing.s1) {
            if let icon {
                icon.swiftUIImage
                    .font(.ghCaption)
            }
            Text(title)
                .font(.ghMicro)
                .lineLimit(1)
        }
        .foregroundStyle(tone.foreground)
        .padding(.horizontal, GuildTokens.Spacing.s2)
        .padding(.vertical, GuildTokens.Spacing.s1)
        .background(tone.background)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous)
                .strokeBorder(tone.border, lineWidth: 1)
        )
    }
}

/// Displays nullable budgets as "Unlimited" / "不限" when nil (Dev Plan §7.3, §16.11, R50).
public struct UnlimitedValueView: View {
    public let microAmount: Int64?
    public let currencySymbol: String
    public let locale: GuildLocale

    public init(microAmount: Int64?, currencySymbol: String = "$", locale: GuildLocale = .en) {
        self.microAmount = microAmount
        self.currencySymbol = currencySymbol
        self.locale = locale
    }

    public var body: some View {
        if let microAmount {
            let value = Double(microAmount) / 1_000_000.0
            Text(String(format: "%@%.2f", currencySymbol, value))
                .font(.ghMonoSmall)
                .foregroundStyle(Color.ghTextPrimary)
        } else {
            Text(GuildL10n.shared.unlimitedLabel(locale: locale))
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextSecondary)
        }
    }
}

/// Global header hub status chip (Dev Plan §7.13, Master Plan 15.9).
/// Hidden when `indicator.visible == false` (healthy hub).
public struct HubStatusChip: View {
    public let indicator: HeaderIndicatorState
    public let status: HubStatusState?
    public let locale: GuildLocale
    public let onTap: () -> Void

    public init(
        indicator: HeaderIndicatorState,
        status: HubStatusState?,
        locale: GuildLocale = .en,
        onTap: @escaping () -> Void = {}
    ) {
        self.indicator = indicator
        self.status = status
        self.locale = locale
        self.onTap = onTap
    }

    public var body: some View {
        if indicator.visible {
            Button(action: onTap) {
                HStack(spacing: GuildTokens.Spacing.s1) {
                    chipIcon.swiftUIImage
                        .font(.ghCaption)
                    Text(chipText)
                        .font(.ghLabel)
                        .lineLimit(1)
                    if indicator.extraCount > 0 {
                        Text("+\(indicator.extraCount)")
                            .font(.ghMicro)
                    }
                }
                .foregroundStyle(chipTone.foreground)
                .padding(.horizontal, GuildTokens.Spacing.s2)
                .padding(.vertical, GuildTokens.Spacing.s1)
                .background(chipTone.background)
                .clipShape(Capsule())
                .overlay(Capsule().strokeBorder(chipTone.border, lineWidth: 1))
            }
            .buttonStyle(.plain)
        }
    }

    public var chipText: String {
        let l10n = GuildL10n.shared
        switch indicator.primaryKind {
        case Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName:
            return l10n.string("hub.status.unreachable", locale: locale)
        case Guildhall_V1_DegradedKind.onBattery.protoEnumName:
            return l10n.string("hub.status.onBattery", locale: locale)
        case Guildhall_V1_DegradedKind.memoryPressure.protoEnumName:
            return l10n.string("hub.status.memoryPressure", locale: locale)
        case Guildhall_V1_DegradedKind.diskLow.protoEnumName:
            return l10n.string("hub.status.diskLow", locale: locale)
        case Guildhall_V1_DegradedKind.queuePaused.protoEnumName:
            let by = status?.queue?.pausedBy ?? ""
            return l10n.string("hub.status.queuePaused", locale: locale, args: [by.isEmpty ? "Admin" : by])
        case Guildhall_V1_DegradedKind.windowActive.protoEnumName:
            let end = status?.window?.end ?? ""
            return l10n.hubStatusWindowActive(end: end, locale: locale)
        default:
            return indicator.primaryKind
        }
    }

    private var chipTone: GuildBadgeTone {
        switch indicator.primaryKind {
        case Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName,
             Guildhall_V1_DegradedKind.onBattery.protoEnumName:
            return .critical
        case Guildhall_V1_DegradedKind.memoryPressure.protoEnumName,
             Guildhall_V1_DegradedKind.diskLow.protoEnumName,
             Guildhall_V1_DegradedKind.queuePaused.protoEnumName:
            return .warning
        default:
            return .info
        }
    }

    private var chipIcon: GuildIcon {
        switch indicator.primaryKind {
        case Guildhall_V1_DegradedKind.onBattery.protoEnumName: return .upsBattery
        case Guildhall_V1_DegradedKind.windowActive.protoEnumName: return .exclusiveWindow
        case Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName: return .alertCritical
        default: return .alertWarning
        }
    }
}

/// Neutral hub profile chip (`8 GB baseline`, `16 GB`, `24 GB+`) — never warning/error color (ADR 0060, V6-13).
public struct HubProfileChip: View {
    public let profile: HubProfileState
    public let locale: GuildLocale

    public init(profile: HubProfileState, locale: GuildLocale = .en) {
        self.profile = profile
        self.locale = locale
    }

    public var body: some View {
        let label = !profile.displayKey.isEmpty
            ? GuildL10n.shared.string(profile.displayKey, locale: locale)
            : profile.displayName
        GuildStatusBadge(label, tone: .neutral, icon: .hubStatus)
    }
}

/// Shared empty / loading / error states (Dev Plan §7.3).
public struct GuildEmptyStateView: View {
    public let icon: GuildIcon
    public let title: String
    public let detail: String

    public init(icon: GuildIcon, title: String, detail: String = "") {
        self.icon = icon
        self.title = title
        self.detail = detail
    }

    public var body: some View {
        VStack(spacing: GuildTokens.Spacing.s2) {
            icon.swiftUIImage
                .font(.ghTitleLarge)
                .foregroundStyle(Color.ghTextMuted)
            Text(title)
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)
            if !detail.isEmpty {
                Text(detail)
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
                    .multilineTextAlignment(.center)
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(maxWidth: .infinity, maxHeight: .infinity)
    }
}
