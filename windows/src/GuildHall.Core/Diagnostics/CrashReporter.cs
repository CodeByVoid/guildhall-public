// V6 Windows Crash Capture & Privacy-Safe Diagnostics Reporter
// (Dev Plan §7.17, §8.13, §16.11; Master Plan C30, R39; WP-150 / WP-186; ADR 0280).
//
// Invariants:
// - Hooks AppDomain.CurrentDomain.UnhandledException & TaskScheduler.UnobservedTaskException
//   (plus CaptureApplicationException for WinUI Application.UnhandledException).
// - Stack text ONLY — NEVER memory dumps, NEVER exception messages that could contain prompts/tokens,
//   NEVER log rings, message text, file contents, or credentials.
// - Strict 8-field JSON allowlist ONLY:
//     app_version, build, platform ("windows"), os_version, device_class, stack_trace, error_code, time.
// - On by default (MemberEnabled = true, AdminMasterEnabled = true).
// - When EITHER switch is off: discards payload in memory, deletes pending local crash files,
//   and makes ZERO HTTP requests.

using System.Net;
using System.Net.Http.Headers;
using System.Runtime.InteropServices;
using System.Text;
using System.Text.Json;
using System.Text.Json.Serialization;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.Net;
using GuildHall.Core.Rpc;

namespace GuildHall.Core.Diagnostics;

/// <summary>
/// Strictly allowlisted 8-field crash report payload matching backend <c>POST /crash</c> (R39, ADR 0280).
/// No other properties exist on this record so JSON serialization can never leak user data.
/// </summary>
public sealed record CrashReportPayload
{
    public const int MaxPayloadBytes = 256 * 1024;
    public const int MaxStackBytes = 192 * 1024;
    public const string WindowsPlatform = "windows";

    public static readonly IReadOnlySet<string> AllowedJsonFields = new HashSet<string>(StringComparer.Ordinal)
    {
        "app_version",
        "build",
        "platform",
        "os_version",
        "device_class",
        "stack_trace",
        "error_code",
        "time",
    };

    [JsonPropertyName("app_version")]
    public string AppVersion { get; init; } = "0.1.0";

    [JsonPropertyName("build")]
    public string Build { get; init; } = "1";

    [JsonPropertyName("platform")]
    public string Platform { get; init; } = WindowsPlatform;

    [JsonPropertyName("os_version")]
    public string OsVersion { get; init; } = string.Empty;

    [JsonPropertyName("device_class")]
    public string DeviceClass { get; init; } = string.Empty;

    [JsonPropertyName("stack_trace")]
    public string StackTrace { get; init; } = string.Empty;

    [JsonPropertyName("error_code")]
    public string ErrorCode { get; init; } = string.Empty;

    [JsonPropertyName("time")]
    public long Time { get; init; }

    /// <summary>
    /// Builds a strictly allowlisted payload from an exception chain using stack text ONLY
    /// (exception type names and sanitized stack frames — never arbitrary exception message text or dumps).
    /// </summary>
    public static CrashReportPayload FromException(
        Exception exception,
        string appVersion,
        string build,
        long timestampMs,
        string? errorCode = null,
        string? osVersion = null,
        string? deviceClass = null)
    {
        ArgumentNullException.ThrowIfNull(exception);
        return new CrashReportPayload
        {
            AppVersion = string.IsNullOrWhiteSpace(appVersion) ? "0.1.0" : appVersion,
            Build = string.IsNullOrWhiteSpace(build) ? "1" : build,
            Platform = WindowsPlatform,
            OsVersion = string.IsNullOrWhiteSpace(osVersion) ? RuntimeInformation.OSDescription : osVersion,
            DeviceClass = string.IsNullOrWhiteSpace(deviceClass) ? DetectDeviceClass() : deviceClass,
            StackTrace = ClampUtf8(ExtractStackTextOnly(exception), MaxStackBytes),
            ErrorCode = string.IsNullOrWhiteSpace(errorCode) ? $"0x{exception.HResult:X8}" : errorCode,
            Time = timestampMs,
        };
    }

