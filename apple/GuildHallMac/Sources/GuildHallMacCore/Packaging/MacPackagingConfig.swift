// MacPackagingConfig.swift — WP-147 macOS packaging, Sparkle Ed25519 appcast model/parser/updater,
// version/build-number coordination, V6 `developer_account_unconfirmed` pre-check, and manifest inspection.
// Spec: Dev Plan §7.8–§7.9, §21.7, §21.11, WP-147; Master Plan Part 20 (R1, R22, R23, R25, R44) & Part 22.

import CryptoKit
import Foundation

// MARK: - Canonical Constants

public enum MacPackagingConstants {
    public static let devinfoAppKey = "guild-hall"
    public static let sparkleKeyDevinfoPath = "apple/sparkle/guild-hall-ed25519.sops"
    public static let appcastFeedPath = "/updates/mac/appcast.xml"
    public static let deepLinkScheme = "guildhall"
    public static let appleSigningDeepLink = "guildhall://admin/people/signing#apple"
    public static let developerAccountUnconfirmedCode = "developer_account_unconfirmed"
    public static let noReleaseManagerCode = "no_release_manager"
    public static let devinfoPinMissingCode = "devinfo_pin_missing"
    public static let devinfoAppUnknownCode = "devinfo_app_unknown"
    public static let matchTypeDeveloperID = "developer_id"
    public static let exportMethodDeveloperID = "developer-id"
    public static let macOSScheme = "GuildHallMac"
    public static let maxAppBundleSizeBytes: Int64 = 40 * 1_048_576 // 40 MiB (DP §7.8)
    public static let supportedLocalizations: [String] = ["en", "zh-Hans"]
}

// MARK: - Errors

public enum MacPackagingError: Error, LocalizedError, Equatable, Sendable {
    case invalidSemanticVersion(String)
    case invalidBuildNumber(Int)
    case buildNumberRegression(previous: Int, candidate: Int)
    case marketingVersionRegression(previous: SemanticVersion, candidate: SemanticVersion)
    case invalidHubURL(String)
    case offHubUpdateURL(expectedHost: String, actualHost: String)
    case invalidAppcastXML(String)
    case missingAppcastField(String)
    case invalidBase64(field: String)
    case invalidEd25519KeyLength(Int)
    case invalidEd25519SignatureLength(Int)
    case enclosureLengthMismatch(expected: Int64, actual: Int64)
    case signatureVerificationFailed
    case releasePrecheckRejected(code: String, message: String)
    case invalidManifest(String)

    public var errorDescription: String? {
        switch self {
        case let .invalidSemanticVersion(raw):
            return "Invalid semantic version '\(raw)'; expected MAJOR.MINOR.PATCH."
        case let .invalidBuildNumber(num):
            return "Invalid build number \(num); expected a positive integer from guildd build_counters."
        case let .buildNumberRegression(previous, candidate):
            return "Build number must strictly increase (previous: \(previous), candidate: \(candidate))."
        case let .marketingVersionRegression(previous, candidate):
            return "Marketing version must not regress (previous: \(previous), candidate: \(candidate))."
        case let .invalidHubURL(raw):
            return "Invalid hub URL '\(raw)' for Sparkle appcast."
        case let .offHubUpdateURL(expectedHost, actualHost):
            return "Refusing off-hub Sparkle update URL on host '\(actualHost)' (expected hub host '\(expectedHost)')."
        case let .invalidAppcastXML(detail):
            return "Failed to parse Sparkle appcast XML: \(detail)"
        case let .missingAppcastField(field):
            return "Sparkle appcast item is missing required field '\(field)'."
        case let .invalidBase64(field):
            return "Invalid base64 encoding for \(field)."
        case let .invalidEd25519KeyLength(length):
            return "Invalid Sparkle Ed25519 public key length \(length) bytes (expected 32)."
        case let .invalidEd25519SignatureLength(length):
            return "Invalid Sparkle Ed25519 signature length \(length) bytes (expected 64)."
        case let .enclosureLengthMismatch(expected, actual):
            return "Downloaded DMG byte length \(actual) does not match appcast enclosure length \(expected)."
        case .signatureVerificationFailed:
            return "Sparkle Ed25519 signature verification failed for downloaded DMG."
        case let .releasePrecheckRejected(code, message):
            return "[\(code)] \(message)"
        case let .invalidManifest(detail):
            return "Invalid macOS packaging manifest: \(detail)"
        }
    }
}

// MARK: - Version & Build-Number Coordinator

public struct SemanticVersion: Comparable, Hashable, Sendable, CustomStringConvertible {
    public let major: Int
    public let minor: Int
    public let patch: Int

    public init(major: Int, minor: Int, patch: Int) {
        self.major = major
        self.minor = minor
        self.patch = patch
    }

    /// Parses strict `MAJOR.MINOR.PATCH` marketing version (Master Plan 22.6).
    public init?(strictSemVer raw: String) {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        let parts = trimmed.split(separator: ".", omittingEmptySubsequences: false)
        guard parts.count == 3 else { return nil }
        guard let maj = Int(parts[0]), let min = Int(parts[1]), let pat = Int(parts[2]),
              maj >= 0, min >= 0, pat >= 0
        else { return nil }
        // Reject leading "+" or spaces or non-ASCII digits.
        guard parts.allSatisfy({ !$0.isEmpty && $0.allSatisfy(\.isASCII) && $0.allSatisfy(\.isNumber) }) else {
            return nil
        }
        self.major = maj
        self.minor = min
        self.patch = pat
    }

