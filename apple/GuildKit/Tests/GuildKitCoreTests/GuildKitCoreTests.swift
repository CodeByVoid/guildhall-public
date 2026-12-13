import Foundation
import Testing
@testable import GuildKitCore
import SwiftProtobuf

@Suite("GuildKitCore")
struct GuildKitCoreTests {
    @Test("All 14 ADR 0013 error reason aliases map to canonical lower_snake reasons")
    func errorReasonAliases() {
        let expected: [(String, ErrorReason)] = [
            ("privacy_notice_required", .privacyAckRequired),
            ("two_person_required", .selfConfirm),
            ("self_approval", .selfConfirm),
            ("transfer_pending", .ownershipTransferPending),
            ("account_deactivated", .memberDeactivated),
            ("check_not_passed", .checkRequired),
            ("last_check_failed", .checkRequired),
            ("provider_not_available", .providerNotImplemented),
            ("windows_provider_not_implemented", .providerNotImplemented),
            ("step_up_required", .reauthRequired),
            ("setting_version_conflict", .versionConflict),
            ("failed_precondition/version_conflict", .versionConflict),
            ("not_release_manager", .releaseManagerRequired),
            ("play_channel_disabled", .channelDisabled),
        ]
        #expect(ErrorReason.aliasToCanonical.count == 14)
        for (alias, canonical) in expected {
            #expect(ErrorReason(rawReason: alias) == canonical)
        }
        #expect(ErrorReason(rawReason: "PROFILE_EXCEEDS_HARDWARE") == .profileExceedsHardware)
        #expect(ErrorReason(rawReason: "policy:no_force_push") == .policy("no_force_push"))
        #expect(ErrorReason(rawReason: "setting_invalid:buildq.exclusive_window") == .settingInvalid("buildq.exclusive_window"))
    }

    @Test("ULID and UUIDv7 formatting")
    func identifiers() {
        let id = GuildULID.generate(prefix: "thr_", timestampMs: 1_797_120_000_000)
        #expect(id.hasPrefix("thr_"))
        #expect(id.count == 30)

        let uuid = GuildUUIDv7.generate(timestampMs: 1_797_120_000_000)
        #expect(uuid.count == 36)
        #expect(uuid.split(separator: "-").map(\.count) == [8, 4, 4, 4, 12])
        #expect(Array(uuid)[14] == "7")
    }

    @Test("TopicKind parses all 9 canonical stream topics")
    func topicParsing() {
        #expect(TopicKind.of("thread:thr_1") == .thread)
        #expect(TopicKind.of("project:prj_1") == .project)
        #expect(TopicKind.of("me") == .me)
        #expect(TopicKind.of("buildq") == .buildq)
        #expect(TopicKind.of("job:job_1") == .job)
        #expect(TopicKind.of("hub") == .hub)
        #expect(TopicKind.of("team") == .team)
        #expect(TopicKind.of("wall") == .wall)
        #expect(TopicKind.of("signing") == .signing)
        #expect(TopicKind.of("thread:") == nil)
        #expect(TopicKind.of("unknown") == nil)
    }

    @Test("ServerOffsetClock applies Welcome server_time offset")
    func serverOffsetClock() {
        let manual = ManualGuildClock(initialMs: 1_000_000)
        let offsetClock = ServerOffsetClock(base: manual)
        offsetClock.update(serverTimeMs: 1_005_000)
        #expect(offsetClock.currentOffsetMs == 5_000)
        #expect(offsetClock.nowMs() == 1_005_000)
        manual.advance(byMs: 2_500)
        #expect(offsetClock.nowMs() == 1_007_500)
    }

    @Test("SwiftProtobuf enum protoEnumName and unknown-field discard")
    func protoHelpers() throws {
        #expect(Guildhall_V1_ThreadStatus.running.protoEnumName == "THREAD_STATUS_RUNNING")
        #expect(Guildhall_V1_Role.superAdmin.protoEnumName == "ROLE_SUPER_ADMIN")
        #expect(Guildhall_V1_ProfileName.lean.protoEnumName == "PROFILE_NAME_LEAN")

        let json = #"{"event":{"topic":"hub","seq":"1","type":"future.event","unknownFutureField":{"x":1}}}"#
        let frame = try GuildProtoCodec.decodeServerFrame(jsonData: Data(json.utf8))
        guard case .event(let ev) = frame.frame else {
            Issue.record("expected event frame")
            return
        }
        #expect(ev.topic == "hub")
        #expect(ev.seq == 1)
        #expect(ev.type == "future.event")
        #expect(ev.payload == nil)
    }
}
