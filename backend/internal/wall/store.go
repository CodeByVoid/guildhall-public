package wall

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	pairingCodeAlphabet = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"
	wallTokenPrefix     = "ghw1."

	metaTopicPrefix    = "wall_meta:"
	pairTopicPrefix    = "wall_pair:"
	legacyMigMetaTopic = "wall_meta:legacy_full_migration"
)

// wallMeta stores non-secret auxiliary device attributes in SQLite `event` (`topic = wall_meta:<id>`,
// seq = 1) with zero schema migrations beyond 0003_v6.sql (ADR 0370).
type wallMeta struct {
	Kind            WallKind `json:"kind"`
	Language        string   `json:"language"`
	ScopeProjectIDs []string `json:"scope_project_ids,omitempty"`
	PairedAt        int64    `json:"paired_at,omitempty"`
	RevokedAt       *int64   `json:"revoked_at,omitempty"`
	RevokedBy       string   `json:"revoked_by,omitempty"`
	RevokeReason    string   `json:"revoke_reason,omitempty"`
	Version         int64    `json:"version"`
}

type cachedPairResult struct {
	code      string
	res       PairWallResult
	expiresAt int64
}

type previewCacheEntry struct {
	deviceVersion int64
	sourceRev     uint64
	effectiveMode WallMode
	renderedAt    int64
	preview       WallPreview
}

// Service manages TV wall pairing, device lifecycle, D2-safe per-device snapshot aggregation,
// rate-limited stream publishing (<= 4 updates/s), and preview rendering (WP-304, WP-320).
type Service struct {
	cfg           Config
	store         *store.Store
	settings      WindowSettingsReader
	buildQueue    BuildQueueReader
	windowStatus  WindowStatusReader
	streamHub     StreamHub
	policy        PolicyChecker
	audit         AuditSink
	txAudit       TxAuditSink
	alerts        AlertRaiser
	tokens        TokenVerifier
	filter        TextFilter
	logger        *slog.Logger
	now           func() time.Time
	loc           *time.Location
	ambientEndMin int

	mu                  sync.RWMutex
	devices             map[string]WallDevice // wallID -> latest cached WallDevice
	connectedWalls      map[string]int64      // wallID -> connectedAt ms UTC
	lastSeenPersisted   map[string]int64      // wallID -> last DB write ms UTC
	pairIdempotency     map[string]cachedPairResult
	pairSessions        map[string]*pairSession
	previewCache        map[string]previewCacheEntry
	lastHubLocalAttempt int64

	sourceRev atomic.Uint64

	// Rate-limited publisher state (<= 4 updates/second coalescing).
	pubMu       sync.Mutex
	pubClosed   bool
	pubDirty    bool
	pubNotifyCh chan struct{}
	pubRecent   []time.Time // sliding window of publish timestamps in the last 1s
	pubCtx      context.Context
	pubCancel   context.CancelFunc
	pubWG       sync.WaitGroup
	pubCount    atomic.Int64
	closeOnce   sync.Once
}

// New creates and starts a wall Service backed by SQLite store and peer ports.
// Call Close() to stop the background publisher goroutine cleanly.
func New(cfg Config, deps Deps) (*Service, error) {
	if deps.Store == nil {
		return nil, errors.New("wall: store is required")
	}

	if cfg.Caps.Name() == "" {
		cfg.Caps = limits.For(limits.Lean, limits.DiskNormal)
	}
	if strings.TrimSpace(cfg.HubWebWallURL) == "" {
		cfg.HubWebWallURL = DefaultHubWebWallURL
	}
	if cfg.Location == nil {
		cfg.Location = time.Local
	}
	if strings.TrimSpace(cfg.AmbientEnd) == "" {
		cfg.AmbientEnd = DefaultAmbientEnd
	}
	ambEndMin, _, ok := ParseHHMM(cfg.AmbientEnd)
	if !ok {
		return nil, fmt.Errorf("wall: invalid AmbientEnd %q (want HH:MM)", cfg.AmbientEnd)
	}
	if cfg.PairingCodeTTL <= 0 {
		cfg.PairingCodeTTL = DefaultPairingCodeTTL
	}
	if cfg.RevokedRetention <= 0 {
		cfg.RevokedRetention = DefaultRevokedRetention
	}
	if cfg.OfflineAfter <= 0 {
		cfg.OfflineAfter = DefaultOfflineAfter
	}
	if cfg.PublishInterval <= 0 {
		cfg.PublishInterval = DefaultPublishInterval
	}
	if cfg.MaxUpdatesPerSec <= 0 {
		cfg.MaxUpdatesPerSec = DefaultMaxUpdatesPerSec
	}
	if cfg.PreviewInterval <= 0 {
		cfg.PreviewInterval = DefaultPreviewMinInterval
	}

	settingsPort := deps.SettingsPort
	if settingsPort == nil && deps.Settings != nil {
		settingsPort = SettingsRegistryWindowReader{Registry: deps.Settings}
	}

	aud := deps.Audit
	if aud == nil && deps.AuditLog != nil {
		aud = NewAuditLogSink(deps.AuditLog)
	}
	var txAud TxAuditSink
	if ta, ok := aud.(TxAuditSink); ok {
		txAud = ta
	}

	filter := deps.OutputFilter
	if filter == nil {
		filter = feishu.NewOutputFilter(nil)
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	pubCtx, pubCancel := context.WithCancel(context.Background())

	s := &Service{
		cfg:               cfg,
		store:             deps.Store,
		settings:          settingsPort,
		buildQueue:        deps.BuildQueue,
		windowStatus:      deps.WindowStatus,
		streamHub:         deps.Stream,
		policy:            deps.Policy,
		audit:             aud,
		txAudit:           txAud,
		alerts:            deps.Alerts,
		tokens:            deps.Tokens,
		filter:            filter,
		logger:            logger,
		now:               nowFn,
		loc:               cfg.Location,
		ambientEndMin:     ambEndMin,
		devices:           make(map[string]WallDevice),
		connectedWalls:    make(map[string]int64),
		lastSeenPersisted: make(map[string]int64),
		pairIdempotency:   make(map[string]cachedPairResult),
		pairSessions:      make(map[string]*pairSession),
		previewCache:      make(map[string]previewCacheEntry),
		pubNotifyCh:       make(chan struct{}, 1),
		pubCtx:            pubCtx,
		pubCancel:         pubCancel,
	}

	if !cfg.DisableAutoHook {
		deps.Store.OnCommit(s.OnStoreCommit)
	}

	s.pubWG.Add(1)
	go func() {
		defer s.pubWG.Done()
		s.runPublisherLoop()
	}()

	return s, nil
}

// Close stops the background wall publisher goroutine and waits for clean shutdown.
func (s *Service) Close() error {
	s.closeOnce.Do(func() {
		s.pubMu.Lock()
		s.pubClosed = true
		s.pubMu.Unlock()
		s.pubCancel()
		s.pubWG.Wait()
	})
	return nil
}

// Caps returns the hub profile caps used by this Service.
func (s *Service) Caps() limits.Caps { return s.cfg.Caps }

// HubWebWallURL returns the configured hub web wall URL used in wall.pair.onHub guidance.
func (s *Service) HubWebWallURL() string { return s.cfg.HubWebWallURL }

// RecentHubLocalAttempt reports whether a hub-local wall request was rejected in the last 10 minutes
// (Master Plan C33 info banner in P18 › Walls).
func (s *Service) RecentHubLocalAttempt() bool {
	s.mu.RLock()
	last := s.lastHubLocalAttempt
	s.mu.RUnlock()
	if last == 0 {
		return false
	}
	return s.now().UTC().UnixMilli()-last <= (10 * time.Minute).Milliseconds()
}

// CheckWallOnHub enforces the 8 GB baseline rule (Part 21 / WP-320): on `lean` (`!Caps.WallOnHub()`),
// requests originating from the hub itself return canonical `failed_precondition/wall_on_hub` with
// `wall.pair.onHub` guidance metadata and hub web wall URL. On `standard` (16 GB) and `plus` (24 GB+),
// hub-local walls are allowed.
func (s *Service) CheckWallOnHub(ctx context.Context, isHubLocal bool) error {
	if !isHubLocal && !IsHubLocalFromContext(ctx) {
		return nil
	}
	if s.cfg.Caps.WallOnHub() {
		return nil
	}
	s.mu.Lock()
	s.lastHubLocalAttempt = s.now().UTC().UnixMilli()
	s.mu.Unlock()
	return NewWallOnHubError(s.cfg.HubWebWallURL)
}

// WebWallGuard returns HTTP middleware protecting `/wall/` against hub-local opens on an 8 GB hub
// (Master Plan C33, Dev Plan §12.4).
func (s *Service) WebWallGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		isLocal := IsHubLocalHTTPRequest(r, s.cfg.HubLocalIPs)
		if err := s.CheckWallOnHub(r.Context(), isLocal); err != nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusPreconditionFailed)
			payload := map[string]any{
				"code":         "failed_precondition",
				"reason":       "wall_on_hub",
				"guidance_key": GuidanceKeyWebWallOnHub,
				"wall_url":     s.cfg.HubWebWallURL,
				"message":      err.(*Error).Message,
			}
			_ = json.NewEncoder(w).Encode(payload)
			return
		}
		if next != nil {
			next.ServeHTTP(w, r)
		}
	})
}

