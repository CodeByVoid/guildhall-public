package nodes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// HTTPError is returned by node client helpers when the hub responds with a non-2xx JSON error.
type HTTPError struct {
	Status int
	Reason string
	Msg    string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("nodes http %d (%s): %s", e.Status, e.Reason, e.Msg)
}

// EnrolledCredentials holds a build node's issued mTLS certificate, keypair, and hub pin.
type EnrolledCredentials struct {
	NodeID       string
	ClientCert   tls.Certificate
	CertPEM      []byte
	KeyPEM       []byte
	CACertPEM    []byte
	CertSHA256   string
	CertNotAfter int64
	HeartbeatS   int32
	HubPin       string
}

// TLSConfig returns a pinned TLS 1.3 mTLS config suitable for dialing /node/v1/ws and side channels.
func (c *EnrolledCredentials) TLSConfig(now func() time.Time) *tls.Config {
	return PinnedTLSConfig(c.HubPin, &c.ClientCert, now)
}

// EnrollNode performs pinned TLS 1.3 enrollment against POST /node/v1/register using a newly
// generated ECDSA P-256 keypair and CSR, verifying the hub's CA SHA-256 pin before sending the
// one-time token.
func EnrollNode(
	ctx context.Context,
	hubBaseURL string,
	hubPin string,
	req RegisterRequest,
	now func() time.Time,
) (*EnrolledCredentials, error) {
	var keyPEM []byte
	if strings.TrimSpace(req.CSRPEM) == "" {
		_, kp, csrPEM, err := GenerateNodeKeyAndCSR(req.Name)
		if err != nil {
			return nil, err
		}
		keyPEM = kp
		req.CSRPEM = string(csrPEM)
	}

	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("nodes: marshal register request: %w", err)
	}

	httpClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: PinnedTLSConfig(hubPin, nil, now),
		},
		Timeout: 15 * time.Second,
	}
	defer httpClient.CloseIdleConnections()

	endpoint := strings.TrimRight(hubBaseURL, "/") + PathRegister
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("nodes: build register request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("nodes: read register response: %w", err)
	}
	if resp.StatusCode != http.StatusCreated {
		var eb httpErrorBody
		_ = json.Unmarshal(rawResp, &eb)
		return nil, &HTTPError{Status: resp.StatusCode, Reason: eb.Reason, Msg: eb.Message}
	}

	var rr RegisterResponse
	if err := json.Unmarshal(rawResp, &rr); err != nil {
		return nil, fmt.Errorf("nodes: decode register response: %w", err)
	}

	creds := &EnrolledCredentials{
		NodeID:       rr.NodeID,
		CertPEM:      []byte(rr.ClientCertPEM),
		KeyPEM:       keyPEM,
		CACertPEM:    []byte(rr.CACertPEM),
		CertSHA256:   rr.CertSHA256,
		CertNotAfter: rr.CertNotAfter,
		HeartbeatS:   rr.HeartbeatS,
		HubPin:       hubPin,
	}
	if len(keyPEM) > 0 {
		tlsCert, err := tls.X509KeyPair(creds.CertPEM, creds.KeyPEM)
		if err != nil {
			return nil, fmt.Errorf("nodes: build mTLS keypair: %w", err)
		}
		creds.ClientCert = tlsCert
	}
	return creds, nil
}

