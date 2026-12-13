// GuildHallMacCore — Service protocol, DTOs, live Connect RPC adapter, and stateful fake for
// P20 Admin · Audit log (WP-145: query, filter, hash-chain verify indicator, and export; strictly immutable).

import Foundation
import GuildKitCore
import GuildKitNet
import GuildKitState

public struct AuditRecordItem: Sendable, Equatable, Identifiable, Hashable {
    public var id: Int64 { seq }
    public let seq: Int64
    public let atMs: Int64
    public let actor: String
    public let action: String
    public let target: String
    public let detailsJSON: String
    public let clientKind: String
    public let deviceID: String
    public let hashHex: String

    public init(
        seq: Int64,
        atMs: Int64,
        actor: String,
        action: String,
        target: String,
        detailsJSON: String = "{}",
        clientKind: String = "macos",
        deviceID: String = "",
        hashHex: String = ""
    ) {
        self.seq = seq
        self.atMs = atMs
        self.actor = actor
        self.action = action
        self.target = target
        self.detailsJSON = detailsJSON
        self.clientKind = clientKind
        self.deviceID = deviceID
        self.hashHex = hashHex
    }

    public static func from(_ r: Guildhall_V1_AuditRecord) -> AuditRecordItem {
        AuditRecordItem(
            seq: r.seq,
            atMs: r.at,
            actor: r.actor,
            action: r.action,
            target: r.target,
            detailsJSON: r.detailsJson,
            clientKind: r.clientKind.protoEnumName,
            deviceID: r.deviceID,
            hashHex: r.hash.map { String(format: "%02x", $0) }.joined()
        )
    }
}

public struct AuditQueryFilter: Sendable, Equatable {
    public var fromMs: Int64?
    public var toMs: Int64?
    public var actor: String
    public var actions: [String]
    public var target: String
    public var includeSecurity: Bool
    public var pageToken: String
    public var pageSize: Int32

    public init(
        fromMs: Int64? = nil,
        toMs: Int64? = nil,
        actor: String = "",
        actions: [String] = [],
        target: String = "",
        includeSecurity: Bool = false,
        pageToken: String = "",
        pageSize: Int32 = 50
    ) {
        self.fromMs = fromMs
        self.toMs = toMs
        self.actor = actor
        self.actions = actions
        self.target = target
        self.includeSecurity = includeSecurity
        self.pageToken = pageToken
        self.pageSize = pageSize
    }
}

public struct AuditQueryResult: Sendable, Equatable {
    public let records: [AuditRecordItem]
    public let nextPageToken: String
    public let chainVerified: Bool
    public let mismatchSeq: Int64?

    public init(
        records: [AuditRecordItem],
        nextPageToken: String = "",
        chainVerified: Bool = true,
        mismatchSeq: Int64? = nil
    ) {
        self.records = records
        self.nextPageToken = nextPageToken
        self.chainVerified = chainVerified
        self.mismatchSeq = mismatchSeq
    }
}

public struct AuditExportResult: Sendable, Equatable {
    public let sha256: String
    public let sizeBytes: Int64
    public let contentType: String
    public let name: String
    public let exportedJSONL: String

    public init(sha256: String, sizeBytes: Int64, contentType: String, name: String, exportedJSONL: String = "") {
        self.sha256 = sha256
        self.sizeBytes = sizeBytes
        self.contentType = contentType
        self.name = name
        self.exportedJSONL = exportedJSONL
    }
}

public protocol AuditServiceClient: Sendable {
    func queryAudit(_ filter: AuditQueryFilter) async throws -> AuditQueryResult
    func exportAudit(fromMs: Int64?, toMs: Int64?) async throws -> AuditExportResult
}

public final class RPCAuditServiceClient: AuditServiceClient, Sendable {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func queryAudit(_ filter: AuditQueryFilter) async throws -> AuditQueryResult {
        var req = Guildhall_V1_QueryAuditRequest()
        if filter.fromMs != nil || filter.toMs != nil {
            var range = Guildhall_V1_TimeRange()
            if let f = filter.fromMs { range.from = f }
            if let t = filter.toMs { range.to = t }
            req.time = range
        }
        req.actor = filter.actor
        req.action = filter.actions
        req.target = filter.target
        req.includeSecurity = filter.includeSecurity
        req.pageToken = filter.pageToken
        req.pageSize = filter.pageSize

        let resp = try await rpc.queryAudit(req)
        let items = resp.records.map(AuditRecordItem.from)
        return AuditQueryResult(
            records: items,
            nextPageToken: resp.nextPageToken,
            chainVerified: resp.chainVerified,
            mismatchSeq: resp.chainVerified ? nil : items.first?.seq
        )
    }

