package winbuild

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	// HeaderAgentToken authenticates host-only HTTP/TLS requests between hub guild-buildd and guild-winagent.
	HeaderAgentToken = "X-Guild-Agent-Token"
	// HeaderArtifactSHA256 carries the lowercase hex SHA-256 digest of a downloaded artifact.
	HeaderArtifactSHA256 = "X-Guild-SHA256"
)

// AgentServerConfig configures the `guild-winagent` HTTP/TLS server (WP-117).
type AgentServerConfig struct {
	Version      string
	Runner       *Runner
	Prober       *WindowsProber
	ArtifactsDir string
	AuthToken    string
	Logger       *slog.Logger
}

// AgentServer serves the WP-117 Windows VM agent HTTP/TLS API:
//   - GET  /healthz                  health & capability probe
//   - POST /jobs                     multipart job spec + optional `.tar.gz` source + log streaming (NDJSON or JSON)
//   - GET  /jobs/{id}/logs           full scrubbed logs of a completed job
//   - GET  /jobs/{id}/artifacts/{nm} artifact download with X-Guild-SHA256
//   - DELETE /jobs/{id}              cleanup retained job artifacts
type AgentServer struct {
	version      string
	runner       *Runner
	prober       *WindowsProber
	artifactsDir string
	authToken    string
	logger       *slog.Logger
	startedAt    time.Time

	mu     sync.Mutex
	busy   bool
	jobs   map[string]*storedJobRecord
	mux    *http.ServeMux
	cached []string
}

type storedJobRecord struct {
	result       *JobResult
	artifactsDir string
}

// NewAgentServer builds an HTTP handler for `cmd/guild-winagent`.
func NewAgentServer(cfg AgentServerConfig) (*AgentServer, error) {
	if cfg.Runner == nil {
		return nil, errors.New("winbuild: AgentServer requires a non-nil Runner")
	}
	artDir := strings.TrimSpace(cfg.ArtifactsDir)
	if artDir == "" {
		artDir = filepath.Join(cfg.Runner.WorkRoot(), "_artifacts")
	}
	absArtDir, err := filepath.Abs(artDir)
	if err != nil {
		return nil, fmt.Errorf("winbuild: resolve artifacts dir: %w", err)
	}
	if err := os.MkdirAll(absArtDir, 0o750); err != nil {
		return nil, fmt.Errorf("winbuild: create artifacts dir: %w", err)
	}
	ver := strings.TrimSpace(cfg.Version)
	if ver == "" {
		ver = DefaultNodeVersion
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	s := &AgentServer{
		version:      ver,
		runner:       cfg.Runner,
		prober:       cfg.Prober,
		artifactsDir: absArtDir,
		authToken:    strings.TrimSpace(cfg.AuthToken),
		logger:       logger,
		startedAt:    time.Now(),
		jobs:         make(map[string]*storedJobRecord),
		mux:          http.NewServeMux(),
	}
	s.mux.HandleFunc("/healthz", s.handleHealthz)
	s.mux.HandleFunc("/jobs", s.handleJobs)
	s.mux.HandleFunc("/jobs/", s.handleJobSubresource)
	return s, nil
}

// ServeHTTP implements http.Handler.
func (s *AgentServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *AgentServer) authorize(w http.ResponseWriter, r *http.Request) bool {
	if s.authToken == "" {
		return true
	}
	got := strings.TrimSpace(r.Header.Get(HeaderAgentToken))
	if subtle.ConstantTimeCompare([]byte(got), []byte(s.authToken)) != 1 {
		writeAgentJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "unauthorized",
		})
		return false
	}
	return true
}

func (s *AgentServer) capabilities(ctx context.Context) []string {
	s.mu.Lock()
	if len(s.cached) > 0 {
		out := append([]string(nil), s.cached...)
		s.mu.Unlock()
		return out
	}
	s.mu.Unlock()

	var caps []string
	if s.prober != nil {
		rep := s.prober.Probe(ctx)
		caps = rep.Capabilities
	} else {
		caps = []string{"os:" + runtime.GOOS, "arch:" + runtime.GOARCH}
	}
	s.mu.Lock()
	s.cached = append([]string(nil), caps...)
	s.mu.Unlock()
	return caps
}

func (s *AgentServer) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAgentJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET required"})
		return
	}
	s.mu.Lock()
	busy := s.busy
	s.mu.Unlock()

	writeAgentJSON(w, http.StatusOK, HealthResponse{
		Status:       "ok",
		Version:      s.version,
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		Capabilities: s.capabilities(r.Context()),
		Busy:         busy,
		UptimeMs:     time.Since(s.startedAt).Milliseconds(),
	})
}

// streamEnvelope is one NDJSON line emitted by `POST /jobs` when the caller sets
// `Accept: application/x-ndjson`.
type streamEnvelope struct {
	Type   string     `json:"type"` // "log" | "result"
	Log    *LogChunk  `json:"log,omitempty"`
	Result *JobResult `json:"result,omitempty"`
}