    /// Parses macOS OS version strings like `15`, `15.0`, or `15.4.1`.
    public static func parseOSVersion(_ raw: String) -> SemanticVersion? {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        let parts = trimmed.split(separator: ".", omittingEmptySubsequences: false)
        guard (1 ... 3).contains(parts.count) else { return nil }
        guard parts.allSatisfy({ !$0.isEmpty && $0.allSatisfy(\.isASCII) && $0.allSatisfy(\.isNumber) }) else {
            return nil
        }
        guard let maj = Int(parts[0]) else { return nil }
        let min = parts.count >= 2 ? (Int(parts[1]) ?? -1) : 0
        let pat = parts.count == 3 ? (Int(parts[2]) ?? -1) : 0
        guard maj >= 0, min >= 0, pat >= 0 else { return nil }
        return SemanticVersion(major: maj, minor: min, patch: pat)
    }

    public var description: String {
        "\(major).\(minor).\(patch)"
    }

    public static func < (lhs: SemanticVersion, rhs: SemanticVersion) -> Bool {
        if lhs.major != rhs.major { return lhs.major < rhs.major }
        if lhs.minor != rhs.minor { return lhs.minor < rhs.minor }
        return lhs.patch < rhs.patch
    }
}

/// Combines the marketing version (`guild-devinfo` `versioning.marketing`) with the
/// monotonic integer build number (`guildd` `build_counters` -> `CFBundleVersion`).
public struct MacAppVersion: Comparable, Hashable, Sendable, CustomStringConvertible {
    public let marketingVersion: SemanticVersion
    public let buildNumber: Int

    public init(marketingVersion: SemanticVersion, buildNumber: Int) throws {
        guard buildNumber > 0 else {
            throw MacPackagingError.invalidBuildNumber(buildNumber)
        }
        self.marketingVersion = marketingVersion
        self.buildNumber = buildNumber
    }

    public init(marketingVersion: String, buildNumber: Int) throws {
        guard let semver = SemanticVersion(strictSemVer: marketingVersion) else {
            throw MacPackagingError.invalidSemanticVersion(marketingVersion)
        }
        try self.init(marketingVersion: semver, buildNumber: buildNumber)
    }

    public var description: String {
        "\(marketingVersion) (\(buildNumber))"
    }

    /// Sparkle comparison order: monotonic `sparkle:version` (CFBundleVersion) wins first;
    /// ties fall back to `sparkle:shortVersionString`.
    public static func < (lhs: MacAppVersion, rhs: MacAppVersion) -> Bool {
        if lhs.buildNumber != rhs.buildNumber {
            return lhs.buildNumber < rhs.buildNumber
        }
        return lhs.marketingVersion < rhs.marketingVersion
    }
}

/// Coordinates release version numbers from `guild-devinfo` (marketing version) and
/// `guildd`'s monotonic `build_counters` (build number) per Master Plan Part 22.9 & WP-147.
public struct MacVersionBuildCoordinator: Sendable {
    public init() {}

    public func nextReleaseVersion(
        registryMarketingVersion: String,
        currentHubBuildNumber: Int
    ) throws -> MacAppVersion {
        guard let semver = SemanticVersion(strictSemVer: registryMarketingVersion) else {
            throw MacPackagingError.invalidSemanticVersion(registryMarketingVersion)
        }
        guard currentHubBuildNumber >= 0 else {
            throw MacPackagingError.invalidBuildNumber(currentHubBuildNumber)
        }
        return try MacAppVersion(marketingVersion: semver, buildNumber: currentHubBuildNumber + 1)
    }

    public func validateMonotonicProgression(
        previous: MacAppVersion,
        candidate: MacAppVersion
    ) throws {
        guard candidate.buildNumber > previous.buildNumber else {
            throw MacPackagingError.buildNumberRegression(
                previous: previous.buildNumber,
                candidate: candidate.buildNumber
            )
        }
        guard candidate.marketingVersion >= previous.marketingVersion else {
            throw MacPackagingError.marketingVersionRegression(
                previous: previous.marketingVersion,
                candidate: candidate.marketingVersion
            )
        }
    }

    public func dmgFilename(for version: MacAppVersion) -> String {
        "GuildHall-\(version.marketingVersion)-\(version.buildNumber).dmg"
    }
}

// MARK: - V6 Apple Developer Account Pre-Check Gate (R44, DP §21.7.1)

public enum AppleDeveloperAccountStatus: String, CaseIterable, Codable, Sendable {
    case unconfigured
    case configured
    case confirmed
    case failed
}

public struct MacReleasePrecheckInput: Equatable, Sendable {
    public let devinfoAppKey: String
    public let appleAccountStatus: AppleDeveloperAccountStatus
    public let appleTeamID: String?
    public let marketingVersion: String
    public let buildNumber: Int
    public let hasReleaseManager: Bool
    public let hasDevinfoPin: Bool
    public let sparkleKeyDevinfoPath: String

    public init(
        devinfoAppKey: String = MacPackagingConstants.devinfoAppKey,
        appleAccountStatus: AppleDeveloperAccountStatus,
        appleTeamID: String? = nil,
        marketingVersion: String,
        buildNumber: Int,
        hasReleaseManager: Bool = true,
        hasDevinfoPin: Bool = true,
        sparkleKeyDevinfoPath: String = MacPackagingConstants.sparkleKeyDevinfoPath
    ) {
        self.devinfoAppKey = devinfoAppKey
        self.appleAccountStatus = appleAccountStatus
        self.appleTeamID = appleTeamID
        self.marketingVersion = marketingVersion
        self.buildNumber = buildNumber
        self.hasReleaseManager = hasReleaseManager
        self.hasDevinfoPin = hasDevinfoPin
        self.sparkleKeyDevinfoPath = sparkleKeyDevinfoPath
    }
}

public struct MacReleasePrecheckResult: Equatable, Sendable {
    public let allowed: Bool
    public let reasonCode: String?
    public let detailDeepLink: String?
    public let messageEN: String
    public let messageZH: String