// CreatePairingCode generates and persists a single-use 6-character pairing code valid for 10 minutes
// (Master Plan C33, WP-304, WP-320).
func (s *Service) CreatePairingCode(ctx context.Context, in CreatePairingCodeInput) (PairingCode, error) {
	kind, err := ParseKind(string(in.Kind))
	if err != nil {
		return PairingCode{}, err
	}
	if in.ApprovedBy != "" {
		if err := s.requireWallAdmin(ctx, in.ApprovedBy); err != nil {
			return PairingCode{}, err
		}
	}

	nowMs := s.now().UTC().UnixMilli()
	expMs := nowMs + s.cfg.PairingCodeTTL.Milliseconds()

	var lastCode string
	for attempt := 0; attempt < 8; attempt++ {
		c, gerr := generatePairingCode(DefaultPairingCodeLen)
		if gerr != nil {
			return PairingCode{}, fmt.Errorf("wall: generate pairing code: %w", gerr)
		}
		lastCode = c
		pc := PairingCode{
			Code:       c,
			Kind:       kind,
			IsHubLocal: in.IsHubLocal || IsHubLocalFromContext(ctx),
			AppVersion: strings.TrimSpace(in.AppVersion),
			ApprovedBy: strings.TrimSpace(in.ApprovedBy),
			CreatedAt:  nowMs,
			ExpiresAt:  expMs,
		}
		raw, merr := json.Marshal(pc)
		if merr != nil {
			return PairingCode{}, fmt.Errorf("wall: marshal pairing code: %w", merr)
		}
		var inserted bool
		err = s.store.Tx(ctx, func(w *store.Writer) error {
			// Prune any expired codes lazily on insert.
			var existingRaw []byte
			qerr := w.QueryRowContext(ctx,
				`SELECT payload FROM event WHERE topic = ? AND seq = 1`,
				pairTopicPrefix+c,
			).Scan(&existingRaw)
			if qerr == nil {
				var old PairingCode
				if json.Unmarshal(existingRaw, &old) == nil && old.ExpiresAt > nowMs {
					return nil // collision with active code; retry
				}
			} else if !errors.Is(qerr, sql.ErrNoRows) {
				return qerr
			}
			if _, eerr := w.ExecContext(ctx,
				`INSERT OR REPLACE INTO event (topic, seq, type, payload, at) VALUES (?, 1, 'wall.pair', ?, ?)`,
				pairTopicPrefix+c, raw, nowMs,
			); eerr != nil {
				return eerr
			}
			inserted = true
			return nil
		})
		if err != nil {
			return PairingCode{}, fmt.Errorf("wall: persist pairing code: %w", err)
		}
		if inserted {
			return pc, nil
		}
	}
	return PairingCode{}, fmt.Errorf("wall: failed to allocate unique pairing code (last=%q)", lastCode)
}

