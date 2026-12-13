// GuildKitL10n — Runtime loader and ICU/positional formatter for generated Localizable.xcstrings.
// Spec: Dev Plan §2.8, §7.3, §14.3, §16.11; ADR 0065; R22 (zh-Hans everywhere, zero hardcoded window times).

import Foundation

/// Supported Guild Hall locales (R22: Simplified Chinese is strictly `zh-Hans`, never `zh-CN`).
public enum GuildLocale: String, CaseIterable, Sendable, Hashable, Codable {
    case en = "en"
    case zhHans = "zh-Hans"

    /// Resolves any BCP-47 / Apple locale identifier to a supported GuildLocale.
    public static func resolve(_ identifier: String) -> GuildLocale {
        let lower = identifier.lowercased()
        if lower.hasPrefix("zh") {
            return .zhHans
        }
        return .en
    }

    public var foundationLocale: Locale {
        Locale(identifier: rawValue)
    }

    public static var systemDefault: GuildLocale {
        for lang in Locale.preferredLanguages {
            if lang.lowercased().hasPrefix("zh") {
                return .zhHans
            }
            if lang.lowercased().hasPrefix("en") {
                return .en
            }
        }
        return .en
    }
}

/// Decoded structure of Xcode String Catalog (`Localizable.xcstrings`) emitted by `i18n/gen`.
private struct XCStringsFile: Decodable, Sendable {
    let sourceLanguage: String
    let version: String
    let strings: [String: XCStringsEntry]
}

private struct XCStringsEntry: Decodable, Sendable {
    let comment: String?
    let localizations: [String: XCStringsLocalization]?
}

private struct XCStringsLocalization: Decodable, Sendable {
    let stringUnit: XCStringsUnit?
    let variations: XCStringsVariations?
}

private struct XCStringsUnit: Decodable, Sendable {
    let state: String
    let value: String
}

private struct XCStringsVariations: Decodable, Sendable {
    let plural: [String: XCStringsLocalization]?
}

/// Thread-safe catalog wrapping generated `Localizable.xcstrings` (731+ keys in `en` and `zh-Hans`).
public final class GuildL10n: Sendable {
    public static let shared = GuildL10n()

    private let entries: [String: XCStringsEntry]

    public var keyCount: Int { entries.count }

    public init(bundle: Bundle? = nil) {
        let targetBundle = bundle ?? Bundle.module
        if let url = targetBundle.url(forResource: "Localizable", withExtension: "xcstrings"),
           let data = try? Data(contentsOf: url),
           let decoded = try? JSONDecoder().decode(XCStringsFile.self, from: data)
        {
            self.entries = decoded.strings
        } else {
            self.entries = [:]
        }
    }

    public init(xcstringsData: Data) throws {
        let decoded = try JSONDecoder().decode(XCStringsFile.self, from: xcstringsData)
        self.entries = decoded.strings
    }

    public func contains(key: String) -> Bool {
        entries[key] != nil
    }

    /// Looks up a plain or positional-format string (`%1$@`, `%2$@`, `%%`) for the given locale.
    public func string(
        _ key: String,
        locale: GuildLocale = .en,
        args: [String] = []
    ) -> String {
        guard let loc = localization(for: key, locale: locale),
              let template = loc.stringUnit?.value
        else {
            return key
        }
        return Self.applyPositional(template: template, args: args)
    }

    /// Looks up a pluralized entry (`zero` / `one` / `other`) and formats `%1$lld` and optional extra args.
    public func plural(
        _ key: String,
        count: Int64,
        locale: GuildLocale = .en,
        extraArgs: [String] = []
    ) -> String {
        guard let loc = localization(for: key, locale: locale) else {
            return key
        }
        let template: String
        if let pluralMap = loc.variations?.plural {
            let category: String
            if count == 0, pluralMap["zero"] != nil {
                category = "zero"
            } else if locale == .en && count == 1 && pluralMap["one"] != nil {
                category = "one"
            } else {
                category = "other"
            }
            template = pluralMap[category]?.stringUnit?.value
                ?? pluralMap["other"]?.stringUnit?.value
                ?? key
        } else if let direct = loc.stringUnit?.value {
            template = direct
        } else {
            return key
        }
        var allArgs = [String(count)]
        allArgs.append(contentsOf: extraArgs)
        return Self.applyPositional(template: template, args: allArgs)
    }