    public init(
        allowed: Bool,
        reasonCode: String?,
        detailDeepLink: String?,
        messageEN: String,
        messageZH: String
    ) {
        self.allowed = allowed
        self.reasonCode = reasonCode
        self.detailDeepLink = detailDeepLink
        self.messageEN = messageEN
        self.messageZH = messageZH
    }
}

/// Evaluates V6 R44 / DP §21.7.1 early signing gates before any match/archive/notarize/Sparkle step.
public struct MacReleaseGate: Sendable {
    public init() {}

    public func evaluate(_ input: MacReleasePrecheckInput) -> MacReleasePrecheckResult {
        // Gate 1 (highest priority per WP-147 / R44): Apple developer account MUST be confirmed.
        if input.appleAccountStatus != .confirmed {
            let teamLabel = (input.appleTeamID?.trimmingCharacters(in: .whitespacesAndNewlines)).flatMap {
                $0.isEmpty ? nil : $0
            } ?? "Apple"
            return MacReleasePrecheckResult(
                allowed: false,
                reasonCode: MacPackagingConstants.developerAccountUnconfirmedCode,
                detailDeepLink: MacPackagingConstants.appleSigningDeepLink,
                messageEN: "The Apple developer account \(teamLabel) is not confirmed. A release manager can confirm it in Developer info and signing.",
                messageZH: "Apple 开发者账号 \(teamLabel) 尚未确认。发布负责人可在“开发者信息与签名”中确认。"
            )
        }

        // Gate 2: Release manager role must have at least one holder (DP §21.7.1).
        if !input.hasReleaseManager {
            return MacReleasePrecheckResult(
                allowed: false,
                reasonCode: MacPackagingConstants.noReleaseManagerCode,
                detailDeepLink: "guildhall://admin/people/roles",
                messageEN: "Nobody holds the release manager role. An admin can grant it in People, accounts and policies › Roles.",
                messageZH: "目前没有人担任发布负责人。管理员可在“人员、账号与策略 › 角色”中授予。"
            )
        }

        // Gate 3: Devinfo pin must exist and be verified (Master Plan 22.8).
        if !input.hasDevinfoPin {
            return MacReleasePrecheckResult(
                allowed: false,
                reasonCode: MacPackagingConstants.devinfoPinMissingCode,
                detailDeepLink: MacPackagingConstants.appleSigningDeepLink,
                messageEN: "No verified guild-devinfo pin is configured for this hub.",
                messageZH: "当前中枢尚未配置已验证的 guild-devinfo 固定提交。"
            )
        }

        // Gate 4: App key must match pattern and point to registered app (`guild-hall`).
        let trimmedAppKey = input.devinfoAppKey.trimmingCharacters(in: .whitespacesAndNewlines)
        let appKeyRegex = /^[a-z][a-z0-9-]{2,30}$/
        if trimmedAppKey.wholeMatch(of: appKeyRegex) == nil {
            return MacReleasePrecheckResult(
                allowed: false,
                reasonCode: MacPackagingConstants.devinfoAppUnknownCode,
                detailDeepLink: MacPackagingConstants.appleSigningDeepLink,
                messageEN: "Invalid devinfo.app key '\(trimmedAppKey)' in guild.yaml.",
                messageZH: "guild.yaml 中的 devinfo.app 键 '\(trimmedAppKey)' 无效。"
            )
        }

        // Gate 5: Marketing version and hub build counter must be valid.
        if SemanticVersion(strictSemVer: input.marketingVersion) == nil {
            return MacReleasePrecheckResult(
                allowed: false,
                reasonCode: "invalid_marketing_version",
                detailDeepLink: MacPackagingConstants.appleSigningDeepLink,
                messageEN: "Marketing version '\(input.marketingVersion)' must be SemVer MAJOR.MINOR.PATCH.",
                messageZH: "版本号 '\(input.marketingVersion)' 必须符合 MAJOR.MINOR.PATCH 规范。"
            )
        }
        if input.buildNumber <= 0 {
            return MacReleasePrecheckResult(
                allowed: false,
                reasonCode: "invalid_build_number",
                detailDeepLink: MacPackagingConstants.appleSigningDeepLink,
                messageEN: "Build number \(input.buildNumber) must be a positive integer from the hub counter.",
                messageZH: "构建号 \(input.buildNumber) 必须是来自中枢计数器的正整数。"
            )
        }

        // Gate 6: Sparkle signing key must be a SOPS-encrypted devinfo path under apple/sparkle/.
        let sparklePath = input.sparkleKeyDevinfoPath.trimmingCharacters(in: .whitespacesAndNewlines)
        if !sparklePath.hasPrefix("apple/sparkle/") || !sparklePath.hasSuffix(".sops") || sparklePath.contains("..") {
            return MacReleasePrecheckResult(
                allowed: false,
                reasonCode: "invalid_sparkle_key_path",
                detailDeepLink: MacPackagingConstants.appleSigningDeepLink,
                messageEN: "Sparkle key path '\(sparklePath)' must be an encrypted SOPS file under apple/sparkle/.",
                messageZH: "Sparkle 密钥路径 '\(sparklePath)' 必须是 apple/sparkle/ 下的 SOPS 加密文件。"
            )
        }

        return MacReleasePrecheckResult(
            allowed: true,
            reasonCode: nil,
            detailDeepLink: nil,
            messageEN: "macOS Developer ID release pre-checks passed.",
            messageZH: "macOS Developer ID 发布前置检查已通过。"
        )
    }

    public func validate(_ input: MacReleasePrecheckInput) throws {
        let result = evaluate(input)
        guard result.allowed else {
            throw MacPackagingError.releasePrecheckRejected(
                code: result.reasonCode ?? "precheck_failed",
                message: result.messageEN
            )
        }
    }
}

