// Connect v2 unary HTTP/2+protobuf/JSON RPC client with single-flight token refresh,
// canonical lower_snake GuildErrorReason decoding, CurrentEntity conflict support,
// and strict hub-host-only validation (Dev Plan §2.1, §2.2, §2.6, §8.2, WP-150).

using System.Globalization;
using System.Net;
using System.Net.Http.Headers;
using System.Text;
using System.Text.Json;
using Google.Protobuf;
using GuildHall.Core.Auth;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.Rpc;

namespace GuildHall.Core.Net;

/// <summary>Wire encoding used for Connect unary RPC requests and responses.</summary>
public enum GuildRpcEncoding
{
    Protobuf,
    Json,
}

/// <summary>Configuration options for <see cref="GuildRpcClient"/>.</summary>
public sealed class GuildRpcClientOptions
{
    public required Uri HubBaseUri { get; init; }
    public ITokenVault? TokenVault { get; init; }
    public ClientKind ClientKind { get; init; } = ClientKind.Windows;
    public string AppVersion { get; init; } = "0.1.0";
    public string BuildNumber { get; init; } = "1";
    public string DeviceName { get; init; } = Environment.MachineName;
    public string Language { get; init; } = "en";
    public TimeSpan Timeout { get; init; } = TimeSpan.FromSeconds(10);
    public int ProtocolVersion { get; init; } = 1;
    public GuildRpcEncoding Encoding { get; init; } = GuildRpcEncoding.Protobuf;
    public IGuildClock Clock { get; init; } = SystemGuildClock.Instance;
}

/// <summary>
/// Full-featured Connect unary RPC client for Windows <c>GuildHall.Core</c>.
/// Wraps HTTP/2 protobuf/JSON transport, enforces strict hub-host-only routing,
/// performs single-flight <c>AuthService.Refresh</c> on <c>token_expired</c>,
/// and decodes canonical <see cref="GuildRpcException"/> errors with <c>CurrentEntity</c>.
/// </summary>
public sealed class GuildRpcClient : IDisposable
{
    private const string ProtoContentType = "application/proto";
    private const string JsonContentType = "application/json";
    private const string ErrorDetailTypeName = "guildhall.v1.ErrorDetail";

    private static readonly JsonFormatter ProtoJsonFormatter = new(
        JsonFormatter.Settings.Default.WithFormatDefaultValues(false));
    private static readonly JsonParser ProtoJsonParser = new(
        JsonParser.Settings.Default.WithIgnoreUnknownFields(true));

    private readonly HttpClient _http;
    private readonly bool _ownsHttpClient;
    private readonly GuildRpcClientOptions _options;
    private readonly ITokenVault _tokenVault;
    private readonly SemaphoreSlim _refreshGate = new(1, 1);
    private bool _disposed;

    public GuildRpcClient(GuildRpcClientOptions options, HttpClient? httpClient = null)
    {
        ArgumentNullException.ThrowIfNull(options);
        if (!HubHostValidator.TryValidateHubBaseUri(options.HubBaseUri.ToString(), out var normalized, out var err) || normalized is null)
        {
            throw new ArgumentException(err ?? "Invalid hub base URI.", nameof(options));
        }

        _options = new GuildRpcClientOptions
        {
            HubBaseUri = normalized,
            TokenVault = options.TokenVault,
            ClientKind = options.ClientKind,
            AppVersion = options.AppVersion,
            BuildNumber = options.BuildNumber,
            DeviceName = options.DeviceName,
            Language = options.Language,
            Timeout = options.Timeout,
            ProtocolVersion = options.ProtocolVersion,
            Encoding = options.Encoding,
            Clock = options.Clock,
        };
        _tokenVault = options.TokenVault ?? new InMemoryTokenVault();
        _ownsHttpClient = httpClient is null;
        _http = httpClient ?? CreateDefaultHttpClient();
    }

    public Uri HubBaseUri => _options.HubBaseUri;
    public ITokenVault TokenVault => _tokenVault;

    /// <summary>Raised when guildd reports <c>unauthenticated/device_revoked</c>.</summary>
    public event EventHandler<GuildRpcException>? DeviceRevoked;

    /// <summary>Raised when guildd reports <c>failed_precondition/privacy_ack_required</c>.</summary>
    public event EventHandler<GuildRpcException>? PrivacyAckRequired;

