package com.guildhall.core.data

import com.guildhall.core.data.reducers.BoardProjection
import com.guildhall.core.data.reducers.InboxProjection
import com.guildhall.core.data.reducers.TopicReducers
import com.guildhall.core.model.*
import com.guildhall.v1.*
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.int
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertTrue
import org.junit.Test
import java.io.File

/**
 * Runs ALL 14 deterministic conformance fixtures in `contracts/conformance/` across ALL 9 canonical
 * stream topics (`thread`, `project`, `me`, `buildq`, `job`, `hub`, `team`, `wall`, `signing`).
 *
 * Verifies:
 * - Exact canonical state JSON match after EVERY single frame step (Dev Plan §2.7, §18.1, ADR 0055).
 * - Reducer immutability (prior step state snapshots remain identical after subsequent frames).
 * - Unknown-event forward compatibility (Dev Plan §2.5).
 * - Gap detection & resync recovery.
 * - Derived `InboxProjection` and `BoardProjection`.
 */
class ConformanceSuiteTest {

    private val json = Json { ignoreUnknownKeys = true }

    private fun locateConformanceDir(): File {
        var dir: File? = File(System.getProperty("user.dir") ?: ".").canonicalFile
        while (dir != null) {
            val candidate = File(dir, "contracts/conformance")
            if (candidate.isDirectory) return candidate
            dir = dir.parentFile
        }
        error("Could not locate contracts/conformance directory from ${System.getProperty("user.dir")}")
    }

    @Test
    fun allFourteenConformanceFixturesAcrossAllNineTopicsPassExactStateMatch() {
        val dir = locateConformanceDir()
        val fixtures = dir.listFiles { f ->
            f.isFile && f.name.endsWith(".json") && f.name != "schema.json"
        }?.sortedBy { it.name }.orEmpty()

        assertEquals("Expected exactly 14 conformance fixture files in $dir", 14, fixtures.size)

        val seenKinds = mutableSetOf<TopicKind>()
        var totalSteps = 0

        for (file in fixtures) {
            val root = json.parseToJsonElement(file.readText(Charsets.UTF_8)).jsonObject
            val fixtureName = root["name"]!!.jsonPrimitive.content
            val topic = root["topic"]!!.jsonPrimitive.content
            val topicKindWire = root["topic_kind"]!!.jsonPrimitive.content
            val kind = TopicKind.entries.firstOrNull { it.wireName == topicKindWire }
                ?: error("Unknown topic_kind '$topicKindWire' in ${file.name}")
            seenKinds.add(kind)

            var state: TopicState = TopicReducers.initialState(kind, topic)
            val steps = root["frames"]!!.jsonArray
            assertTrue("Fixture $fixtureName must have at least 1 step", steps.isNotEmpty())

            for (stepEl in steps) {
                val stepObj = stepEl.jsonObject
                val stepNum = stepObj["step"]!!.jsonPrimitive.int
                val comment = stepObj["comment"]?.jsonPrimitive?.content.orEmpty()
                val frameJson = stepObj["frame"]!!.jsonObject
                val expectEl = stepObj["expect_state"]!!

                // Capture canonical JSON of previous state BEFORE reduction to prove immutability.
                val beforeJson = CanonicalJson.encodeTopicState(state)
                val previousStateRef = state

                val frame = ProtoJsonFrameDecoder.decodeServerFrame(frameJson)
                val next = TopicReducers.reduce(state, frame)

                // Prior immutable value must not have been mutated by reducing the next frame.
                assertEquals(
                    "Immutability violated in $fixtureName step $stepNum",
                    beforeJson,
                    CanonicalJson.encodeTopicState(previousStateRef),
                )

                val actualCanonical = CanonicalJson.encodeTopicState(next)
                val expectedCanonical = CanonicalJson.json.encodeToString(
                    JsonElement.serializer(),
                    CanonicalJson.normalize(expectEl),
                )

                if (actualCanonical != expectedCanonical) {
                    val diff = describeJsonDiff(
                        CanonicalJson.json.parseToJsonElement(expectedCanonical),
                        CanonicalJson.json.parseToJsonElement(actualCanonical),
                        path = "$",
                    )
                    throw AssertionError(
                        "Conformance mismatch in ${file.name} ($fixtureName) step $stepNum [$comment]:\n$diff\n" +
                            "EXPECTED: $expectedCanonical\nACTUAL:   $actualCanonical",
                    )
                }
                state = next
                totalSteps++
            }
        }

        // Verify ALL 9 canonical topics are covered by the 14 fixtures.
        assertEquals(TopicKind.entries.toSet(), seenKinds)
        assertTrue("Expected > 50 total conformance steps verified, got $totalSteps", totalSteps > 50)
    }

