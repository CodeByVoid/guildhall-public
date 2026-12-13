package buildq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	connect "connectrpc.com/connect/v2"
)

// Internal HTTP path prefixes served on $GH/run/buildd.sock and loopback internal HTTP.
const (
	RunnerPrefix = "/runner/v1/"
	ShimPrefix   = "/internal/shim/v1/"

	HeaderTurnToken = "X-Guildhall-Turn-Token"

	maxRunnerBodyBytes = 8 << 20  // 8 MiB
	maxShimBodyBytes   = 32 << 20 // 32 MiB (accommodates <= 20 MiB untracked + patch payload)
)

// Runner wire request/response types over $GH/run/buildd.sock.

// RunnerHelloRequest is sent by guild-buildd on connect/reconnect.
type RunnerHelloRequest struct {
	RunnerID     string `json:"runner_id"`
	BootID       string `json:"boot_id,omitempty"`
	Version      string `json:"version,omitempty"`
	RunningJobID string `json:"running_job_id,omitempty"`
}

// RunnerHelloResponse acknowledges runner connection with guildd's boot ID.
type RunnerHelloResponse struct {
	OK        bool   `json:"ok"`
	HubBootID string `json:"hub_boot_id"`
	HubSlots  int    `json:"hub_slots"`
}

// RunnerClaimRequest requests the next assigned job (long-poll).
type RunnerClaimRequest struct {
	RunnerID string `json:"runner_id"`
	WaitMs   int64  `json:"wait_ms,omitempty"`
}

// RunnerStateRequest updates a claimed job's state (Preparing -> Running).
type RunnerStateRequest struct {
	State State  `json:"state"`
	Label string `json:"label,omitempty"`
}

// RunnerHeartbeatRequest reports progress and checks cancellation.
type RunnerHeartbeatRequest struct {
	RunnerID string `json:"runner_id,omitempty"`
	Percent  *int32 `json:"percent,omitempty"`
	Label    string `json:"label,omitempty"`
}

// RunnerHeartbeatResponse tells guild-buildd whether cancel has been requested.
type RunnerHeartbeatResponse struct {
	CancelRequested bool `json:"cancel_requested"`
}

// Shim wire request/response types for /internal/shim/v1/* (authenticated by GUILDHALL_TURN_TOKEN).

// ShimSubmitRequest is sent by guild-shim to enqueue a build command.
type ShimSubmitRequest struct {
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	Kind           Kind            `json:"kind,omitempty"`
	Tool           string          `json:"tool"`
	Args           []string        `json:"args,omitempty"`
	Cmd            string          `json:"cmd,omitempty"`
	CwdRel         string          `json:"cwd_rel,omitempty"`
	Branch         string          `json:"branch,omitempty"`
	RepoPath       string          `json:"repo_path,omitempty"`
	WorkDir        string          `json:"work_dir,omitempty"`
	SrcCommit      string          `json:"src_commit,omitempty"`
	Patch          []byte          `json:"patch,omitempty"`
	Untracked      []UntrackedFile `json:"untracked,omitempty"`
	Toolchain      string          `json:"toolchain,omitempty"`
	TimeoutS       int32           `json:"timeout_s,omitempty"`
	ProjectID      string          `json:"project_id,omitempty"`
	ThreadID       string          `json:"thread_id,omitempty"`
	Requires       []string        `json:"requires,omitempty"`
	PinnedNode     string          `json:"pinned_node,omitempty"`
	NeedsSigning   bool            `json:"needs_signing,omitempty"`
	NodeRequired   bool            `json:"node_required,omitempty"`
	NoCoalesce     bool            `json:"no_coalesce,omitempty"`
}