    /// <summary>Calls <c>POST /rpc/guildhall.v1.{service}/{method}</c> with single-flight token refresh.</summary>
    public async Task<TResponse> CallAsync<TRequest, TResponse>(
        string service,
        string method,
        TRequest request,
        MessageParser<TResponse> parser,
        CancellationToken cancellationToken = default,
        IReadOnlyDictionary<string, string>? headers = null,
        bool allowAuthRefresh = true)
        where TRequest : class, IMessage<TRequest>
        where TResponse : class, IMessage<TResponse>, new()
    {
        ObjectDisposedException.ThrowIf(_disposed, this);
        ArgumentException.ThrowIfNullOrEmpty(service);
        ArgumentException.ThrowIfNullOrEmpty(method);
        ArgumentNullException.ThrowIfNull(request);
        ArgumentNullException.ThrowIfNull(parser);

        var isAuthMethod = service.Equals("AuthService", StringComparison.Ordinal) &&
            method is "StartFeishuLogin" or "CompleteLogin" or "Refresh";

        var currentTokens = _tokenVault.Load();
        if (allowAuthRefresh && !isAuthMethod &&
            currentTokens is { HasRefreshToken: true } &&
            currentTokens.IsAccessTokenExpiringSoon(_options.Clock.UtcNowMs()))
        {
            currentTokens = await RefreshSingleFlightAsync(currentTokens.AccessToken, cancellationToken).ConfigureAwait(false);
        }

        var tokenUsed = isAuthMethod ? null : currentTokens?.AccessToken;

        try
        {
            return await SendUnaryAsync(service, method, request, parser, tokenUsed, headers, cancellationToken).ConfigureAwait(false);
        }
        catch (GuildRpcException ex) when (allowAuthRefresh && !isAuthMethod && ShouldRetryWithRefresh(ex))
        {
            var refreshed = await RefreshSingleFlightAsync(tokenUsed, cancellationToken).ConfigureAwait(false);
            return await SendUnaryAsync(service, method, request, parser, refreshed.AccessToken, headers, cancellationToken).ConfigureAwait(false);
        }
        catch (GuildRpcException ex)
        {
            if (ex.IsDeviceRevoked)
            {
                _tokenVault.Clear();
                DeviceRevoked?.Invoke(this, ex);
            }
            else if (ex.IsPrivacyAckRequired)
            {
                PrivacyAckRequired?.Invoke(this, ex);
            }

            throw;
        }
    }

    private static bool ShouldRetryWithRefresh(GuildRpcException ex)
        => ex.Code == ConnectCode.Unauthenticated &&
           (string.IsNullOrEmpty(ex.Reason) || ex.Reason == GuildErrorReason.TokenExpired);

    /// <summary>
    /// Deduplicates concurrent refresh calls so N simultaneous expired RPCs issue at most ONE
    /// <c>AuthService.Refresh</c> RPC (single-flight refresh).
    /// </summary>
    public async Task<StoredSessionTokens> RefreshSingleFlightAsync(
        string? failedAccessToken,
        CancellationToken cancellationToken = default)
    {
        await _refreshGate.WaitAsync(cancellationToken).ConfigureAwait(false);
        try
        {
            var latest = _tokenVault.Load();
            if (latest is null || !latest.HasRefreshToken)
            {
                var unauth = new GuildRpcException(
                    ConnectCode.Unauthenticated,
                    "No refresh token available.",
                    new ErrorDetail { Reason = GuildErrorReason.TokenExpired },
                    401);
                throw unauth;
            }

            // If another in-flight caller already rotated the token, reuse it immediately!
            if (!string.IsNullOrEmpty(failedAccessToken) &&
                !string.Equals(latest.AccessToken, failedAccessToken, StringComparison.Ordinal) &&
                !latest.IsAccessTokenExpiringSoon(_options.Clock.UtcNowMs()))
            {
                return latest;
            }

            var req = new RefreshRequest
            {
                RefreshToken = latest.RefreshToken,
                DeviceId = latest.DeviceId,
                DeviceInfo = BuildDeviceInfo(latest.DeviceId),
            };

            RefreshResponse resp;
            try
            {
                resp = await SendUnaryAsync(
                    "AuthService",
                    "Refresh",
                    req,
                    RefreshResponse.Parser,
                    accessToken: null,
                    headers: null,
                    cancellationToken).ConfigureAwait(false);
            }
            catch (GuildRpcException ex) when (ex.IsDeviceRevoked)
            {
                _tokenVault.Clear();
                DeviceRevoked?.Invoke(this, ex);
                throw;
            }

            var updated = latest with
            {
                AccessToken = resp.AccessToken,
                AccessExpiresAt = resp.AccessExpiresAt,
                RefreshToken = string.IsNullOrEmpty(resp.RefreshToken) ? latest.RefreshToken : resp.RefreshToken,
                RefreshExpiresAt = resp.RefreshExpiresAt > 0 ? resp.RefreshExpiresAt : latest.RefreshExpiresAt,
            };
            _tokenVault.Save(updated);
            return updated;
        }
        finally
        {
            _refreshGate.Release();
        }
    }