// RenewNodeCert renews an enrolled node's mTLS client certificate over POST /node/v1/renew
// using its existing valid mTLS certificate and a newly generated ECDSA P-256 keypair + CSR.
func RenewNodeCert(ctx context.Context, hubBaseURL string, creds *EnrolledCredentials, now func() time.Time) (*EnrolledCredentials, error) {
	_, keyPEM, csrPEM, err := GenerateNodeKeyAndCSR(creds.NodeID)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(RenewRequest{CSRPEM: string(csrPEM)})
	if err != nil {
		return nil, err
	}

	httpClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: creds.TLSConfig(now)},
		Timeout:   15 * time.Second,
	}
	defer httpClient.CloseIdleConnections()

	endpoint := strings.TrimRight(hubBaseURL, "/") + PathRenew
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		var eb httpErrorBody
		_ = json.Unmarshal(rawResp, &eb)
		return nil, &HTTPError{Status: resp.StatusCode, Reason: eb.Reason, Msg: eb.Message}
	}
	var rr RenewResponse
	if err := json.Unmarshal(rawResp, &rr); err != nil {
		return nil, err
	}
	tlsCert, err := tls.X509KeyPair([]byte(rr.ClientCertPEM), keyPEM)
	if err != nil {
		return nil, err
	}
	return &EnrolledCredentials{
		NodeID:       rr.NodeID,
		ClientCert:   tlsCert,
		CertPEM:      []byte(rr.ClientCertPEM),
		KeyPEM:       keyPEM,
		CACertPEM:    []byte(rr.CACertPEM),
		CertSHA256:   rr.CertSHA256,
		CertNotAfter: rr.CertNotAfter,
		HeartbeatS:   creds.HeartbeatS,
		HubPin:       creds.HubPin,
	}, nil
}

// DownloadJobBundle fetches GET /node/v1/jobs/{jobID}/bundle over pinned mTLS and verifies X-Guild-SHA256.
func DownloadJobBundle(ctx context.Context, hubBaseURL, jobID string, creds *EnrolledCredentials, now func() time.Time) (data []byte, digest string, err error) {
	httpClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: creds.TLSConfig(now)},
		Timeout:   30 * time.Second,
	}
	defer httpClient.CloseIdleConnections()

	url := strings.TrimRight(hubBaseURL, "/") + PathJobsPrefix + jobID + "/bundle"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		var eb httpErrorBody
		_ = json.NewDecoder(resp.Body).Decode(&eb)
		return nil, "", &HTTPError{Status: resp.StatusCode, Reason: eb.Reason, Msg: eb.Message}
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(raw)
	gotSHA := hex.EncodeToString(sum[:])
	if wantSHA := strings.ToLower(strings.TrimSpace(resp.Header.Get("X-Guild-SHA256"))); wantSHA != "" && wantSHA != gotSHA {
		return nil, "", fmt.Errorf("nodes: downloaded bundle sha mismatch (got %s, header %s)", gotSHA, wantSHA)
	}
	return raw, gotSHA, nil
}

// DownloadJobPatch fetches GET /node/v1/jobs/{jobID}/patch over pinned mTLS.
func DownloadJobPatch(ctx context.Context, hubBaseURL, jobID string, creds *EnrolledCredentials, now func() time.Time) ([]byte, string, error) {
	httpClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: creds.TLSConfig(now)},
		Timeout:   30 * time.Second,
	}
	defer httpClient.CloseIdleConnections()

	url := strings.TrimRight(hubBaseURL, "/") + PathJobsPrefix + jobID + "/patch"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		var eb httpErrorBody
		_ = json.NewDecoder(resp.Body).Decode(&eb)
		return nil, "", &HTTPError{Status: resp.StatusCode, Reason: eb.Reason, Msg: eb.Message}
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:]), nil
}

// UploadJobArtifact uploads an artifact to PUT /node/v1/jobs/{jobID}/artifacts/{name} over pinned mTLS
// with X-Guild-SHA256 verification.
func UploadJobArtifact(ctx context.Context, hubBaseURL, jobID, name string, body []byte, creds *EnrolledCredentials, now func() time.Time) (digest string, size int64, err error) {
	sum := sha256.Sum256(body)
	shaHex := hex.EncodeToString(sum[:])

	httpClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: creds.TLSConfig(now)},
		Timeout:   30 * time.Second,
	}
	defer httpClient.CloseIdleConnections()

	url := strings.TrimRight(hubBaseURL, "/") + PathJobsPrefix + jobID + "/artifacts/" + name
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("X-Guild-SHA256", shaHex)

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusCreated {
		var eb httpErrorBody
		_ = json.NewDecoder(resp.Body).Decode(&eb)
		return "", 0, &HTTPError{Status: resp.StatusCode, Reason: eb.Reason, Msg: eb.Message}
	}
	var ar artifactUploadResponse
	if err := json.NewDecoder(resp.Body).Decode(&ar); err != nil {
		return "", 0, err
	}
	return ar.SHA256, ar.SizeBytes, nil
}