// ShimSubmitResponse is returned by /internal/shim/v1/SubmitJob.
type ShimSubmitResponse struct {
	JobID         string        `json:"job_id"`
	Kind          Kind          `json:"kind"`
	ResourceClass ResourceClass `json:"resource_class"`
	HeavyType     string        `json:"heavy_type,omitempty"`
	State         State         `json:"state"`
	Position      int32         `json:"position"`
	Route         string        `json:"route"`
	RouteLabel    string        `json:"route_label"`
	WaitReason    string        `json:"wait_reason,omitempty"`
	EtaAt         *int64        `json:"eta_at,omitempty"`
	Detached      bool          `json:"detached,omitempty"`
	NodeRequired  bool          `json:"node_required,omitempty"`
}

// ShimStatusResponse is returned by /internal/shim/v1/JobStatus.
type ShimStatusResponse struct {
	JobID         string        `json:"job_id"`
	Kind          Kind          `json:"kind"`
	ResourceClass ResourceClass `json:"resource_class"`
	HeavyType     string        `json:"heavy_type,omitempty"`
	State         State         `json:"state"`
	Position      int32         `json:"position"`
	Route         string        `json:"route"`
	RouteLabel    string        `json:"route_label"`
	WaitReason    string        `json:"wait_reason,omitempty"`
	ExitCode      *int32        `json:"exit_code,omitempty"`
	EndReason     string        `json:"end_reason,omitempty"`
	Summary       string        `json:"summary,omitempty"`
	EtaAt         *int64        `json:"eta_at,omitempty"`
	NodeRequired  bool          `json:"node_required,omitempty"`
}

// ShimCancelRequest is sent to /internal/shim/v1/CancelJob.
type ShimCancelRequest struct {
	JobID  string `json:"job_id"`
	Reason string `json:"reason,omitempty"`
}

// ShimLogsResponse is returned by /internal/shim/v1/JobLogs.
type ShimLogsResponse struct {
	JobID      string `json:"job_id"`
	Offset     int64  `json:"offset"`
	TotalBytes int64  `json:"total_bytes"`
	Complete   bool   `json:"complete"`
	Data       []byte `json:"data"`
}

// RunnerHandler returns an http.Handler serving /runner/v1/* for guild-buildd.
func (q *Queue) RunnerHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /runner/v1/hello", q.handleRunnerHello)
	mux.HandleFunc("POST /runner/v1/claim", q.handleRunnerClaim)
	mux.HandleFunc("POST /runner/v1/jobs/{id}/state", q.handleRunnerState)
	mux.HandleFunc("POST /runner/v1/jobs/{id}/heartbeat", q.handleRunnerHeartbeat)
	mux.HandleFunc("GET /runner/v1/jobs/{id}/cancel-watch", q.handleRunnerCancelWatch)
	mux.HandleFunc("POST /runner/v1/jobs/{id}/logs", q.handleRunnerLogs)
	mux.HandleFunc("POST /runner/v1/jobs/{id}/finish", q.handleRunnerFinish)
	return mux
}

// ShimHandler returns an http.Handler serving /internal/shim/v1/* authenticated by
// GUILDHALL_TURN_TOKEN (Master Plan C1 & C14). Mount on 127.0.0.1:8481 (or buildd.sock).
func (q *Queue) ShimHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/shim/v1/SubmitJob", q.withTurnAuth(q.handleShimSubmit))
	mux.HandleFunc("GET /internal/shim/v1/StreamJob", q.withTurnAuth(q.handleShimStream))
	mux.HandleFunc("POST /internal/shim/v1/WaitJob", q.withTurnAuth(q.handleShimStream))
	mux.HandleFunc("GET /internal/shim/v1/JobStatus", q.withTurnAuth(q.handleShimStatus))
	mux.HandleFunc("POST /internal/shim/v1/CancelJob", q.withTurnAuth(q.handleShimCancel))
	mux.HandleFunc("GET /internal/shim/v1/JobLogs", q.withTurnAuth(q.handleShimLogs))
	return mux
}