    /// Formats a message with named ICU parameters (including `{var, select, case {...} other {...}}`).
    public func icu(
        _ key: String,
        locale: GuildLocale = .en,
        params: [String: String]
    ) -> String {
        guard let loc = localization(for: key, locale: locale),
              let template = loc.stringUnit?.value
        else {
            return key
        }
        return Self.formatICU(template, params: params)
    }

    // MARK: - Domain helpers (zero hardcoded window times, Dev Plan §16.11)

    public func hubStatusWindowActive(end: String, locale: GuildLocale = .en) -> String {
        string("hub.status.windowActive", locale: locale, args: [end])
    }

    public func windowBannerBefore(start: String, countdown: String, locale: GuildLocale = .en) -> String {
        string("window.banner.before", locale: locale, args: [start, countdown])
    }

    public func windowBannerDuring(end: String, locale: GuildLocale = .en) -> String {
        string("window.banner.during", locale: locale, args: [end])
    }

    public func queueETA(position: Int32, time: String?, locale: GuildLocale = .en) -> String {
        if let time, !time.isEmpty {
            return string("queue.eta.about", locale: locale, args: [String(position), time])
        }
        return string("queue.eta.noEstimate", locale: locale, args: [String(position)])
    }

    public func unlimitedLabel(locale: GuildLocale = .en) -> String {
        string("budget.unlimited", locale: locale)
    }

    // MARK: - Date / Time / Countdown formatting (Dev Plan §7.3)

    /// Formats short dates as `Dec 11` in `en` and `12月11日` in `zh-Hans`.
    public static func formatShortDate(
        unixMs: Int64,
        locale: GuildLocale,
        timeZone: TimeZone = .current
    ) -> String {
        let date = Date(timeIntervalSince1970: Double(unixMs) / 1000.0)
        let fmt = DateFormatter()
        fmt.timeZone = timeZone
        fmt.locale = locale.foundationLocale
        fmt.dateFormat = locale == .zhHans ? "M月d日" : "MMM d"
        return fmt.string(from: date)
    }

    /// Formats clock time in 24-hour (`HH:mm`, default) or 12-hour format in the specified time zone.
    public static func formatClockTime(
        unixMs: Int64,
        locale: GuildLocale,
        use24Hour: Bool = true,
        timeZone: TimeZone = .current
    ) -> String {
        let date = Date(timeIntervalSince1970: Double(unixMs) / 1000.0)
        let fmt = DateFormatter()
        fmt.timeZone = timeZone
        fmt.locale = locale.foundationLocale
        fmt.dateFormat = use24Hour ? "HH:mm" : "h:mm a"
        return fmt.string(from: date)
    }

    /// Formats a local countdown duration (`{countdown}`) from remaining seconds.
    public static func formatCountdown(remainingSeconds: Int64, locale: GuildLocale) -> String {
        let clamped = max(0, remainingSeconds)
        if clamped < 60 {
            return locale == .zhHans ? "\(clamped) 秒" : "\(clamped)s"
        }
        let totalMinutes = (clamped + 59) / 60
        let hours = totalMinutes / 60
        let minutes = totalMinutes % 60
        if hours == 0 {
            return locale == .zhHans ? "\(minutes) 分钟" : "\(minutes) min"
        }
        if minutes == 0 {
            return locale == .zhHans ? "\(hours) 小时" : "\(hours)h"
        }
        return locale == .zhHans ? "\(hours) 小时 \(minutes) 分钟" : "\(hours)h \(minutes)m"
    }

    // MARK: - Internal formatting engine

    private func localization(for key: String, locale: GuildLocale) -> XCStringsLocalization? {
        guard let entry = entries[key], let locs = entry.localizations else {
            return nil
        }
        return locs[locale.rawValue] ?? locs[GuildLocale.en.rawValue]
    }