    /// <summary>
    /// Extracts ONLY exception type hierarchy and sanitized stack frames (no user message text, no local paths).
    /// </summary>
    public static string ExtractStackTextOnly(Exception exception)
    {
        var sb = new StringBuilder();
        var current = exception;
        var depth = 0;
        while (current is not null && depth < 12)
        {
            if (depth > 0)
            {
                sb.AppendLine("--- InnerException ---");
            }

            sb.AppendLine(current.GetType().FullName ?? current.GetType().Name);
            if (!string.IsNullOrWhiteSpace(current.StackTrace))
            {
                foreach (var rawLine in current.StackTrace.Split('\n'))
                {
                    var line = rawLine.TrimEnd('\r');
                    if (string.IsNullOrWhiteSpace(line))
                    {
                        continue;
                    }

                    // Strip source file paths (` in C:\Users\...`) so usernames/local paths never leave the PC.
                    var inIdx = line.IndexOf(" in ", StringComparison.Ordinal);
                    if (inIdx > 0)
                    {
                        line = line[..inIdx];
                    }

                    sb.AppendLine(line);
                }
            }

            current = current.InnerException;
            depth++;
        }

        return sb.ToString().TrimEnd();
    }

    /// <summary>Serializes the strict 8-field allowlisted JSON, clamping <c>stack_trace</c> to stay within 256 KiB.</summary>
    public byte[] ToAllowlistedJsonBytes()
    {
        var payload = this with
        {
            Platform = WindowsPlatform,
            StackTrace = ClampUtf8(StackTrace, MaxStackBytes),
        };
        var bytes = JsonSerializer.SerializeToUtf8Bytes(payload);
        if (bytes.Length <= MaxPayloadBytes)
        {
            return bytes;
        }

        var overhead = Math.Max(0, bytes.Length - Encoding.UTF8.GetByteCount(payload.StackTrace));
        var allowedStackBytes = Math.Max(1024, MaxPayloadBytes - overhead - 256);
        var trimmed = payload with { StackTrace = ClampUtf8(payload.StackTrace, allowedStackBytes) };
        return JsonSerializer.SerializeToUtf8Bytes(trimmed);
    }

    public static string DetectDeviceClass()
    {
        var arch = RuntimeInformation.OSArchitecture.ToString().ToLowerInvariant();
        return $"windows-{arch}";
    }

    private static string ClampUtf8(string value, int maxBytes)
    {
        if (string.IsNullOrEmpty(value))
        {
            return string.Empty;
        }

        var utf8 = Encoding.UTF8.GetBytes(value);
        if (utf8.Length <= maxBytes)
        {
            return value;
        }

        var len = maxBytes;
        while (len > 0 && (utf8[len - 1] & 0xC0) == 0x80)
        {
            len--;
        }

        return Encoding.UTF8.GetString(utf8, 0, len);
    }
}

/// <summary>Upload outcome for a crash capture or flush attempt.</summary>
public enum CrashUploadOutcome
{
    Uploaded,
    QueuedLocally,
    DiscardedDisabled,
    RejectedCrashReportsOff,
    Failed,
}

/// <summary>Response returned after uploading a crash report to the hub.</summary>
public sealed record CrashUploadResponse(
    [property: JsonPropertyName("id")] string Id,
    [property: JsonPropertyName("stack_hash")] string StackHash = "",
    [property: JsonPropertyName("symbolicated")] bool Symbolicated = false);

/// <summary>Injectable crash report transport (HTTP <c>POST /crash</c> or Connect RPC).</summary>
public interface ICrashUploadTransport
{
    Task<CrashUploadResponse> UploadAsync(
        CrashReportPayload payload,
        Uri hubBaseUri,
        string accessToken,
        CancellationToken cancellationToken = default);
}

/// <summary>Hub-only <c>POST /crash</c> JSON transport enforcing the strict 8-field allowlist and 256 KiB cap.</summary>
public sealed class HttpCrashUploadTransport : ICrashUploadTransport
{
    private readonly HttpClient _http;

    public HttpCrashUploadTransport(HttpClient httpClient)
    {
        _http = httpClient ?? throw new ArgumentNullException(nameof(httpClient));
    }