// CombinedSocketHandler mounts both /runner/v1/* and /internal/shim/v1/* on a single mux so
// $GH/run/buildd.sock serves guild-buildd AND local guild-shim callers cleanly.
func (q *Queue) CombinedSocketHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle(RunnerPrefix, q.RunnerHandler())
	mux.Handle(ShimPrefix, q.ShimHandler())
	return mux
}

// SocketServer serves Queue's runner and shim HTTP handlers over a mode-0600 Unix domain socket
// at $GH/run/buildd.sock.
type SocketServer struct {
	path     string
	listener net.Listener
	httpSrv  *http.Server

	closeOnce sync.Once
}

// ListenUnix creates and starts a mode-0600 Unix domain socket server at socketPath.
func ListenUnix(socketPath string, q *Queue) (*SocketServer, error) {
	if strings.TrimSpace(socketPath) == "" {
		return nil, errors.New("buildq: socket path is required")
	}
	if q == nil {
		return nil, errors.New("buildq: queue is required")
	}
	cleanPath := filepath.Clean(socketPath)
	if err := os.MkdirAll(filepath.Dir(cleanPath), 0o700); err != nil {
		return nil, fmt.Errorf("buildq: create socket directory: %w", err)
	}
	// Remove a stale socket file if present, refusing to remove directories or regular files.
	if info, err := os.Lstat(cleanPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("buildq: socket path %q exists and is not a Unix socket", cleanPath)
		}
		if err := os.Remove(cleanPath); err != nil {
			return nil, fmt.Errorf("buildq: remove stale socket %q: %w", cleanPath, err)
		}
	}

	ln, err := listenUnixPath(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("buildq: listen unix %q: %w", cleanPath, err)
	}
	if err := os.Chmod(cleanPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(cleanPath)
		return nil, fmt.Errorf("buildq: chmod 0600 %q: %w", cleanPath, err)
	}

	srv := &http.Server{
		Handler:           q.CombinedSocketHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	ss := &SocketServer{
		path:     cleanPath,
		listener: ln,
		httpSrv:  srv,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			q.log.Error("buildq socket server exited with error", "socket", cleanPath, "err", err)
		}
	}()
	return ss, nil
}

// listenUnixPath binds a Unix domain socket at cleanPath, transparently working around macOS's
// 104-byte sockaddr_un.sun_path limit when tests run under deep temp directories by binding via
// a short-lived parent-directory symlink (so the actual socket inode lives directly at cleanPath).
func listenUnixPath(cleanPath string) (net.Listener, error) {
	if len(cleanPath) < 100 {
		return net.Listen("unix", cleanPath)
	}
	tmpDir, err := os.MkdirTemp("/tmp", "ghsock-*")
	if err != nil {
		return net.Listen("unix", cleanPath)
	}
	linkDir := filepath.Join(tmpDir, "d")
	defer func() {
		_ = os.Remove(linkDir)
		_ = os.Remove(tmpDir)
	}()
	if err := os.Symlink(filepath.Dir(cleanPath), linkDir); err != nil {
		return net.Listen("unix", cleanPath)
	}
	return net.Listen("unix", filepath.Join(linkDir, filepath.Base(cleanPath)))
}

// Path returns the Unix socket path.
func (s *SocketServer) Path() string { return s.path }

// Close gracefully shuts down the HTTP server and removes the Unix socket file.
func (s *SocketServer) Close(ctx context.Context) error {
	var retErr error
	s.closeOnce.Do(func() {
		if ctx == nil {
			ctx = context.Background()
		}
		shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		err := s.httpSrv.Shutdown(shutCtx)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			retErr = errors.Join(retErr, err)
		}
		_ = s.listener.Close()
		if rerr := os.Remove(s.path); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			retErr = errors.Join(retErr, rerr)
		}
	})
	return retErr
}

// ---------- Runner HTTP handlers ----------

