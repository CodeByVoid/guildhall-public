// GuildHallMacCore — ViewModel for P17 Settings (WP-145 + WP-185 + WP-186).
// Manages Appearance, Language, Devices & Sessions, Privacy & Diagnostics (`WhatIsRecordedCardView`,
// crash reporting switch synced with `CrashCaptureService`, My diagnostics with per-row delete and
// confirmed Delete all), and the role-gated V6 Signing link card (`release_manager`/`admin`/`super_admin`).

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation
import SwiftUI

/// Appearance preference for macOS Settings (P17).
public enum AppAppearancePreference: String, CaseIterable, Sendable, Hashable, Codable, Identifiable {
    case system
    case light
    case dark

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .system: return "settings.theme.system"
        case .light: return "settings.theme.light"
        case .dark: return "settings.theme.dark"
        }
    }

    public var colorScheme: ColorScheme? {
        switch self {
        case .system: return nil
        case .light: return .light
        case .dark: return .dark
        }
    }
}

@Observable
@MainActor
public final class SettingsViewModel {
    public let appStore: AppStore
    public let crashCaptureService: CrashCaptureService?
    private let service: any SettingsServiceClient

    public var devices: [SignedInDeviceItem] = []
    public var diagnostics: [MyDiagnosticReportItem] = []
    public var selectedDiagnostic: MyDiagnosticReportItem?
    public var isDeleteAllConfirmationPresented: Bool = false
    public var devicePendingRevoke: SignedInDeviceItem?
    public var signingSummary: SigningCardSummary?
    public var ackedAtMs: Int64?

    public private(set) var isLoading: Bool = false
    public private(set) var isMutating: Bool = false
    public private(set) var errorMessage: String?
    public private(set) var statusBanner: String?