    public async Task<CrashUploadResponse> UploadAsync(
        CrashReportPayload payload,
        Uri hubBaseUri,
        string accessToken,
        CancellationToken cancellationToken = default)
    {
        ArgumentNullException.ThrowIfNull(payload);
        var endpoint = HubHostValidator.BuildHubUri(hubBaseUri, "/crash");
        HubHostValidator.EnsureSameHubOrigin(hubBaseUri, endpoint);

        var body = payload.ToAllowlistedJsonBytes();
        if (body.Length > CrashReportPayload.MaxPayloadBytes)
        {
            throw new GuildRpcException(
                ConnectCode.InvalidArgument,
                "Crash payload exceeds 256 KiB",
                new ErrorDetail { Reason = GuildErrorReason.BodyTooLarge },
                413);
        }

        using var req = new HttpRequestMessage(HttpMethod.Post, endpoint)
        {
            Content = new ByteArrayContent(body),
        };
        req.Content.Headers.ContentType = new MediaTypeHeaderValue("application/json");
        req.Headers.Add("x-client-kind", "windows");
        if (!string.IsNullOrEmpty(accessToken))
        {
            req.Headers.Authorization = new AuthenticationHeaderValue("Bearer", accessToken);
        }

        using var resp = await _http.SendAsync(req, cancellationToken).ConfigureAwait(false);
        var respBytes = await resp.Content.ReadAsByteArrayAsync(cancellationToken).ConfigureAwait(false);
        if (resp.IsSuccessStatusCode)
        {
            try
            {
                var parsed = JsonSerializer.Deserialize<CrashUploadResponse>(respBytes);
                if (parsed is not null && !string.IsNullOrEmpty(parsed.Id))
                {
                    return parsed;
                }
            }
            catch (JsonException)
            {
                // Fall back to generated ID when response body is minimal.
            }

            return new CrashUploadResponse(GuildUlid.Generate("err_"));
        }

        if (resp.StatusCode == HttpStatusCode.PreconditionFailed)
        {
            throw new GuildRpcException(
                ConnectCode.FailedPrecondition,
                "crash_reports_off",
                new ErrorDetail { Reason = GuildErrorReason.CrashReportsOff },
                412);
        }

        if (resp.StatusCode == HttpStatusCode.Unauthorized)
        {
            throw new GuildRpcException(
                ConnectCode.Unauthenticated,
                "Unauthenticated POST /crash",
                new ErrorDetail { Reason = GuildErrorReason.TokenExpired },
                401);
        }

        throw new GuildRpcException(
            ConnectCode.Unavailable,
            $"POST /crash failed with HTTP {(int)resp.StatusCode}",
            httpStatus: (int)resp.StatusCode);
    }
}

/// <summary>
/// Local pending crash queue under <c>%LOCALAPPDATA%\GuildHall\crash\</c>
/// (max 20 reports / 5 MiB per Dev Plan §7.17, §8.13).
/// </summary>
public sealed class LocalCrashQueue
{
    public const int MaxQueuedReports = 20;
    public const long MaxTotalBytes = 5 * 1024 * 1024;

    public LocalCrashQueue(string? directoryPath = null)
    {
        if (string.IsNullOrWhiteSpace(directoryPath))
        {
            var localAppData = Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData);
            if (string.IsNullOrEmpty(localAppData))
            {
                localAppData = Path.GetTempPath();
            }

            directoryPath = Path.Combine(localAppData, "GuildHall", "crash");
        }

