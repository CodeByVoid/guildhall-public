// GuildKitDesignTests — Verifies generated Tokens.swift, Icons.swift, and SwiftUI helpers.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI
import Testing

@Suite("GuildKitDesign")
struct GuildKitDesignTests {
    @Test("Generated tokens and 41 icons are accessible")
    func tokensAndIcons() {
        #expect(GuildTokens.gridPx == 4)
        #expect(GuildTokens.Radii.card == 10)
        #expect(GuildTokens.Radii.button == 7)
        #expect(GuildTokens.Radii.tag == 5)
        #expect(GuildTokens.Colors.brandPrimary.lightHex == 0x4F46E5)
        #expect(GuildIcon.allCases.count == 41)
        #expect(GuildIcon.guildMark.usesSFSymbol == false)
        #expect(GuildIcon.home.sfSymbolName == "house")
        _ = GuildIcon.guildMark.swiftUIImage
        _ = GuildIcon.home.swiftUIImage
    }

    @Test("HubStatusChip formats window active using dynamic end time without hardcoded defaults")
    @MainActor
    func hubStatusChipText() {
        let ind = HeaderIndicatorState(
            visible: true,
            primaryKind: Guildhall_V1_DegradedKind.windowActive.protoEnumName,
            extraCount: 1,
            affectsMe: []
        )
        let status = HubStatusState(window: WindowStatusState(enabled: true, effective: true, active: true, start: "22:00", end: "02:00"))
        let chip = HubStatusChip(indicator: ind, status: status, locale: .en)
        #expect(chip.chipText.contains("02:00"))
    }

    @Test("WhatIsRecordedCardView renders dynamic retention days, active time on by default, and zero Q17 banner")
    @MainActor
    func whatIsRecordedCardBilingualAndLiveRetention() {
        let defaultSnap = WhatIsRecordedSnapshot(promptRetentionDays: 180, activeTimeEnabled: true)
        let en180 = WhatIsRecordedCardModel.make(snapshot: defaultSnap, locale: .en)
        let zh180 = WhatIsRecordedCardModel.make(snapshot: defaultSnap, locale: .zhHans)
        #expect(en180.title == "What is recorded / never recorded")
        #expect(zh180.title == "记录哪些内容 / 从不记录哪些内容")
        #expect(en180.allRenderedText.contains("180"))
        #expect(zh180.allRenderedText.contains("180"))
        #expect(!en180.allRenderedText.lowercased().contains("q17"))
        #expect(!zh180.allRenderedText.lowercased().contains("q17"))

        var updatedSnap = defaultSnap
        updatedSnap.promptRetentionDays = 90
        let en90 = WhatIsRecordedCardModel.make(snapshot: updatedSnap, locale: .en)
        #expect(en90.allRenderedText.contains("90"))
        #expect(!en90.allRenderedText.contains("180"))
    }
}