// MARK: - Sparkle Ed25519 Signature Verification

public enum SparkleSignatureVerifier {
    /// Verifies a Sparkle 2 Ed25519 signature (base64 of 64-byte PureEdDSA signature)
    /// against `data` and a base64-encoded 32-byte raw Ed25519 public key (`SUPublicEDKey`).
    public static func verify(
        data: Data,
        base64Signature: String,
        base64PublicKey: String
    ) throws -> Bool {
        let cleanSig = base64Signature.trimmingCharacters(in: .whitespacesAndNewlines)
        let cleanPub = base64PublicKey.trimmingCharacters(in: .whitespacesAndNewlines)

        guard let sigData = Data(base64Encoded: cleanSig) else {
            throw MacPackagingError.invalidBase64(field: "sparkle:edSignature")
        }
        guard sigData.count == 64 else {
            throw MacPackagingError.invalidEd25519SignatureLength(sigData.count)
        }

        guard let pubData = Data(base64Encoded: cleanPub) else {
            throw MacPackagingError.invalidBase64(field: "SUPublicEDKey")
        }
        guard pubData.count == 32 else {
            throw MacPackagingError.invalidEd25519KeyLength(pubData.count)
        }

        let publicKey = try Curve25519.Signing.PublicKey(rawRepresentation: pubData)
        return publicKey.isValidSignature(sigData, for: data)
    }

    /// Produces a Sparkle 2 base64 Ed25519 signature for `data` (used in tests and tooling).
    public static func sign(data: Data, privateKey: Curve25519.Signing.PrivateKey) throws -> String {
        let signature = try privateKey.signature(for: data)
        return signature.base64EncodedString()
    }

    /// Returns the base64-encoded 32-byte raw public key string suitable for `SUPublicEDKey`.
    public static func publicKeyBase64(for privateKey: Curve25519.Signing.PrivateKey) -> String {
        privateKey.publicKey.rawRepresentation.base64EncodedString()
    }
}

// MARK: - Sparkle Appcast Model & XML Parser

public struct SparkleAppcastItem: Equatable, Sendable {
    public let title: String
    public let publicationDate: String?
    public let buildNumber: Int
    public let shortVersionString: String
    public let minimumSystemVersion: String?
    public let releaseNotesHTML: String?
    public let enclosureURL: URL
    public let enclosureLength: Int64
    public let enclosureType: String
    public let edSignature: String

    public init(
        title: String,
        publicationDate: String?,
        buildNumber: Int,
        shortVersionString: String,
        minimumSystemVersion: String?,
        releaseNotesHTML: String?,
        enclosureURL: URL,
        enclosureLength: Int64,
        enclosureType: String,
        edSignature: String
    ) {
        self.title = title
        self.publicationDate = publicationDate
        self.buildNumber = buildNumber
        self.shortVersionString = shortVersionString
        self.minimumSystemVersion = minimumSystemVersion
        self.releaseNotesHTML = releaseNotesHTML
        self.enclosureURL = enclosureURL
        self.enclosureLength = enclosureLength
        self.enclosureType = enclosureType
        self.edSignature = edSignature
    }

    public func appVersion() throws -> MacAppVersion {
        try MacAppVersion(marketingVersion: shortVersionString, buildNumber: buildNumber)
    }
}

public struct SparkleAppcastFeed: Equatable, Sendable {
    public let title: String
    public let link: URL
    public let description: String
    public let language: String
    public let items: [SparkleAppcastItem]

    public init(
        title: String,
        link: URL,
        description: String,
        language: String,
        items: [SparkleAppcastItem]
    ) {
        self.title = title
        self.link = link
        self.description = description
        self.language = language
        self.items = items
    }
}

public struct SparkleAppcastParser: Sendable {
    public init() {}

    public func parse(_ xmlData: Data) throws -> SparkleAppcastFeed {
        let delegate = SparkleXMLParserDelegate()
        let parser = XMLParser(data: xmlData)
        parser.shouldProcessNamespaces = false
        parser.shouldReportNamespacePrefixes = false
        parser.delegate = delegate

        guard parser.parse() else {
            let reason = delegate.parseError?.localizedDescription
                ?? parser.parserError?.localizedDescription
                ?? "malformed XML"
            throw MacPackagingError.invalidAppcastXML(reason)
        }
        return try delegate.buildFeed()
    }
}

private final class SparkleXMLParserDelegate: NSObject, XMLParserDelegate {
    struct DraftItem {
        var title = ""
        var pubDate = ""
        var buildNumber = ""
        var shortVersion = ""
        var minSystemVersion = ""
        var description = ""
        var enclosureURL = ""
        var enclosureLength = ""
        var enclosureType = ""
        var edSignature = ""
    }

    var channelTitle = ""
    var channelLink = ""
    var channelDescription = ""
    var channelLanguage = "en"
    var items: [DraftItem] = []
    var parseError: Error?

    private var inChannel = false
    private var inItem = false
    private var currentElement = ""
    private var currentText = ""
    private var currentItem: DraftItem?

    func parser(
        _ parser: XMLParser,
        didStartElement elementName: String,
        namespaceURI: String?,
        qualifiedName qName: String?,
        attributes attributeDict: [String: String] = [:]
    ) {
        currentElement = elementName
        currentText = ""

        if elementName == "channel" {
            inChannel = true
        } else if elementName == "item", inChannel {
            inItem = true
            currentItem = DraftItem()
        } else if elementName == "enclosure", inItem, var item = currentItem {
            if let url = attributeDict["url"] { item.enclosureURL = url }
            if let length = attributeDict["length"] { item.enclosureLength = length }
            if let type = attributeDict["type"] { item.enclosureType = type }
            if let sig = attributeDict["sparkle:edSignature"] { item.edSignature = sig }
            if item.buildNumber.isEmpty, let ver = attributeDict["sparkle:version"] {
                item.buildNumber = ver
            }
            if item.shortVersion.isEmpty, let short = attributeDict["sparkle:shortVersionString"] {
                item.shortVersion = short
            }
            currentItem = item
        }
    }