        DirectoryPath = directoryPath;
    }

    public string DirectoryPath { get; }

    public string Write(CrashReportPayload payload)
    {
        ArgumentNullException.ThrowIfNull(payload);
        Directory.CreateDirectory(DirectoryPath);

        var fileName = $"crash-{payload.Time}-{GuildUlid.Generate()}.json";
        var fullPath = Path.Combine(DirectoryPath, fileName);
        var bytes = payload.ToAllowlistedJsonBytes();
        File.WriteAllBytes(fullPath, bytes);
        EnforceLimits();
        return fullPath;
    }

    public IReadOnlyList<string> ListPendingFiles()
    {
        if (!Directory.Exists(DirectoryPath))
        {
            return Array.Empty<string>();
        }

        return Directory.GetFiles(DirectoryPath, "*.json", SearchOption.TopDirectoryOnly)
            .OrderBy(static f => Path.GetFileName(f), StringComparer.Ordinal)
            .ToArray();
    }

    public CrashReportPayload? ReadPayload(string filePath)
    {
        if (!File.Exists(filePath))
        {
            return null;
        }

        var json = File.ReadAllBytes(filePath);
        return JsonSerializer.Deserialize<CrashReportPayload>(json);
    }

    public void DeleteFile(string filePath)
    {
        try
        {
            if (File.Exists(filePath))
            {
                File.Delete(filePath);
            }
        }
        catch (IOException)
        {
            // Ignore race if already removed.
        }
    }

    public int DeleteAllPending()
    {
        var files = ListPendingFiles();
        var deleted = 0;
        foreach (var file in files)
        {
            DeleteFile(file);
            deleted++;
        }

        return deleted;
    }

    private void EnforceLimits()
    {
        var files = ListPendingFiles().ToList();
        while (files.Count > MaxQueuedReports)
        {
            DeleteFile(files[0]);
            files.RemoveAt(0);
        }

        long total = 0;
        var infos = new List<(string Path, long Length)>(files.Count);
        foreach (var file in files)
        {
            var len = new FileInfo(file).Length;
            total += len;
            infos.Add((file, len));
        }

        var idx = 0;
        while (total > MaxTotalBytes && idx < infos.Count)
        {
            DeleteFile(infos[idx].Path);
            total -= infos[idx].Length;
            idx++;
        }
    }
}

/// <summary>
/// V6 Windows crash reporter (Dev Plan §8.13, R39).
/// On by default; immediately discards in memory and deletes local files with ZERO HTTP requests
/// whenever either the member switch or the admin master switch is off.
/// </summary>
public sealed class CrashReporter : IDisposable
{
    private readonly LocalCrashQueue _queue;
    private readonly ICrashUploadTransport _transport;
    private readonly IGuildClock _clock;
    private readonly string _appVersion;
    private readonly string _buildNumber;
    private readonly object _gate = new();

    private bool _memberEnabled = true;      // On by default (V6 R39)
    private bool _adminMasterEnabled = true; // On by default (V6 R39)
    private bool _hooksInstalled;
    private bool _disposed;

    public CrashReporter(
        ICrashUploadTransport transport,
        LocalCrashQueue? queue = null,
        IGuildClock? clock = null,
        string appVersion = "0.1.0",
        string buildNumber = "1")
    {
        _transport = transport ?? throw new ArgumentNullException(nameof(transport));
        _queue = queue ?? new LocalCrashQueue();
        _clock = clock ?? SystemGuildClock.Instance;
        _appVersion = appVersion;
        _buildNumber = buildNumber;
    }

    public LocalCrashQueue Queue => _queue;

    public bool MemberEnabled
    {
        get { lock (_gate) { return _memberEnabled; } }
    }

    public bool AdminMasterEnabled
    {
        get { lock (_gate) { return _adminMasterEnabled; } }
    }

    public bool IsEffectiveEnabled
    {
        get { lock (_gate) { return _memberEnabled && _adminMasterEnabled; } }
    }

    /// <summary>
    /// Updates member opt-in / admin master switches. Turning either switch off immediately
    /// deletes all pending local crash files so zero reports are ever kept or sent.
    /// </summary>
    public void UpdateSwitches(bool? memberEnabled = null, bool? adminMasterEnabled = null)
    {
        var shouldPurge = false;
        lock (_gate)
        {
            if (memberEnabled.HasValue)
            {
                _memberEnabled = memberEnabled.Value;
            }

            if (adminMasterEnabled.HasValue)
            {
                _adminMasterEnabled = adminMasterEnabled.Value;
            }

            shouldPurge = !(_memberEnabled && _adminMasterEnabled);
        }

        if (shouldPurge)
        {
            _queue.DeleteAllPending();
        }
    }

    /// <summary>Installs <c>AppDomain.UnhandledException</c> and <c>TaskScheduler.UnobservedTaskException</c> hooks.</summary>
    public void InstallProcessHooks()
    {
        ObjectDisposedException.ThrowIf(_disposed, this);
        lock (_gate)
        {
            if (_hooksInstalled)
            {
                return;
            }

            _hooksInstalled = true;
        }

        AppDomain.CurrentDomain.UnhandledException += OnAppDomainUnhandledException;
        TaskScheduler.UnobservedTaskException += OnUnobservedTaskException;
    }

