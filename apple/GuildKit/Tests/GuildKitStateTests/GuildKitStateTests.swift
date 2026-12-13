// GuildKitStateTests — Conformance suite replaying ALL contracts/conformance/*.json fixtures.
// Spec: Dev Plan §18.1, WP-025 step 2; ADR 0055.

import Foundation
import GuildKitCore
@testable import GuildKitState
import Testing

/// Exact JSON AST used to assert strict structural equality (including explicit `null` keys).
private enum JSONValue: Equatable, CustomStringConvertible {
    case null
    case bool(Bool)
    case int(Int64)
    case double(Double)
    case string(String)
    case array([JSONValue])
    case object([String: JSONValue])

    static func parse(_ data: Data) throws -> JSONValue {
        let raw = try JSONSerialization.jsonObject(with: data, options: [.fragmentsAllowed])
        return try fromFoundation(raw)
    }

    private static func fromFoundation(_ obj: Any) throws -> JSONValue {
        switch obj {
        case is NSNull:
            return .null
        case let num as NSNumber:
            if CFGetTypeID(num) == CFBooleanGetTypeID() {
                return .bool(num.boolValue)
            }
            let d = num.doubleValue
            if d.rounded(.towardZero) == d,
               d >= Double(Int64.min),
               d < 9_223_372_036_854_775_808.0,
               !CFNumberIsFloatType(num)
            {
                return .int(num.int64Value)
            }
            return .double(d)
        case let str as String:
            return .string(str)
        case let arr as [Any]:
            return .array(try arr.map(fromFoundation))
        case let dict as [String: Any]:
            var out: [String: JSONValue] = [:]
            out.reserveCapacity(dict.count)
            for (k, v) in dict {
                out[k] = try fromFoundation(v)
            }
            return .object(out)
        default:
            throw NSError(domain: "JSONValue", code: 1, userInfo: [NSLocalizedDescriptionKey: "Unsupported JSON type \(type(of: obj))"])
        }
    }

    /// Compares two JSON trees strictly; allows numeric equality between `.int(0)` and `.double(0.0)`
    /// for float fields serialized as integer `0` by Go's `encoding/json`.
    static func diff(got: JSONValue, want: JSONValue, path: String = "$") -> [String] {
        switch (got, want) {
        case (.null, .null):
            return []
        case (.bool(let a), .bool(let b)):
            return a == b ? [] : ["\(path): got \(a), want \(b)"]
        case (.int(let a), .int(let b)):
            return a == b ? [] : ["\(path): got \(a), want \(b)"]
        case (.double(let a), .double(let b)):
            return a == b ? [] : ["\(path): got \(a), want \(b)"]
        case (.double(let a), .int(let b)):
            return a == Double(b) ? [] : ["\(path): got \(a), want \(b)"]
        case (.int(let a), .double(let b)):
            return Double(a) == b ? [] : ["\(path): got \(a), want \(b)"]
        case (.string(let a), .string(let b)):
            return a == b ? [] : ["\(path): got \(String(reflecting: a)), want \(String(reflecting: b))"]
        case (.array(let a), .array(let b)):
            var diffs: [String] = []
            if a.count != b.count {
                diffs.append("\(path): array length got \(a.count), want \(b.count)")
            }
            for i in 0..<min(a.count, b.count) {
                diffs.append(contentsOf: diff(got: a[i], want: b[i], path: "\(path)[\(i)]"))
            }
            return diffs
        case (.object(let a), .object(let b)):
            var diffs: [String] = []
            let allKeys = Set(a.keys).union(b.keys).sorted()
            for k in allKeys {
                let childPath = "\(path).\(k)"
                switch (a[k], b[k]) {
                case (nil, let w?):
                    diffs.append("\(childPath): missing key (want \(w))")
                case (let g?, nil):
                    diffs.append("\(childPath): unexpected extra key (got \(g))")
                case (let g?, let w?):
                    diffs.append(contentsOf: diff(got: g, want: w, path: childPath))
                case (nil, nil):
                    break
                }
            }
            return diffs
        default:
            return ["\(path): type/value mismatch got \(got), want \(want)"]
        }
    }