// PairWall exchanges a valid 6-character pairing code for a newly paired wall_device row (defaulting
// to mode="full", ambient_start="19:00", name="Team room TV", scope="all") and returns its opaque
// wall bearer token once (WP-304, WP-320, R51).
func (s *Service) PairWall(ctx context.Context, in PairWallInput) (PairWallResult, error) {
	code := normalizePairingCode(in.PairingCode)
	nowMs := s.now().UTC().UnixMilli()

	// Idempotent replay for identical idempotency_key within 24 hours (in-memory; never stores raw token in SQLite).
	if key := strings.TrimSpace(in.IdempotencyKey); key != "" {
		s.mu.RLock()
		if cached, ok := s.pairIdempotency[key]; ok && cached.expiresAt > nowMs && cached.code == code {
			s.mu.RUnlock()
			cp := cached.res
			cp.Device = cp.Device.Clone()
			return cp, nil
		}
		s.mu.RUnlock()
	}

	// Check hub-local origin up front (Part 21 / WP-320).
	if err := s.CheckWallOnHub(ctx, in.IsHubLocal); err != nil {
		return PairWallResult{}, err
	}

	if code == "" {
		return PairWallResult{}, ErrInvalidPairingCode
	}

	// Look up the pairing code to check hub-local origin and approval metadata before consuming.
	pc, found, err := s.loadPairingCode(ctx, code)
	if err != nil {
		return PairWallResult{}, err
	}
	if !found || pc.ExpiresAt <= nowMs {
		if found {
			_ = s.deletePairingCode(ctx, code)
		}
		return PairWallResult{}, ErrInvalidPairingCode
	}

	// Enforce 8 GB lean wall_on_hub rule if the pairing code itself came from the hub host.
	if err := s.CheckWallOnHub(ctx, pc.IsHubLocal); err != nil {
		return PairWallResult{}, err
	}

	// Resolve actor and enforce admin / super_admin via policy.Engine.
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" {
		if sess, ok := identity.SessionFromContext(ctx); ok && sess.MemberID != "" {
			actorID = sess.MemberID
		}
	}
	if actorID == "" && pc.ApprovedBy != "" {
		actorID = pc.ApprovedBy
	}
	if actorID == "" {
		return PairWallResult{}, ErrUnauthenticated
	}
	if err := s.requireWallAdmin(ctx, actorID); err != nil {
		return PairWallResult{}, err
	}

	// Apply V6 defaults (WP-320 step 1 & step 4, Q24, R51).
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = DefaultWallName
	}
	if len([]rune(name)) > DefaultMaxNameChars {
		return PairWallResult{}, newInvalidArg("wall name is too long")
	}

	kind := in.Kind
	if kind == "" {
		kind = pc.Kind
	}
	if kind == "" {
		kind = KindAppleTV
	}
	if !kind.Valid() {
		return PairWallResult{}, newInvalidArg(fmt.Sprintf("invalid wall kind %q", kind))
	}

	scope, scopeIDs, err := NormalizeScope(in.Scope, in.ScopeProjectIDs)
	if err != nil {
		return PairWallResult{}, err
	}

	mode, err := ParseMode(string(in.Mode))
	if err != nil {
		return PairWallResult{}, err
	}

	var ambientStart *string
	if !in.AmbientStartSet && in.AmbientStart == nil {
		def := DefaultAmbientStart
		ambientStart = &def
	} else {
		ambientStart, err = ValidateAmbientStart(in.AmbientStart)
		if err != nil {
			return PairWallResult{}, err
		}
	}

	lang := NormalizeLanguage(in.Language)
	appVersion := strings.TrimSpace(in.AppVersion)
	if appVersion == "" {
		appVersion = pc.AppVersion
	}

	wallID := "wal_" + ulid.Make().String()
	rawToken, err := generateWallToken(wallID)
	if err != nil {
		return PairWallResult{}, fmt.Errorf("wall: generate wall token: %w", err)
	}
	tokenHash := sha256Hex(rawToken)

	meta := wallMeta{
		Kind:            kind,
		Language:        lang,
		ScopeProjectIDs: scopeIDs,
		PairedAt:        nowMs,
		Version:         1,
	}
	metaRaw, err := json.Marshal(meta)
	if err != nil {
		return PairWallResult{}, fmt.Errorf("wall: marshal wall meta: %w", err)
	}

	auditDetails := map[string]any{
		"wall_id":     wallID,
		"name":        name,
		"kind":        string(kind),
		"scope":       scope,
		"mode":        string(mode),
		"language":    lang,
		"app_version": appVersion,
	}
	if len(scopeIDs) > 0 {
		auditDetails["scope_project_ids"] = scopeIDs
	}
	if ambientStart != nil {
		auditDetails["ambient_start"] = *ambientStart
	} else {
		auditDetails["ambient_start"] = nil
	}
	auditEntry := audit.Entry{
		Actor:   actorID,
		Action:  AuditActionWallPaired,
		Target:  wallID,
		Details: auditDetails,
		At:      nowMs,
	}

	var consumed bool
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		// Re-check and consume pairing code atomically so two concurrent PairWall calls cannot race.
		var rawPC []byte
		qerr := w.QueryRowContext(ctx,
			`SELECT payload FROM event WHERE topic = ? AND seq = 1`,
			pairTopicPrefix+code,
		).Scan(&rawPC)
		if errors.Is(qerr, sql.ErrNoRows) {
			return ErrInvalidPairingCode
		}
		if qerr != nil {
			return qerr
		}
		var curPC PairingCode
		if uerr := json.Unmarshal(rawPC, &curPC); uerr != nil || curPC.ExpiresAt <= nowMs {
			_, _ = w.ExecContext(ctx, `DELETE FROM event WHERE topic = ?`, pairTopicPrefix+code)
			return ErrInvalidPairingCode
		}
		if _, derr := w.ExecContext(ctx, `DELETE FROM event WHERE topic = ?`, pairTopicPrefix+code); derr != nil {
			return derr
		}
		consumed = true

		var ambArg any
		if ambientStart != nil {
			ambArg = *ambientStart
		}
		if _, ierr := w.ExecContext(ctx, `
			INSERT INTO wall_device (id, name, scope, mode, token_hash, paired_by, last_seen, ambient_start, app_version)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			wallID, name, scope, string(mode), tokenHash, actorID, nowMs, ambArg, appVersion,
		); ierr != nil {
			return fmt.Errorf("wall: insert wall_device: %w", ierr)
		}

		if _, merr := w.ExecContext(ctx,
			`INSERT OR REPLACE INTO event (topic, seq, type, payload, at) VALUES (?, 1, 'wall.meta', ?, ?)`,
			metaTopicPrefix+wallID, metaRaw, nowMs,
		); merr != nil {
			return fmt.Errorf("wall: insert wall_meta: %w", merr)
		}

		if s.txAudit != nil {
			if aerr := s.txAudit.RecordTx(ctx, w, auditEntry); aerr != nil {
				return fmt.Errorf("wall: audit wall.paired: %w", aerr)
			}
		}
		return nil
	})
	if err != nil {
		return PairWallResult{}, err
	}
	if !consumed {
		return PairWallResult{}, ErrInvalidPairingCode
	}
	if s.txAudit == nil && s.audit != nil {
		if aerr := s.audit.Record(ctx, auditEntry); aerr != nil {
			return PairWallResult{}, fmt.Errorf("wall: audit wall.paired: %w", aerr)
		}
	}

	pairedAt := nowMs
	lastSeen := nowMs
	dev := WallDevice{
		ID:              wallID,
		Name:            name,
		Kind:            kind,
		Scope:           scope,
		ScopeProjectIDs: scopeIDs,
		Mode:            mode,
		AmbientStart:    cloneStringPtr(ambientStart),
		Language:        lang,
		AppVersion:      appVersion,
		PairedBy:        actorID,
		PairedAt:        &pairedAt,
		LastSeen:        &lastSeen,
		Status:          StatusOnline,
		Version:         1,
	}

	s.putCachedDevice(dev)
	s.sourceRev.Add(1)

	res := PairWallResult{
		Device:    dev.Clone(),
		WallToken: rawToken,
	}
	s.attachPairSessionResult(code, res, nowMs)
	if key := strings.TrimSpace(in.IdempotencyKey); key != "" {
		s.mu.Lock()
		s.prunePairIdempotencyLocked(nowMs)
		s.pairIdempotency[key] = cachedPairResult{
			code:      code,
			res:       res,
			expiresAt: nowMs + (24 * time.Hour).Milliseconds(),
		}
		s.mu.Unlock()
	}

	return res, nil
}

// VerifyToken validates a raw wall bearer token against SQLite wall_device.token_hash.
// Returns identity.ErrDeviceRevoked when the wall was revoked (so stream closes with 4003),
// or identity.ErrTokenExpired when invalid.
func (s *Service) VerifyToken(ctx context.Context, rawToken string) (WallDevice, error) {
	tok := strings.TrimSpace(rawToken)
	if tok == "" {
		return WallDevice{}, identity.ErrTokenExpired
	}
	hashHex := sha256Hex(tok)

	var (
		row        wallDeviceRow
		foundByTok bool
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		qerr := r.QueryRowContext(ctx, `
			SELECT id, COALESCE(name,''), COALESCE(scope,'all'), mode, token_hash,
			       COALESCE(paired_by,''), last_seen, ambient_start, COALESCE(app_version,'')
			FROM wall_device
			WHERE token_hash = ?`, hashHex,
		).Scan(
			&row.id, &row.name, &row.scope, &row.mode, &row.tokenHash,
			&row.pairedBy, &row.lastSeen, &row.ambientStart, &row.appVersion,
		)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		foundByTok = true
		return nil
	})
	if err != nil {
		return WallDevice{}, fmt.Errorf("wall: verify token query: %w", err)
	}

	if !foundByTok {
		// If the token encodes a known wall ID whose row is revoked (token_hash IS NULL),
		// surface canonical unauthenticated/device_revoked.
		if wallID, ok := extractWallIDFromToken(tok); ok {
			revoked, rerr := s.isWallRevokedInDB(ctx, wallID)
			if rerr == nil && revoked {
				return WallDevice{}, identity.ErrDeviceRevoked
			}
		}
		return WallDevice{}, identity.ErrTokenExpired
	}

	if !row.tokenHash.Valid || subtle.ConstantTimeCompare([]byte(row.tokenHash.String), []byte(hashHex)) != 1 {
		return WallDevice{}, identity.ErrTokenExpired
	}

	meta, err := s.loadWallMeta(ctx, row.id)
	if err != nil {
		return WallDevice{}, err
	}
	if meta.RevokedAt != nil {
		return WallDevice{}, identity.ErrDeviceRevoked
	}

	nowMs := s.now().UTC().UnixMilli()
	dev := s.hydrateDevice(row, meta, nowMs)
	dev.LastSeen = &nowMs
	dev.Status = StatusOnline
	s.putCachedDevice(dev)
	s.touchLastSeen(ctx, dev.ID, nowMs)
	return dev, nil
}

// RecordWallConnect updates wall_device.app_version and last_seen when a wall connects on stream
// (WP-320 step 1: app_version reported on each connect).
func (s *Service) RecordWallConnect(ctx context.Context, wallID, appVersion string) error {
	id := strings.TrimSpace(wallID)
	if id == "" {
		return nil
	}
	nowMs := s.now().UTC().UnixMilli()
	ver := strings.TrimSpace(appVersion)

	s.mu.Lock()
	s.connectedWalls[id] = nowMs
	s.lastSeenPersisted[id] = nowMs
	s.mu.Unlock()

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		if ver != "" {
			_, uerr := w.ExecContext(ctx,
				`UPDATE wall_device SET last_seen = ?, app_version = ? WHERE id = ?`,
				nowMs, ver, id,
			)
			return uerr
		}
		_, uerr := w.ExecContext(ctx,
			`UPDATE wall_device SET last_seen = ? WHERE id = ?`,
			nowMs, id,
		)
		return uerr
	})
	if err != nil {
		return fmt.Errorf("wall: record connect %s: %w", id, err)
	}

	if dev, ok := s.getCachedDevice(id); ok {
		dev.LastSeen = &nowMs
		if ver != "" {
			dev.AppVersion = ver
		}
		if dev.Status != StatusRevoked {
			dev.Status = StatusOnline
		}
		s.putCachedDevice(dev)
	}
	return nil
}

// RecordWallDisconnect marks a wall WebSocket as disconnected.
func (s *Service) RecordWallDisconnect(wallID string) {
	id := strings.TrimSpace(wallID)
	if id == "" {
		return
	}
	s.mu.Lock()
	delete(s.connectedWalls, id)
	s.mu.Unlock()
}

// GetWallDevice loads one wall device by ID (with live online/offline/revoked status).
func (s *Service) GetWallDevice(ctx context.Context, wallID string) (WallDevice, error) {
	id := strings.TrimSpace(wallID)
	if id == "" {
		return WallDevice{}, newInvalidArg("wall_id is required")
	}
	row, found, err := s.readWallRow(ctx, id)
	if err != nil {
		return WallDevice{}, err
	}
	if !found {
		return WallDevice{}, newNotFound(id)
	}
	meta, err := s.loadWallMeta(ctx, id)
	if err != nil {
		return WallDevice{}, err
	}
	dev := s.hydrateDevice(row, meta, s.now().UTC().UnixMilli())
	s.putCachedDevice(dev)
	return dev, nil
}

// ListWallDevices returns all active wall devices plus devices revoked within the last 30 days
// for the audit trail (WP-320 step 2 & step 6). Enforces admin or super_admin via policy.Engine.
func (s *Service) ListWallDevices(ctx context.Context, actorID string) ([]WallDevice, error) {
	if err := s.requireWallAdmin(ctx, actorID); err != nil {
		return nil, err
	}
	return s.listAllDevices(ctx)
}

func (s *Service) listAllDevices(ctx context.Context) ([]WallDevice, error) {
	nowMs := s.now().UTC().UnixMilli()
	retMs := s.cfg.RevokedRetention.Milliseconds()

	var rowsData []wallDeviceRow
	metaMap := make(map[string]wallMeta)

	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT id, COALESCE(name,''), COALESCE(scope,'all'), mode, token_hash,
			       COALESCE(paired_by,''), last_seen, ambient_start, COALESCE(app_version,'')
			FROM wall_device
			ORDER BY id ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var dr wallDeviceRow
			if err := rows.Scan(
				&dr.id, &dr.name, &dr.scope, &dr.mode, &dr.tokenHash,
				&dr.pairedBy, &dr.lastSeen, &dr.ambientStart, &dr.appVersion,
			); err != nil {
				return err
			}
			rowsData = append(rowsData, dr)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		mrows, err := r.QueryContext(ctx, `
			SELECT topic, payload
			FROM event
			WHERE topic LIKE 'wall_meta:%' AND topic <> ? AND seq = 1`, legacyMigMetaTopic)
		if err != nil {
			return err
		}
		defer func() { _ = mrows.Close() }()
		for mrows.Next() {
			var topic string
			var payload []byte
			if err := mrows.Scan(&topic, &payload); err != nil {
				return err
			}
			id := strings.TrimPrefix(topic, metaTopicPrefix)
			var m wallMeta
			if json.Unmarshal(payload, &m) == nil {
				metaMap[id] = m
			}
		}
		return mrows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("wall: list wall_device: %w", err)
	}

	out := make([]WallDevice, 0, len(rowsData))
	for _, dr := range rowsData {
		meta, ok := metaMap[dr.id]
		if !ok {
			meta = defaultMetaForRow(dr)
		}
		dev := s.hydrateDevice(dr, meta, nowMs)
		// Exclude revoked rows past the 30-day retention window.
		if dev.Status == StatusRevoked && dev.RevokedAt != nil && nowMs-*dev.RevokedAt > retMs {
			continue
		}
		s.putCachedDevice(dev)
		out = append(out, dev)
	}
	return out, nil
}

// UpdateWallDevice updates name, scope, mode, ambient_start, and/or language of an active wall
// device, enforces admin/super_admin RBAC via policy.Engine, writes a hash-chained `wall.updated`
// audit entry with old and new values, and pushes mode/scope changes to live walls immediately (< 2 s).
func (s *Service) UpdateWallDevice(ctx context.Context, actorID string, in UpdateWallInput) (WallDevice, error) {
	if err := s.requireWallAdmin(ctx, actorID); err != nil {
		return WallDevice{}, err
	}
	wallID := strings.TrimSpace(in.WallID)
	if wallID == "" {
		return WallDevice{}, newInvalidArg("wall_id is required")
	}

	// Pre-validate patch values before acquiring the writer lock.
	var newName *string
	if in.Name != nil {
		n := strings.TrimSpace(*in.Name)
		if n == "" {
			return WallDevice{}, newInvalidArg("wall name must not be empty")
		}
		if len([]rune(n)) > DefaultMaxNameChars {
			return WallDevice{}, newInvalidArg("wall name is too long")
		}
		newName = &n
	}

	var (
		scopeChanged bool
		newScope     string
		newScopeIDs  []string
	)
	if in.ScopeIDsSet || in.Scope != nil {
		rawScope := ""
		if in.Scope != nil {
			rawScope = *in.Scope
		}
		var serr error
		newScope, newScopeIDs, serr = NormalizeScope(rawScope, in.ScopeProjectIDs)
		if serr != nil {
			return WallDevice{}, serr
		}
		scopeChanged = true
	}

	var newMode *WallMode
	if in.Mode != nil {
		m, merr := ParseMode(string(*in.Mode))
		if merr != nil {
			return WallDevice{}, merr
		}
		newMode = &m
	}

	var (
		ambientChanged bool
		newAmbient     *string
	)
	if in.AmbientStartSet || in.AmbientStart != nil {
		var aerr error
		newAmbient, aerr = ValidateAmbientStart(in.AmbientStart)
		if aerr != nil {
			return WallDevice{}, aerr
		}
		ambientChanged = true
	}

	var newLang *string
	if in.Language != nil {
		l := NormalizeLanguage(*in.Language)
		newLang = &l
	}

	nowMs := s.now().UTC().UnixMilli()
	var (
		updated       WallDevice
		changes       map[string]map[string]any
		pushImmediate bool
		auditEntry    *audit.Entry
	)

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		row, found, rerr := scanWallRow(ctx, w, wallID)
		if rerr != nil {
			return rerr
		}
		if !found {
			return newNotFound(wallID)
		}
		meta, merr := loadWallMetaTx(ctx, w, wallID, row)
		if merr != nil {
			return merr
		}
		cur := s.hydrateDevice(row, meta, nowMs)
		if cur.Status == StatusRevoked {
			return newInvalidArg("cannot update a revoked wall device")
		}
		if in.ExpectedVersion > 0 && cur.Version != in.ExpectedVersion {
			return newVersionConflict(cur)
		}

		next := cur.Clone()
		changes = make(map[string]map[string]any)

		if newName != nil && *newName != cur.Name {
			changes["name"] = map[string]any{"old": cur.Name, "new": *newName}
			next.Name = *newName
		}
		if scopeChanged && (newScope != cur.Scope || !slices.Equal(newScopeIDs, cur.ScopeProjectIDs)) {
			changes["scope"] = map[string]any{"old": cur.Scope, "new": newScope}
			next.Scope = newScope
			next.ScopeProjectIDs = newScopeIDs
			pushImmediate = true
		}
		if newMode != nil && *newMode != cur.Mode {
			changes["mode"] = map[string]any{"old": string(cur.Mode), "new": string(*newMode)}
			next.Mode = *newMode
			pushImmediate = true
		}
		if ambientChanged && !stringPtrEqual(cur.AmbientStart, newAmbient) {
			var oldV, newV any
			if cur.AmbientStart != nil {
				oldV = *cur.AmbientStart
			}
			if newAmbient != nil {
				newV = *newAmbient
			}
			changes["ambient_start"] = map[string]any{"old": oldV, "new": newV}
			next.AmbientStart = cloneStringPtr(newAmbient)
			pushImmediate = true
		}
		if newLang != nil && *newLang != cur.Language {
			changes["language"] = map[string]any{"old": cur.Language, "new": *newLang}
			next.Language = *newLang
			pushImmediate = true
		}

		if len(changes) == 0 {
			updated = cur
			return nil
		}

		next.Version = cur.Version + 1
		var ambArg any
		if next.AmbientStart != nil {
			ambArg = *next.AmbientStart
		}
		if _, uerr := w.ExecContext(ctx, `
			UPDATE wall_device
			SET name = ?, scope = ?, mode = ?, ambient_start = ?
			WHERE id = ?`,
			next.Name, next.Scope, string(next.Mode), ambArg, wallID,
		); uerr != nil {
			return fmt.Errorf("wall: update wall_device %s: %w", wallID, uerr)
		}

		meta.Language = next.Language
		meta.ScopeProjectIDs = next.ScopeProjectIDs
		meta.Version = next.Version
		metaRaw, jerr := json.Marshal(meta)
		if jerr != nil {
			return jerr
		}
		if _, merr := w.ExecContext(ctx,
			`INSERT OR REPLACE INTO event (topic, seq, type, payload, at) VALUES (?, 1, 'wall.meta', ?, ?)`,
			metaTopicPrefix+wallID, metaRaw, nowMs,
		); merr != nil {
			return fmt.Errorf("wall: update wall_meta %s: %w", wallID, merr)
		}

		ae := audit.Entry{
			Actor:  actorID,
			Action: AuditActionWallUpdated,
			Target: wallID,
			Details: map[string]any{
				"wall_id": wallID,
				"changes": changes,
				"version": next.Version,
			},
			At: nowMs,
		}
		if s.txAudit != nil {
			if aerr := s.txAudit.RecordTx(ctx, w, ae); aerr != nil {
				return fmt.Errorf("wall: audit wall.updated: %w", aerr)
			}
		} else {
			auditEntry = &ae
		}

		updated = next
		return nil
	})
	if err != nil {
		return WallDevice{}, err
	}
	if auditEntry != nil && s.audit != nil {
		if aerr := s.audit.Record(ctx, *auditEntry); aerr != nil {
			return WallDevice{}, fmt.Errorf("wall: audit wall.updated: %w", aerr)
		}
	}

	s.putCachedDevice(updated)
	s.sourceRev.Add(1)

	if pushImmediate {
		s.pushDeviceConfigChange(ctx, wallID)
	}
	return updated, nil
}

// RevokeWallDevice revokes a wall device's token immediately, disconnects any live WebSocket on
// stream.Hub with close code 4003, retains the row with status="revoked" for 30 days for the audit
// trail, and writes a hash-chained `wall.revoked` audit row (WP-320 step 2 & step 6).
func (s *Service) RevokeWallDevice(ctx context.Context, actorID string, in RevokeWallInput) (WallDevice, error) {
	if err := s.requireWallAdmin(ctx, actorID); err != nil {
		return WallDevice{}, err
	}
	return s.revokeWallInternal(ctx, actorID, in.WallID, in.Reason)
}

// RevokeWall implements handover.WallPort so WP-183 handover closures revoke wall devices cleanly.
func (s *Service) RevokeWall(ctx context.Context, actorID, wallID, reason string) error {
	_, err := s.revokeWallInternal(ctx, actorID, wallID, reason)
	return err
}

func (s *Service) revokeWallInternal(ctx context.Context, actorID, wallID, reason string) (WallDevice, error) {
	id := strings.TrimSpace(wallID)
	if id == "" {
		return WallDevice{}, newInvalidArg("wall_id is required")
	}
	actor := strings.TrimSpace(actorID)
	if actor == "" {
		actor = "system"
	}
	nowMs := s.now().UTC().UnixMilli()
	var (
		revokedDev WallDevice
		didRevoke  bool
		auditEntry *audit.Entry
	)

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		row, found, rerr := scanWallRow(ctx, w, id)
		if rerr != nil {
			return rerr
		}
		if !found {
			return newNotFound(id)
		}
		meta, merr := loadWallMetaTx(ctx, w, id, row)
		if merr != nil {
			return merr
		}
		cur := s.hydrateDevice(row, meta, nowMs)
		if cur.Status == StatusRevoked {
			revokedDev = cur
			return nil
		}

		// Clear token_hash so the device token can never authenticate again, while keeping the
		// row for 30 days for the P18 › Walls audit trail (WP-320 step 6, handover compat).
		if _, uerr := w.ExecContext(ctx, `UPDATE wall_device SET token_hash = NULL WHERE id = ?`, id); uerr != nil {
			return fmt.Errorf("wall: clear token_hash for %s: %w", id, uerr)
		}

		revAt := nowMs
		meta.RevokedAt = &revAt
		meta.RevokedBy = actor
		meta.RevokeReason = strings.TrimSpace(reason)
		meta.Version = cur.Version + 1
		metaRaw, jerr := json.Marshal(meta)
		if jerr != nil {
			return jerr
		}
		if _, merr := w.ExecContext(ctx,
			`INSERT OR REPLACE INTO event (topic, seq, type, payload, at) VALUES (?, 1, 'wall.meta', ?, ?)`,
			metaTopicPrefix+id, metaRaw, nowMs,
		); merr != nil {
			return fmt.Errorf("wall: persist revoked meta %s: %w", id, merr)
		}

		details := map[string]any{
			"wall_id":        id,
			"name":           cur.Name,
			"revoked_at":     revAt,
			"retention_days": int(s.cfg.RevokedRetention / (24 * time.Hour)),
		}
		if r := strings.TrimSpace(reason); r != "" {
			details["reason"] = r
		}
		ae := audit.Entry{
			Actor:   actor,
			Action:  AuditActionWallRevoked,
			Target:  id,
			Details: details,
			At:      nowMs,
		}
		if s.txAudit != nil {
			if aerr := s.txAudit.RecordTx(ctx, w, ae); aerr != nil {
				return fmt.Errorf("wall: audit wall.revoked: %w", aerr)
			}
		} else {
			auditEntry = &ae
		}

		next := cur.Clone()
		next.RevokedAt = &revAt
		next.RevokedBy = actor
		next.RevokeReason = meta.RevokeReason
		next.Status = StatusRevoked
		next.Version = meta.Version
		revokedDev = next
		didRevoke = true
		return nil
	})
	if err != nil {
		return WallDevice{}, err
	}
	if auditEntry != nil && s.audit != nil {
		if aerr := s.audit.Record(ctx, *auditEntry); aerr != nil {
			return WallDevice{}, fmt.Errorf("wall: audit wall.revoked: %w", aerr)
		}
	}

	s.putCachedDevice(revokedDev)
	s.RecordWallDisconnect(id)
	s.sourceRev.Add(1)

	if didRevoke && s.streamHub != nil {
		// Closes any live wall WebSocket immediately with close code 4003 (CloseDeviceRevoked).
		if derr := s.streamHub.RevokeDevice(ctx, id); derr != nil {
			s.logger.Warn("wall: stream disconnect on revoke failed", "wall_id", id, "err", derr)
		}
	}
	return revokedDev, nil
}

// PruneExpiredRevoked deletes wall_device rows (and their wall_meta records) that have been
// revoked for longer than RevokedRetention (default 30 days). Audit rows are never modified or deleted.
func (s *Service) PruneExpiredRevoked(ctx context.Context) (int, error) {
	nowMs := s.now().UTC().UnixMilli()
	cutoff := nowMs - s.cfg.RevokedRetention.Milliseconds()
	var expiredIDs []string

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		rows, err := w.QueryContext(ctx, `
			SELECT topic, payload
			FROM event
			WHERE topic LIKE 'wall_meta:%' AND topic <> ? AND seq = 1`, legacyMigMetaTopic)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var topic string
			var payload []byte
			if err := rows.Scan(&topic, &payload); err != nil {
				return err
			}
			var m wallMeta
			if json.Unmarshal(payload, &m) == nil && m.RevokedAt != nil && *m.RevokedAt < cutoff {
				expiredIDs = append(expiredIDs, strings.TrimPrefix(topic, metaTopicPrefix))
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}

		for _, id := range expiredIDs {
			if _, derr := w.ExecContext(ctx, `DELETE FROM wall_device WHERE id = ? AND token_hash IS NULL`, id); derr != nil {
				return derr
			}
			if _, derr := w.ExecContext(ctx, `DELETE FROM event WHERE topic = ?`, metaTopicPrefix+id); derr != nil {
				return derr
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("wall: prune expired revoked devices: %w", err)
	}
	if len(expiredIDs) > 0 {
		s.mu.Lock()
		for _, id := range expiredIDs {
			delete(s.devices, id)
		}
		s.mu.Unlock()
	}
	return len(expiredIDs), nil
}

// EnsureLegacyDevicesDefaultFull runs once per hub to set any pre-existing non-default (legacy v5
// or test) wall_device pairings to `mode = "full"` and `ambient_start = "19:00"` (when unset),
// writing a `setting.changed` audit entry with old and new values for each updated device
// (WP-320 step 1). Subsequent calls are idempotent no-ops so intentional admin edits to `summary`
// or `ambient` are never overwritten.
func (s *Service) EnsureLegacyDevicesDefaultFull(ctx context.Context) (LegacyMigrationResult, error) {
	nowMs := s.now().UTC().UnixMilli()
	var (
		res           LegacyMigrationResult
		pendingAudits []audit.Entry
	)

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var markerCount int
		if err := w.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM event WHERE topic = ? AND seq = 1`,
			legacyMigMetaTopic,
		).Scan(&markerCount); err != nil {
			return err
		}
		if markerCount > 0 {
			res.AlreadyRan = true
			return nil
		}

		rows, err := w.QueryContext(ctx, `
			SELECT id, COALESCE(name,''), COALESCE(scope,'all'), COALESCE(mode,''),
			       token_hash, COALESCE(paired_by,''), last_seen, ambient_start, COALESCE(app_version,'')
			FROM wall_device
			ORDER BY id ASC`)
		if err != nil {
			return err
		}
		var allRows []wallDeviceRow
		for rows.Next() {
			var dr wallDeviceRow
			if err := rows.Scan(
				&dr.id, &dr.name, &dr.scope, &dr.mode,
				&dr.tokenHash, &dr.pairedBy, &dr.lastSeen, &dr.ambientStart, &dr.appVersion,
			); err != nil {
				_ = rows.Close()
				return err
			}
			allRows = append(allRows, dr)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		for _, dr := range allRows {
			meta, merr := loadWallMetaTx(ctx, w, dr.id, dr)
			if merr != nil {
				return merr
			}
			if meta.RevokedAt != nil {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(dr.mode), string(ModeFull)) {
				continue
			}

			oldMode := dr.mode
			if _, uerr := w.ExecContext(ctx, `
				UPDATE wall_device
				SET mode = 'full', ambient_start = COALESCE(ambient_start, ?)
				WHERE id = ?`,
				DefaultAmbientStart, dr.id,
			); uerr != nil {
				return fmt.Errorf("wall: migrate device %s to full: %w", dr.id, uerr)
			}

			if meta.Version <= 0 {
				meta.Version = 1
			}
			meta.Version++
			metaRaw, jerr := json.Marshal(meta)
			if jerr != nil {
				return jerr
			}
			if _, uerr := w.ExecContext(ctx,
				`INSERT OR REPLACE INTO event (topic, seq, type, payload, at) VALUES (?, 1, 'wall.meta', ?, ?)`,
				metaTopicPrefix+dr.id, metaRaw, nowMs,
			); uerr != nil {
				return uerr
			}

			ae := audit.Entry{
				Actor:  "system",
				Action: AuditActionSettingChange,
				Target: dr.id,
				Details: map[string]any{
					"key":     "wall_device.mode",
					"wall_id": dr.id,
					"old":     oldMode,
					"new":     string(ModeFull),
				},
				At: nowMs,
			}
			if s.txAudit != nil {
				if aerr := s.txAudit.RecordTx(ctx, w, ae); aerr != nil {
					return fmt.Errorf("wall: audit setting.changed for %s: %w", dr.id, aerr)
				}
			} else {
				pendingAudits = append(pendingAudits, ae)
			}

			res.UpdatedCount++
			res.UpdatedIDs = append(res.UpdatedIDs, dr.id)
		}

		markerRaw, _ := json.Marshal(map[string]any{
			"ran_at":        nowMs,
			"updated_count": res.UpdatedCount,
			"updated_ids":   res.UpdatedIDs,
		})
		if _, err := w.ExecContext(ctx,
			`INSERT OR REPLACE INTO event (topic, seq, type, payload, at) VALUES (?, 1, 'wall.migration', ?, ?)`,
			legacyMigMetaTopic, markerRaw, nowMs,
		); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return LegacyMigrationResult{}, fmt.Errorf("wall: EnsureLegacyDevicesDefaultFull: %w", err)
	}

	if len(pendingAudits) > 0 && s.audit != nil {
		for _, ae := range pendingAudits {
			if aerr := s.audit.Record(ctx, ae); aerr != nil {
				return res, fmt.Errorf("wall: audit setting.changed: %w", aerr)
			}
		}
	}

	if res.UpdatedCount > 0 {
		// Invalidate cached devices so subsequent snapshot/stream reads pick up mode="full".
		s.mu.Lock()
		for _, id := range res.UpdatedIDs {
			delete(s.devices, id)
		}
		s.mu.Unlock()
		s.sourceRev.Add(1)
	}
	return res, nil
}