func (s *AgentServer) handleJobs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAgentJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	if !s.authorize(w, r) {
		return
	}

	// Enforce strict single-job execution inside the VM (one build slot).
	s.mu.Lock()
	if s.busy {
		s.mu.Unlock()
		writeAgentJSON(w, http.StatusConflict, map[string]string{"error": "agent busy with another job"})
		return
	}
	s.busy = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.busy = false
		s.mu.Unlock()
	}()

	req, srcReader, cleanupSrc, err := parseJobHTTPRequest(r)
	if err != nil {
		writeAgentJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	defer cleanupSrc()

	if strings.TrimSpace(req.JobID) == "" {
		req.JobID = fmt.Sprintf("winjob_%d", time.Now().UTC().UnixNano())
	}
	safeID := SanitizeFilePart(req.JobID, "winjob")
	jobArtDir := filepath.Join(s.artifactsDir, safeID)

	streamNDJSON := strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/x-ndjson")
	var (
		writeMu sync.Mutex
		flusher http.Flusher
	)
	if streamNDJSON {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		flusher, _ = w.(http.Flusher)
	}

	hooks := RunHooks{
		PreserveArtifactsDir: jobArtDir,
	}
	if streamNDJSON {
		hooks.OnLogChunk = func(_ context.Context, chunk LogChunk) error {
			writeMu.Lock()
			defer writeMu.Unlock()
			_ = json.NewEncoder(w).Encode(streamEnvelope{Type: "log", Log: &chunk})
			if flusher != nil {
				flusher.Flush()
			}
			return nil
		}
	}

	res, runErr := s.runner.Execute(r.Context(), req, srcReader, hooks)
	if res == nil {
		res = &JobResult{
			JobID:     req.JobID,
			ExitCode:  1,
			Outcome:   OutcomeFailed,
			EndReason: ReasonPrepareFailed,
			Summary:   fmt.Sprintf("execution error: %v", runErr),
		}
	}

	for i := range res.Artifacts {
		res.Artifacts[i].DownloadURL = fmt.Sprintf("/jobs/%s/artifacts/%s", safeID, res.Artifacts[i].Name)
	}

	s.mu.Lock()
	s.jobs[safeID] = &storedJobRecord{
		result:       res,
		artifactsDir: jobArtDir,
	}
	s.mu.Unlock()

	if streamNDJSON {
		writeMu.Lock()
		_ = json.NewEncoder(w).Encode(streamEnvelope{Type: "result", Result: res})
		if flusher != nil {
			flusher.Flush()
		}
		writeMu.Unlock()
		return
	}

	status := http.StatusOK
	if errors.Is(runErr, ErrSigningNotAllowed) {
		status = http.StatusForbidden
	}
	writeAgentJSON(w, status, res)
}

func (s *AgentServer) handleJobSubresource(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(w, r) {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/jobs/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeAgentJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}
	safeID := SanitizeFilePart(parts[0], "")
	if safeID == "" {
		writeAgentJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid job id"})
		return
	}

	// DELETE /jobs/{id}
	if len(parts) == 1 && r.Method == http.MethodDelete {
		s.mu.Lock()
		rec := s.jobs[safeID]
		delete(s.jobs, safeID)
		s.mu.Unlock()
		if rec != nil && rec.artifactsDir != "" {
			_ = SafeRemoveTree(s.artifactsDir, rec.artifactsDir)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	s.mu.Lock()
	rec := s.jobs[safeID]
	s.mu.Unlock()
	if rec == nil {
		writeAgentJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}

	// GET /jobs/{id}/logs
	if len(parts) == 2 && parts[1] == "logs" && r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, rec.result.Logs)
		return
	}

	// GET /jobs/{id}/artifacts/{name}
	if len(parts) == 3 && parts[1] == "artifacts" && r.Method == http.MethodGet {
		artName := SanitizeFilePart(parts[2], "")
		if artName == "" || artName != parts[2] {
			writeAgentJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid artifact name"})
			return
		}
		targetPath, err := SafeSubdir(rec.artifactsDir, artName)
		if err != nil {
			writeAgentJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid artifact path"})
			return
		}
		sha, sz, err := HashFileSHA256(targetPath)
		if err != nil {
			writeAgentJSON(w, http.StatusNotFound, map[string]string{"error": "artifact not found"})
			return
		}
		f, err := os.Open(targetPath)
		if err != nil {
			writeAgentJSON(w, http.StatusNotFound, map[string]string{"error": "artifact not found"})
			return
		}
		defer func() { _ = f.Close() }()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", sz))
		w.Header().Set(HeaderArtifactSHA256, sha)
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, f)
		return
	}

	writeAgentJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
}