    var description: String {
        switch self {
        case .null: return "null"
        case .bool(let b): return b ? "true" : "false"
        case .int(let i): return "\(i)"
        case .double(let d): return "\(d)"
        case .string(let s): return String(reflecting: s)
        case .array(let a): return "[\(a.count) items]"
        case .object(let o): return "{\(o.count) keys}"
        }
    }
}

private struct ConformanceFixture: Decodable {
    let schemaVersion: Int
    let protocolVersion: Int
    let name: String
    let description: String
    let topic: String
    let topicKind: TopicKind
    let frames: [ConformanceStep]

    enum CodingKeys: String, CodingKey {
        case schemaVersion = "schema_version"
        case protocolVersion = "protocol_version"
        case name, description, topic
        case topicKind = "topic_kind"
        case frames
    }
}

private struct ConformanceStep: Decodable {
    let step: Int
    let comment: String?
}

@Suite("Conformance Suite (all 14 contracts/conformance/*.json)")
struct ConformanceSuiteTests {
    private static func conformanceDirectory() throws -> URL {
        // #filePath -> .../apple/GuildKit/Tests/GuildKitStateTests/GuildKitStateTests.swift
        var dir = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
        for _ in 0..<8 {
            let candidate = dir.appendingPathComponent("contracts/conformance", isDirectory: true)
            if FileManager.default.fileExists(atPath: candidate.path) {
                return candidate
            }
            dir.deleteLastPathComponent()
        }
        throw NSError(domain: "ConformanceSuite", code: 1, userInfo: [
            NSLocalizedDescriptionKey: "Could not locate contracts/conformance/ above \(#filePath)",
        ])
    }

    private static func fixtureURLs() throws -> [URL] {
        let dir = try conformanceDirectory()
        let contents = try FileManager.default.contentsOfDirectory(
            at: dir,
            includingPropertiesForKeys: nil,
            options: [.skipsHiddenFiles]
        )
        return contents
            .filter { $0.pathExtension == "json" && $0.lastPathComponent != "schema.json" }
            .sorted { $0.lastPathComponent < $1.lastPathComponent }
    }

    @Test("Replays every conformance fixture step-for-step with exact state equality")
    func replayAllConformanceFixtures() throws {
        let urls = try Self.fixtureURLs()
        #expect(urls.count >= 14, "Expected at least 14 conformance fixtures, found \(urls.count)")

        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]

        var totalSteps = 0
        for url in urls {
            let rawData = try Data(contentsOf: url)
            let fixture = try JSONDecoder().decode(ConformanceFixture.self, from: rawData)
            guard let topObj = try JSONSerialization.jsonObject(with: rawData) as? [String: Any],
                  let rawFrames = topObj["frames"] as? [[String: Any]]
            else {
                Issue.record("\(url.lastPathComponent): invalid top-level JSON structure")
                continue
            }
            #expect(rawFrames.count == fixture.frames.count)

            var state = AnyTopicState.initial(kind: fixture.topicKind, topic: fixture.topic)
            for (idx, stepMeta) in fixture.frames.enumerated() {
                #expect(stepMeta.step == idx + 1, "\(fixture.name): step number mismatch")
                let stepDict = rawFrames[idx]
                let frameJSONData = try JSONSerialization.data(withJSONObject: stepDict["frame"] as Any)
                let expectJSONData = try JSONSerialization.data(withJSONObject: stepDict["expect_state"] as Any)

                let serverFrame = try GuildProtoCodec.decodeServerFrame(jsonData: frameJSONData)
                let nextState = state.reducing(serverFrame)

                let actualData = try encoder.encode(nextState)
                let actualJSON = try JSONValue.parse(actualData)
                let expectedJSON = try JSONValue.parse(expectJSONData)

                let diffs = JSONValue.diff(got: actualJSON, want: expectedJSON)
                if !diffs.isEmpty {
                    let preview = diffs.prefix(10).joined(separator: "\n  ")
                    Issue.record("\(fixture.name) step \(stepMeta.step) (\(stepMeta.comment ?? "")): \(diffs.count) diff(s):\n  \(preview)")
                    break
                }
                state = nextState
                totalSteps += 1
            }
        }
        #expect(totalSteps >= 95, "Expected at least 95 conformance steps across 14 fixtures, ran \(totalSteps)")
    }
}