// ---------- internal store & RBAC helpers ----------

type wallDeviceRow struct {
	id           string
	name         string
	scope        string
	mode         string
	tokenHash    sql.NullString
	pairedBy     string
	lastSeen     sql.NullInt64
	ambientStart sql.NullString
	appVersion   string
}

type sqlRowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func scanWallRow(ctx context.Context, q sqlRowQuerier, wallID string) (wallDeviceRow, bool, error) {
	var dr wallDeviceRow
	err := q.QueryRowContext(ctx, `
		SELECT id, COALESCE(name,''), COALESCE(scope,'all'), mode, token_hash,
		       COALESCE(paired_by,''), last_seen, ambient_start, COALESCE(app_version,'')
		FROM wall_device
		WHERE id = ?`, wallID,
	).Scan(
		&dr.id, &dr.name, &dr.scope, &dr.mode, &dr.tokenHash,
		&dr.pairedBy, &dr.lastSeen, &dr.ambientStart, &dr.appVersion,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return wallDeviceRow{}, false, nil
	}
	if err != nil {
		return wallDeviceRow{}, false, fmt.Errorf("wall: read wall_device %s: %w", wallID, err)
	}
	return dr, true, nil
}

func (s *Service) readWallRow(ctx context.Context, wallID string) (wallDeviceRow, bool, error) {
	var (
		dr    wallDeviceRow
		found bool
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var rerr error
		dr, found, rerr = scanWallRow(ctx, r, wallID)
		return rerr
	})
	return dr, found, err
}