    private async Task<TResponse> SendUnaryAsync<TRequest, TResponse>(
        string service,
        string method,
        TRequest request,
        MessageParser<TResponse> parser,
        string? accessToken,
        IReadOnlyDictionary<string, string>? headers,
        CancellationToken cancellationToken)
        where TRequest : class, IMessage<TRequest>
        where TResponse : class, IMessage<TResponse>, new()
    {
        var endpoint = HubHostValidator.BuildHubUri(_options.HubBaseUri, $"/rpc/guildhall.v1.{service}/{method}");
        HubHostValidator.EnsureSameHubOrigin(_options.HubBaseUri, endpoint);

        using var timeoutCts = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
        timeoutCts.CancelAfter(_options.Timeout);

        using var message = new HttpRequestMessage(HttpMethod.Post, endpoint)
        {
            Version = HttpVersion.Version20,
            VersionPolicy = HttpVersionPolicy.RequestVersionOrLower,
        };

        var contentType = _options.Encoding == GuildRpcEncoding.Json ? JsonContentType : ProtoContentType;
        if (_options.Encoding == GuildRpcEncoding.Json)
        {
            var json = ProtoJsonFormatter.Format(request);
            message.Content = new StringContent(json, Encoding.UTF8, JsonContentType);
        }
        else
        {
            message.Content = new ByteArrayContent(request.ToByteArray());
            message.Content.Headers.ContentType = new MediaTypeHeaderValue(ProtoContentType);
        }

        message.Headers.Accept.Add(new MediaTypeWithQualityHeaderValue(contentType));
        message.Headers.Add("Connect-Protocol-Version", "1");
        message.Headers.Add("Connect-Timeout-Ms", ((long)_options.Timeout.TotalMilliseconds).ToString(CultureInfo.InvariantCulture));
        message.Headers.Add("Guildhall-Protocol-Version", _options.ProtocolVersion.ToString(CultureInfo.InvariantCulture));
        message.Headers.Add("x-client-kind", ClientKindHeader(_options.ClientKind));

        if (!string.IsNullOrEmpty(accessToken))
        {
            message.Headers.Authorization = new AuthenticationHeaderValue("Bearer", accessToken);
        }

        if (headers is not null)
        {
            foreach (var (k, v) in headers)
            {
                message.Headers.TryAddWithoutValidation(k, v);
            }
        }

        HttpResponseMessage response;
        try
        {
            response = await _http.SendAsync(message, HttpCompletionOption.ResponseContentRead, timeoutCts.Token).ConfigureAwait(false);
        }
        catch (OperationCanceledException) when (!cancellationToken.IsCancellationRequested)
        {
            throw new GuildRpcException(ConnectCode.DeadlineExceeded, $"{service}/{method}: deadline exceeded");
        }
        catch (HttpRequestException ex)
        {
            throw new GuildRpcException(ConnectCode.Unavailable, $"{service}/{method}: {ex.Message}", innerException: ex);
        }

        using (response)
        {
            var body = await response.Content.ReadAsByteArrayAsync(timeoutCts.Token).ConfigureAwait(false);
            if (response.IsSuccessStatusCode)
            {
                var responseMediaType = response.Content.Headers.ContentType?.MediaType;
                if (_options.Encoding == GuildRpcEncoding.Json ||
                    string.Equals(responseMediaType, JsonContentType, StringComparison.OrdinalIgnoreCase))
                {
                    var text = Encoding.UTF8.GetString(body);
                    return string.IsNullOrWhiteSpace(text) ? new TResponse() : ProtoJsonParser.Parse<TResponse>(text);
                }

                return parser.ParseFrom(body);
            }

            throw DecodeConnectError(service, method, (int)response.StatusCode, body);
        }
    }