    internal static func applyPositional(template: String, args: [String]) -> String {
        var result = ""
        result.reserveCapacity(template.count)
        let chars = Array(template)
        var i = 0
        var implicitIndex = 0
        while i < chars.count {
            if chars[i] == "%", i + 1 < chars.count {
                if chars[i + 1] == "%" {
                    result.append("%")
                    i += 2
                    continue
                }
                // Parse optional positional `<n>$`
                var j = i + 1
                var digits = ""
                while j < chars.count, chars[j].isNumber {
                    digits.append(chars[j])
                    j += 1
                }
                var argIndex: Int?
                if !digits.isEmpty, j < chars.count, chars[j] == "$" {
                    if let parsed = Int(digits), parsed >= 1 {
                        argIndex = parsed - 1
                    }
                    j += 1
                } else {
                    j = i + 1
                }
                // Match format specifier (`@`, `lld`, `ld`, `d`, `f`, `s`)
                let specStart = j
                while j < chars.count, chars[j] == "l" || chars[j] == "." || chars[j].isNumber {
                    j += 1
                }
                if j < chars.count, "@dfsiu".contains(chars[j]) {
                    let idx = argIndex ?? implicitIndex
                    if argIndex == nil { implicitIndex += 1 }
                    if idx >= 0 && idx < args.count {
                        result.append(args[idx])
                    } else {
                        result.append(contentsOf: chars[i...j])
                    }
                    i = j + 1
                    continue
                } else {
                    _ = specStart
                }
            }
            result.append(chars[i])
            i += 1
        }
        return result
    }

    /// Minimal recursive ICU MessageFormat evaluator supporting `{name}` and `{name, select, ...}`.
    internal static func formatICU(_ pattern: String, params: [String: String]) -> String {
        let chars = Array(pattern)
        var idx = 0
        return evalICU(chars: chars, idx: &idx, stopAtCloseBrace: false, params: params)
    }

    private static func evalICU(
        chars: [Character],
        idx: inout Int,
        stopAtCloseBrace: Bool,
        params: [String: String]
    ) -> String {
        var out = ""
        while idx < chars.count {
            let ch = chars[idx]
            if stopAtCloseBrace && ch == "}" {
                return out
            }
            if ch == "{" {
                idx += 1
                let expr = parseICUExpression(chars: chars, idx: &idx, params: params)
                out.append(expr)
                continue
            }
            out.append(ch)
            idx += 1
        }
        return out
    }

    private static func parseICUExpression(
        chars: [Character],
        idx: inout Int,
        params: [String: String]
    ) -> String {
        // Read variable name up to `,` or `}`
        var name = ""
        while idx < chars.count, chars[idx] != ",", chars[idx] != "}" {
            name.append(chars[idx])
            idx += 1
        }
        name = name.trimmingCharacters(in: .whitespaces)
        if idx >= chars.count { return "{\(name)" }
        if chars[idx] == "}" {
            idx += 1
            return params[name] ?? "{\(name)}"
        }
        // Skip `,`
        idx += 1
        var kind = ""
        while idx < chars.count, chars[idx] != ",", chars[idx] != "}" {
            kind.append(chars[idx])
            idx += 1
        }
        kind = kind.trimmingCharacters(in: .whitespaces)
        if idx < chars.count, chars[idx] == "}" {
            idx += 1
            return params[name] ?? "{\(name)}"
        }
        // Skip `,`
        if idx < chars.count, chars[idx] == "," { idx += 1 }
        if kind == "select" {
            var cases: [String: String] = [:]
            while idx < chars.count {
                while idx < chars.count, chars[idx].isWhitespace { idx += 1 }
                if idx < chars.count, chars[idx] == "}" {
                    idx += 1
                    break
                }
                var selector = ""
                while idx < chars.count, !chars[idx].isWhitespace, chars[idx] != "{", chars[idx] != "}" {
                    selector.append(chars[idx])
                    idx += 1
                }
                while idx < chars.count, chars[idx].isWhitespace { idx += 1 }
                guard idx < chars.count, chars[idx] == "{" else { break }
                idx += 1 // enter case body
                let body = evalICU(chars: chars, idx: &idx, stopAtCloseBrace: true, params: params)
                if idx < chars.count, chars[idx] == "}" { idx += 1 }
                cases[selector] = body
            }
            let val = params[name] ?? ""
            return cases[val] ?? cases["other"] ?? ""
        }
        // Unsupported/number/date format fallback: skip balanced braces
        var depth = 1
        while idx < chars.count, depth > 0 {
            if chars[idx] == "{" { depth += 1 }
            else if chars[idx] == "}" { depth -= 1 }
            idx += 1
        }
        return params[name] ?? "{\(name)}"
    }
}
