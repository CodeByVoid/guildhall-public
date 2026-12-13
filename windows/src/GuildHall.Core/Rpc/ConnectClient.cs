// Handwritten Connect unary client for GuildHall.Core (Dev Plan §2.1, WP-009 step 4).
// No first-party Connect C# client exists, so the Windows client calls guildd with HttpClient:
// POST /rpc/guildhall.v1.<Service>/<Method>, binary protobuf body (application/proto), Connect error
// JSON mapped to ConnectException with the guildhall.v1.ErrorDetail reason (contracts/errors.md).
// Typed per-service wrappers are generated later (Master Plan C35, protoc-gen-guild-csharp).

using System;
using System.Collections.Generic;
using System.Globalization;
using System.Net.Http;
using System.Net.Http.Headers;
using System.Text.Json;
using System.Threading;
using System.Threading.Tasks;
using Google.Protobuf;
using GuildHall.Core.Gen.V1;

namespace GuildHall.Core.Rpc;

/// <summary>Connect error codes (https://connectrpc.com/docs/protocol#error-codes).</summary>
public enum ConnectCode
{
    Unknown,
    Canceled,
    InvalidArgument,
    DeadlineExceeded,
    NotFound,
    AlreadyExists,
    PermissionDenied,
    ResourceExhausted,
    FailedPrecondition,
    Aborted,
    OutOfRange,
    Unimplemented,
    Internal,
    Unavailable,
    DataLoss,
    Unauthenticated,
}

/// <summary>An RPC failed. <see cref="Reason"/> is the lower_snake reason of contracts/errors.md.</summary>
public sealed class ConnectException : Exception
{
    public ConnectException(ConnectCode code, string message, ErrorDetail? detail, int httpStatus)
        : base(message)
    {
        Code = code;
        Detail = detail;
        HttpStatus = httpStatus;
    }

    public ConnectCode Code { get; }

    /// <summary>The guildhall.v1.ErrorDetail sent by guildd, if any.</summary>
    public ErrorDetail? Detail { get; }

    public int HttpStatus { get; }

    /// <summary>lower_snake reason (for example <c>privacy_ack_required</c>), or empty.</summary>
    public string Reason => Detail?.Reason ?? string.Empty;
}

/// <summary>Options of a <see cref="ConnectClient"/>.</summary>
public sealed class ConnectClientOptions
{
    /// <summary>Hub origin, for example https://guildhall.example.ts.net.</summary>
    public required Uri BaseAddress { get; init; }

    /// <summary>Returns the current access token, or null before sign-in.</summary>
    public Func<CancellationToken, ValueTask<string?>>? AccessToken { get; init; }

    /// <summary>Unary deadline sent as Connect-Timeout-Ms (Master Plan C1 default 10 s).</summary>
    public TimeSpan Timeout { get; init; } = TimeSpan.FromSeconds(10);

    /// <summary>Protocol version header of Dev Plan §2.5.</summary>
    public int ProtocolVersion { get; init; } = 1;
}

/// <summary>Connect protocol unary client over HttpClient (binary protobuf only).</summary>
public sealed class ConnectClient
{
    private const string ProtoContentType = "application/proto";
    private const string ErrorDetailTypeName = "guildhall.v1.ErrorDetail";

    private readonly HttpClient _http;
    private readonly ConnectClientOptions _options;

    public ConnectClient(HttpClient http, ConnectClientOptions options)
    {
        _http = http ?? throw new ArgumentNullException(nameof(http));
        _options = options ?? throw new ArgumentNullException(nameof(options));
    }

