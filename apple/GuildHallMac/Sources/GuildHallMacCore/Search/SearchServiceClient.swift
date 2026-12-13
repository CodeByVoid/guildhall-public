// GuildHallMacCore — Injectable Search & Command Palette RPC service protocol, live Connect RPC
// adapter, and deterministic FakeSearchServiceClient for WP-144 (P16 Search & ⌘K Command Palette).
// Spec: Dev Plan §2.3, §7.4, §14.1, §22 WP-144; Master Plan D2 (never another member's private thread).

import Foundation
import GuildKitCore
import GuildKitNet

// MARK: - Search Records

public struct SearchHitRecord: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let kind: String // "thread", "message", "project", "backlog_item", "job", "document", "member", "command"
    public let title: String
    public let snippet: String
    public let projectID: String
    public let threadID: String
    public let messageSeq: Int64?
    public let at: Int64
    public let score: Double
    public let isPrivate: Bool
    public let creatorID: String
    public let deepLink: String

    public init(
        id: String,
        kind: String,
        title: String,
        snippet: String = "",
        projectID: String = "",
        threadID: String = "",
        messageSeq: Int64? = nil,
        at: Int64 = 0,
        score: Double = 1.0,
        isPrivate: Bool = false,
        creatorID: String = "",
        deepLink: String = ""
    ) {
        self.id = id
        self.kind = kind
        self.title = title
        self.snippet = snippet
        self.projectID = projectID
        self.threadID = threadID
        self.messageSeq = messageSeq
        self.at = at
        self.score = score
        self.isPrivate = isPrivate
        self.creatorID = creatorID
        self.deepLink = deepLink
    }

    public static func from(_ proto: Guildhall_V1_SearchHit) -> SearchHitRecord {
        SearchHitRecord(
            id: proto.id,
            kind: proto.kind,
            title: proto.title,
            snippet: proto.snippet,
            projectID: proto.projectID,
            threadID: proto.threadID,
            messageSeq: nil,
            at: proto.at,
            score: proto.score,
            isPrivate: false,
            creatorID: "",
            deepLink: ""
        )
    }
}

public struct PaletteCommandRecord: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let titleKey: String
    public let shortcut: String
    public let link: String

    public init(id: String, titleKey: String, shortcut: String = "", link: String = "") {
        self.id = id
        self.titleKey = titleKey
        self.shortcut = shortcut
        self.link = link
    }

    public static func from(_ proto: Guildhall_V1_PaletteCommand) -> PaletteCommandRecord {
        PaletteCommandRecord(
            id: proto.id,
            titleKey: proto.titleKey,
            shortcut: proto.shortcut,
            link: proto.link
        )
    }
}

// MARK: - Injectable Service Protocol

public protocol SearchServiceClient: Sendable {
    func search(
        query: String,
        scopes: [String],
        projectID: String,
        limit: Int32
    ) async throws -> [SearchHitRecord]
    func listCommands() async throws -> [PaletteCommandRecord]
}

// MARK: - Live Connect RPC Adapter

public actor RPCSearchServiceClient: SearchServiceClient {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func search(
        query: String,
        scopes: [String] = [],
        projectID: String = "",
        limit: Int32 = 30
    ) async throws -> [SearchHitRecord] {
        let resp = try await rpc.search(query: query, scopes: scopes, projectID: projectID, limit: limit)
        return resp.hits.map(SearchHitRecord.from)
    }

    public func listCommands() async throws -> [PaletteCommandRecord] {
        let resp = try await rpc.listPaletteCommands()
        return resp.commands.map(PaletteCommandRecord.from)
    }
}

// MARK: - Deterministic Fake Search Service (WP-144 Acceptance Tests)

public actor FakeSearchServiceClient: SearchServiceClient {
    public private(set) var hits: [SearchHitRecord] = []
    public private(set) var commands: [PaletteCommandRecord] = []
    public private(set) var searchCalls: [(query: String, scopes: [String], projectID: String)] = []

    public init(hits: [SearchHitRecord] = [], commands: [PaletteCommandRecord] = []) {
        self.hits = hits
        self.commands = commands
    }

    public func seedHits(_ list: [SearchHitRecord]) {
        hits = list
    }

    public func seedCommands(_ list: [PaletteCommandRecord]) {
        commands = list
    }

    public func search(
        query: String,
        scopes: [String],
        projectID: String,
        limit: Int32
    ) async throws -> [SearchHitRecord] {
        searchCalls.append((query, scopes, projectID))
        let trimmed = query.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let scopeSet = Set(scopes)
        var matched = hits.filter { hit in
            if !scopeSet.isEmpty && !scopeSet.contains(hit.kind) {
                return false
            }
            if !projectID.isEmpty && hit.projectID != projectID {
                return false
            }
            guard !trimmed.isEmpty else { return true }
            let hay = "\(hit.title) \(hit.snippet) \(hit.id) \(hit.kind)".lowercased()
            return hay.contains(trimmed)
        }
        matched.sort { $0.score > $1.score }
        if limit > 0 && matched.count > Int(limit) {
            matched = Array(matched.prefix(Int(limit)))
        }
        return matched
    }

    public func listCommands() async throws -> [PaletteCommandRecord] {
        commands
    }
}