func (s *Service) loadWallMeta(ctx context.Context, wallID string) (wallMeta, error) {
	var (
		raw   []byte
		found bool
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		qerr := r.QueryRowContext(ctx,
			`SELECT payload FROM event WHERE topic = ? AND seq = 1`,
			metaTopicPrefix+wallID,
		).Scan(&raw)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		found = true
		return nil
	})
	if err != nil {
		return wallMeta{}, fmt.Errorf("wall: load meta %s: %w", wallID, err)
	}
	if !found {
		return wallMeta{Kind: KindAppleTV, Language: DefaultLanguage, Version: 1}, nil
	}
	var m wallMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		return wallMeta{Kind: KindAppleTV, Language: DefaultLanguage, Version: 1}, nil
	}
	if m.Kind == "" {
		m.Kind = KindAppleTV
	}
	if m.Language == "" {
		m.Language = DefaultLanguage
	}
	if m.Version <= 0 {
		m.Version = 1
	}
	return m, nil
}

func loadWallMetaTx(ctx context.Context, q sqlRowQuerier, wallID string, row wallDeviceRow) (wallMeta, error) {
	var raw []byte
	err := q.QueryRowContext(ctx,
		`SELECT payload FROM event WHERE topic = ? AND seq = 1`,
		metaTopicPrefix+wallID,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return defaultMetaForRow(row), nil
	}
	if err != nil {
		return wallMeta{}, fmt.Errorf("wall: load meta tx %s: %w", wallID, err)
	}
	var m wallMeta
	if uerr := json.Unmarshal(raw, &m); uerr != nil {
		return defaultMetaForRow(row), nil
	}
	if m.Kind == "" {
		m.Kind = KindAppleTV
	}
	if m.Language == "" {
		m.Language = DefaultLanguage
	}
	if m.Version <= 0 {
		m.Version = 1
	}
	return m, nil
}