    func parser(_ parser: XMLParser, foundCharacters string: String) {
        currentText += string
    }

    func parser(_ parser: XMLParser, foundCDATA CDATABlock: Data) {
        if let text = String(data: CDATABlock, encoding: .utf8) {
            currentText += text
        }
    }

    func parser(
        _ parser: XMLParser,
        didEndElement elementName: String,
        namespaceURI: String?,
        qualifiedName qName: String?
    ) {
        let trimmed = currentText.trimmingCharacters(in: .whitespacesAndNewlines)

        if inItem, var item = currentItem {
            switch elementName {
            case "title":
                item.title = trimmed
            case "pubDate":
                item.pubDate = trimmed
            case "sparkle:version":
                if !trimmed.isEmpty { item.buildNumber = trimmed }
            case "sparkle:shortVersionString":
                if !trimmed.isEmpty { item.shortVersion = trimmed }
            case "sparkle:minimumSystemVersion":
                item.minSystemVersion = trimmed
            case "description":
                item.description = trimmed
            case "item":
                items.append(item)
                currentItem = nil
                inItem = false
                currentElement = ""
                currentText = ""
                return
            default:
                break
            }
            currentItem = item
        } else if inChannel {
            switch elementName {
            case "title":
                channelTitle = trimmed
            case "link":
                channelLink = trimmed
            case "description":
                channelDescription = trimmed
            case "language":
                if !trimmed.isEmpty { channelLanguage = trimmed }
            case "channel":
                inChannel = false
            default:
                break
            }
        }

        currentElement = ""
        currentText = ""
    }

    func parser(_ parser: XMLParser, parseErrorOccurred parseError: Error) {
        self.parseError = parseError
    }

    func buildFeed() throws -> SparkleAppcastFeed {
        guard !channelTitle.isEmpty else {
            throw MacPackagingError.missingAppcastField("channel.title")
        }
        guard let linkURL = URL(string: channelLink), linkURL.scheme != nil else {
            throw MacPackagingError.missingAppcastField("channel.link")
        }

        var parsedItems: [SparkleAppcastItem] = []
        parsedItems.reserveCapacity(items.count)

        for draft in items {
            guard let buildNumber = Int(draft.buildNumber), buildNumber > 0 else {
                throw MacPackagingError.missingAppcastField("sparkle:version")
            }
            guard SemanticVersion(strictSemVer: draft.shortVersion) != nil else {
                throw MacPackagingError.invalidSemanticVersion(draft.shortVersion)
            }
            guard let enclosureURL = URL(string: draft.enclosureURL), enclosureURL.scheme != nil else {
                throw MacPackagingError.missingAppcastField("enclosure.url")
            }
            guard let length = Int64(draft.enclosureLength), length > 0 else {
                throw MacPackagingError.missingAppcastField("enclosure.length")
            }
            let edSig = draft.edSignature.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !edSig.isEmpty else {
                throw MacPackagingError.missingAppcastField("sparkle:edSignature")
            }
            guard let sigBytes = Data(base64Encoded: edSig), sigBytes.count == 64 else {
                throw MacPackagingError.invalidBase64(field: "sparkle:edSignature")
            }

            parsedItems.append(
                SparkleAppcastItem(
                    title: draft.title.isEmpty ? "Version \(draft.shortVersion) (Build \(buildNumber))" : draft.title,
                    publicationDate: draft.pubDate.isEmpty ? nil : draft.pubDate,
                    buildNumber: buildNumber,
                    shortVersionString: draft.shortVersion,
                    minimumSystemVersion: draft.minSystemVersion.isEmpty ? nil : draft.minSystemVersion,
                    releaseNotesHTML: draft.description.isEmpty ? nil : draft.description,
                    enclosureURL: enclosureURL,
                    enclosureLength: length,
                    enclosureType: draft.enclosureType.isEmpty ? "application/octet-stream" : draft.enclosureType,
                    edSignature: edSig
                )
            )
        }

        return SparkleAppcastFeed(
            title: channelTitle,
            link: linkURL,
            description: channelDescription,
            language: channelLanguage,
            items: parsedItems
        )
    }
}

// MARK: - Sparkle Updater Check (Hub-Only `/updates/mac/appcast.xml`)

public enum SparkleUpdateDecision: Equatable, Sendable {
    case updateAvailable(item: SparkleAppcastItem, from: MacAppVersion, to: MacAppVersion)
    case upToDate(installed: MacAppVersion)
}

public protocol SparkleFeedFetcher: Sendable {
    func fetchAppcast(from url: URL) async throws -> Data
}

public struct URLSessionSparkleFeedFetcher: SparkleFeedFetcher {
    public init() {}

    public func fetchAppcast(from url: URL) async throws -> Data {
        var request = URLRequest(url: url)
        request.httpMethod = "GET"
        request.setValue("application/rss+xml, application/xml, text/xml", forHTTPHeaderField: "Accept")
        let (data, response) = try await URLSession.shared.data(for: request)
        guard let http = response as? HTTPURLResponse, (200 ..< 300).contains(http.statusCode) else {
            let status = (response as? HTTPURLResponse)?.statusCode ?? -1
            throw MacPackagingError.invalidAppcastXML("HTTP status \(status) from \(url.absoluteString)")
        }
        return data
    }
}

public struct MacUpdateChecker: Sendable {
    private let parser: SparkleAppcastParser

