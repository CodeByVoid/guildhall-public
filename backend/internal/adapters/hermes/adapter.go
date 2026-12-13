package hermes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	connect "connectrpc.com/connect/v2"
	"github.com/oklog/ulid/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const (
	unmappedLogFloodThreshold = 100 // Master Plan C5: sample unmapped logs above 100/turn
	unmappedLogSampleEvery    = 50
)

// AdapterConfig configures the Hermes HTTP/SSE adapter.
type AdapterConfig struct {
	ProcessManager *ProcessManager
	// StreamHTTPClient is used for long-lived SSE requests (Timeout must be 0 so streams are not cut off).
	StreamHTTPClient *http.Client
	// ControlHTTPClient is used for short control calls (/v1/sessions, /steer, /stop).
	ControlHTTPClient *http.Client
	EventBuffer       int           // default adapters.DefaultEventBuffer (256)
	KillGrace         time.Duration // default adapters.DefaultKillGrace (5 s)
	Metrics           adapters.MetricsRecorder
	Logger            *slog.Logger
	Now               func() time.Time
}

func (c AdapterConfig) withDefaults() AdapterConfig {
	if c.StreamHTTPClient == nil {
		c.StreamHTTPClient = &http.Client{Timeout: 0}
	}
	if c.ControlHTTPClient == nil {
		c.ControlHTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	if c.EventBuffer <= 0 {
		c.EventBuffer = adapters.DefaultEventBuffer
	}
	if c.KillGrace <= 0 {
		c.KillGrace = adapters.DefaultKillGrace
	}
	if c.Metrics == nil {
		c.Metrics = adapters.NopMetrics{}
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

type sessionEntry struct {
	ref  adapters.SessionRef
	spec adapters.SessionSpec
}

type activeTurn struct {
	turnID      string
	session     adapters.SessionRef
	procKey     ProcessKey
	isReporter  bool
	events      chan adapters.AdapterEvent
	cancel      context.CancelFunc
	interrupted atomic.Bool

	runIDMu    sync.Mutex
	runID      string
	runIDReady chan struct{}
	runIDOnce  sync.Once
}

func (t *activeTurn) setRunID(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	t.runIDMu.Lock()
	if t.runID == "" {
		t.runID = id
	}
	t.runIDMu.Unlock()
	t.runIDOnce.Do(func() {
		close(t.runIDReady)
	})
}

func (t *activeTurn) getRunID(ctx context.Context) (string, error) {
	t.runIDMu.Lock()
	id := t.runID
	t.runIDMu.Unlock()
	if id != "" {
		return id, nil
	}
	select {
	case <-t.runIDReady:
		t.runIDMu.Lock()
		id = t.runID
		t.runIDMu.Unlock()
		if id == "" {
			return "", adapters.NewError(adapters.ErrTurnNotFound, connect.CodeNotFound, "",
				"hermes run ended before run_id was assigned", nil)
		}
		return id, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Adapter implements adapters.Adapter for Guild Hall's Hermes API server backend
// (Master Plan Part 20 C5 & C5.1, Dev Plan §3.4 `adapters`, WP-020).
type Adapter struct {
	cfg AdapterConfig
	pm  *ProcessManager

	mu           sync.Mutex
	sessions     map[string]*sessionEntry // threadID -> sessionEntry
	turns        map[string]*activeTurn   // turnID -> activeTurn
	activeRuns   int
	reporterRuns int
	closed       bool
	streamWG     sync.WaitGroup
}

var _ adapters.Adapter = (*Adapter)(nil)

// NewAdapter creates a Hermes Adapter backed by cfg.ProcessManager.
func NewAdapter(cfg AdapterConfig) (*Adapter, error) {
	if cfg.ProcessManager == nil {
		return nil, errors.New("hermes: ProcessManager is required")
	}
	cfg = cfg.withDefaults()
	return &Adapter{
		cfg:      cfg,
		pm:       cfg.ProcessManager,
		sessions: make(map[string]*sessionEntry),
		turns:    make(map[string]*activeTurn),
	}, nil
}

// Kind returns "hermes" (Master Plan C5).
func (a *Adapter) Kind() string { return adapters.KindHermes }

// Capabilities returns Hermes runtime capabilities derived from limits.Caps.
func (a *Adapter) Capabilities() adapters.Caps {
	return adapters.Caps{
		Steer:          true,
		Resume:         true,
		RunsPerProcess: a.pm.Caps().HermesRuns(),
		ProcessScope:   adapters.ProcessScopeProfileOrg,
	}
}

// ProcessManager returns the underlying ProcessManager.
func (a *Adapter) ProcessManager() *ProcessManager { return a.pm }

// EnsureSession ensures the (profile, org) Hermes process is running and establishes the
// thread-scoped session key `X-Hermes-Session-Key: thr_<id>` (Master Plan C5.1).
// No sender identity is ever sent to Hermes (§0.2 item 5).
func (a *Adapter) EnsureSession(ctx context.Context, spec adapters.SessionSpec) (adapters.SessionRef, error) {
	sessionKey := SessionKeyForThread(spec.ThreadID)
	if sessionKey == "" {
		return adapters.SessionRef{}, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			"thread_id is required", nil)
	}
	orgID := strings.TrimSpace(spec.OrgID)
	if orgID == "" {
		orgID = strings.TrimSpace(spec.ProviderAccount.OrgID)
	}
	if err := validateSegment("org_id", orgID); err != nil {
		return adapters.SessionRef{}, err
	}
	profile, err := ProfileForRole(spec.Profile, spec.Role)
	if err != nil {
		return adapters.SessionRef{}, err
	}

	proc, err := a.pm.EnsureProcess(ctx, EnsureProcessRequest{
		Profile:        profile,
		OrgID:          orgID,
		Model:          spec.Model,
		Effort:         spec.Effort,
		ProviderVendor: spec.ProviderAccount.Vendor,
		HomeDir:        spec.ProviderAccount.HomeDir,
		Env:            mergeEnv(spec.ProviderAccount.Env, spec.Env),
		Secrets:        spec.ProviderAccount.Secrets,
	})
	if err != nil {
		return adapters.SessionRef{}, err
	}

	// Notify Hermes of the thread-scoped session with `X-Hermes-Session-Key: thr_<id>`.
	// Servers that create sessions lazily on POST /v1/runs may return 404/405/501, which we accept.
	if err := a.ensureSessionHTTP(ctx, proc.Endpoint, sessionKey, profile, spec.Model, spec.Effort); err != nil {
		return adapters.SessionRef{}, err
	}

	ref := adapters.SessionRef{
		ID:                sessionKey,
		ThreadID:          spec.ThreadID,
		OrgID:             orgID,
		Profile:           profile,
		ProcessKey:        proc.Key.String(),
		Endpoint:          proc.Endpoint,
		ProviderAccountID: spec.ProviderAccount.AccountID,
		Model:             spec.Model,
		Effort:            spec.Effort,
	}

	a.mu.Lock()
	a.sessions[spec.ThreadID] = &sessionEntry{ref: ref, spec: spec}
	a.mu.Unlock()

	return ref, nil
}

func (a *Adapter) ensureSessionHTTP(ctx context.Context, endpoint, sessionKey, profile, model, effort string) error {
	payload := struct {
		SessionKey string `json:"session_key"`
		Profile    string `json:"profile"`
		Model      string `json:"model,omitempty"`
		Effort     string `json:"effort,omitempty"`
	}{
		SessionKey: sessionKey,
		Profile:    profile,
		Model:      model,
		Effort:     effort,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("hermes: marshal session request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/v1/sessions", bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("hermes: build session request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(SessionKeyHeader, sessionKey)

	resp, err := a.cfg.ControlHTTPClient.Do(req)
	if err != nil {
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"Hermes session request failed", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented:
		// Graceful fallback: session will be established lazily by POST /v1/runs with X-Hermes-Session-Key.
		return nil
	case resp.StatusCode == http.StatusServiceUnavailable:
		return adapters.NewError(adapters.ErrHermesStarting, connect.CodeUnavailable, "hermes_starting",
			"Hermes is starting", nil)
	default:
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			fmt.Sprintf("Hermes session endpoint returned HTTP %d", resp.StatusCode), nil)
	}
}

// runRequestBody is the exact JSON payload sent to Hermes `POST /v1/runs`.
// By construction (Dev Plan §0.2 item 5), it contains ZERO sender identity fields.
type runRequestBody struct {
	TurnID        string                   `json:"turn_id"`
	Input         string                   `json:"input"`
	SystemContext string                   `json:"system_context,omitempty"`
	Model         string                   `json:"model,omitempty"`
	Effort        string                   `json:"effort,omitempty"`
	Attachments   []adapters.AttachmentRef `json:"attachments,omitempty"`
	MCPURL        string                   `json:"mcp_url,omitempty"`
}

// StartTurn sends POST /v1/runs with header `X-Hermes-Session-Key: thr_<id>` and streams SSE events
// onto the channel returned by Events(handle). Sender identity is NEVER sent in prompt text or
// readable tool arguments (Dev Plan §0.2 item 5).
func (a *Adapter) StartTurn(ctx context.Context, ref adapters.SessionRef, input adapters.TurnInput) (adapters.TurnHandle, error) {
	sessionKey := SessionKeyForThread(firstNonEmpty(ref.ID, ref.ThreadID))
	if sessionKey == "" {
		return adapters.TurnHandle{}, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			"session ref requires thread_id or session id", nil)
	}
	if strings.TrimSpace(input.Text) == "" {
		return adapters.TurnHandle{}, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			"turn input text is required", nil)
	}
	turnID := strings.TrimSpace(input.TurnID)
	if turnID == "" {
		turnID = "trn_" + ulid.Make().String()
	}

	// Look up stored session spec so we can re-ensure the process if it was hibernated.
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return adapters.TurnHandle{}, adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"hermes adapter is closed", nil)
	}
	sess := a.sessions[ref.ThreadID]
	profile := ref.Profile
	if profile == "" && sess != nil {
		profile = sess.ref.Profile
	}
	if profile == "" {
		profile = ProfileCoordinator
	}
	orgID := ref.OrgID
	if orgID == "" && sess != nil {
		orgID = sess.ref.OrgID
	}

	// Enforce concurrent run caps strictly from limits.Caps (HermesRuns and ReporterRuns).
	isReporter := profile == ProfileReporter
	if a.activeRuns >= a.pm.Caps().HermesRuns() {
		a.mu.Unlock()
		return adapters.TurnHandle{}, adapters.NewError(adapters.ErrProfileLimit, connect.CodeFailedPrecondition,
			"profile_limit", fmt.Sprintf("concurrent Hermes runs cap (%d) reached", a.pm.Caps().HermesRuns()), nil)
	}
	if isReporter && a.reporterRuns >= a.pm.Caps().ReporterRuns() {
		a.mu.Unlock()
		return adapters.TurnHandle{}, adapters.NewError(adapters.ErrProfileLimit, connect.CodeFailedPrecondition,
			"profile_limit", fmt.Sprintf("concurrent reporter runs cap (%d) reached", a.pm.Caps().ReporterRuns()), nil)
	}
	a.activeRuns++
	if isReporter {
		a.reporterRuns++
	}
	a.mu.Unlock()

	releaseSlots := func() {
		a.mu.Lock()
		if a.activeRuns > 0 {
			a.activeRuns--
		}
		if isReporter && a.reporterRuns > 0 {
			a.reporterRuns--
		}
		a.mu.Unlock()
	}

	// Atomically ensure & pin the backing (profile, org) Hermes process so it cannot be evicted
	// by LRU, idle stop, or DropToWindowCap while this turn streams.
	var ensureReq EnsureProcessRequest
	ensureReq.Profile = profile
	ensureReq.OrgID = orgID
	ensureReq.Model = firstNonEmpty(input.Model, ref.Model)
	ensureReq.Effort = firstNonEmpty(input.Effort, ref.Effort)
	if sess != nil {
		ensureReq.ProviderVendor = sess.spec.ProviderAccount.Vendor
		ensureReq.HomeDir = sess.spec.ProviderAccount.HomeDir
		ensureReq.Env = mergeEnv(sess.spec.ProviderAccount.Env, sess.spec.Env)
		ensureReq.Secrets = sess.spec.ProviderAccount.Secrets
	}
	proc, err := a.pm.AcquireProcessForRun(ctx, ensureReq)
	if err != nil {
		releaseSlots()
		return adapters.TurnHandle{}, err
	}

	mcpURL := strings.TrimSpace(input.MCPURL)
	if mcpURL == "" && sess != nil {
		mcpURL = strings.TrimSpace(sess.spec.MCPURL)
	}
	if mcpURL == "" {
		mcpURL = a.pm.cfg.MCPURL
	}
	mcpToken := input.MCPToken
	if mcpToken.IsEmpty() && sess != nil {
		mcpToken = sess.spec.MCPToken
	}

	reqBody := runRequestBody{
		TurnID:        turnID,
		Input:         input.Text,
		SystemContext: input.SystemContext,
		Model:         firstNonEmpty(input.Model, ref.Model),
		Effort:        firstNonEmpty(input.Effort, ref.Effort),
		Attachments:   input.Attachments,
		MCPURL:        mcpURL,
	}
	rawBody, err := json.Marshal(reqBody)
	if err != nil {
		a.pm.ReleaseRun(context.Background(), proc.Key)
		releaseSlots()
		return adapters.TurnHandle{}, fmt.Errorf("hermes: marshal run request: %w", err)
	}

	turnCtx, cancel := context.WithCancel(ctx)
	httpReq, err := http.NewRequestWithContext(turnCtx, http.MethodPost, proc.Endpoint+"/v1/runs", bytes.NewReader(rawBody))
	if err != nil {
		cancel()
		a.pm.ReleaseRun(context.Background(), proc.Key)
		releaseSlots()
		return adapters.TurnHandle{}, fmt.Errorf("hermes: build run request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set(SessionKeyHeader, sessionKey)
	if !mcpToken.IsEmpty() {
		httpReq.Header.Set(MCPTokenHeader, mcpToken.Value())
	}

	resp, err := a.cfg.StreamHTTPClient.Do(httpReq)
	if err != nil {
		cancel()
		a.pm.ReleaseRun(context.Background(), proc.Key)
		releaseSlots()
		scrubbed := secrets.ScrubString(err.Error(), mcpToken)
		if ensureReq.Secrets != nil {
			scrubbed = ensureReq.Secrets.Scrub(scrubbed)
		}
		return adapters.TurnHandle{}, adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable,
			"backend_down", "Hermes run request failed: "+scrubbed, nil)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		bodySnippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		cancel()
		a.pm.ReleaseRun(context.Background(), proc.Key)
		releaseSlots()
		return adapters.TurnHandle{}, a.classifyRunHTTPError(resp, string(bodySnippet), mcpToken, ensureReq.Secrets)
	}

	updatedRef := ref
	updatedRef.ID = sessionKey
	updatedRef.OrgID = orgID
	updatedRef.Profile = profile
	updatedRef.ProcessKey = proc.Key.String()
	updatedRef.Endpoint = proc.Endpoint

	initialRunID := strings.TrimSpace(resp.Header.Get(RunIDHeader))
	turn := &activeTurn{
		turnID:     turnID,
		session:    updatedRef,
		procKey:    proc.Key,
		isReporter: isReporter,
		events:     make(chan adapters.AdapterEvent, a.cfg.EventBuffer),
		cancel:     cancel,
		runIDReady: make(chan struct{}),
	}
	if initialRunID != "" {
		turn.setRunID(initialRunID)
	}

	a.mu.Lock()
	a.turns[turnID] = turn
	a.mu.Unlock()

	a.streamWG.Add(1)
	go a.pumpSSE(turnCtx, turn, resp.Body, mcpToken, ensureReq.Secrets, releaseSlots)

	return adapters.TurnHandle{
		TurnID:  turnID,
		RunID:   initialRunID,
		Session: updatedRef,
	}, nil
}

func (a *Adapter) pumpSSE(
	ctx context.Context,
	turn *activeTurn,
	body io.ReadCloser,
	mcpToken secrets.Secret,
	credSecrets *secrets.Secrets,
	releaseSlots func(),
) {
	defer a.streamWG.Done()
	defer func() {
		_ = body.Close()
		turn.cancel()
		turn.runIDOnce.Do(func() { close(turn.runIDReady) })
		a.pm.ReleaseRun(context.Background(), turn.procKey)
		releaseSlots()
		a.mu.Lock()
		delete(a.turns, turn.turnID)
		a.mu.Unlock()
		close(turn.events)
	}()

	reader := NewSSEReader(body)
	var unmappedCount int

	emit := func(ev adapters.AdapterEvent) bool {
		select {
		case turn.events <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}

	for {
		sseEv, err := reader.Next()
		if err != nil {
			a.emitDisconnectTerminal(turn, err, mcpToken, credSecrets)
			return
		}

		mapped := MapSSEEvent(turn.turnID, turn.session.ProviderAccountID, turn.session.Model, sseEv)
		if mapped.Keepalive {
			continue
		}
		if mapped.RunID != "" {
			turn.setRunID(mapped.RunID)
		}

		for _, ev := range mapped.Events {
			if ev.Kind == adapters.EventKindUnmapped {
				unmappedCount++
				a.cfg.Metrics.IncEvent(adapters.KindHermes, false)
				if unmappedCount <= unmappedLogFloodThreshold || unmappedCount%unmappedLogSampleEvery == 0 {
					a.cfg.Logger.Warn("unmapped hermes SSE event",
						"turn_id", turn.turnID,
						"backend_event", ev.RawBackendEvent,
						"unmapped_count", unmappedCount,
					)
				}
			} else {
				a.cfg.Metrics.IncEvent(adapters.KindHermes, true)
			}
			// Scrub any accidental secret text from error outcomes.
			if ev.Outcome != nil && ev.Outcome.ErrorMessage != "" {
				msg := secrets.ScrubString(ev.Outcome.ErrorMessage, mcpToken)
				if credSecrets != nil {
					msg = credSecrets.Scrub(msg)
				}
				ev.Outcome.ErrorMessage = msg
			}
			if !emit(ev) {
				return
			}
		}
		if mapped.Terminal {
			return
		}
	}
}

func (a *Adapter) emitDisconnectTerminal(turn *activeTurn, readErr error, mcpToken secrets.Secret, credSecrets *secrets.Secrets) {
	var (
		state     = v1.TurnState_TURN_STATE_FAILED
		stateStr  = "failed"
		endReason = "backend_exited"
		errMsg    = ""
	)
	if turn.interrupted.Load() {
		state = v1.TurnState_TURN_STATE_STOPPED
		stateStr = "stopped"
		endReason = "stopped"
	} else if readErr != nil && !errors.Is(readErr, io.EOF) {
		msg := secrets.ScrubString(readErr.Error(), mcpToken)
		if credSecrets != nil {
			msg = credSecrets.Scrub(msg)
		}
		errMsg = msg
	} else {
		errMsg = "Hermes stream closed unexpectedly before turn completion"
	}

	ev := adapters.AdapterEvent{
		Kind: "turn.ended",
		Payload: &v1.TurnPayload{
			Turn: &v1.Turn{
				Id:        turn.turnID,
				State:     state,
				EndReason: endReason,
			},
		},
		Outcome: &adapters.TurnOutcome{
			State:        stateStr,
			EndReason:    endReason,
			ErrorMessage: errMsg,
		},
		RawBackendEvent: "stream.eof",
	}
	// Best-effort non-blocking/buffered send so a canceled consumer never deadlocks teardown.
	select {
	case turn.events <- ev:
	default:
	}
}

func (a *Adapter) classifyRunHTTPError(resp *http.Response, body string, mcpToken secrets.Secret, credSecrets *secrets.Secrets) error {
	cleanBody := secrets.ScrubString(strings.TrimSpace(body), mcpToken)
	if credSecrets != nil {
		cleanBody = credSecrets.Scrub(cleanBody)
	}
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		var resetAt *int64
		if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
			if secs, err := strconv.ParseInt(ra, 10, 64); err == nil && secs > 0 {
				ts := a.cfg.Now().Add(time.Duration(secs) * time.Second).UnixMilli()
				resetAt = &ts
			}
		}
		ae := adapters.NewError(adapters.ErrRateLimited, connect.CodeResourceExhausted, "quota",
			"Hermes provider rate limit reached", nil)
		ae.ResetAt = resetAt
		return ae
	case http.StatusServiceUnavailable:
		return adapters.NewError(adapters.ErrHermesStarting, connect.CodeUnavailable, "hermes_starting",
			"Hermes is starting", nil)
	default:
		msg := fmt.Sprintf("Hermes /v1/runs returned HTTP %d", resp.StatusCode)
		if cleanBody != "" && len(cleanBody) <= 256 {
			msg += ": " + cleanBody
		}
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down", msg, nil)
	}
}

// Steer delivers a mid-turn steering prompt to a running Hermes turn via `POST /v1/runs/{run_id}/steer`
// with `X-Hermes-Session-Key: thr_<id>`. Sender identity is NEVER included (§0.2 item 5).
func (a *Adapter) Steer(ctx context.Context, h adapters.TurnHandle, text string) error {
	if strings.TrimSpace(text) == "" {
		return adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			"steer text is required", nil)
	}
	turn, ok := a.lookupTurn(h.TurnID)
	if !ok {
		return adapters.NewError(adapters.ErrThreadBusyForSteer, connect.CodeFailedPrecondition,
			"thread_busy_for_steer", "no active Hermes turn to steer", nil)
	}
	runID := strings.TrimSpace(h.RunID)
	if runID == "" {
		var err error
		runID, err = turn.getRunID(ctx)
		if err != nil {
			return err
		}
	}

	raw, err := json.Marshal(struct {
		Text string `json:"text"`
	}{Text: text})
	if err != nil {
		return fmt.Errorf("hermes: marshal steer request: %w", err)
	}
	endpoint := turn.session.Endpoint + "/v1/runs/" + url.PathEscape(runID) + "/steer"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("hermes: build steer request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(SessionKeyHeader, turn.session.ID)

	resp, err := a.cfg.ControlHTTPClient.Do(req)
	if err != nil {
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"Hermes steer request failed", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusPreconditionFailed:
		return adapters.NewError(adapters.ErrThreadBusyForSteer, connect.CodeFailedPrecondition,
			"thread_busy_for_steer", "Hermes turn cannot be steered right now", nil)
	case resp.StatusCode == http.StatusNotFound:
		return adapters.NewError(adapters.ErrTurnNotFound, connect.CodeNotFound, "",
			"Hermes run not found", nil)
	case resp.StatusCode == http.StatusNotImplemented:
		return adapters.ErrSteerUnsupported
	default:
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			fmt.Sprintf("Hermes steer returned HTTP %d", resp.StatusCode), nil)
	}
}

// Interrupt stops a running Hermes turn via `POST /v1/runs/{run_id}/stop` with `X-Hermes-Session-Key: thr_<id>`.
func (a *Adapter) Interrupt(ctx context.Context, h adapters.TurnHandle) error {
	turn, ok := a.lookupTurn(h.TurnID)
	if !ok {
		return adapters.NewError(adapters.ErrTurnNotFound, connect.CodeNotFound, "",
			"active Hermes turn not found", nil)
	}
	turn.interrupted.Store(true)

	// Schedule a fallback stream cancel after KillGrace so Interrupt always terminates even if
	// Hermes hangs on /stop.
	time.AfterFunc(a.cfg.KillGrace, func() {
		turn.cancel()
	})

	runID := strings.TrimSpace(h.RunID)
	if runID == "" {
		waitCtx, cancel := context.WithTimeout(ctx, a.cfg.KillGrace)
		defer cancel()
		var err error
		runID, err = turn.getRunID(waitCtx)
		if err != nil {
			turn.cancel()
			return nil
		}
	}

	endpoint := turn.session.Endpoint + "/v1/runs/" + url.PathEscape(runID) + "/stop"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		turn.cancel()
		return fmt.Errorf("hermes: build stop request: %w", err)
	}
	req.Header.Set(SessionKeyHeader, turn.session.ID)

	resp, err := a.cfg.ControlHTTPClient.Do(req)
	if err != nil {
		turn.cancel()
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"Hermes stop request failed", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode >= 200 && resp.StatusCode < 300 || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	turn.cancel()
	return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
		fmt.Sprintf("Hermes stop returned HTTP %d", resp.StatusCode), nil)
}

