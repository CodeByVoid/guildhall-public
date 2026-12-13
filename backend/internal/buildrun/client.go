package buildrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
)

// Client talks to guildd's buildq runner endpoints over the Unix domain socket ($GH/run/buildd.sock).
type Client struct {
	socketPath string
	httpClient *http.Client
	pollClient *http.Client
}

// NewClient constructs a Unix-socket Client targeting socketPath.
func NewClient(socketPath string) *Client {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socketPath)
	}
	shortTr := &http.Transport{DialContext: dial}
	pollTr := &http.Transport{DialContext: dial}
	return &Client{
		socketPath: socketPath,
		httpClient: &http.Client{Transport: shortTr, Timeout: 15 * time.Second},
		pollClient: &http.Client{Transport: pollTr}, // bounded by per-request ctx
	}
}

// Close releases idle connections.
func (c *Client) Close() {
	c.httpClient.CloseIdleConnections()
	c.pollClient.CloseIdleConnections()
}

// Hello announces this guild-buildd instance to guildd.
func (c *Client) Hello(ctx context.Context, req buildq.RunnerHelloRequest) (buildq.RunnerHelloResponse, error) {
	var resp buildq.RunnerHelloResponse
	err := c.postJSON(ctx, c.httpClient, "/runner/v1/hello", req, &resp)
	return resp, err
}

// ClaimNext long-polls guildd for the next assigned job. Returns (nil, nil) on empty poll timeout.
func (c *Client) ClaimNext(ctx context.Context, runnerID string, wait time.Duration) (*buildq.ClaimedJob, error) {
	if wait <= 0 {
		wait = buildq.DefaultClaimPollTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, wait+5*time.Second)
	defer cancel()

	body, err := json.Marshal(buildq.RunnerClaimRequest{
		RunnerID: runnerID,
		WaitMs:   wait.Milliseconds(),
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://unix/runner/v1/claim", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	res, err := c.pollClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()

	if res.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	if res.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return nil, fmt.Errorf("buildrun: claim status %d: %s", res.StatusCode, string(raw))
	}
	var job buildq.ClaimedJob
	if err := json.NewDecoder(res.Body).Decode(&job); err != nil {
		return nil, fmt.Errorf("buildrun: decode claimed job: %w", err)
	}
	return &job, nil
}

// ReportState notifies guildd that jobID entered Preparing or Running.
func (c *Client) ReportState(ctx context.Context, jobID string, state buildq.State, label string) error {
	return c.postJSON(ctx, c.httpClient, "/runner/v1/jobs/"+jobID+"/state", buildq.RunnerStateRequest{
		State: state,
		Label: label,
	}, nil)
}

// Heartbeat reports progress and checks whether cancellation was requested.
func (c *Client) Heartbeat(ctx context.Context, jobID, runnerID, label string) (bool, error) {
	var resp buildq.RunnerHeartbeatResponse
	err := c.postJSON(ctx, c.httpClient, "/runner/v1/jobs/"+jobID+"/heartbeat", buildq.RunnerHeartbeatRequest{
		RunnerID: runnerID,
		Label:    label,
	}, &resp)
	return resp.CancelRequested, err
}

// WatchCancel long-polls until cancellation is requested for jobID or ctx is cancelled.
func (c *Client) WatchCancel(ctx context.Context, jobID string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/runner/v1/jobs/"+jobID+"/cancel-watch", nil)
	if err != nil {
		return false, err
	}
	res, err := c.pollClient.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("buildrun: cancel-watch status %d", res.StatusCode)
	}
	var resp buildq.RunnerHeartbeatResponse
	if err := json.NewDecoder(res.Body).Decode(&resp); err != nil {
		return false, err
	}
	return resp.CancelRequested, nil
}

// AppendLog uploads one batched log chunk to guildd.
func (c *Client) AppendLog(ctx context.Context, chunk buildq.LogChunk) error {
	return c.postJSON(ctx, c.httpClient, "/runner/v1/jobs/"+chunk.JobID+"/logs", chunk, nil)
}

// Finish reports final exit code, state, summary, and duration to guildd.
func (c *Client) Finish(ctx context.Context, jobID string, rep buildq.FinishReport) error {
	return c.postJSON(ctx, c.httpClient, "/runner/v1/jobs/"+jobID+"/finish", rep, nil)
}

func (c *Client) postJSON(ctx context.Context, hc *http.Client, path string, in any, out any) error {
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix"+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return fmt.Errorf("buildrun: POST %s status %d: %s", path, res.StatusCode, string(errBody))
	}
	if out != nil {
		if err := json.NewDecoder(res.Body).Decode(out); err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("buildrun: decode %s response: %w", path, err)
		}
	}
	return nil
}