func (q *Queue) handleRunnerHello(w http.ResponseWriter, r *http.Request) {
	var req RunnerHelloRequest
	if err := decodeJSONBody(w, r, maxRunnerBodyBytes, &req); err != nil {
		writeHTTPError(w, err)
		return
	}
	q.log.Info("build runner connected",
		"runner_id", req.RunnerID,
		"version", req.Version,
		"running_job_id", req.RunningJobID,
	)
	writeJSON(w, http.StatusOK, RunnerHelloResponse{
		OK:        true,
		HubBootID: q.cfg.BootID,
		HubSlots:  q.HubSlots(),
	})
}

func (q *Queue) handleRunnerClaim(w http.ResponseWriter, r *http.Request) {
	var req RunnerClaimRequest
	if err := decodeJSONBody(w, r, maxRunnerBodyBytes, &req); err != nil {
		writeHTTPError(w, err)
		return
	}
	wait := q.cfg.ClaimPollTimeout
	if req.WaitMs > 0 {
		wait = time.Duration(req.WaitMs) * time.Millisecond
		if wait > q.cfg.ClaimPollTimeout {
			wait = q.cfg.ClaimPollTimeout
		}
	}
	claimed, err := q.ClaimNext(r.Context(), req.RunnerID, wait)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeHTTPError(w, err)
		return
	}
	if claimed == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, claimed)
}