func defaultMetaForRow(dr wallDeviceRow) wallMeta {
	_, ids, _ := NormalizeScope(dr.scope, nil)
	return wallMeta{
		Kind:            KindAppleTV,
		Language:        DefaultLanguage,
		ScopeProjectIDs: ids,
		Version:         1,
	}
}

func (s *Service) hydrateDevice(dr wallDeviceRow, meta wallMeta, nowMs int64) WallDevice {
	mode, err := ParseMode(dr.mode)
	if err != nil {
		mode = ModeFull
	}
	scope, scopeIDs, serr := NormalizeScope(dr.scope, meta.ScopeProjectIDs)
	if serr != nil {
		scope = DefaultWallScope
		scopeIDs = nil
	}
	kind := meta.Kind
	if !kind.Valid() {
		kind = KindAppleTV
	}
	lang := NormalizeLanguage(meta.Language)
	ver := meta.Version
	if ver <= 0 {
		ver = 1
	}

	var amb *string
	if dr.ambientStart.Valid && strings.TrimSpace(dr.ambientStart.String) != "" {
		v := strings.TrimSpace(dr.ambientStart.String)
		amb = &v
	}
	var lastSeen *int64
	if dr.lastSeen.Valid {
		v := dr.lastSeen.Int64
		lastSeen = &v
	}
	var pairedAt *int64
	if meta.PairedAt > 0 {
		v := meta.PairedAt
		pairedAt = &v
	}
	var revokedAt *int64
	if meta.RevokedAt != nil {
		v := *meta.RevokedAt
		revokedAt = &v
	}

	isRevoked := revokedAt != nil || !dr.tokenHash.Valid || strings.TrimSpace(dr.tokenHash.String) == ""
	if isRevoked && revokedAt == nil {
		// Row revoked outside wall.Service (e.g. direct handover SQL fallback): treat as revoked.
		fallback := nowMs
		if lastSeen != nil {
			fallback = *lastSeen
		}
		revokedAt = &fallback
	}

	status := StatusOffline
	if isRevoked {
		status = StatusRevoked
	} else if s.isWallConnected(dr.id) || (lastSeen != nil && nowMs-*lastSeen <= s.cfg.OfflineAfter.Milliseconds()) {
		status = StatusOnline
	}

	return WallDevice{
		ID:              dr.id,
		Name:            dr.name,
		Kind:            kind,
		Scope:           scope,
		ScopeProjectIDs: scopeIDs,
		Mode:            mode,
		AmbientStart:    amb,
		Language:        lang,
		AppVersion:      dr.appVersion,
		PairedBy:        dr.pairedBy,
		PairedAt:        pairedAt,
		LastSeen:        lastSeen,
		RevokedAt:       revokedAt,
		RevokedBy:       meta.RevokedBy,
		RevokeReason:    meta.RevokeReason,
		Status:          status,
		Version:         ver,
	}
}