    @Test
    fun unknownFutureEventIsToleratedWithoutLosingSequenceProgress() {
        val initial = TopicReducers.initialState(TopicKind.THREAD, "thread:thr_unk") as ThreadState
        val snapFrame = ServerFrame.newBuilder()
            .setSnapshot(
                Snapshot.newBuilder()
                    .setTopic("thread:thr_unk")
                    .setSeq(10L)
                    .setThread(
                        ThreadSnapshot.newBuilder()
                            .setThread(
                                com.guildhall.v1.Thread.newBuilder()
                                    .setId("thr_unk")
                                    .setProjectId("prj_1")
                                    .setTitle("Forward compat")
                                    .setStatus(ThreadStatus.THREAD_STATUS_IDLE)
                                    .setVisibility(ThreadVisibility.THREAD_VISIBILITY_SHARED)
                                    .setLastSeq(10L),
                            ),
                    ),
            )
            .build()

        val afterSnap = TopicReducers.reduce(initial, snapFrame) as ThreadState
        assertEquals(10L, afterSnap.lastSeq)
        assertEquals(ReduceOutcome.SNAPSHOT, afterSnap.lastOutcome)

        // Unknown future event decoded from proto3 JSON with an unknown oneof field.
        val futureJson = """
            {
              "event": {
                "topic": "thread:thr_unk",
                "seq": "11",
                "kind": "future.experiment.flagged",
                "futureExperimentFlagged": { "flag": "beta_v9" }
              }
            }
        """.trimIndent()
        val futureFrame = ProtoJsonFrameDecoder.decodeServerFrame(futureJson)
        val afterUnknown = TopicReducers.reduce(afterSnap, futureFrame) as ThreadState
        assertEquals(11L, afterUnknown.lastSeq)
        assertEquals(ReduceOutcome.UNKNOWN_EVENT, afterUnknown.lastOutcome)
        assertFalse(afterUnknown.needsResync)
        assertEquals("Forward compat", afterUnknown.thread?.title)

        // Immutability check
        assertNotEquals(afterSnap.lastSeq, afterUnknown.lastSeq)
        assertEquals(10L, afterSnap.lastSeq)
    }

    @Test
    fun inboxAndBoardProjectionsDeriveFromMeAndProjectStates() {
        val me = MeState(
            unread = 3,
            notifications = listOf(NotificationRecord(id = "ntf_1", titleKey = "notif.mention", state = "NOTIFICATION_STATE_UNREAD")),
            routedAlerts = listOf(AlertRoutedRecord(alertId = "alr_1", escalationLevel = 1)),
            signoffCards = listOf(SignOffRequestRecord(requestId = "sgo_1", appKey = "ios_main")),
        )
        val inbox = InboxProjection.from(me)
        assertEquals(3, inbox.unreadCount)
        assertEquals(1, inbox.notifications.size)
        assertEquals(1, inbox.routedAlerts.size)
        assertEquals(1, inbox.pendingSignoffs.size)

        val project = ProjectState(
            project = ProjectRecord(id = "prj_demo", name = "Demo"),
            backlog = listOf(
                BacklogItemRecord(id = "itm_2", title = "Second", card = BoardCardState(backlogItemId = "itm_2", column = "doing", sortKey = "b")),
                BacklogItemRecord(id = "itm_1", title = "First", card = BoardCardState(backlogItemId = "itm_1", column = "doing", sortKey = "a")),
                BacklogItemRecord(id = "itm_3", title = "Backlog only", card = null),
            ),
        )
        val board = BoardProjection.from(project)
        assertEquals("prj_demo", board.projectId)
        assertEquals(listOf("itm_1", "itm_2"), board.columns["doing"]?.map { it.id })
        assertEquals(setOf("doing"), board.columns.keys)
    }

    private fun describeJsonDiff(expected: JsonElement, actual: JsonElement, path: String): String {
        if (expected == actual) return ""
        return when {
            expected is JsonObject && actual is JsonObject -> {
                val keys = (expected.keys + actual.keys).sorted()
                val diffs = mutableListOf<String>()
                for (k in keys) {
                    val ev = expected[k]
                    val av = actual[k]
                    if (ev == null) {
                        diffs.add("  + extra key $path.$k = $av")
                    } else if (av == null) {
                        diffs.add("  - missing key $path.$k (expected $ev)")
                    } else if (ev != av) {
                        diffs.add(describeJsonDiff(ev, av, "$path.$k"))
                    }
                }
                diffs.joinToString("\n")
            }
            expected is JsonArray && actual is JsonArray -> {
                if (expected.size != actual.size) {
                    "  ~ array length mismatch at $path: expected ${expected.size}, actual ${actual.size}"
                } else {
                    expected.indices.mapNotNull { i ->
                        if (expected[i] != actual[i]) describeJsonDiff(expected[i], actual[i], "$path[$i]") else null
                    }.joinToString("\n")
                }
            }
            else -> "  ~ value mismatch at $path: expected=$expected, actual=$actual"
        }
    }
}