func (q *Queue) handleRunnerState(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("id")
	var req RunnerStateRequest
	if err := decodeJSONBody(w, r, maxRunnerBodyBytes, &req); err != nil {
		writeHTTPError(w, err)
		return
	}
	if err := q.ReportState(r.Context(), jobID, req.State, req.Label); err != nil {
		writeHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (q *Queue) handleRunnerHeartbeat(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("id")
	var req RunnerHeartbeatRequest
	if err := decodeJSONBody(w, r, maxRunnerBodyBytes, &req); err != nil {
		writeHTTPError(w, err)
		return
	}
	cancelReq, err := q.Heartbeat(r.Context(), jobID, req.Percent, req.Label)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, RunnerHeartbeatResponse{CancelRequested: cancelReq})
}

func (q *Queue) handleRunnerCancelWatch(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("id")
	cancelled := q.WatchCancel(r.Context(), jobID)
	writeJSON(w, http.StatusOK, RunnerHeartbeatResponse{CancelRequested: cancelled})
}

func (q *Queue) handleRunnerLogs(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("id")
	var chunk LogChunk
	if err := decodeJSONBody(w, r, maxRunnerBodyBytes, &chunk); err != nil {
		writeHTTPError(w, err)
		return
	}
	chunk.JobID = jobID
	if err := q.AppendLog(r.Context(), chunk); err != nil {
		writeHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (q *Queue) handleRunnerFinish(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("id")
	var rep FinishReport
	if err := decodeJSONBody(w, r, maxRunnerBodyBytes, &rep); err != nil {
		writeHTTPError(w, err)
		return
	}
	if _, err := q.Finish(r.Context(), jobID, rep); err != nil {
		writeHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---------- Shim HTTP handlers (turn-token authenticated) ----------

func (q *Queue) withTurnAuth(next func(http.ResponseWriter, *http.Request, TurnClaims)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if q.turnAuth == nil {
			writeHTTPError(w, ErrUnauthenticated)
			return
		}
		rawToken := extractTurnToken(r)
		if rawToken == "" {
			writeHTTPError(w, ErrUnauthenticated)
			return
		}
		claims, err := q.turnAuth.VerifyTurnToken(r.Context(), rawToken)
		if err != nil {
			writeHTTPError(w, ErrUnauthenticated)
			return
		}
		next(w, r, claims)
	}
}

func extractTurnToken(r *http.Request) string {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if tok, ok := strings.CutPrefix(auth, "Bearer "); ok {
			return strings.TrimSpace(tok)
		}
		if tok, ok := strings.CutPrefix(auth, "bearer "); ok {
			return strings.TrimSpace(tok)
		}
	}
	return strings.TrimSpace(r.Header.Get(HeaderTurnToken))
}

func (q *Queue) handleShimSubmit(w http.ResponseWriter, r *http.Request, claims TurnClaims) {
	var req ShimSubmitRequest
	if err := decodeJSONBody(w, r, maxShimBodyBytes, &req); err != nil {
		writeHTTPError(w, err)
		return
	}
	projectID := claims.ProjectID
	if projectID == "" {
		projectID = req.ProjectID
	}
	threadID := claims.ThreadID
	if threadID == "" {
		threadID = req.ThreadID
	}
	repoPath := req.RepoPath
	if repoPath == "" {
		repoPath = claims.RepoPath
	}
	workDir := req.WorkDir
	if workDir == "" {
		workDir = claims.WorkDir
	}

	job, err := q.Submit(r.Context(), SubmitSpec{
		IdempotencyKey: req.IdempotencyKey,
		Kind:           req.Kind,
		ProjectID:      projectID,
		ThreadID:       threadID,
		TurnID:         claims.TurnID,
		InitiatorID:    claims.InitiatorID,
		RepositoryID:   claims.RepositoryID,
		RepoPath:       repoPath,
		WorkDir:        workDir,
		Branch:         req.Branch,
		SrcCommit:      req.SrcCommit,
		Patch:          req.Patch,
		Untracked:      req.Untracked,
		Tool:           req.Tool,
		Args:           req.Args,
		Cmd:            req.Cmd,
		CwdRel:         req.CwdRel,
		Toolchain:      req.Toolchain,
		TimeoutS:       req.TimeoutS,
		Requires:       req.Requires,
		PinnedNode:     req.PinnedNode,
		NeedsSigning:   req.NeedsSigning,
		NodeRequired:   req.NodeRequired,
		NoCoalesce:     req.NoCoalesce,
	})
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ShimSubmitResponse{
		JobID:         job.ID,
		Kind:          job.Kind,
		ResourceClass: job.ResourceClass,
		HeavyType:     job.HeavyType,
		State:         job.State,
		Position:      job.Position,
		Route:         job.Route,
		RouteLabel:    job.RouteLabel,
		WaitReason:    job.WaitReason,
		EtaAt:         job.EtaAt,
		Detached:      job.Detached,
		NodeRequired:  job.NodeRequired,
	})
}

func (q *Queue) handleShimStream(w http.ResponseWriter, r *http.Request, _ TurnClaims) {
	jobID := strings.TrimSpace(r.URL.Query().Get("job_id"))
	var fromOffset int64
	if rawOff := strings.TrimSpace(r.URL.Query().Get("offset")); rawOff != "" {
		if parsed, err := strconv.ParseInt(rawOff, 10, 64); err == nil && parsed >= 0 {
			fromOffset = parsed
		}
	}
	if jobID == "" && r.Method == http.MethodPost {
		var body struct {
			JobID  string `json:"job_id"`
			Offset int64  `json:"offset"`
		}
		if err := decodeJSONBody(w, r, maxRunnerBodyBytes, &body); err != nil {
			writeHTTPError(w, err)
			return
		}
		jobID = strings.TrimSpace(body.JobID)
		if body.Offset > 0 {
			fromOffset = body.Offset
		}
	}
	if jobID == "" {
		writeHTTPError(w, invalidArg("job_id is required"))
		return
	}

	updates, unsub, err := q.SubscribeJob(r.Context(), jobID, fromOffset)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	defer unsub()

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	flusher, canFlush := w.(http.Flusher)
	if canFlush {
		flusher.Flush()
	}

	enc := json.NewEncoder(w)
	for ev := range updates {
		if err := enc.Encode(ev); err != nil {
			return
		}
		if canFlush {
			flusher.Flush()
		}
	}
}

func (q *Queue) handleShimStatus(w http.ResponseWriter, r *http.Request, _ TurnClaims) {
	jobID := strings.TrimSpace(r.URL.Query().Get("job_id"))
	job, err := q.GetJob(r.Context(), jobID)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ShimStatusResponse{
		JobID:         job.ID,
		Kind:          job.Kind,
		ResourceClass: job.ResourceClass,
		HeavyType:     job.HeavyType,
		State:         job.State,
		Position:      job.Position,
		Route:         job.Route,
		RouteLabel:    job.RouteLabel,
		WaitReason:    job.WaitReason,
		ExitCode:      job.ExitCode,
		EndReason:     job.EndReason,
		Summary:       job.Summary,
		EtaAt:         job.EtaAt,
		NodeRequired:  job.NodeRequired,
	})
}

func (q *Queue) handleShimCancel(w http.ResponseWriter, r *http.Request, claims TurnClaims) {
	var req ShimCancelRequest
	if err := decodeJSONBody(w, r, maxRunnerBodyBytes, &req); err != nil {
		writeHTTPError(w, err)
		return
	}
	actor := claims.InitiatorID
	if actor == "" {
		actor = "turn:" + claims.TurnID
	}
	job, err := q.Cancel(r.Context(), req.JobID, actor, req.Reason, "")
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ShimStatusResponse{
		JobID:         job.ID,
		Kind:          job.Kind,
		ResourceClass: job.ResourceClass,
		State:         job.State,
		Position:      job.Position,
		Route:         job.Route,
		RouteLabel:    job.RouteLabel,
		ExitCode:      job.ExitCode,
		EndReason:     job.EndReason,
		Summary:       job.Summary,
	})
}