    public init(
        appStore: AppStore,
        service: (any SettingsServiceClient)? = nil,
        crashCaptureService: CrashCaptureService? = nil
    ) {
        self.appStore = appStore
        self.crashCaptureService = crashCaptureService
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCSettingsServiceClient(rpc: rpc)
        } else {
            self.service = FakeSettingsServiceClient(callerMemberID: appStore.currentMember?.id ?? "mem_local")
        }
    }

    public var roleSet: MacMemberRoleSet {
        MacMemberRoleSet.from(
            member: appStore.currentMember,
            effectiveRoleNames: appStore.effectiveRoleNames,
            isOwner: appStore.isOwner
        )
    }

    /// Strict V6 gate (WP-145, R34): ONLY `release_manager`, `admin`, and `super_admin` see the Signing link card!
    public var shouldShowSigningCard: Bool {
        roleSet.canViewSigningCard
    }

    /// Live `WhatIsRecordedSnapshot` dynamically driven by `AppStore` (`promptRetentionDays`, `activeTimeEnabled`,
    /// crash reporting switches, and privacy notice state). Updates instantaneously (< 2 s) on `setting.changed`!
    public var whatIsRecordedSnapshot: WhatIsRecordedSnapshot {
        WhatIsRecordedSnapshot.from(appStore: appStore, ackedAtMs: ackedAtMs)
    }

    public var memberCrashReportsEnabled: Bool {
        appStore.crashReportsMemberEnabled
    }

    public var adminCrashReportsEnabled: Bool {
        appStore.crashReportsAdminEnabled
    }

    public var effectiveCrashReportsEnabled: Bool {
        memberCrashReportsEnabled && adminCrashReportsEnabled
    }

    public var diagnosticsRetentionDays: Int32 {
        appStore.diagnosticsRetentionDays
    }

    public var activeDevices: [SignedInDeviceItem] {
        devices.filter { $0.revokedAtMs == nil }
    }

    /// Confirmation text matching WP-186 step 7 verbatim in both `en` and `zh-Hans`.
    public func deleteAllConfirmationMessage(locale: GuildLocale) -> String {
        MacL10n.string("mac.settings.diag.deleteAllConfirm", locale: locale, args: [String(diagnostics.count)])
    }

    /// Loads devices, live privacy/diagnostics state, caller's diagnostics, and (if authorized) signing card summary.
    public func load() async {
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }

        do {
            let loadedDevices = try await service.listDevices()
            self.devices = loadedDevices
        } catch {
            self.errorMessage = error.localizedDescription
        }

        do {
            let snap = try await service.loadPrivacySnapshot()
            appStore.promptRetentionDays = snap.promptRetentionDays
            appStore.activeTimeEnabled = snap.activeTimeEnabled
            appStore.crashReportsMemberEnabled = snap.memberCrashReportsEnabled
            appStore.crashReportsAdminEnabled = snap.adminCrashReportsEnabled
            appStore.diagnosticsRetentionDays = snap.diagnosticsRetentionDays
            self.ackedAtMs = snap.ackedAtMs
            if let notice = snap.notice {
                var resp = Guildhall_V1_GetPrivacyNoticeResponse()
                resp.notice = notice
                appStore.privacyStore.applyNoticeResponse(resp)
            }
            crashCaptureService?.updatePolicy(
                memberEnabled: snap.memberCrashReportsEnabled,
                adminEnabled: snap.adminCrashReportsEnabled
            )
        } catch {
            if errorMessage == nil { errorMessage = error.localizedDescription }
        }

        do {
            let diagResp = try await service.listMyDiagnostics()
            self.diagnostics = diagResp.reports
            if diagResp.retentionDays > 0 {
                appStore.diagnosticsRetentionDays = diagResp.retentionDays
            }
        } catch {
            if errorMessage == nil { errorMessage = error.localizedDescription }
        }

        if shouldShowSigningCard {
            do {
                self.signingSummary = try await service.loadSigningCardSummary(nowMs: appStore.clock.nowMs())
            } catch {
                // Keep card resilient; show fallback summary if signing service temporarily unavailable.
                self.signingSummary = nil
            }
        } else {
            self.signingSummary = nil
        }
    }

    /// Updates member display language on the hub (`MeService.UpdateProfile`).
    public func saveLanguagePreference(_ locale: GuildLocale) async {
        do {
            try await service.updateLanguage(locale.rawValue)
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    /// Signs out a specific device session (`AuthService.RevokeDevice`).
    public func revokeDevice(deviceID: String) async {
        isMutating = true
        errorMessage = nil
        defer { isMutating = false }
        do {
            let revoked = try await service.revokeDevice(deviceID: deviceID)
            if let idx = devices.firstIndex(where: { $0.id == revoked.id }) {
                devices[idx] = revoked
            }
            devicePendingRevoke = nil
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    /// Toggles `me.crash_reports` (WP-186). No-op when admin master switch is off.
    public func setMyCrashReporting(enabled: Bool) async {
        guard adminCrashReportsEnabled else { return }
        isMutating = true
        errorMessage = nil
        defer { isMutating = false }
        do {
            let result = try await service.setMyCrashReporting(enabled: enabled)
            appStore.crashReportsMemberEnabled = result.enabled
            appStore.crashReportsAdminEnabled = result.adminEnabled
            crashCaptureService?.updatePolicy(
                memberEnabled: result.enabled,
                adminEnabled: result.adminEnabled
            )
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    /// Deletes a single crash report belonging to the signed-in member (`MeService.DeleteMyDiagnostic`).
    public func deleteDiagnostic(id: String) async {
        isMutating = true
        errorMessage = nil
        defer { isMutating = false }
        do {
            try await service.deleteMyDiagnostic(id: id)
            diagnostics.removeAll { $0.id == id }
            if selectedDiagnostic?.id == id {
                selectedDiagnostic = nil
            }
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    /// Deletes all crash reports belonging to the signed-in member (`MeService.DeleteAllMyDiagnostics`).
    @discardableResult
    public func deleteAllDiagnostics() async -> Int32 {
        isMutating = true
        errorMessage = nil
        defer {
            isMutating = false
            isDeleteAllConfirmationPresented = false
        }
        do {
            let deleted = try await service.deleteAllMyDiagnostics()
            diagnostics.removeAll()
            selectedDiagnostic = nil
            return deleted
        } catch {
            errorMessage = error.localizedDescription
            return 0
        }
    }

    /// Localized label for the Windows signing provider shown on the P17 Signing link card.
    public func windowsProviderLabel(locale: GuildLocale) -> String {
        guard let summary = signingSummary else {
            return MacL10n.string("signing.windows.unsigned", locale: locale)
        }
        return MacL10n.string(summary.windowsProviderLabelKey, locale: locale)
    }

    /// Returns all rendered user-visible copy on P17 for bilingual & zero-Q17-banner audit tests.
    public func renderedAuditStrings(locale: GuildLocale) -> [String] {
        var out: [String] = [
            MacL10n.string("page.p17.title", locale: locale),
            MacL10n.string("settings.theme.title", locale: locale),
            MacL10n.string("settings.language.title", locale: locale),
            MacL10n.string("settings.devices.title", locale: locale),
            MacL10n.string("settings.privacy.title", locale: locale),
            WhatIsRecordedCardModel.make(snapshot: whatIsRecordedSnapshot, locale: locale).allRenderedText,
            MacL10n.string("settings.privacy.crashSwitch", locale: locale),
            MacL10n.string("mac.settings.diag.helpLine", locale: locale),
            MacL10n.string("diagnostics.mine.title", locale: locale),
            MacL10n.string("diagnostics.mine.empty", locale: locale),
        ]
        if !adminCrashReportsEnabled {
            out.append(MacL10n.string("mac.settings.diag.adminOff", locale: locale))
        }
        if shouldShowSigningCard {
            out.append(MacL10n.string("settings.signing.cardTitle", locale: locale))
            out.append(MacL10n.string("settings.signing.open", locale: locale))
            out.append(windowsProviderLabel(locale: locale))
        }
        return out
    }
}
