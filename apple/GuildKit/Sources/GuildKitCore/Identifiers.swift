// GuildKitCore — Prefixed ULID, UUIDv7 idempotency keys, and stream topic helpers.
// Spec: Dev Plan §2.3, §2.4; Master Plan Part 20 C1; ADR 0010, ADR 0055.

import Foundation

/// Prefixed text ULID generator (`mem_`, `thr_`, `job_`, `dev_`, etc.).
public enum GuildULID {
    private static let alphabet: [UInt8] = Array("0123456789ABCDEFGHJKMNPQRSTVWXYZ".utf8)

    public static func generate(prefix: String = "", timestampMs: Int64? = nil) -> String {
        let ms = UInt64(max(0, timestampMs ?? Int64(Date().timeIntervalSince1970 * 1000)))
        var bytes = [UInt8](repeating: 0, count: 16)
        // 48-bit big-endian Unix timestamp in milliseconds
        bytes[0] = UInt8((ms >> 40) & 0xFF)
        bytes[1] = UInt8((ms >> 32) & 0xFF)
        bytes[2] = UInt8((ms >> 24) & 0xFF)
        bytes[3] = UInt8((ms >> 16) & 0xFF)
        bytes[4] = UInt8((ms >> 8) & 0xFF)
        bytes[5] = UInt8(ms & 0xFF)
        // 80-bit cryptographic randomness
        var rng = SystemRandomNumberGenerator()
        for i in 6..<16 {
            bytes[i] = UInt8.random(in: 0...255, using: &rng)
        }
        return prefix + encodeBase32(bytes)
    }

    private static func encodeBase32(_ b: [UInt8]) -> String {
        var chars = [UInt8](repeating: 0, count: 26)
        // 10-char timestamp (48 bits)
        chars[0] = alphabet[Int((b[0] & 0xE0) >> 5)]
        chars[1] = alphabet[Int(b[0] & 0x1F)]
        chars[2] = alphabet[Int((b[1] & 0xF8) >> 3)]
        chars[3] = alphabet[Int(((b[1] & 0x07) << 2) | ((b[2] & 0xC0) >> 6))]
        chars[4] = alphabet[Int((b[2] & 0x3E) >> 1)]
        chars[5] = alphabet[Int(((b[2] & 0x01) << 4) | ((b[3] & 0xF0) >> 4))]
        chars[6] = alphabet[Int(((b[3] & 0x0F) << 1) | ((b[4] & 0x80) >> 7))]
        chars[7] = alphabet[Int((b[4] & 0x7C) >> 2)]
        chars[8] = alphabet[Int(((b[4] & 0x03) << 3) | ((b[5] & 0xE0) >> 5))]
        chars[9] = alphabet[Int(b[5] & 0x1F)]

        // 16-char randomness (80 bits)
        chars[10] = alphabet[Int((b[6] & 0xF8) >> 3)]
        chars[11] = alphabet[Int(((b[6] & 0x07) << 2) | ((b[7] & 0xC0) >> 6))]
        chars[12] = alphabet[Int((b[7] & 0x3E) >> 1)]
        chars[13] = alphabet[Int(((b[7] & 0x01) << 4) | ((b[8] & 0xF0) >> 4))]
        chars[14] = alphabet[Int(((b[8] & 0x0F) << 1) | ((b[9] & 0x80) >> 7))]
        chars[15] = alphabet[Int((b[9] & 0x7C) >> 2)]
        chars[16] = alphabet[Int(((b[9] & 0x03) << 3) | ((b[10] & 0xE0) >> 5))]
        chars[17] = alphabet[Int(b[10] & 0x1F)]
        chars[18] = alphabet[Int((b[11] & 0xF8) >> 3)]
        chars[19] = alphabet[Int(((b[11] & 0x07) << 2) | ((b[12] & 0xC0) >> 6))]
        chars[20] = alphabet[Int((b[12] & 0x3E) >> 1)]
        chars[21] = alphabet[Int(((b[12] & 0x01) << 4) | ((b[13] & 0xF0) >> 4))]
        chars[22] = alphabet[Int(((b[13] & 0x0F) << 1) | ((b[14] & 0x80) >> 7))]
        chars[23] = alphabet[Int((b[14] & 0x7C) >> 2)]
        chars[24] = alphabet[Int(((b[14] & 0x03) << 3) | ((b[15] & 0xE0) >> 5))]
        chars[25] = alphabet[Int(b[15] & 0x1F)]

        return String(decoding: chars, as: UTF8.self)
    }
}

/// RFC 9562 UUIDv7 generator for mutation `idempotency_key` and `client_msg_id` (Dev Plan §2.3).
public enum GuildUUIDv7 {
    public static func generate(timestampMs: Int64? = nil) -> String {
        let ms = UInt64(max(0, timestampMs ?? Int64(Date().timeIntervalSince1970 * 1000)))
        var bytes = [UInt8](repeating: 0, count: 16)
        bytes[0] = UInt8((ms >> 40) & 0xFF)
        bytes[1] = UInt8((ms >> 32) & 0xFF)
        bytes[2] = UInt8((ms >> 24) & 0xFF)
        bytes[3] = UInt8((ms >> 16) & 0xFF)
        bytes[4] = UInt8((ms >> 8) & 0xFF)
        bytes[5] = UInt8(ms & 0xFF)
        var rng = SystemRandomNumberGenerator()
        for i in 6..<16 {
            bytes[i] = UInt8.random(in: 0...255, using: &rng)
        }
        // Version 7 (0111xxxx) and RFC 4122/9562 variant (10xxxxxx)
        bytes[6] = (bytes[6] & 0x0F) | 0x70
        bytes[8] = (bytes[8] & 0x3F) | 0x80

        let hex = bytes.map { String(format: "%02x", $0) }.joined()
        let i0 = hex.startIndex
        let i8 = hex.index(i0, offsetBy: 8)
        let i12 = hex.index(i0, offsetBy: 12)
        let i16 = hex.index(i0, offsetBy: 16)
        let i20 = hex.index(i0, offsetBy: 20)
        return "\(hex[i0..<i8])-\(hex[i8..<i12])-\(hex[i12..<i16])-\(hex[i16..<i20])-\(hex[i20...])"
    }
}

/// Stream topic kinds matching `contracts/conformance/schema.json` and ADR 0055.
public enum TopicKind: String, Codable, CaseIterable, Sendable, Hashable {
    case thread
    case project
    case me
    case buildq
    case job
    case hub
    case team
    case wall
    case signing

    public static func of(_ topic: String) -> TopicKind? {
        if topic.hasPrefix("thread:") && topic.count > "thread:".count {
            return .thread
        }
        if topic.hasPrefix("project:") && topic.count > "project:".count {
            return .project
        }
        if topic.hasPrefix("job:") && topic.count > "job:".count {
            return .job
        }
        switch topic {
        case "me": return .me
        case "buildq": return .buildq
        case "hub": return .hub
        case "team": return .team
        case "wall": return .wall
        case "signing": return .signing
        default: return nil
        }
    }
}

/// Typed builders for canonical wire topic strings (Dev Plan §2.4).
public enum StreamTopic {
    public static let me = "me"
    public static let buildq = "buildq"
    public static let hub = "hub"
    public static let team = "team"
    public static let wall = "wall"
    public static let signing = "signing"

    public static func thread(_ id: String) -> String { "thread:\(id)" }
    public static func project(_ id: String) -> String { "project:\(id)" }
    public static func job(_ id: String) -> String { "job:\(id)" }
}
