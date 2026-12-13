package signer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// HubBackend is the interface Engine uses to communicate with guildd.
// Both *HubService (in-process) and *HubHTTPClient (loopback HTTP / Connect) implement it.
type HubBackend interface {
	GetSigningJobSpec(ctx context.Context, jobID string) (SigningJobSpec, error)
	GetDevinfoPin(ctx context.Context, teamID string) (DevinfoPin, error)
	RedeemTicket(ctx context.Context, token string, expectedJobID string) (TicketClaims, error)
	MintDevinfoReadToken(ctx context.Context, actor string) (secrets.Secret, error)
	OpenSession(ctx context.Context, jobID, nodeID string) (SigningSession, error)
	MarkSessionReady(ctx context.Context, jobID string) error
	CloseSession(ctx context.Context, in CloseSessionInput) error
	ListInterruptedSessions(ctx context.Context) ([]SigningSession, error)
	RecordSigningEvent(ctx context.Context, in RecordEventInput) (SigningEvent, error)
}

var (
	_ HubBackend = (*HubService)(nil)
	_ HubBackend = (*HubHTTPClient)(nil)
)

// HubHTTPClient connects guild-signer / signerd to guildd's InternalHTTPHandler over HTTP
// using Connect v2 for InternalSignerService.GetSigningJob and JSON endpoints for tickets,
// sessions, devinfo read tokens, and signing events.
type HubHTTPClient struct {
	baseURL       string
	bearerToken   secrets.Secret
	httpClient    *http.Client
	connectClient guildhallv1connect.InternalSignerServiceClient
}

// NewHubHTTPClient creates a HubHTTPClient targeting baseURL (e.g. "http://127.0.0.1:8480").
func NewHubHTTPClient(baseURL string, bearerToken secrets.Secret, httpClient *http.Client) *HubHTTPClient {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	var tokCopy secrets.Secret
	if !bearerToken.IsEmpty() {
		raw := bearerToken.Bytes()
		tokCopy = secrets.NewSecretBytes(raw)
		secrets.ZeroBytes(raw)
	}

	authedHTTP := &bearerRoundTripper{
		base:  httpClient.Transport,
		token: tokCopy,
	}
	wrappedClient := &http.Client{
		Transport: authedHTTP,
		Timeout:   httpClient.Timeout,
	}
	transport := connecthttp.NewTransport(wrappedClient, base)
	c := connect.NewClient(transport)
	return &HubHTTPClient{
		baseURL:       base,
		bearerToken:   tokCopy,
		httpClient:    wrappedClient,
		connectClient: guildhallv1connect.NewInternalSignerServiceClient(c),
	}
}

// Zero wipes the client's bearer token bytes.
func (c *HubHTTPClient) Zero() {
	c.bearerToken.Zero()
}

type bearerRoundTripper struct {
	base  http.RoundTripper
	token secrets.Secret
}

func (rt *bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	cloned := req.Clone(req.Context())
	if !rt.token.IsEmpty() && cloned.Header.Get("Authorization") == "" {
		cloned.Header.Set("Authorization", "Bearer "+rt.token.Value())
	}
	return base.RoundTrip(cloned)
}

// GetSigningJobSpec calls Connect InternalSignerService.GetSigningJob.
func (c *HubHTTPClient) GetSigningJobSpec(ctx context.Context, jobID string) (SigningJobSpec, error) {
	resp, err := c.connectClient.GetSigningJob(ctx, &v1.GetSigningJobRequest{JobId: jobID})
	if err != nil {
		return SigningJobSpec{}, wireErrorFromConnect(err)
	}
	return SigningJobSpecFromProto(resp), nil
}

// GetDevinfoPin fetches the active devinfo pin from guildd.
func (c *HubHTTPClient) GetDevinfoPin(ctx context.Context, teamID string) (DevinfoPin, error) {
	u := c.baseURL + "/internal/signer/v1/pin"
	if teamID != "" {
		u += "?team_id=" + teamID
	}
	var pin DevinfoPin
	if err := c.doJSON(ctx, http.MethodGet, u, nil, &pin); err != nil {
		return DevinfoPin{}, err
	}
	return pin, nil
}