    /// <summary>
    /// Calls <c>guildhall.v1.{service}/{method}</c>, for example
    /// <c>CallAsync("MeService", "GetMe", new GetMeRequest(), GetMeResponse.Parser, ct)</c>.
    /// Extra headers carry, for example, the emergency-action re-authentication of Dev Plan §2.2.
    /// </summary>
    public async Task<TResponse> CallAsync<TRequest, TResponse>(
        string service,
        string method,
        TRequest request,
        MessageParser<TResponse> parser,
        CancellationToken cancellationToken = default,
        IReadOnlyDictionary<string, string>? headers = null)
        where TRequest : IMessage<TRequest>
        where TResponse : IMessage<TResponse>
    {
        ArgumentException.ThrowIfNullOrEmpty(service);
        ArgumentException.ThrowIfNullOrEmpty(method);
        ArgumentNullException.ThrowIfNull(request);
        ArgumentNullException.ThrowIfNull(parser);

        using var timeout = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
        timeout.CancelAfter(_options.Timeout);

        using var message = new HttpRequestMessage(HttpMethod.Post, new Uri(_options.BaseAddress, $"/rpc/guildhall.v1.{service}/{method}"));
        message.Content = new ByteArrayContent(request.ToByteArray());
        message.Content.Headers.ContentType = new MediaTypeHeaderValue(ProtoContentType);
        message.Headers.Accept.Add(new MediaTypeWithQualityHeaderValue(ProtoContentType));
        message.Headers.Add("Connect-Protocol-Version", "1");
        message.Headers.Add("Connect-Timeout-Ms", ((long)_options.Timeout.TotalMilliseconds).ToString(CultureInfo.InvariantCulture));
        message.Headers.Add("Guildhall-Protocol-Version", _options.ProtocolVersion.ToString(CultureInfo.InvariantCulture));
        if (_options.AccessToken is not null)
        {
            var token = await _options.AccessToken(timeout.Token).ConfigureAwait(false);
            if (!string.IsNullOrEmpty(token))
            {
                message.Headers.Authorization = new AuthenticationHeaderValue("Bearer", token);
            }
        }
        if (headers is not null)
        {
            foreach (var (name, value) in headers)
            {
                message.Headers.TryAddWithoutValidation(name, value);
            }
        }

        HttpResponseMessage response;
        try
        {
            response = await _http.SendAsync(message, HttpCompletionOption.ResponseContentRead, timeout.Token).ConfigureAwait(false);
        }
        catch (OperationCanceledException) when (!cancellationToken.IsCancellationRequested)
        {
            throw new ConnectException(ConnectCode.DeadlineExceeded, $"{service}/{method}: deadline exceeded", null, 0);
        }
        catch (HttpRequestException e)
        {
            throw new ConnectException(ConnectCode.Unavailable, $"{service}/{method}: {e.Message}", null, 0);
        }

        using (response)
        {
            var body = await response.Content.ReadAsByteArrayAsync(timeout.Token).ConfigureAwait(false);
            if (response.IsSuccessStatusCode)
            {
                return parser.ParseFrom(body);
            }
            throw ToException(service, method, (int)response.StatusCode, body);
        }
    }

    /// <summary>Maps a Connect unary error body (JSON) to a <see cref="ConnectException"/>.</summary>
    internal static ConnectException ToException(string service, string method, int httpStatus, byte[] body)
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
                foreach (var d in details.EnumerateArray())
                {
                    if (d.TryGetProperty("type", out var t) && t.GetString() == ErrorDetailTypeName &&
                        d.TryGetProperty("value", out var v) && v.ValueKind == JsonValueKind.String)
                    {
                        detail = ErrorDetail.Parser.ParseFrom(DecodeBase64(v.GetString()!));
                        break;
                    }
                }
            }
        }
        catch (JsonException)
        {
            // Not a Connect error body (for example a proxy page); keep the HTTP status mapping.
        }
        catch (InvalidProtocolBufferException)
        {
            // A malformed detail; the code and message still apply.
        }
        catch (FormatException)
        {
            // A detail value that is not base64; the code and message still apply.
        }
        return new ConnectException(code, text, detail, httpStatus);
    }

    private static byte[] DecodeBase64(string value)
    {
        // Connect sends unpadded standard base64; accept URL-safe and padded forms too.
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

    // Connect protocol: HTTP status to code when the body carries no code.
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
}
