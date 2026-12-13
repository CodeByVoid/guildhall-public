# Guild Hall Android ProGuard / R8 Full Mode Rules (Dev Plan §10.2, §10.9, Master Plan C31, WP-214).
# R8 full mode is enabled via `android.enableR8.fullMode=true` in `android/gradle.properties`.

# ---------------------------------------------------------------------------
# 1. Debug/verbose log stripping in release (Master Plan C31)
# ---------------------------------------------------------------------------
-assumenosideeffects class android.util.Log {
    public static int v(...);
    public static int d(...);
}

# ---------------------------------------------------------------------------
# 2. Diagnostics & R8 symbolication attributes (Dev Plan §10.13)
# ---------------------------------------------------------------------------
-keepattributes SourceFile,LineNumberTable,Signature,InnerClasses,EnclosingMethod,RuntimeVisibleAnnotations,RuntimeVisibleParameterAnnotations,AnnotationDefault
-renamesourcefileattribute SourceFile

# Preserve V6 CrashReporter allowlisted diagnostics classes and payload contract
-keep class com.guildhall.core.data.diagnostics.CrashReporter { *; }
-keep class com.guildhall.core.data.diagnostics.CrashReportPayload { *; }
-keep class com.guildhall.core.data.diagnostics.CrashReportPayload$** { *; }
-keep class com.guildhall.core.data.diagnostics.CrashReportingPolicy { *; }
-keep class com.guildhall.core.data.diagnostics.StackTraceSanitizer { *; }

# Preserve release distribution policy contract
-keep class com.guildhall.android.release.** { *; }

# ---------------------------------------------------------------------------
# 3. Protobuf Lite (com.guildhall.v1.* & com.google.protobuf.*)
# R8 full mode requires keeping reflective fields/methods on live GeneratedMessageLite
# subclasses while still allowing R8 to tree-shake unreferenced desktop-only protos.
# ---------------------------------------------------------------------------
-keepclassmembers class com.guildhall.v1.** extends com.google.protobuf.GeneratedMessageLite {
    *** DEFAULT_INSTANCE;
    *** PARSER;
    *** newBuilder(...);
    *** parseFrom(...);
    *** getDefaultInstance();
    *** dynamicMethod(...);
    <fields>;
}
-keepclassmembers class * extends com.google.protobuf.GeneratedMessageLite {
    *** DEFAULT_INSTANCE;
    *** PARSER;
    *** newBuilder(...);
    *** parseFrom(...);
    *** getDefaultInstance();
    *** dynamicMethod(...);
    <fields>;
}
-keepclassmembers class * extends com.google.protobuf.GeneratedMessageLite$Builder {
    <methods>;
}
-keepclassmembers enum * implements com.google.protobuf.Internal$EnumLite {
    public static ** forNumber(int);
    public static ** valueOf(java.lang.String);
    public static **[] values();
}
-dontwarn com.google.protobuf.**

# ---------------------------------------------------------------------------
# 4. Connect-Kotlin, OkHttp & Okio
# ---------------------------------------------------------------------------
-keep class com.connectrpc.** { *; }
-keepclassmembers class * implements com.connectrpc.ProtocolClientInterface { *; }
-dontwarn com.connectrpc.**
-dontwarn okhttp3.**
-dontwarn okio.**
-dontwarn javax.annotation.**
-dontwarn org.conscrypt.**
-dontwarn org.bouncycastle.**
-dontwarn org.openjsse.**

# ---------------------------------------------------------------------------
# 5. Kotlinx Serialization (PersistedSession, CrashReportPayload, ProtoJsonFrameDecoder)
# ---------------------------------------------------------------------------
-keepattributes *Annotation*
-keep,includedescriptorclasses class com.guildhall.**$$serializer { *; }
-keepclassmembers class com.guildhall.** {
    *** Companion;
}
-keepclasseswithmembers class com.guildhall.** {
    kotlinx.serialization.KSerializer serializer(...);
}
-keep @kotlinx.serialization.Serializable class com.guildhall.** { *; }

# ---------------------------------------------------------------------------
# 6. Room & SQLite (cache.db: TopicSnapshot, ThreadEvent, Outbox, CrashQueue)
# ---------------------------------------------------------------------------
-keep class * extends androidx.room.RoomDatabase
-keep class * extends androidx.room.RoomDatabase {
    <init>(...);
}
-keep class com.guildhall.core.data.db.** { *; }
-keep class androidx.sqlite.db.** { *; }
-dontwarn androidx.room.**

# ---------------------------------------------------------------------------
# 7. WorkManager (OutboxRetryWorker reflective instantiation)
# ---------------------------------------------------------------------------
-keep class com.guildhall.core.data.outbox.OutboxRetryWorker {
    public <init>(android.content.Context, androidx.work.WorkerParameters);
}
-keep class * extends androidx.work.ListenableWorker {
    public <init>(android.content.Context, androidx.work.WorkerParameters);
}

# ---------------------------------------------------------------------------
# 8. AndroidX BiometricPrompt & FragmentActivity (P18 Level-E emergency actions)
# ---------------------------------------------------------------------------
-keep class androidx.biometric.** { *; }
-keep class com.guildhall.android.feature.admin.AndroidBiometricEmergencyAuthenticator { *; }
-keep class com.guildhall.android.feature.admin.EmergencyConfirm { *; }
-keep class com.guildhall.android.MainActivity { *; }
-keep class com.guildhall.android.GuildHallApplication { *; }

# ---------------------------------------------------------------------------
# 9. Jetpack Compose & Coroutines (R8 full mode safety)
# ---------------------------------------------------------------------------
-keepclassmembers class androidx.compose.runtime.** { *; }
-keepclassmembers class * {
    @androidx.compose.runtime.Composable <methods>;
}
-keepclassmembers class kotlinx.coroutines.android.AndroidDispatcherFactory { *; }
-keepclassmembers class kotlinx.coroutines.android.AndroidExceptionPreHandler { *; }
-dontwarn sun.misc.Unsafe
