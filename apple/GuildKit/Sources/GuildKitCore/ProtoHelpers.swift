// GuildKitCore — SwiftProtobuf canonical enum name and JSON decoding helpers.
// Spec: Dev Plan §2.5 (forward-compatible unknown field discarding); ADR 0055.

import Foundation
import os
import SwiftProtobuf

private struct ProtoEnumBox<E: SwiftProtobuf.Enum>: SwiftProtobuf.Message, SwiftProtobuf._MessageImplementationBase, SwiftProtobuf._ProtoNameProviding where E.RawValue == Int {
    static var protoMessageName: String { "_GuildEnumBox" }
    static var _protobuf_nameMap: SwiftProtobuf._NameMap {
        SwiftProtobuf._NameMap(bytecode: "\0\u{1}v\0")
    }
    var value: E = E()
    var unknownFields = SwiftProtobuf.UnknownStorage()

    init() {}
    init(value: E) { self.value = value }

    mutating func decodeMessage<D: SwiftProtobuf.Decoder>(decoder: inout D) throws {
        while let fieldNumber = try decoder.nextFieldNumber() {
            if fieldNumber == 1 {
                try decoder.decodeSingularEnumField(value: &value)
            }
        }
    }

    func traverse<V: SwiftProtobuf.Visitor>(visitor: inout V) throws {
        try visitor.visitSingularEnumField(value: value, fieldNumber: 1)
    }

    static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.value == rhs.value
    }
}

private struct EnumCacheKey: Hashable, Sendable {
    let typeID: ObjectIdentifier
    let rawValue: Int
}

private let protoEnumNameCache = OSAllocatedUnfairLock<[EnumCacheKey: String]>(initialState: [:])

extension SwiftProtobuf.Enum where Self: SwiftProtobuf._ProtoNameProviding, Self.RawValue == Int {
    /// Returns the exact protobuf enum value name (e.g. `THREAD_STATUS_RUNNING`), matching Go `.String()`.
    /// Memoized per `(EnumType, rawValue)` so hot 10,000-event cache hydration avoids repeated TextFormat work.
    public var protoEnumName: String {
        let key = EnumCacheKey(typeID: ObjectIdentifier(Self.self), rawValue: rawValue)
        if let cached = protoEnumNameCache.withLock({ $0[key] }) {
            return cached
        }
        let text = ProtoEnumBox(value: self).textFormatString()
        let resolved: String
        if let colon = text.firstIndex(of: ":") {
            resolved = text[text.index(after: colon)...].trimmingCharacters(in: .whitespacesAndNewlines)
        } else {
            resolved = String(rawValue)
        }
        protoEnumNameCache.withLock { $0[key] = resolved }
        return resolved
    }
}

// Fast-path zero-lock switches for the highest-frequency per-message enums (WP-142 10k hydration).
public extension Guildhall_V1_MessageKind {
    var protoEnumName: String {
        switch self {
        case .unspecified: return "MESSAGE_KIND_UNSPECIFIED"
        case .prompt: return "MESSAGE_KIND_PROMPT"
        case .comment: return "MESSAGE_KIND_COMMENT"
        case .system: return "MESSAGE_KIND_SYSTEM"
        case .agent: return "MESSAGE_KIND_AGENT"
        case .UNRECOGNIZED(let v): return String(v)
        }
    }
}

public extension Guildhall_V1_MessageMode {
    var protoEnumName: String {
        switch self {
        case .unspecified: return "MESSAGE_MODE_UNSPECIFIED"
        case .queue: return "MESSAGE_MODE_QUEUE"
        case .steer: return "MESSAGE_MODE_STEER"
        case .UNRECOGNIZED(let v): return String(v)
        }
    }
}

public extension Guildhall_V1_MessageState {
    var protoEnumName: String {
        switch self {
        case .unspecified: return "MESSAGE_STATE_UNSPECIFIED"
        case .queued: return "MESSAGE_STATE_QUEUED"
        case .inTurn: return "MESSAGE_STATE_IN_TURN"
        case .answered: return "MESSAGE_STATE_ANSWERED"
        case .withdrawn: return "MESSAGE_STATE_WITHDRAWN"
        case .posted: return "MESSAGE_STATE_POSTED"
        case .UNRECOGNIZED(let v): return String(v)
        }
    }
}

public enum GuildProtoCodec {
    /// Forward-compatible proto3 JSON decoding options (Dev Plan §2.5, ADR 0055).
    public static var jsonDecodingOptions: JSONDecodingOptions {
        var opts = JSONDecodingOptions()
        opts.ignoreUnknownFields = true
        return opts
    }

    /// Standard proto3 JSON encoding options.
    public static var jsonEncodingOptions: JSONEncodingOptions {
        JSONEncodingOptions()
    }

    public static func decodeServerFrame(jsonData: Data) throws -> Guildhall_V1_ServerFrame {
        try Guildhall_V1_ServerFrame(jsonUTF8Data: jsonData, options: jsonDecodingOptions)
    }

    public static func decodeServerFrame(binaryData: Data) throws -> Guildhall_V1_ServerFrame {
        try Guildhall_V1_ServerFrame(serializedBytes: binaryData)
    }

    public static func encodeClientFrameBinary(_ frame: Guildhall_V1_ClientFrame) throws -> Data {
        try frame.serializedData()
    }

    public static func encodeClientFrameJSON(_ frame: Guildhall_V1_ClientFrame) throws -> String {
        try frame.jsonString(options: jsonEncodingOptions)
    }
}