// Events returns the ordered read-only AdapterEvent channel for an active turn handle.
func (a *Adapter) Events(h adapters.TurnHandle) <-chan adapters.AdapterEvent {
	turn, ok := a.lookupTurn(h.TurnID)
	if !ok {
		closed := make(chan adapters.AdapterEvent)
		close(closed)
		return closed
	}
	return turn.events
}

// Hibernate removes the session from active memory and stops its backing Hermes process if no
// other active session or running turn still needs that process (Master Plan C5).
func (a *Adapter) Hibernate(ctx context.Context, ref adapters.SessionRef) error {
	key, shouldStop := a.detachSession(ref)
	if shouldStop && key.Profile != "" && key.OrgID != "" {
		a.pm.StopProcessIfIdle(ctx, key, "hibernate")
	}
	return nil
}

// Close detaches ref without stopping a shared (profile, org) Hermes server while other sessions remain.
func (a *Adapter) Close(ctx context.Context, ref adapters.SessionRef) error {
	return a.Hibernate(ctx, ref)
}

// StopIdle delegates directly to ProcessManager.StopIdle (used by reaper, memory guard, window).
func (a *Adapter) StopIdle(ctx context.Context, olderThan time.Duration) int {
	return a.pm.StopIdle(ctx, olderThan)
}