func parseJobHTTPRequest(r *http.Request) (JobRequest, io.Reader, func(), error) {
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.HasPrefix(ct, "application/json") {
		var req JobRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
			return JobRequest{}, nil, func() {}, fmt.Errorf("decode JSON job request: %w", err)
		}
		return req, nil, func() {}, nil
	}

	mr, err := r.MultipartReader()
	if err != nil {
		return JobRequest{}, nil, func() {}, fmt.Errorf("parse multipart job request: %w", err)
	}

	var (
		req        JobRequest
		hasSpec    bool
		srcTmpFile *os.File
		srcTmpPath string
	)
	cleanup := func() {
		if srcTmpFile != nil {
			_ = srcTmpFile.Close()
		}
		if srcTmpPath != "" {
			_ = os.Remove(srcTmpPath)
		}
	}

	for {
		part, perr := mr.NextPart()
		if errors.Is(perr, io.EOF) {
			break
		}
		if perr != nil {
			cleanup()
			return JobRequest{}, nil, func() {}, fmt.Errorf("read multipart section: %w", perr)
		}
		switch part.FormName() {
		case "spec":
			if derr := json.NewDecoder(io.LimitReader(part, 4<<20)).Decode(&req); derr != nil {
				_ = part.Close()
				cleanup()
				return JobRequest{}, nil, func() {}, fmt.Errorf("decode job spec: %w", derr)
			}
			hasSpec = true
		case "signing":
			var mat SigningMaterial
			if derr := json.NewDecoder(io.LimitReader(part, 16<<20)).Decode(&mat); derr != nil {
				_ = part.Close()
				cleanup()
				return JobRequest{}, nil, func() {}, fmt.Errorf("decode signing channel payload: %w", derr)
			}
			req.Signing = &mat
		case "source":
			tf, terr := os.CreateTemp("", "guild-winagent-src-*.tar.gz")
			if terr != nil {
				_ = part.Close()
				cleanup()
				return JobRequest{}, nil, func() {}, fmt.Errorf("create temp archive file: %w", terr)
			}
			srcTmpFile = tf
			srcTmpPath = tf.Name()
			if _, cerr := io.Copy(tf, io.LimitReader(part, DefaultMaxArchiveBytes+1)); cerr != nil {
				_ = part.Close()
				cleanup()
				return JobRequest{}, nil, func() {}, fmt.Errorf("buffer source tarball: %w", cerr)
			}
			if _, serr := tf.Seek(0, io.SeekStart); serr != nil {
				_ = part.Close()
				cleanup()
				return JobRequest{}, nil, func() {}, fmt.Errorf("rewind source tarball: %w", serr)
			}
		}
		_ = part.Close()
	}

	if !hasSpec {
		cleanup()
		return JobRequest{}, nil, func() {}, errors.New("missing multipart field 'spec'")
	}
	return req, srcTmpFile, cleanup, nil
}

func writeAgentJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// AgentClient communicates with a running `guild-winagent` instance over HTTP/TLS.
type AgentClient struct {
	BaseURL    string
	AuthToken  string
	HTTPClient *http.Client
}

func (c *AgentClient) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 0} // Streaming jobs use request context timeouts.
}