    public func exportAudit(fromMs: Int64?, toMs: Int64?) async throws -> AuditExportResult {
        var range: Guildhall_V1_TimeRange?
        if fromMs != nil || toMs != nil {
            var r = Guildhall_V1_TimeRange()
            if let f = fromMs { r.from = f }
            if let t = toMs { r.to = t }
            range = r
        }
        let resp = try await rpc.exportAudit(time: range)
        let blob = resp.export
        return AuditExportResult(
            sha256: blob.sha256,
            sizeBytes: blob.sizeBytes,
            contentType: blob.contentType,
            name: blob.name.isEmpty ? "audit-export.jsonl" : blob.name
        )
    }
}

public actor FakeAuditServiceClient: AuditServiceClient {
    public private(set) var records: [AuditRecordItem]
    public var chainVerified: Bool
    public var mismatchSeq: Int64?
    public var shouldFail: Bool = false
    public private(set) var exportCount: Int = 0

    public init(
        records: [AuditRecordItem]? = nil,
        chainVerified: Bool = true,
        mismatchSeq: Int64? = nil
    ) {
        self.records = records ?? [
            AuditRecordItem(
                seq: 103,
                atMs: 1_797_120_000_000,
                actor: "mem_lin",
                action: "setting.changed",
                target: "privacy.prompt_retention_days",
                detailsJSON: #"{"old":180,"new":90}"#,
                clientKind: "macos",
                deviceID: "dev_mac_1",
                hashHex: "a3f190c8b21e44"
            ),
            AuditRecordItem(
                seq: 102,
                atMs: 1_797_116_400_000,
                actor: "mem_wei",
                action: "alert.acked",
                target: "alt_crit_1",
                detailsJSON: #"{"note":"Investigating UPS event"}"#,
                clientKind: "macos",
                deviceID: "dev_mac_2",
                hashHex: "90c8b21e4471ab"
            ),
            AuditRecordItem(
                seq: 101,
                atMs: 1_797_112_800_000,
                actor: "mem_alice",
                action: "privacy.acked",
                target: "privacy_notice:v1",
                detailsJSON: #"{"version":1,"client":"macos"}"#,
                clientKind: "macos",
                deviceID: "dev_mac_3",
                hashHex: "4471ab8920cd12"
            ),
            AuditRecordItem(
                seq: 100,
                atMs: 1_797_109_200_000,
                actor: "mem_wei",
                action: "security.role.granted",
                target: "mem_lin",
                detailsJSON: #"{"role":"admin","scope":"all"}"#,
                clientKind: "macos",
                deviceID: "dev_mac_2",
                hashHex: "8920cd12f0e3a1"
            ),
        ]
        self.chainVerified = chainVerified
        self.mismatchSeq = mismatchSeq
    }

    public func setChainStatus(verified: Bool, mismatchSeq: Int64? = nil) {
        self.chainVerified = verified
        self.mismatchSeq = mismatchSeq
    }

    public func queryAudit(_ filter: AuditQueryFilter) async throws -> AuditQueryResult {
        if shouldFail {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Audit log unavailable")
        }
        let filtered = records.filter { rec in
            if !filter.includeSecurity && rec.action.hasPrefix("security.") {
                return false
            }
            if !filter.actor.isEmpty && !rec.actor.localizedCaseInsensitiveContains(filter.actor) {
                return false
            }
            if !filter.target.isEmpty && !rec.target.localizedCaseInsensitiveContains(filter.target) {
                return false
            }
            if !filter.actions.isEmpty && !filter.actions.contains(where: { rec.action.localizedCaseInsensitiveContains($0) }) {
                return false
            }
            if let from = filter.fromMs, rec.atMs < from { return false }
            if let to = filter.toMs, rec.atMs > to { return false }
            return true
        }
        return AuditQueryResult(
            records: filtered,
            nextPageToken: "",
            chainVerified: chainVerified,
            mismatchSeq: mismatchSeq
        )
    }

    public func exportAudit(fromMs: Int64?, toMs: Int64?) async throws -> AuditExportResult {
        if shouldFail {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Audit export unavailable")
        }
        exportCount += 1
        let matching = records.filter { rec in
            if let from = fromMs, rec.atMs < from { return false }
            if let to = toMs, rec.atMs > to { return false }
            return true
        }
        let lines = matching.map { rec in
            #"{"seq":\#(rec.seq),"at":\#(rec.atMs),"actor":"\#(rec.actor)","action":"\#(rec.action)","target":"\#(rec.target)"}"#
        }.joined(separator: "\n")
        let data = Data(lines.utf8)
        return AuditExportResult(
            sha256: "e3b0c44298fc1c149afbf4c8996fb924",
            sizeBytes: Int64(data.count),
            contentType: "application/x-ndjson",
            name: "audit-export-\(exportCount).jsonl",
            exportedJSONL: lines
        )
    }
}