// Shutdown cancels all active turn streams, waits for stream goroutines to exit, and closes ProcessManager.
func (a *Adapter) Shutdown(ctx context.Context) error {
	a.mu.Lock()
	a.closed = true
	turns := make([]*activeTurn, 0, len(a.turns))
	for _, t := range a.turns {
		turns = append(turns, t)
	}
	a.mu.Unlock()

	for _, t := range turns {
		t.interrupted.Store(true)
		t.cancel()
	}
	a.streamWG.Wait()
	return a.pm.Close(ctx)
}

func (a *Adapter) lookupTurn(turnID string) (*activeTurn, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.turns[turnID]
	return t, ok
}

func (a *Adapter) detachSession(ref adapters.SessionRef) (ProcessKey, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	key := ProcessKey{Profile: ref.Profile, OrgID: ref.OrgID}
	if entry, ok := a.sessions[ref.ThreadID]; ok {
		if key.Profile == "" {
			key.Profile = entry.ref.Profile
		}
		if key.OrgID == "" {
			key.OrgID = entry.ref.OrgID
		}
		delete(a.sessions, ref.ThreadID)
	}
	if key.Profile == "" || key.OrgID == "" {
		return key, false
	}
	for _, entry := range a.sessions {
		if entry.ref.Profile == key.Profile && entry.ref.OrgID == key.OrgID {
			return key, false
		}
	}
	return key, true
}

func mergeEnv(base, override map[string]string) map[string]string {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		out[k] = v
	}
	return out
}