func (q *Queue) handleShimLogs(w http.ResponseWriter, r *http.Request, _ TurnClaims) {
	jobID := strings.TrimSpace(r.URL.Query().Get("job_id"))
	var offset int64
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v >= 0 {
			offset = v
		}
	}
	length := int64(DefaultMaxLogRangeBytes)
	if raw := strings.TrimSpace(r.URL.Query().Get("length")); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v > 0 {
			length = v
		}
	}
	data, total, complete, err := q.GetJobLog(r.Context(), jobID, offset, length)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ShimLogsResponse{
		JobID:      jobID,
		Offset:     offset,
		TotalBytes: total,
		Complete:   complete,
		Data:       data,
	})
}

// ---------- JSON / HTTP helpers ----------

func decodeJSONBody(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return &WireError{
				Code:    connect.CodeResourceExhausted,
				Reason:  "body_too_large",
				Message: fmt.Sprintf("request body exceeds %d byte limit", maxErr.Limit),
				Cause:   err,
			}
		}
		return invalidArg("invalid JSON body: " + err.Error())
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeHTTPError(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	if we, ok := asWireError(err); ok {
		status := httpStatusForCode(we.Code)
		w.WriteHeader(status)
		_, _ = w.Write(encodeJSONError(we.Code.String(), we.Reason, we.Message))
		return
	}
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = w.Write(encodeJSONError(connect.CodeInternal.String(), "internal", "internal error"))
}

func httpStatusForCode(code connect.Code) int {
	switch code {
	case connect.CodeInvalidArgument:
		return http.StatusBadRequest
	case connect.CodeUnauthenticated:
		return http.StatusUnauthorized
	case connect.CodePermissionDenied:
		return http.StatusForbidden
	case connect.CodeNotFound:
		return http.StatusNotFound
	case connect.CodeAlreadyExists, connect.CodeAborted:
		return http.StatusConflict
	case connect.CodeFailedPrecondition:
		return http.StatusPreconditionFailed
	case connect.CodeResourceExhausted:
		return http.StatusTooManyRequests
	case connect.CodeUnavailable:
		return http.StatusServiceUnavailable
	case connect.CodeDeadlineExceeded:
		return http.StatusGatewayTimeout
	default:
		return http.StatusInternalServerError
	}
}