@Suite("GuildKitState Stores & ReducerActor")
struct GuildKitStoreTests {
    @Test("HubStatusStore synthesizes hub_unreachable after 10s down and prioritizes reasons")
    @MainActor
    func hubStatusStorePriorityAndUnreachable() {
        let manual = ManualGuildClock(initialMs: 1_797_120_000_000)
        let offsetClock = ServerOffsetClock(base: manual)
        let store = HubStatusStore(clock: offsetClock)

        // Healthy hub -> indicator hidden.
        #expect(store.effectiveHeaderIndicator().visible == false)

        // Apply degraded hub status (window_active + memory_pressure -> memory_pressure wins).
        var hs = HubState()
        hs.status = HubStatusState(
            degraded: [
                DegradedReasonState(kind: Guildhall_V1_DegradedKind.windowActive.protoEnumName, since: 1_797_119_000_000),
                DegradedReasonState(kind: Guildhall_V1_DegradedKind.memoryPressure.protoEnumName, since: 1_797_119_500_000),
            ],
            affectsMe: [Guildhall_V1_DegradedKind.windowActive.protoEnumName],
            window: WindowStatusState(
                enabled: true,
                effective: true,
                active: false,
                start: "22:00",
                end: "02:00",
                nextStartAt: 1_797_120_000_000 + 20 * 60 * 1_000 // 20 min from now
            )
        )
        store.apply(hs)
        let ind1 = store.effectiveHeaderIndicator()
        #expect(ind1.visible == true)
        #expect(ind1.primaryKind == Guildhall_V1_DegradedKind.memoryPressure.protoEnumName)
        #expect(ind1.extraCount == 1)
        #expect(store.shouldShowWindowBanner() == true)
        #expect(store.windowCountdownSeconds() == 1_200)

        // Disconnect for 5 seconds -> still under 10s threshold.
        store.updateConnectionState(.reconnecting(attempt: 1, disconnectedSinceMs: 1_797_120_000_000))
        manual.advance(byMs: 5_000)
        #expect(store.isUnreachableExceeded() == false)
        #expect(store.effectiveHeaderIndicator().primaryKind == Guildhall_V1_DegradedKind.memoryPressure.protoEnumName)

        // Advance another 6 seconds (11s total) -> hub_unreachable synthesized and wins top priority!
        manual.advance(byMs: 6_000)
        #expect(store.isUnreachableExceeded() == true)
        let ind2 = store.effectiveHeaderIndicator()
        #expect(ind2.primaryKind == Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName)
        #expect(ind2.extraCount == 2)
    }

    @Test("ReducerActor coalesces frames and emits resync request on gap")
    func reducerActorCoalescingAndGap() async {
        let published = PublishedBox()
        let actor = ReducerActor(coalesceIntervalMs: 50) { batch in
            await published.record(batch)
        }

        var snap = Guildhall_V1_Snapshot()
        snap.topic = "thread:thr_1"
        snap.seq = 1
        snap.thread = Guildhall_V1_ThreadSnapshot()
        var f1 = Guildhall_V1_ServerFrame()
        f1.snapshot = snap

        var evGap = Guildhall_V1_Event()
        evGap.topic = "thread:thr_1"
        evGap.seq = 4 // gap!
        evGap.type = "thread.renamed"
        var f2 = Guildhall_V1_ServerFrame()
        f2.event = evGap

        await actor.reduce(frame: f1)
        await actor.reduce(frame: f2)
        await actor.flushNow()

        let batches = await published.batches
        #expect(batches.count == 1)
        #expect(batches[0].resyncRequests.count == 1)
        #expect(batches[0].resyncRequests[0].topic == "thread:thr_1")
        #expect(batches[0].resyncRequests[0].fromSeq == 1)
    }
}

private actor PublishedBox {
    var batches: [ReducerBatchUpdate] = []
    func record(_ b: ReducerBatchUpdate) { batches.append(b) }
}
