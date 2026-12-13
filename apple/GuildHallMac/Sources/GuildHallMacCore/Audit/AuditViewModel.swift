// GuildHallMacCore — ViewModel for P20 Admin · Audit log (WP-145).
// Strictly read-only / immutable (R5: nobody, owner & super_admin included, can disable or delete audit rows).

import Foundation
import GuildKitCore
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation

@Observable
@MainActor
public final class AuditViewModel {
    public let appStore: AppStore
    private let service: any AuditServiceClient

    public var records: [AuditRecordItem] = []
    public var selectedRecord: AuditRecordItem?
    public var chainVerified: Bool = true
    public var mismatchSeq: Int64?

    public var actorFilter: String = ""
    public var actionFilter: String = ""
    public var targetFilter: String = ""
    public var includeSecurityEvents: Bool = false
    public var timeWindowHours: Int? = nil // nil = all time

    public var lastExport: AuditExportResult?
    public private(set) var isLoading: Bool = false
    public private(set) var isExporting: Bool = false
    public var errorMessage: String?

    public init(appStore: AppStore, service: (any AuditServiceClient)? = nil) {
        self.appStore = appStore
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCAuditServiceClient(rpc: rpc)
        } else {
            self.service = FakeAuditServiceClient()
        }
    }

    public var isSuperAdmin: Bool {
        MacMemberRoleSet.from(
            member: appStore.currentMember,
            effectiveRoleNames: appStore.effectiveRoleNames,
            isOwner: appStore.isOwner
        ).isSuperAdmin
    }

    public func chainStatusText(locale: GuildLocale) -> String {
        if chainVerified {
            return MacL10n.string("audit.verify.ok", locale: locale)
        }
        return MacL10n.string("audit.verify.failed", locale: locale, args: [String(mismatchSeq ?? 0)])
    }

    public func query() async {
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }

        let nowMs = appStore.clock.nowMs()
        let fromMs: Int64? = timeWindowHours.map { nowMs - Int64($0) * 3_600_000 }
        let actions = actionFilter
            .split(separator: ",")
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { !$0.isEmpty }

        let filter = AuditQueryFilter(
            fromMs: fromMs,
            toMs: nil,
            actor: actorFilter.trimmingCharacters(in: .whitespacesAndNewlines),
            actions: actions,
            target: targetFilter.trimmingCharacters(in: .whitespacesAndNewlines),
            includeSecurity: isSuperAdmin && includeSecurityEvents
        )
        do {
            let result = try await service.queryAudit(filter)
            self.records = result.records
            self.chainVerified = result.chainVerified
            self.mismatchSeq = result.mismatchSeq
        } catch {
            self.errorMessage = error.localizedDescription
        }
    }

    @discardableResult
    public func export() async -> AuditExportResult? {
        isExporting = true
        errorMessage = nil
        defer { isExporting = false }

        let nowMs = appStore.clock.nowMs()
        let fromMs: Int64? = timeWindowHours.map { nowMs - Int64($0) * 3_600_000 }
        do {
            let exported = try await service.exportAudit(fromMs: fromMs, toMs: nil)
            self.lastExport = exported
            return exported
        } catch {
            self.errorMessage = error.localizedDescription
            return nil
        }
    }
}
