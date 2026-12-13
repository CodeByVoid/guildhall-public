package com.guildhall.core.model

import com.connectrpc.Code
import com.connectrpc.ConnectErrorDetail
import com.connectrpc.ConnectException
import com.guildhall.v1.AckPrivacyNoticeRequest
import com.guildhall.v1.AuthServiceClient
import com.guildhall.v1.ClientKind
import com.guildhall.v1.DiagnosticsServiceClient
import com.guildhall.v1.ErrorDetail
import com.guildhall.v1.GetPrivacyNoticeRequest
import com.guildhall.v1.MeServiceClient
import com.guildhall.v1.SetupServiceClient
import com.guildhall.v1.StartFeishuLoginRequest
import com.guildhall.v1.StreamError
import okio.ByteString.Companion.toByteString
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class ModelContractsTest {
    @Test
    fun wp009GeneratedProtosAndConnectStubsCompileAndRoundTrip() {
        val ack = AckPrivacyNoticeRequest.newBuilder()
            .setIdempotencyKey(GuildUUIDv7.generate(1_797_120_000_000L))
            .setVersion(2)
            .setClient("android 0.1.0 (1)")
            .setDeviceId(GuildULID.generate("dev_", 1_797_120_000_000L))
            .build()
        val parsed = AckPrivacyNoticeRequest.parseFrom(ack.toByteArray())
        assertEquals(2, parsed.version)
        assertEquals("android 0.1.0 (1)", parsed.client)
        assertTrue(parsed.deviceId.startsWith("dev_"))
        assertEquals(30, parsed.deviceId.length)

        val loginReq = StartFeishuLoginRequest.newBuilder()
            .setPlatform(ClientKind.CLIENT_KIND_ANDROID)
            .setDeviceId(parsed.deviceId)
            .build()
        assertEquals(ClientKind.CLIENT_KIND_ANDROID, loginReq.platform)
        assertEquals(GetPrivacyNoticeRequest.getDefaultInstance(), GetPrivacyNoticeRequest.newBuilder().build())

        // Reference generated Connect client classes to prove WP-009 service codegen compiles cleanly.
        assertEquals("AuthServiceClient", AuthServiceClient::class.simpleName)
        assertEquals("MeServiceClient", MeServiceClient::class.simpleName)
        assertEquals("SetupServiceClient", SetupServiceClient::class.simpleName)
        assertEquals("DiagnosticsServiceClient", DiagnosticsServiceClient::class.simpleName)
    }

    @Test
    fun errorReasonCanonicalizesAliasesAndUnpacksDetail() {
        assertEquals(ErrorReason.PrivacyAckRequired, ErrorReason.parse("privacy_notice_required"))
        assertEquals(ErrorReason.ReauthRequired, ErrorReason.parse("step_up_required"))
        assertEquals(ErrorReason.MemberDeactivated, ErrorReason.parse("account_deactivated"))
        assertEquals(ErrorReason.Policy("no_push"), ErrorReason.parse("policy:no_push"))
        assertEquals(ErrorReason.SettingInvalid("window"), ErrorReason.parse("setting_invalid:window"))

        val detail = ErrorDetail.newBuilder()
            .setReason("privacy_notice_required")
            .setMessage("Please read the privacy notice")
            .setCorrelationId("cor_01")
            .build()
        val connectEx = ConnectException(
            code = Code.FAILED_PRECONDITION,
            message = "privacy required",
        ).withErrorDetails(
            errorParser = com.connectrpc.extensions.GoogleJavaLiteProtobufStrategy().errorDetailParser(),
            details = listOf(
                ConnectErrorDetail(
                    type = "type.googleapis.com/guildhall.v1.ErrorDetail",
                    payload = detail.toByteByteString(),
                ),
            ),
        )
        val guildErr = GuildError.fromConnectException(connectEx)
        assertEquals(GuildErrorCode.FAILED_PRECONDITION, guildErr.code)
        assertEquals(ErrorReason.PrivacyAckRequired, guildErr.reason)
        assertEquals("cor_01", guildErr.correlationId)

        val streamErr = GuildError.fromStreamError(
            StreamError.newBuilder()
                .setCode("unauthenticated")
                .setReason("device_revoked")
                .setMessage("Revoked")
                .build(),
        )
        assertEquals(GuildErrorCode.UNAUTHENTICATED, streamErr.code)
        assertEquals(ErrorReason.DeviceRevoked, streamErr.reason)
    }

    @Test
    fun identifiersTopicKindAndOffsetClockBehaveDeterministically() {
        val u1 = GuildUUIDv7.generate(1_797_120_000_000L)
        val u2 = GuildUUIDv7.generate(1_797_120_000_001L)
        assertEquals(36, u1.length)
        assertEquals('7', u1[14])
        assertNotEquals(u1, u2)

        assertEquals(TopicKind.THREAD, TopicKind.of(StreamTopic.thread("thr_1")))
        assertEquals(TopicKind.PROJECT, TopicKind.of(StreamTopic.project("prj_1")))
        assertEquals(TopicKind.JOB, TopicKind.of(StreamTopic.job("job_1")))
        assertEquals(TopicKind.ME, TopicKind.of(StreamTopic.ME))
        assertEquals(TopicKind.HUB, TopicKind.of(StreamTopic.HUB))
        assertNull(TopicKind.of("thread:"))

        val manual = ManualGuildClock(1_000L)
        val offset = ServerOffsetClock(manual)
        offset.update(serverTimeMs = 6_000L)
        assertEquals(5_000L, offset.currentOffsetMs)
        assertEquals(6_000L, offset.nowMs())
        manual.advanceBy(2_500L)
        assertEquals(8_500L, offset.nowMs())
    }

    private fun ErrorDetail.toByteByteString(): okio.ByteString = toByteArray().toByteString()
}