    /// <summary>Removes installed process hooks.</summary>
    public void UninstallProcessHooks()
    {
        lock (_gate)
        {
            if (!_hooksInstalled)
            {
                return;
            }

            _hooksInstalled = false;
        }

        AppDomain.CurrentDomain.UnhandledException -= OnAppDomainUnhandledException;
        TaskScheduler.UnobservedTaskException -= OnUnobservedTaskException;
    }

    /// <summary>
    /// Captures a WinUI <c>Application.UnhandledException</c> or process exception synchronously.
    /// Writes stack text ONLY (never memory dumps) to disk when enabled; discards in memory and
    /// deletes any pending files when disabled.
    /// </summary>
    public CrashUploadOutcome CaptureException(Exception exception, string? errorCode = null)
    {
        ArgumentNullException.ThrowIfNull(exception);
        if (!IsEffectiveEnabled)
        {
            _queue.DeleteAllPending();
            return CrashUploadOutcome.DiscardedDisabled;
        }

        var payload = CrashReportPayload.FromException(
            exception,
            _appVersion,
            _buildNumber,
            _clock.UtcNowMs(),
            errorCode);
        _queue.Write(payload);
        return CrashUploadOutcome.QueuedLocally;
    }

    /// <summary>
    /// Flushes queued crash reports to the hub at startup or on stream reconnect.
    /// Makes ZERO HTTP requests and deletes all local files if either switch is off.
    /// </summary>
    public async Task<IReadOnlyList<CrashUploadOutcome>> FlushPendingAsync(
        Uri hubBaseUri,
        string accessToken,
        CancellationToken cancellationToken = default)
    {
        ArgumentNullException.ThrowIfNull(hubBaseUri);
        HubHostValidator.EnsureSameHubOrigin(hubBaseUri, HubHostValidator.BuildHubUri(hubBaseUri, "/crash"));

        if (!IsEffectiveEnabled)
        {
            var pendingBeforePurge = _queue.ListPendingFiles().Count;
            _queue.DeleteAllPending();
            return Enumerable.Repeat(CrashUploadOutcome.DiscardedDisabled, pendingBeforePurge).ToArray();
        }

        var files = _queue.ListPendingFiles();
        var outcomes = new List<CrashUploadOutcome>(files.Count);

        foreach (var file in files)
        {
            cancellationToken.ThrowIfCancellationRequested();

            if (!IsEffectiveEnabled)
            {
                _queue.DeleteAllPending();
                outcomes.Add(CrashUploadOutcome.DiscardedDisabled);
                break;
            }

            CrashReportPayload? payload;
            try
            {
                payload = _queue.ReadPayload(file);
            }
            catch (JsonException)
            {
                _queue.DeleteFile(file);
                outcomes.Add(CrashUploadOutcome.Failed);
                continue;
            }

            if (payload is null)
            {
                _queue.DeleteFile(file);
                continue;
            }

            try
            {
                await _transport.UploadAsync(payload, hubBaseUri, accessToken, cancellationToken).ConfigureAwait(false);
                _queue.DeleteFile(file);
                outcomes.Add(CrashUploadOutcome.Uploaded);
            }
            catch (GuildRpcException ex) when (ex.IsCrashReportsOff)
            {
                UpdateSwitches(adminMasterEnabled: false);
                outcomes.Add(CrashUploadOutcome.RejectedCrashReportsOff);
                break;
            }
            catch (Exception) when (cancellationToken.IsCancellationRequested == false)
            {
                outcomes.Add(CrashUploadOutcome.Failed);
                break;
            }
        }

        return outcomes;
    }

    private void OnAppDomainUnhandledException(object sender, UnhandledExceptionEventArgs e)
    {
        if (e.ExceptionObject is Exception ex)
        {
            CaptureException(ex, "UNHANDLED_APPDOMAIN");
        }
    }

    private void OnUnobservedTaskException(object? sender, UnobservedTaskExceptionEventArgs e)
    {
        CaptureException(e.Exception, "UNOBSERVED_TASK");
    }

    public void Dispose()
    {
        if (_disposed)
        {
            return;
        }

        _disposed = true;
        UninstallProcessHooks();
    }
}