    public init(parser: SparkleAppcastParser = SparkleAppcastParser()) {
        self.parser = parser
    }

    /// Resolves `<hubBaseURL>/updates/mac/appcast.xml` enforcing HTTPS on tailnet hosts
    /// (allowing HTTP only for local loopback test hubs).
    public func appcastURL(forHubBaseURL hubBaseURL: URL) throws -> URL {
        guard let host = hubBaseURL.host?.lowercased(), !host.isEmpty else {
            throw MacPackagingError.invalidHubURL(hubBaseURL.absoluteString)
        }
        let scheme = (hubBaseURL.scheme ?? "").lowercased()
        let isLoopback = host == "127.0.0.1" || host == "localhost" || host == "::1"
        guard scheme == "https" || (scheme == "http" && isLoopback) else {
            throw MacPackagingError.invalidHubURL(hubBaseURL.absoluteString)
        }
        guard var components = URLComponents(url: hubBaseURL, resolvingAgainstBaseURL: false) else {
            throw MacPackagingError.invalidHubURL(hubBaseURL.absoluteString)
        }
        components.path = MacPackagingConstants.appcastFeedPath
        components.query = nil
        components.fragment = nil
        guard let url = components.url else {
            throw MacPackagingError.invalidHubURL(hubBaseURL.absoluteString)
        }
        return url
    }

    /// Evaluates whether an appcast XML payload offers a compatible newer build over `installed`.
    /// When `expectedHubHost` is supplied, every candidate enclosure URL must reside on that exact
    /// hub host (enforcing DP §0.2 item 1 & §7.11 item 5: client traffic goes ONLY to guildd).
    public func checkForUpdate(
        installed: MacAppVersion,
        currentMacOSVersion: SemanticVersion? = nil,
        feedXML: Data,
        expectedHubHost: String? = nil
    ) throws -> SparkleUpdateDecision {
        let feed = try parser.parse(feedXML)

        var bestItem: SparkleAppcastItem?
        var bestVersion: MacAppVersion?

        for item in feed.items {
            if let expectedHost = expectedHubHost?.lowercased(), !expectedHost.isEmpty {
                let actualHost = (item.enclosureURL.host ?? "").lowercased()
                guard actualHost == expectedHost else {
                    throw MacPackagingError.offHubUpdateURL(expectedHost: expectedHost, actualHost: actualHost)
                }
            }

            if let osVersion = currentMacOSVersion,
               let minStr = item.minimumSystemVersion,
               let minOS = SemanticVersion.parseOSVersion(minStr),
               osVersion < minOS
            {
                continue
            }

            let candidateVersion = try item.appVersion()
            if candidateVersion > installed {
                if let currentBest = bestVersion {
                    if candidateVersion > currentBest {
                        bestVersion = candidateVersion
                        bestItem = item
                    }
                } else {
                    bestVersion = candidateVersion
                    bestItem = item
                }
            }
        }

        if let item = bestItem, let target = bestVersion {
            return .updateAvailable(item: item, from: installed, to: target)
        }
        return .upToDate(installed: installed)
    }

    public func checkForUpdate(
        installed: MacAppVersion,
        currentMacOSVersion: SemanticVersion? = nil,
        hubBaseURL: URL,
        fetcher: any SparkleFeedFetcher = URLSessionSparkleFeedFetcher()
    ) async throws -> SparkleUpdateDecision {
        let feedURL = try appcastURL(forHubBaseURL: hubBaseURL)
        let xmlData = try await fetcher.fetchAppcast(from: feedURL)
        return try checkForUpdate(
            installed: installed,
            currentMacOSVersion: currentMacOSVersion,
            feedXML: xmlData,
            expectedHubHost: hubBaseURL.host
        )
    }

    /// Verifies a downloaded DMG matches the appcast item's byte length and Ed25519 signature.
    public func verifyDownloadedUpdate(
        dmgData: Data,
        item: SparkleAppcastItem,
        publicKeyBase64: String
    ) throws {
        let actualLength = Int64(dmgData.count)
        guard actualLength == item.enclosureLength else {
            throw MacPackagingError.enclosureLengthMismatch(
                expected: item.enclosureLength,
                actual: actualLength
            )
        }
        let valid = try SparkleSignatureVerifier.verify(
            data: dmgData,
            base64Signature: item.edSignature,
            base64PublicKey: publicKeyBase64
        )
        guard valid else {
            throw MacPackagingError.signatureVerificationFailed
        }
    }
}

// MARK: - Packaging Manifest & Secret-Hygiene Inspection

public struct MacInfoPlistSummary: Equatable, Sendable {
    public let bundleIdentifier: String
    public let shortVersionString: String
    public let bundleVersion: String
    public let suFeedURL: String
    public let suPublicEDKey: String
    public let urlSchemes: [String]
    public let localizations: [String]
    public let allowsArbitraryLoads: Bool
}

public struct MacEntitlementsSummary: Equatable, Sendable {
    public let appSandbox: Bool
    public let getTaskAllow: Bool
    public let allowJIT: Bool
    public let allowUnsignedExecutableMemory: Bool
    public let allowDyldEnvironmentVariables: Bool
    public let disableLibraryValidation: Bool
    public let disableExecutablePageProtection: Bool
    public let networkClient: Bool
    public let networkServer: Bool
    public let keychainAccessGroups: [String]
    public let forbiddenPrivacyEntitlements: [String]

    /// True when Hardened Runtime has zero dangerous code-signing relaxations and debugging disabled.
    public var isHardenedRuntimeStrict: Bool {
        !getTaskAllow
            && !allowJIT
            && !allowUnsignedExecutableMemory
            && !allowDyldEnvironmentVariables
            && !disableLibraryValidation
            && !disableExecutablePageProtection
            && networkClient
            && !networkServer
            && !keychainAccessGroups.isEmpty
            && forbiddenPrivacyEntitlements.isEmpty
    }
}

