package wall

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
)

const (
	// DefaultPairingPollIntervalMs is the recommended poll interval for waiting unpaired TV/web walls.
	DefaultPairingPollIntervalMs = 1500
	// pairedSessionHandoffTTL bounds how long an unclaimed wall_token stays in memory waiting for the screen's poll.
	pairedSessionHandoffTTL = 2 * time.Minute
	maxPairingHTTPBodyBytes = 8 << 10
)

type pairSession struct {
	sessionID     string
	pollTokenHash string
	code          string
	expiresAt     int64
	paired        *PairWallResult
	pairedExpAt   int64
}

// PairingSessionStartResult is returned to an unpaired wall screen when it registers a code with the hub.
type PairingSessionStartResult struct {
	SessionID      string `json:"session_id"`
	PollToken      string `json:"poll_token"`
	Code           string `json:"code"`
	ExpiresAt      int64  `json:"expires_at"`
	WallURL        string `json:"wall_url"`
	PollIntervalMs int64  `json:"poll_interval_ms"`
}

// PairingSessionWallInfo is the JSON representation of a paired wall returned once via polling.
type PairingSessionWallInfo struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Scope        string  `json:"scope"`
	Mode         string  `json:"mode"`
	AmbientStart *string `json:"ambient_start,omitempty"`
	Language     string  `json:"language"`
	AppVersion   string  `json:"app_version,omitempty"`
}

// PairingSessionPollResult is returned to a waiting wall screen polling for admin confirmation.
type PairingSessionPollResult struct {
	Status    string                  `json:"status"` // "pending" | "paired" | "expired"
	Code      string                  `json:"code,omitempty"`
	ExpiresAt int64                   `json:"expires_at,omitempty"`
	Wall      *PairingSessionWallInfo `json:"wall,omitempty"`
	WallToken string                  `json:"wall_token,omitempty"`
}

// StartPairingSession enforces 8 GB wall_on_hub policy, registers a real 6-character code in SQLite
// via CreatePairingCode, and binds a single-use memory-only polling session so the unpaired wall screen
// receives its wall_token cleanly once an admin confirms via AuthService.PairWall.
func (s *Service) StartPairingSession(ctx context.Context, in CreatePairingCodeInput) (PairingSessionStartResult, error) {
	isHubLocal := in.IsHubLocal || IsHubLocalFromContext(ctx)
	if err := s.CheckWallOnHub(ctx, isHubLocal); err != nil {
		return PairingSessionStartResult{}, err
	}
	in.IsHubLocal = isHubLocal
	pc, err := s.CreatePairingCode(ctx, in)
	if err != nil {
		return PairingSessionStartResult{}, err
	}

	rawPoll := make([]byte, 32)
	if _, err := rand.Read(rawPoll); err != nil {
		return PairingSessionStartResult{}, fmt.Errorf("wall: generate poll token: %w", err)
	}
	pollToken := base64.RawURLEncoding.EncodeToString(rawPoll)
	sessionID := "wps_" + ulid.Make().String()

	nowMs := s.now().UTC().UnixMilli()
	s.mu.Lock()
	s.prunePairSessionsLocked(nowMs)
	s.pairSessions[sessionID] = &pairSession{
		sessionID:     sessionID,
		pollTokenHash: sha256Hex(pollToken),
		code:          pc.Code,
		expiresAt:     pc.ExpiresAt,
	}
	s.mu.Unlock()

	return PairingSessionStartResult{
		SessionID:      sessionID,
		PollToken:      pollToken,
		Code:           pc.Code,
		ExpiresAt:      pc.ExpiresAt,
		WallURL:        s.cfg.HubWebWallURL,
		PollIntervalMs: DefaultPairingPollIntervalMs,
	}, nil
}