    /// <summary>Decodes a Connect JSON error envelope and embedded <c>guildhall.v1.ErrorDetail</c>.</summary>
    public static GuildRpcException DecodeConnectError(string service, string method, int httpStatus, byte[] body)
    {
        var code = CodeFromHttpStatus(httpStatus);
        var text = $"{service}/{method}: HTTP {httpStatus}";
        ErrorDetail? detail = null;

        try
        {
            using var doc = JsonDocument.Parse(body);
            var root = doc.RootElement;
            if (root.TryGetProperty("code", out var c) && c.ValueKind == JsonValueKind.String)
            {
                code = ParseCode(c.GetString());
            }

            if (root.TryGetProperty("message", out var m) && m.ValueKind == JsonValueKind.String)
            {
                text = m.GetString() ?? text;
            }

            if (root.TryGetProperty("details", out var details) && details.ValueKind == JsonValueKind.Array)
            {
                foreach (var item in details.EnumerateArray())
                {
                    if (item.TryGetProperty("type", out var typeProp) &&
                        string.Equals(typeProp.GetString(), ErrorDetailTypeName, StringComparison.Ordinal) &&
                        item.TryGetProperty("value", out var valueProp) &&
                        valueProp.ValueKind == JsonValueKind.String)
                    {
                        detail = ErrorDetail.Parser.ParseFrom(DecodeBase64(valueProp.GetString()!));
                        break;
                    }
                }
            }
        }
        catch (JsonException)
        {
            // Proxy / non-Connect error body.
        }
        catch (InvalidProtocolBufferException)
        {
            // Keep HTTP status + Connect code.
        }
        catch (FormatException)
        {
            // Malformed base64 detail.
        }

        return new GuildRpcException(code, text, detail, httpStatus);
    }

    public DeviceInfo BuildDeviceInfo(string deviceId, int loopbackPort = 0)
    {
        return new DeviceInfo
        {
            DeviceId = deviceId,
            ClientKind = _options.ClientKind,
            AppVersion = _options.AppVersion,
            BuildNumber = _options.BuildNumber,
            OsVersion = Environment.OSVersion.VersionString,
            DeviceName = _options.DeviceName,
            Language = _options.Language,
            LoopbackPort = loopbackPort,
        };
    }

    // ---- Typed Service RPC Wrappers ----

    public Task<StartFeishuLoginResponse> StartFeishuLoginAsync(
        string deviceId,
        int loopbackPort,
        CancellationToken ct = default)
        => CallAsync(
            "AuthService",
            "StartFeishuLogin",
            new StartFeishuLoginRequest
            {
                Platform = _options.ClientKind,
                RedirectKind = RedirectKind.Loopback,
                DeviceId = deviceId,
                LoopbackPort = loopbackPort,
            },
            StartFeishuLoginResponse.Parser,
            ct,
            allowAuthRefresh: false);

    public async Task<CompleteLoginResponse> CompleteLoginAsync(
        string oneTimeCode,
        string codeVerifier,
        string deviceId,
        int loopbackPort = 0,
        CancellationToken ct = default)
    {
        var resp = await CallAsync(
            "AuthService",
            "CompleteLogin",
            new CompleteLoginRequest
            {
                OneTimeCode = oneTimeCode,
                CodeVerifier = codeVerifier,
                DeviceInfo = BuildDeviceInfo(deviceId, loopbackPort),
            },
            CompleteLoginResponse.Parser,
            ct,
            allowAuthRefresh: false).ConfigureAwait(false);

        _tokenVault.Save(new StoredSessionTokens
        {
            HubUrl = _options.HubBaseUri.ToString(),
            AccessToken = resp.AccessToken,
            AccessExpiresAt = resp.AccessExpiresAt,
            RefreshToken = resp.RefreshToken,
            RefreshExpiresAt = resp.RefreshExpiresAt,
            MemberId = resp.MemberId,
            DeviceId = string.IsNullOrEmpty(resp.DeviceId) ? deviceId : resp.DeviceId,
            ReauthAt = resp.HasReauthAt ? resp.ReauthAt : null,
        });

        return resp;
    }

    public async Task LogoutAsync(CancellationToken ct = default)
    {
        try
        {
            await CallAsync(
                "AuthService",
                "Logout",
                new LogoutRequest { IdempotencyKey = GuildUuidV7.Generate() },
                LogoutResponse.Parser,
                ct,
                allowAuthRefresh: false).ConfigureAwait(false);
        }
        finally
        {
            _tokenVault.Clear();
        }
    }