public struct MacExportOptionsSummary: Equatable, Sendable {
    public let method: String
    public let signingStyle: String
    public let signingCertificate: String
    public let teamID: String
    public let stripSwiftSymbols: Bool
    public let manageAppVersionAndBuildNumber: Bool
}

public struct GuildYAMLMacSummary: Equatable, Sendable {
    public let schema: Int
    public let devinfoApp: String
    public let macOSScheme: String
    public let macOSWorkspace: String
    public let macOSConfiguration: String
    public let macOSNotarize: Bool
    public let protectedBranches: [String]
    public let releaseTags: [String]
    public let releaseChecklist: String
}

public enum MacPlistInspector {
    private static let forbiddenPrivacyKeys: [String] = [
        "com.apple.security.device.camera",
        "com.apple.security.device.audio-input",
        "com.apple.security.device.microphone",
        "com.apple.security.personal-information.location",
        "com.apple.developer.associated-domains",
    ]

    public static func inspectInfoPlist(data: Data) throws -> MacInfoPlistSummary {
        guard let dict = try PropertyListSerialization.propertyList(
            from: data,
            options: [],
            format: nil
        ) as? [String: Any] else {
            throw MacPackagingError.invalidManifest("Info.plist root must be a dictionary")
        }

        let bundleID = dict["CFBundleIdentifier"] as? String ?? ""
        let shortVer = dict["CFBundleShortVersionString"] as? String ?? ""
        let bundleVer = dict["CFBundleVersion"] as? String ?? ""
        let feedURL = dict["SUFeedURL"] as? String ?? ""
        let pubKey = dict["SUPublicEDKey"] as? String ?? ""
        let localizations = dict["CFBundleLocalizations"] as? [String] ?? []

        var schemes: [String] = []
        if let urlTypes = dict["CFBundleURLTypes"] as? [[String: Any]] {
            for entry in urlTypes {
                if let list = entry["CFBundleURLSchemes"] as? [String] {
                    schemes.append(contentsOf: list)
                }
            }
        }

        let ats = dict["NSAppTransportSecurity"] as? [String: Any]
        let allowsArbitraryLoads = ats?["NSAllowsArbitraryLoads"] as? Bool ?? false

        return MacInfoPlistSummary(
            bundleIdentifier: bundleID,
            shortVersionString: shortVer,
            bundleVersion: bundleVer,
            suFeedURL: feedURL,
            suPublicEDKey: pubKey,
            urlSchemes: schemes,
            localizations: localizations,
            allowsArbitraryLoads: allowsArbitraryLoads
        )
    }

    public static func inspectEntitlements(data: Data) throws -> MacEntitlementsSummary {
        guard let dict = try PropertyListSerialization.propertyList(
            from: data,
            options: [],
            format: nil
        ) as? [String: Any] else {
            throw MacPackagingError.invalidManifest("Entitlements plist root must be a dictionary")
        }

        let forbiddenPresent = forbiddenPrivacyKeys.filter { dict[$0] != nil }

        return MacEntitlementsSummary(
            appSandbox: dict["com.apple.security.app-sandbox"] as? Bool ?? false,
            getTaskAllow: dict["com.apple.security.get-task-allow"] as? Bool ?? false,
            allowJIT: dict["com.apple.security.cs.allow-jit"] as? Bool ?? false,
            allowUnsignedExecutableMemory: dict["com.apple.security.cs.allow-unsigned-executable-memory"] as? Bool ?? false,
            allowDyldEnvironmentVariables: dict["com.apple.security.cs.allow-dyld-environment-variables"] as? Bool ?? false,
            disableLibraryValidation: dict["com.apple.security.cs.disable-library-validation"] as? Bool ?? false,
            disableExecutablePageProtection: dict["com.apple.security.cs.disable-executable-page-protection"] as? Bool ?? false,
            networkClient: dict["com.apple.security.network.client"] as? Bool ?? false,
            networkServer: dict["com.apple.security.network.server"] as? Bool ?? false,
            keychainAccessGroups: dict["keychain-access-groups"] as? [String] ?? [],
            forbiddenPrivacyEntitlements: forbiddenPresent
        )
    }

    public static func inspectExportOptions(data: Data) throws -> MacExportOptionsSummary {
        guard let dict = try PropertyListSerialization.propertyList(
            from: data,
            options: [],
            format: nil
        ) as? [String: Any] else {
            throw MacPackagingError.invalidManifest("ExportOptions.plist root must be a dictionary")
        }

        return MacExportOptionsSummary(
            method: dict["method"] as? String ?? "",
            signingStyle: dict["signingStyle"] as? String ?? "",
            signingCertificate: dict["signingCertificate"] as? String ?? "",
            teamID: dict["teamID"] as? String ?? "",
            stripSwiftSymbols: dict["stripSwiftSymbols"] as? Bool ?? false,
            manageAppVersionAndBuildNumber: dict["manageAppVersionAndBuildNumber"] as? Bool ?? true
        )
    }