func (s *Service) isWallConnected(wallID string) bool {
	s.mu.RLock()
	_, ok := s.connectedWalls[wallID]
	s.mu.RUnlock()
	return ok
}

func (s *Service) getCachedDevice(wallID string) (WallDevice, bool) {
	s.mu.RLock()
	d, ok := s.devices[wallID]
	s.mu.RUnlock()
	if !ok {
		return WallDevice{}, false
	}
	return d.Clone(), true
}

func (s *Service) putCachedDevice(d WallDevice) {
	s.mu.Lock()
	s.devices[d.ID] = d.Clone()
	s.mu.Unlock()
}

func (s *Service) lookupLiveDevice(ctx context.Context, wallID string) (WallDevice, bool) {
	if d, ok := s.getCachedDevice(wallID); ok {
		return d, true
	}
	d, err := s.GetWallDevice(ctx, wallID)
	if err != nil {
		return WallDevice{}, false
	}
	return d, true
}

func (s *Service) touchLastSeen(ctx context.Context, wallID string, nowMs int64) {
	s.mu.Lock()
	prev := s.lastSeenPersisted[wallID]
	if nowMs-prev < DefaultLastSeenWriteMin.Milliseconds() {
		s.mu.Unlock()
		return
	}
	s.lastSeenPersisted[wallID] = nowMs
	s.mu.Unlock()

	_ = s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE wall_device SET last_seen = ? WHERE id = ?`, nowMs, wallID)
		return err
	})
}

func (s *Service) isWallRevokedInDB(ctx context.Context, wallID string) (bool, error) {
	row, found, err := s.readWallRow(ctx, wallID)
	if err != nil || !found {
		return false, err
	}
	if !row.tokenHash.Valid || strings.TrimSpace(row.tokenHash.String) == "" {
		return true, nil
	}
	meta, merr := s.loadWallMeta(ctx, wallID)
	if merr != nil {
		return false, merr
	}
	return meta.RevokedAt != nil, nil
}

func (s *Service) loadPairingCode(ctx context.Context, code string) (PairingCode, bool, error) {
	var (
		raw   []byte
		found bool
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		qerr := r.QueryRowContext(ctx,
			`SELECT payload FROM event WHERE topic = ? AND seq = 1`,
			pairTopicPrefix+code,
		).Scan(&raw)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		found = true
		return nil
	})
	if err != nil {
		return PairingCode{}, false, fmt.Errorf("wall: load pairing code: %w", err)
	}
	if !found {
		return PairingCode{}, false, nil
	}
	var pc PairingCode
	if err := json.Unmarshal(raw, &pc); err != nil {
		return PairingCode{}, false, nil
	}
	return pc, true, nil
}

func (s *Service) deletePairingCode(ctx context.Context, code string) error {
	return s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `DELETE FROM event WHERE topic = ?`, pairTopicPrefix+code)
		return err
	})
}

func (s *Service) requireWallAdmin(ctx context.Context, actorID string) error {
	id := strings.TrimSpace(actorID)
	if id == "" {
		return ErrUnauthenticated
	}
	if s.policy == nil {
		return ErrPermissionDenied
	}
	allowed, err := s.policy.Allow(ctx, id, PermissionWallAdmin, identity.ScopeAll)
	if err != nil {
		return fmt.Errorf("wall: authorize %s: %w", id, err)
	}
	if !allowed {
		return ErrPermissionDenied
	}
	return nil
}

func (s *Service) prunePairIdempotencyLocked(nowMs int64) {
	for k, v := range s.pairIdempotency {
		if v.expiresAt <= nowMs {
			delete(s.pairIdempotency, k)
		}
	}
}

func generatePairingCode(length int) (string, error) {
	maxIdx := big.NewInt(int64(len(pairingCodeAlphabet)))
	buf := make([]byte, length)
	for i := 0; i < length; i++ {
		n, err := rand.Int(rand.Reader, maxIdx)
		if err != nil {
			return "", err
		}
		buf[i] = pairingCodeAlphabet[n.Int64()]
	}
	return string(buf), nil
}

func normalizePairingCode(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "-", "")
	return s
}

func generateWallToken(wallID string) (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return wallTokenPrefix + wallID + "." + base64.RawURLEncoding.EncodeToString(buf), nil
}

func extractWallIDFromToken(tok string) (string, bool) {
	rest, ok := strings.CutPrefix(tok, wallTokenPrefix)
	if !ok {
		return "", false
	}
	dot := strings.IndexByte(rest, '.')
	if dot <= 0 {
		return "", false
	}
	return rest[:dot], true
}

func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func stringPtrEqual(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}