    public Task<GetMeResponse> GetMeAsync(CancellationToken ct = default)
        => CallAsync("MeService", "GetMe", new GetMeRequest(), GetMeResponse.Parser, ct);

    public Task<GetPrivacyNoticeResponse> GetPrivacyNoticeAsync(int? version = null, CancellationToken ct = default)
    {
        var req = new GetPrivacyNoticeRequest();
        if (version.HasValue)
        {
            req.Version = version.Value;
        }

        return CallAsync("MeService", "GetPrivacyNotice", req, GetPrivacyNoticeResponse.Parser, ct);
    }

    public Task<AckPrivacyNoticeResponse> AckPrivacyNoticeAsync(
        int version,
        string client,
        string deviceId,
        CancellationToken ct = default)
        => CallAsync(
            "MeService",
            "AckPrivacyNotice",
            new AckPrivacyNoticeRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                Version = version,
                Client = client,
                DeviceId = deviceId,
            },
            AckPrivacyNoticeResponse.Parser,
            ct);

    public Task<SetMyCrashReportingResponse> SetMyCrashReportingAsync(bool enabled, CancellationToken ct = default)
        => CallAsync(
            "MeService",
            "SetMyCrashReporting",
            new SetMyCrashReportingRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                Enabled = enabled,
            },
            SetMyCrashReportingResponse.Parser,
            ct);

    public Task<SubmitCrashReportResponse> SubmitCrashReportAsync(SubmitCrashReportRequest request, CancellationToken ct = default)
        => CallAsync("DiagnosticsService", "SubmitCrashReport", request, SubmitCrashReportResponse.Parser, ct);

    public Task<GetSetupStateResponse> GetSetupStateAsync(CancellationToken ct = default)
        => CallAsync("SetupService", "GetSetupState", new GetSetupStateRequest(), GetSetupStateResponse.Parser, ct);

    public Task<CompleteStepResponse> CompleteSetupStepAsync(string key, bool skip = false, CancellationToken ct = default)
        => CallAsync(
            "SetupService",
            "CompleteStep",
            new CompleteStepRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                Key = key,
                Skip = skip,
            },
            CompleteStepResponse.Parser,
            ct);

    public Task<GetHubStatusResponse> GetHubStatusAsync(CancellationToken ct = default)
        => CallAsync("AdminService", "GetHubStatus", new GetHubStatusRequest(), GetHubStatusResponse.Parser, ct);

    public Task<GetHubProfileResponse> GetHubProfileAsync(CancellationToken ct = default)
        => CallAsync("AdminService", "GetHubProfile", new GetHubProfileRequest(), GetHubProfileResponse.Parser, ct);

    public Task<SetHubProfileResponse> SetHubProfileAsync(ProfileName name, string reason, CancellationToken ct = default)
        => CallAsync(
            "AdminService",
            "SetHubProfile",
            new SetHubProfileRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                Name = name,
                Reason = reason,
            },
            SetHubProfileResponse.Parser,
            ct);

    public Task<ListOrganizationsResponse> ListOrganizationsAsync(CancellationToken ct = default)
        => CallAsync("AdminService", "ListOrganizations", new ListOrganizationsRequest(), ListOrganizationsResponse.Parser, ct);

    public Task<SaveOrganizationResponse> SaveOrganizationAsync(Organization org, long expectedVersion, CancellationToken ct = default)
        => CallAsync(
            "AdminService",
            "SaveOrganization",
            new SaveOrganizationRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                Organization = org,
                ExpectedVersion = expectedVersion,
            },
            SaveOrganizationResponse.Parser,
            ct);

    public Task<ListProjectsResponse> ListProjectsAsync(CancellationToken ct = default)
        => CallAsync("ProjectService", "ListProjects", new ListProjectsRequest(), ListProjectsResponse.Parser, ct);

    public Task<CreateProjectResponse> CreateProjectAsync(CreateProjectRequest req, CancellationToken ct = default)
        => CallAsync("ProjectService", "CreateProject", req, CreateProjectResponse.Parser, ct);

    public Task<ListProviderAccountsResponse> ListProviderAccountsAsync(string organizationId, CancellationToken ct = default)
        => CallAsync(
            "AdminService",
            "ListProviderAccounts",
            new ListProviderAccountsRequest { OrganizationId = organizationId },
            ListProviderAccountsResponse.Parser,
            ct);

    public Task<SaveProviderAccountResponse> SaveProviderAccountAsync(SaveProviderAccountRequest req, CancellationToken ct = default)
        => CallAsync("AdminService", "SaveProviderAccount", req, SaveProviderAccountResponse.Parser, ct);

    public Task<TestProviderAccountResponse> TestProviderAccountAsync(string accountId, CancellationToken ct = default)
        => CallAsync(
            "AdminService",
            "TestProviderAccount",
            new TestProviderAccountRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                AccountId = accountId,
            },
            TestProviderAccountResponse.Parser,
            ct);

    public Task<GetCleanupPolicyResponse> GetCleanupPolicyAsync(CancellationToken ct = default)
        => CallAsync("AdminService", "GetCleanupPolicy", new GetCleanupPolicyRequest(), GetCleanupPolicyResponse.Parser, ct);

    public Task<UpdateCleanupPolicyResponse> UpdateCleanupPolicyAsync(string yaml, long expectedVersion, CancellationToken ct = default)
        => CallAsync(
            "AdminService",
            "UpdateCleanupPolicy",
            new UpdateCleanupPolicyRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                Yaml = yaml,
                ExpectedVersion = expectedVersion,
            },
            UpdateCleanupPolicyResponse.Parser,
            ct);

    public Task<SendMessageResponse> SendMessageAsync(SendMessageRequest req, CancellationToken ct = default)
        => CallAsync("ThreadService", "SendMessage", req, SendMessageResponse.Parser, ct);

    public Task<ListThreadsResponse> ListThreadsAsync(string projectId = "", CancellationToken ct = default)
        => CallAsync("ThreadService", "ListThreads", new ListThreadsRequest { ProjectId = projectId }, ListThreadsResponse.Parser, ct);

    private static HttpClient CreateDefaultHttpClient()
    {
        var handler = new SocketsHttpHandler
        {
            PooledConnectionLifetime = TimeSpan.FromMinutes(10),
            EnableMultipleHttp2Connections = true,
            AutomaticDecompression = DecompressionMethods.GZip | DecompressionMethods.Deflate,
        };
        return new HttpClient(handler, disposeHandler: true);
    }

    private static string ClientKindHeader(ClientKind kind) => kind switch
    {
        ClientKind.Windows => "windows",
        ClientKind.Macos => "macos",
        ClientKind.Ios => "ios",
        ClientKind.Ipados => "ipados",
        ClientKind.Android => "android",
        ClientKind.H5 => "h5",
        ClientKind.Tvos => "tvos",
        ClientKind.WebWall => "web_wall",
        ClientKind.Guildctl => "guildctl",
        _ => "windows",
    };

    private static byte[] DecodeBase64(string value)
    {
        var s = value.Replace('-', '+').Replace('_', '/');
        s = s.PadRight(s.Length + ((4 - (s.Length % 4)) % 4), '=');
        return Convert.FromBase64String(s);
    }

    private static ConnectCode ParseCode(string? code) => code switch
    {
        "canceled" => ConnectCode.Canceled,
        "invalid_argument" => ConnectCode.InvalidArgument,
        "deadline_exceeded" => ConnectCode.DeadlineExceeded,
        "not_found" => ConnectCode.NotFound,
        "already_exists" => ConnectCode.AlreadyExists,
        "permission_denied" => ConnectCode.PermissionDenied,
        "resource_exhausted" => ConnectCode.ResourceExhausted,
        "failed_precondition" => ConnectCode.FailedPrecondition,
        "aborted" => ConnectCode.Aborted,
        "out_of_range" => ConnectCode.OutOfRange,
        "unimplemented" => ConnectCode.Unimplemented,
        "internal" => ConnectCode.Internal,
        "unavailable" => ConnectCode.Unavailable,
        "data_loss" => ConnectCode.DataLoss,
        "unauthenticated" => ConnectCode.Unauthenticated,
        _ => ConnectCode.Unknown,
    };

    private static ConnectCode CodeFromHttpStatus(int status) => status switch
    {
        400 => ConnectCode.Internal,
        401 => ConnectCode.Unauthenticated,
        403 => ConnectCode.PermissionDenied,
        404 => ConnectCode.Unimplemented,
        429 => ConnectCode.Unavailable,
        502 or 503 or 504 => ConnectCode.Unavailable,
        _ => ConnectCode.Unknown,
    };

    public void Dispose()
    {
        if (_disposed)
        {
            return;
        }

        _disposed = true;
        _refreshGate.Dispose();
        if (_ownsHttpClient)
        {
            _http.Dispose();
        }
    }
}