    /// Scans text of tracked packaging files for accidentally embedded private keys or secrets.
    public static func scanForForbiddenSecrets(in content: String) -> [String] {
        var findings: [String] = []
        if content.contains("-----BEGIN ") && content.contains("PRIVATE KEY-----") {
            findings.append("embedded PEM private key header")
        }
        if content.contains("AGE-SECRET-KEY-1") {
            findings.append("embedded age secret key")
        }
        // Check if SUPublicEDKey holds a raw 44-char base64 key instead of a placeholder variable.
        let supubRegex = /<key>SUPublicEDKey<\/key>\s*<string>([^<]+)<\/string>/
        if let match = content.firstMatch(of: supubRegex) {
            let value = String(match.1).trimmingCharacters(in: .whitespacesAndNewlines)
            if !value.contains("$("), let decoded = Data(base64Encoded: value), decoded.count == 32 {
                findings.append("hardcoded Sparkle Ed25519 key in Info.plist")
            }
        }
        // Check if ExportOptions.plist teamID holds a literal 10-char Apple Team ID.
        let teamRegex = /<key>teamID<\/key>\s*<string>([^<]+)<\/string>/
        if let match = content.firstMatch(of: teamRegex) {
            let value = String(match.1).trimmingCharacters(in: .whitespacesAndNewlines)
            let literalTeamID = /^[A-Z0-9]{10}$/
            if value.wholeMatch(of: literalTeamID) != nil {
                findings.append("hardcoded Apple Team ID '\(value)' in ExportOptions.plist")
            }
        }
        return findings
    }
}

public enum GuildYAMLInspector {
    /// Inspects repository-root `guild.yaml` for required WP-147 fields matching `backend/internal/git/guildyaml.go`.
    public static func inspect(yamlText: String) throws -> GuildYAMLMacSummary {
        var schema: Int?
        var devinfoApp = ""
        var macOSScheme = ""
        var macOSWorkspace = ""
        var macOSConfiguration = ""
        var macOSNotarize = false
        var protectedBranches: [String] = []
        var releaseTags: [String] = []
        var releaseChecklist = ""

        var topSection = ""
        var subSection = ""

        for rawLine in yamlText.components(separatedBy: .newlines) {
            let noComment = stripYAMLComment(rawLine)
            let trimmed = noComment.trimmingCharacters(in: .whitespaces)
            if trimmed.isEmpty { continue }

            let indent = rawLine.prefix(while: { $0 == " " }).count

            if indent == 0 {
                subSection = ""
                if let (k, v) = splitKeyValue(trimmed) {
                    topSection = k
                    if k == "schema", let n = Int(v) {
                        schema = n
                    }
                }
            } else if indent == 2 {
                if let (k, v) = splitKeyValue(trimmed) {
                    subSection = k
                    if topSection == "devinfo", k == "app" {
                        devinfoApp = unquote(v)
                    } else if topSection == "release", k == "checklist" {
                        releaseChecklist = unquote(v)
                    } else if topSection == "signing", k == "protected_branches", !v.isEmpty {
                        protectedBranches.append(contentsOf: parseInlineList(v))
                    } else if topSection == "signing", k == "release_tags", !v.isEmpty {
                        releaseTags.append(contentsOf: parseInlineList(v))
                    }
                }
            } else if indent >= 4 {
                if trimmed.hasPrefix("- ") {
                    let val = unquote(String(trimmed.dropFirst(2)).trimmingCharacters(in: .whitespaces))
                    if topSection == "signing", subSection == "protected_branches" {
                        protectedBranches.append(val)
                    } else if topSection == "signing", subSection == "release_tags" {
                        releaseTags.append(val)
                    }
                } else if topSection == "signing", subSection == "macos", let (k, v) = splitKeyValue(trimmed) {
                    switch k {
                    case "scheme": macOSScheme = unquote(v)
                    case "workspace": macOSWorkspace = unquote(v)
                    case "configuration": macOSConfiguration = unquote(v)
                    case "notarize": macOSNotarize = unquote(v).lowercased() == "true"
                    default: break
                    }
                }
            }
        }

        guard let parsedSchema = schema, parsedSchema == 1 else {
            throw MacPackagingError.invalidManifest("guild.yaml must declare schema: 1")
        }
        guard !devinfoApp.isEmpty else {
            throw MacPackagingError.invalidManifest("guild.yaml must declare devinfo.app")
        }

        return GuildYAMLMacSummary(
            schema: parsedSchema,
            devinfoApp: devinfoApp,
            macOSScheme: macOSScheme,
            macOSWorkspace: macOSWorkspace,
            macOSConfiguration: macOSConfiguration,
            macOSNotarize: macOSNotarize,
            protectedBranches: protectedBranches,
            releaseTags: releaseTags,
            releaseChecklist: releaseChecklist
        )
    }

    private static func stripYAMLComment(_ line: String) -> String {
        var inSingle = false
        var inDouble = false
        var result = ""
        for ch in line {
            if ch == "'", !inDouble { inSingle.toggle() }
            else if ch == "\"", !inSingle { inDouble.toggle() }
            else if ch == "#", !inSingle, !inDouble { break }
            result.append(ch)
        }
        return result
    }

    private static func splitKeyValue(_ line: String) -> (String, String)? {
        guard let idx = line.firstIndex(of: ":") else { return nil }
        let key = String(line[..<idx]).trimmingCharacters(in: .whitespaces)
        let val = String(line[line.index(after: idx)...]).trimmingCharacters(in: .whitespaces)
        guard !key.isEmpty else { return nil }
        return (key, val)
    }

    private static func unquote(_ value: String) -> String {
        let s = value.trimmingCharacters(in: .whitespaces)
        if (s.hasPrefix("\"") && s.hasSuffix("\"")) || (s.hasPrefix("'") && s.hasSuffix("'")), s.count >= 2 {
            return String(s.dropFirst().dropLast())
        }
        return s
    }

    private static func parseInlineList(_ raw: String) -> [String] {
        let trimmed = raw.trimmingCharacters(in: .whitespaces)
        guard trimmed.hasPrefix("["), trimmed.hasSuffix("]") else {
            return [unquote(trimmed)]
        }
        let inner = String(trimmed.dropFirst().dropLast())
        return inner.split(separator: ",").map { unquote(String($0)) }.filter { !$0.isEmpty }
    }
}