// RedeemTicket redeems a single-use Ed25519 signing ticket with guildd.
func (c *HubHTTPClient) RedeemTicket(ctx context.Context, token string, expectedJobID string) (TicketClaims, error) {
	var claims TicketClaims
	err := c.doJSON(ctx, http.MethodPost, c.baseURL+"/internal/signer/v1/tickets/redeem", map[string]string{
		"token":  token,
		"job_id": expectedJobID,
	}, &claims)
	return claims, err
}

// MintDevinfoReadToken requests a narrowed `contents: read` token for `guild-devinfo`.
func (c *HubHTTPClient) MintDevinfoReadToken(ctx context.Context, actor string) (secrets.Secret, error) {
	var out struct {
		Token string `json:"token"`
	}
	if err := c.doJSON(ctx, http.MethodPost, c.baseURL+"/internal/signer/v1/devinfo-token", map[string]string{
		"actor": actor,
	}, &out); err != nil {
		return secrets.Secret{}, err
	}
	return secrets.NewSecret(out.Token), nil
}

// OpenSession opens a signing_session row in guildd.
func (c *HubHTTPClient) OpenSession(ctx context.Context, jobID, nodeID string) (SigningSession, error) {
	var sess SigningSession
	err := c.doJSON(ctx, http.MethodPost, c.baseURL+"/internal/signer/v1/sessions/open", map[string]string{
		"job_id":  jobID,
		"node_id": nodeID,
	}, &sess)
	return sess, err
}

// MarkSessionReady transitions a signing_session row to `ready`.
func (c *HubHTTPClient) MarkSessionReady(ctx context.Context, jobID string) error {
	return c.doJSON(ctx, http.MethodPost, c.baseURL+"/internal/signer/v1/sessions/ready", map[string]string{
		"job_id": jobID,
	}, nil)
}

// CloseSession closes a signing_session row and audits cleanup.
func (c *HubHTTPClient) CloseSession(ctx context.Context, in CloseSessionInput) error {
	return c.doJSON(ctx, http.MethodPost, c.baseURL+"/internal/signer/v1/sessions/close", in, nil)
}

// ListInterruptedSessions lists all signing_session rows requiring crash recovery.
func (c *HubHTTPClient) ListInterruptedSessions(ctx context.Context) ([]SigningSession, error) {
	var out struct {
		Sessions []SigningSession `json:"sessions"`
	}
	if err := c.doJSON(ctx, http.MethodGet, c.baseURL+"/internal/signer/v1/sessions/interrupted", nil, &out); err != nil {
		return nil, err
	}
	return out.Sessions, nil
}

// RecordSigningEvent persists a signing_events row and signing.decrypt audit record.
func (c *HubHTTPClient) RecordSigningEvent(ctx context.Context, in RecordEventInput) (SigningEvent, error) {
	var ev SigningEvent
	err := c.doJSON(ctx, http.MethodPost, c.baseURL+"/internal/signer/v1/events", in, &ev)
	return ev, err
}

func (c *HubHTTPClient) doJSON(ctx context.Context, method, endpoint string, body any, dst any) error {
	var reqBody io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reqBody = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reqBody)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("signer: hub request %s %s: %w", method, endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var errBody struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(respBytes, &errBody)
		code := connectCodeFromHTTPStatus(resp.StatusCode)
		msg := errBody.Message
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return &WireError{
			Code:    code,
			Reason:  errBody.Reason,
			Message: msg,
		}
	}
	if dst != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, dst); err != nil {
			return fmt.Errorf("signer: decode hub response: %w", err)
		}
	}
	return nil
}

func connectCodeFromHTTPStatus(status int) connect.Code {
	switch status {
	case http.StatusBadRequest:
		return connect.CodeInvalidArgument
	case http.StatusUnauthorized:
		return connect.CodeUnauthenticated
	case http.StatusForbidden:
		return connect.CodePermissionDenied
	case http.StatusNotFound:
		return connect.CodeNotFound
	case http.StatusPreconditionFailed:
		return connect.CodeFailedPrecondition
	case http.StatusServiceUnavailable:
		return connect.CodeUnavailable
	default:
		return connect.CodeInternal
	}
}

func wireErrorFromConnect(err error) error {
	if err == nil {
		return nil
	}
	reason := ReasonFromConnectError(err)
	var ce *connect.Error
	if errors.As(err, &ce) {
		return &WireError{
			Code:    ce.Code(),
			Reason:  reason,
			Message: ce.Message(),
			Cause:   err,
		}
	}
	return err
}