// Health queries `GET /healthz` once.
func (c *AgentClient) Health(ctx context.Context) (*HealthResponse, error) {
	endpoint := strings.TrimRight(c.BaseURL, "/") + "/healthz"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if c.AuthToken != "" {
		req.Header.Set(HeaderAgentToken, c.AuthToken)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("winagent /healthz HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var hr HealthResponse
	if err := json.NewDecoder(resp.Body).Decode(&hr); err != nil {
		return nil, fmt.Errorf("decode /healthz: %w", err)
	}
	if hr.Status != "ok" {
		return nil, fmt.Errorf("winagent unhealthy status %q", hr.Status)
	}
	return &hr, nil
}

// WaitHealthy polls `GET /healthz` until it succeeds or timeout expires (Dev Plan §4.6: <= 90 s).
func (c *AgentClient) WaitHealthy(ctx context.Context, timeout, pollInterval time.Duration) (*HealthResponse, error) {
	if timeout <= 0 {
		timeout = DefaultHealthTimeout
	}
	if pollInterval <= 0 {
		pollInterval = DefaultHealthPollInterval
	}
	deadlineCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var lastErr error
	for {
		hr, err := c.Health(deadlineCtx)
		if err == nil {
			return hr, nil
		}
		lastErr = err
		select {
		case <-deadlineCtx.Done():
			if lastErr != nil {
				return nil, fmt.Errorf("winagent healthz unreachable after %s: %w", timeout, lastErr)
			}
			return nil, deadlineCtx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// RunJob posts a job spec and optional `.tar.gz` source archive to `POST /jobs`, streaming NDJSON
// log chunks into hooks.OnLogChunk and optionally downloading verified artifacts into hooks.ArtifactDestDir.
func (c *AgentClient) RunJob(ctx context.Context, req JobRequest, srcTarGz io.Reader, hooks RunHooks) (*JobResult, error) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)

	go func() {
		defer func() { _ = pw.Close() }()
		specPart, err := mw.CreateFormField("spec")
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if err := json.NewEncoder(specPart).Encode(req); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if srcTarGz != nil {
			srcPart, err := mw.CreateFormFile("source", "source.tar.gz")
			if err != nil {
				_ = pw.CloseWithError(err)
				return
			}
			if _, err := io.Copy(srcPart, srcTarGz); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
		}
		if err := mw.Close(); err != nil {
			_ = pw.CloseWithError(err)
		}
	}()

	endpoint := strings.TrimRight(c.BaseURL, "/") + "/jobs"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, pr)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", mw.FormDataContentType())
	httpReq.Header.Set("Accept", "application/x-ndjson")
	if c.AuthToken != "" {
		httpReq.Header.Set(HeaderAgentToken, c.AuthToken)
	}

	resp, err := c.httpClient().Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("winagent POST /jobs: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("winagent POST /jobs HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var result *JobResult
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var env streamEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			return nil, fmt.Errorf("decode winagent stream frame: %w", err)
		}
		switch env.Type {
		case "log":
			if env.Log != nil && hooks.OnLogChunk != nil {
				_ = hooks.OnLogChunk(ctx, *env.Log)
			}
		case "result":
			result = env.Result
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read winagent stream: %w", err)
	}
	if result == nil {
		return nil, errors.New("winagent stream ended without JobResult")
	}

	// Download collected artifacts with SHA-256 verification when requested.
	if hooks.ArtifactDestDir != "" && len(result.Artifacts) > 0 {
		if err := os.MkdirAll(hooks.ArtifactDestDir, 0o750); err != nil {
			return result, fmt.Errorf("create artifact dest dir: %w", err)
		}
		for i := range result.Artifacts {
			dst := filepath.Join(hooks.ArtifactDestDir, SanitizeFilePart(result.Artifacts[i].Name, "artifact"))
			if err := c.DownloadArtifact(ctx, result.JobID, result.Artifacts[i].Name, result.Artifacts[i].SHA256, dst); err != nil {
				return result, fmt.Errorf("download artifact %q: %w", result.Artifacts[i].Name, err)
			}
			result.Artifacts[i].AbsPath = dst
		}
	}

	return result, nil
}

// DownloadArtifact fetches `GET /jobs/{jobID}/artifacts/{name}` to destPath and verifies SHA-256.
func (c *AgentClient) DownloadArtifact(ctx context.Context, jobID, name, expectedSHA256, destPath string) error {
	safeID := SanitizeFilePart(jobID, "winjob")
	safeName := SanitizeFilePart(name, "artifact")
	endpoint := strings.TrimRight(c.BaseURL, "/") + fmt.Sprintf("/jobs/%s/artifacts/%s", safeID, safeName)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if c.AuthToken != "" {
		req.Header.Set(HeaderAgentToken, c.AuthToken)
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("winagent artifact download HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	if err := os.MkdirAll(filepath.Dir(destPath), 0o750); err != nil {
		return err
	}
	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, cerr := io.Copy(f, resp.Body)
	closeErr := f.Close()
	if cerr != nil {
		_ = os.Remove(destPath)
		return cerr
	}
	if closeErr != nil {
		_ = os.Remove(destPath)
		return closeErr
	}

	gotSHA, _, err := HashFileSHA256(destPath)
	if err != nil {
		_ = os.Remove(destPath)
		return err
	}
	headerSHA := strings.ToLower(strings.TrimSpace(resp.Header.Get(HeaderArtifactSHA256)))
	wantSHA := strings.ToLower(strings.TrimSpace(expectedSHA256))
	if wantSHA != "" && gotSHA != wantSHA {
		_ = os.Remove(destPath)
		return fmt.Errorf("artifact %q sha256 mismatch (got %s, want %s)", name, gotSHA, wantSHA)
	}
	if headerSHA != "" && gotSHA != headerSHA {
		_ = os.Remove(destPath)
		return fmt.Errorf("artifact %q header sha256 mismatch (got %s, header %s)", name, gotSHA, headerSHA)
	}
	return nil
}

// CleanupJob issues `DELETE /jobs/{jobID}` to release retained artifacts on the VM agent.
func (c *AgentClient) CleanupJob(ctx context.Context, jobID string) error {
	safeID := SanitizeFilePart(jobID, "winjob")
	endpoint := strings.TrimRight(c.BaseURL, "/") + "/jobs/" + safeID
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	if c.AuthToken != "" {
		req.Header.Set(HeaderAgentToken, c.AuthToken)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return nil
}