// PollPairingSession checks whether an admin has confirmed the session's pairing code.
// When paired, the wall_token is handed off exactly once and immediately wiped from memory.
func (s *Service) PollPairingSession(_ context.Context, sessionID, pollToken string) PairingSessionPollResult {
	sid := strings.TrimSpace(sessionID)
	tok := strings.TrimSpace(pollToken)
	if sid == "" || tok == "" {
		return PairingSessionPollResult{Status: "expired"}
	}
	tokHash := sha256Hex(tok)
	nowMs := s.now().UTC().UnixMilli()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.prunePairSessionsLocked(nowMs)

	ps, ok := s.pairSessions[sid]
	if !ok {
		return PairingSessionPollResult{Status: "expired"}
	}
	if subtle.ConstantTimeCompare([]byte(ps.pollTokenHash), []byte(tokHash)) != 1 {
		return PairingSessionPollResult{Status: "expired"}
	}
	if ps.paired != nil {
		res := *ps.paired
		delete(s.pairSessions, sid)
		if ps.pairedExpAt <= nowMs {
			return PairingSessionPollResult{Status: "expired"}
		}
		return PairingSessionPollResult{
			Status: "paired",
			Wall: &PairingSessionWallInfo{
				ID:           res.Device.ID,
				Name:         res.Device.Name,
				Scope:        res.Device.Scope,
				Mode:         string(res.Device.Mode),
				AmbientStart: cloneStringPtr(res.Device.AmbientStart),
				Language:     res.Device.Language,
				AppVersion:   res.Device.AppVersion,
			},
			WallToken: res.WallToken,
		}
	}
	if ps.expiresAt <= nowMs {
		delete(s.pairSessions, sid)
		return PairingSessionPollResult{Status: "expired"}
	}
	return PairingSessionPollResult{
		Status:    "pending",
		Code:      ps.code,
		ExpiresAt: ps.expiresAt,
	}
}

func (s *Service) attachPairSessionResult(code string, res PairWallResult, nowMs int64) {
	norm := normalizePairingCode(code)
	if norm == "" {
		return
	}
	cp := res
	cp.Device = res.Device.Clone()
	handoffExp := nowMs + pairedSessionHandoffTTL.Milliseconds()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.prunePairSessionsLocked(nowMs)
	for _, ps := range s.pairSessions {
		if ps.code == norm && ps.paired == nil && ps.expiresAt > nowMs {
			ps.paired = &cp
			ps.pairedExpAt = handoffExp
		}
	}
}

func (s *Service) prunePairSessionsLocked(nowMs int64) {
	for id, ps := range s.pairSessions {
		if ps.paired != nil {
			if ps.pairedExpAt <= nowMs {
				delete(s.pairSessions, id)
			}
		} else if ps.expiresAt <= nowMs {
			delete(s.pairSessions, id)
		}
	}
}

type pairingStartHTTPRequest struct {
	Kind       string `json:"kind"`
	AppVersion string `json:"app_version"`
}

type pairingPollHTTPRequest struct {
	SessionID string `json:"session_id"`
	PollToken string `json:"poll_token"`
}

// PairingHTTPHandler serves the unauthenticated tailnet pairing endpoints under `/wall/pairing/`:
//   - POST /wall/pairing/start: checks 8 GB wall_on_hub policy, registers a real 6-char code, returns session + poll token.
//   - POST /wall/pairing/poll: polls session status and delivers wall_token once after admin confirmation.
func (s *Service) PairingHTTPHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /wall/pairing/start", s.handlePairingStartHTTP)
	mux.HandleFunc("POST /wall/pairing/poll", s.handlePairingPollHTTP)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		mux.ServeHTTP(w, r)
	})
}

func (s *Service) handlePairingStartHTTP(w http.ResponseWriter, r *http.Request) {
	var body pairingStartHTTPRequest
	if r.Body != nil {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPairingHTTPBodyBytes))
		_ = dec.Decode(&body)
	}
	kind := KindWebWall
	if strings.TrimSpace(body.Kind) != "" {
		parsed, err := ParseKind(body.Kind)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    "invalid_argument",
				"message": err.Error(),
			})
			return
		}
		kind = parsed
	}

	isLocal := IsHubLocalHTTPRequest(r, s.cfg.HubLocalIPs)
	res, err := s.StartPairingSession(r.Context(), CreatePairingCodeInput{
		Kind:       kind,
		IsHubLocal: isLocal,
		AppVersion: body.AppVersion,
	})
	if err != nil {
		if errors.Is(err, ErrWallOnHub) {
			wallURL := s.cfg.HubWebWallURL
			var we *Error
			if errors.As(err, &we) {
				if u := strings.TrimSpace(we.Params["wall_url"]); u != "" {
					wallURL = u
				}
			}
			w.WriteHeader(http.StatusPreconditionFailed)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":         "failed_precondition",
				"reason":       "wall_on_hub",
				"guidance_key": GuidanceKeyPairOnHub,
				"wall_url":     wallURL,
				"message":      err.Error(),
			})
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":    "internal",
			"message": "failed to start pairing session",
		})
		return
	}

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(res)
}

func (s *Service) handlePairingPollHTTP(w http.ResponseWriter, r *http.Request) {
	var body pairingPollHTTPRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPairingHTTPBodyBytes))
	if err := dec.Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":    "invalid_argument",
			"message": "invalid json body",
		})
		return
	}
	res := s.PollPairingSession(r.Context(), body.SessionID, body.PollToken)
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(res)
}
