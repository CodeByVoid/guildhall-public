package identity

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	defaultH5CallbackPath = "/app/auth/callback"
	defaultH5ReauthPath   = "/app/auth/reauth"
	appSchemeCallbackBase = "guildhall://auth"
	minSessionKeyBytes    = 32
)

// ServiceConfig configures Service.
type ServiceConfig struct {
	SessionKey      []byte        // >= 32 random bytes derived from the hub master key
	CallbackURL     string        // public tailnet URL of /auth/feishu/callback
	H5CallbackPath  string        // default /app/auth/callback
	H5ReauthPath    string        // default /app/auth/reauth
	AccessTokenTTL  time.Duration // default 15m (Dev Plan §2.2)
	RefreshTokenTTL time.Duration // default 30d (Dev Plan §2.2)
	LoginStateTTL   time.Duration // default 10m (Master Plan C7)
	OrgSyncInterval time.Duration // default 30m (Master Plan C7)
	// SyncedDepartments optionally lists Feishu department IDs whose users may sign in without
	// prior manual provisioning (WP-181 step 3). Empty by default: unprovisioned users get not_provisioned.
	SyncedDepartments []string
}

// Deps holds the injected ports of Service. All ports except Feishu (needed for OAuth/org sync) have
// safe no-op defaults.
type Deps struct {
	Feishu             FeishuClient
	Audit              AuditSink
	Alerts             AlertSink
	Publisher          Publisher
	Reauthorizer       Reauthorizer
	TokenBroker        TokenBroker
	WallPairer         WallPairer
	CrashReportsAdmin  CrashReportsAdminPolicy
	Notifier           Notifier
	DepartmentProjects DepartmentProjectsResolver
	TwoPerson          TwoPersonCoordinator
	Logger             *slog.Logger
	Now                func() time.Time
}

type cachedDevice struct {
	memberID     string
	clientKind   ClientKind
	deviceName   string
	reauthAt     *time.Time
	hasReauthKey bool
}

type pendingLogin struct {
	state               string
	feishuCodeVerifier  string
	clientCodeChallenge string // optional client-side PKCE challenge
	platform            ClientKind
	redirectKind        RedirectKind
	deviceID            string
	loopbackPort        int32
	expiresAt           time.Time
}

type pendingCode struct {
	code         string
	platform     ClientKind
	redirectKind RedirectKind
	deviceID     string
	clientChal   string
	userInfo     FeishuUserInfo
	feishuToken  FeishuUserToken
	expiresAt    time.Time
}

// Service owns authentication, device sessions, token verification, member activation, Feishu org
// sync, role grants, and hub-owner bootstrapping.
type Service struct {
	store      *store.Store
	cfg        ServiceConfig
	deps       Deps
	accessKey  []byte
	refreshKey []byte
	now        func() time.Time

	mu             sync.RWMutex
	devices        map[string]*cachedDevice
	revokedDevices map[string]struct{}
	memberVersions map[string]int64
	memberStatus   map[string]string
	twoPerson      TwoPersonCoordinator

	loginMu       sync.Mutex
	pendingLogins map[string]*pendingLogin
	pendingCodes  map[string]*pendingCode
}

// New constructs a Service and loads active/revoked devices and member states from store so
// VerifyAccessToken serves the hot path without database reads.
func New(ctx context.Context, st *store.Store, cfg ServiceConfig, deps Deps) (*Service, error) {
	if st == nil {
		return nil, errors.New("identity: store is required")
	}
	if len(cfg.SessionKey) < minSessionKeyBytes {
		return nil, fmt.Errorf("identity: SessionKey must be at least %d bytes", minSessionKeyBytes)
	}
	if cfg.AccessTokenTTL <= 0 {
		cfg.AccessTokenTTL = DefaultAccessTokenTTL
	}
	if cfg.RefreshTokenTTL <= 0 {
		cfg.RefreshTokenTTL = DefaultRefreshTokenTTL
	}
	if cfg.LoginStateTTL <= 0 {
		cfg.LoginStateTTL = config.DefaultLoginStateTTL
	}
	if cfg.OrgSyncInterval <= 0 {
		cfg.OrgSyncInterval = config.DefaultFeishuOrgSync
	}
	if cfg.H5CallbackPath == "" {
		cfg.H5CallbackPath = defaultH5CallbackPath
	}
	if cfg.H5ReauthPath == "" {
		cfg.H5ReauthPath = defaultH5ReauthPath
	}
	if deps.Audit == nil {
		deps.Audit = nopAuditSink{}
	}
	if deps.Alerts == nil {
		deps.Alerts = nopAlertSink{}
	}
	if deps.Publisher == nil {
		deps.Publisher = nopPublisher{}
	}
	if deps.Reauthorizer == nil {
		deps.Reauthorizer = nopReauthorizer{}
	}
	if deps.TokenBroker == nil {
		deps.TokenBroker = nopTokenBroker{}
	}
	if deps.CrashReportsAdmin == nil {
		deps.CrashReportsAdmin = defaultCrashReportsAdminPolicy{}
	}
	if deps.Notifier == nil {
		deps.Notifier = nopNotifier{}
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}

	s := &Service{
		store:          st,
		cfg:            cfg,
		deps:           deps,
		accessKey:      deriveSubkey(cfg.SessionKey, "access-token"),
		refreshKey:     deriveSubkey(cfg.SessionKey, "refresh-token"),
		now:            now,
		devices:        make(map[string]*cachedDevice),
		revokedDevices: make(map[string]struct{}),
		memberVersions: make(map[string]int64),
		memberStatus:   make(map[string]string),
		twoPerson:      deps.TwoPerson,
		pendingLogins:  make(map[string]*pendingLogin),
		pendingCodes:   make(map[string]*pendingCode),
	}
	if err := s.loadCache(ctx); err != nil {
		return nil, fmt.Errorf("identity: load cache: %w", err)
	}
	return s, nil
}

func (s *Service) loadCache(ctx context.Context) error {
	return s.store.Read(ctx, func(r *store.Reader) error {
		mRows, err := r.QueryContext(ctx, `SELECT id, status FROM member`)
		if err != nil {
			return err
		}
		defer func() { _ = mRows.Close() }()
		for mRows.Next() {
			var id, status string
			if err := mRows.Scan(&id, &status); err != nil {
				return err
			}
			s.memberStatus[id] = status
			s.memberVersions[id] = 1
		}
		if err := mRows.Err(); err != nil {
			return err
		}

		dRows, err := r.QueryContext(ctx, `SELECT id, COALESCE(member_id, ''), platform, revoked_at, reauth_at, COALESCE(reauth_pubkey, '') FROM device`)
		if err != nil {
			return err
		}
		defer func() { _ = dRows.Close() }()
		for dRows.Next() {
			var (
				id, memberID, platform, reauthPub string
				revokedAt, reauthAt               sql.NullInt64
			)
			if err := dRows.Scan(&id, &memberID, &platform, &revokedAt, &reauthAt, &reauthPub); err != nil {
				return err
			}
			if revokedAt.Valid {
				s.revokedDevices[id] = struct{}{}
				continue
			}
			cd := &cachedDevice{
				memberID:     memberID,
				clientKind:   ClientKind(platform),
				hasReauthKey: reauthPub != "",
			}
			if reauthAt.Valid {
				t := time.UnixMilli(reauthAt.Int64).UTC()
				cd.reauthAt = &t
			}
			s.devices[id] = cd
		}
		return dRows.Err()
	})
}

// StartFeishuLoginInput configures StartFeishuLogin.
type StartFeishuLoginInput struct {
	Platform            ClientKind
	RedirectKind        RedirectKind
	DeviceID            string
	LoopbackPort        int32
	ClientCodeChallenge string // optional client-side PKCE S256 challenge verified in CompleteLogin
}

// StartFeishuLoginResult is returned by StartFeishuLogin.
type StartFeishuLoginResult struct {
	AuthorizeURL string
	State        string
	ExpiresAt    int64
}

// StartFeishuLogin generates a PKCE S256 verifier/challenge and opaque state, stores the pending
// login state, and returns the Feishu authorize URL (Dev Plan §2.2 step 1).
func (s *Service) StartFeishuLogin(ctx context.Context, in StartFeishuLoginInput) (StartFeishuLoginResult, error) {
	if s.deps.Feishu == nil {
		return StartFeishuLoginResult{}, newError(ErrFeishuUnreachable, "Feishu client is not configured", nil)
	}
	if s.cfg.CallbackURL == "" {
		return StartFeishuLoginResult{}, newError(ErrInvalidArgument, "feishu callback_url is not configured", nil)
	}
	if in.Platform != ClientKindUnspecified && !ValidClientKind(in.Platform) {
		return StartFeishuLoginResult{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid client platform %q", in.Platform), nil)
	}
	switch in.RedirectKind {
	case RedirectKindAppScheme, RedirectKindH5, RedirectKindReauth:
	case RedirectKindLoopback:
		if in.LoopbackPort <= 0 || in.LoopbackPort > 65535 {
			return StartFeishuLoginResult{}, newError(ErrInvalidArgument, "loopback_port must be 1..65535 for loopback redirect", nil)
		}
	default:
		return StartFeishuLoginResult{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid redirect_kind %q", in.RedirectKind), nil)
	}
	if in.DeviceID != "" && !validDeviceID(in.DeviceID) {
		return StartFeishuLoginResult{}, newError(ErrInvalidArgument, "device_id may contain only [A-Za-z0-9_-] (max 64 chars)", nil)
	}

	state, err := randomURLToken(32)
	if err != nil {
		return StartFeishuLoginResult{}, fmt.Errorf("identity: generate state: %w", err)
	}
	verifier, challenge, err := GeneratePKCE()
	if err != nil {
		return StartFeishuLoginResult{}, err
	}
	authorizeURL, err := s.deps.Feishu.AuthorizeURL(FeishuAuthorizeParams{
		State:         state,
		CodeChallenge: challenge,
		RedirectURI:   s.cfg.CallbackURL,
		ForcePrompt:   in.RedirectKind == RedirectKindReauth,
	})
	if err != nil {
		return StartFeishuLoginResult{}, err
	}

	now := s.now().UTC()
	exp := now.Add(s.cfg.LoginStateTTL)
	s.loginMu.Lock()
	s.prunePendingLocked(now)
	s.pendingLogins[state] = &pendingLogin{
		state:               state,
		feishuCodeVerifier:  verifier,
		clientCodeChallenge: strings.TrimSpace(in.ClientCodeChallenge),
		platform:            in.Platform,
		redirectKind:        in.RedirectKind,
		deviceID:            in.DeviceID,
		loopbackPort:        in.LoopbackPort,
		expiresAt:           exp,
	}
	s.loginMu.Unlock()

	return StartFeishuLoginResult{
		AuthorizeURL: authorizeURL,
		State:        state,
		ExpiresAt:    exp.UnixMilli(),
	}, nil
}

// HandleFeishuCallback serves GET /auth/feishu/callback (Dev Plan §2.2 step 3). It validates and
// consumes the single-use state, exchanges the Feishu authorization code using the stored PKCE S256
// verifier, fetches Feishu user info, mints a single-use one_time_code, and redirects to the app's
// fixed redirect destination (never an open redirect).
func (s *Service) HandleFeishuCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")

	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	state := q.Get("state")
	if state == "" {
		http.Error(w, "missing state", http.StatusBadRequest)
		return
	}

	now := s.now().UTC()
	s.loginMu.Lock()
	s.prunePendingLocked(now)
	pl, ok := s.pendingLogins[state]
	if ok {
		delete(s.pendingLogins, state)
	}
	s.loginMu.Unlock()
	if !ok || now.After(pl.expiresAt) {
		http.Error(w, "invalid or expired state", http.StatusBadRequest)
		return
	}

	if feishuErr := q.Get("error"); feishuErr != "" {
		target := buildCallbackRedirect(pl, s.cfg, "", feishuErr)
		http.Redirect(w, r, target, http.StatusFound)
		return
	}
	code := q.Get("code")
	if code == "" {
		http.Error(w, "missing code", http.StatusBadRequest)
		return
	}
	if s.deps.Feishu == nil {
		http.Error(w, "feishu_unreachable", http.StatusServiceUnavailable)
		return
	}

	feishuTok, err := s.deps.Feishu.ExchangeCode(r.Context(), code, pl.feishuCodeVerifier, s.cfg.CallbackURL)
	if err != nil {
		s.deps.Logger.Warn("feishu callback: code exchange failed", "err", err)
		http.Error(w, ReasonFeishuUnreachable, http.StatusServiceUnavailable)
		return
	}
	userInfo, err := s.deps.Feishu.GetUserInfo(r.Context(), feishuTok.AccessToken)
	if err != nil {
		s.deps.Logger.Warn("feishu callback: user_info failed", "err", err)
		http.Error(w, ReasonFeishuUnreachable, http.StatusServiceUnavailable)
		return
	}

	otc, err := randomURLToken(32)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	exp := s.now().UTC().Add(s.cfg.LoginStateTTL)
	s.loginMu.Lock()
	s.prunePendingLocked(now)
	s.pendingCodes[otc] = &pendingCode{
		code:         otc,
		platform:     pl.platform,
		redirectKind: pl.redirectKind,
		deviceID:     pl.deviceID,
		clientChal:   pl.clientCodeChallenge,
		userInfo:     userInfo,
		feishuToken:  feishuTok,
		expiresAt:    exp,
	}
	s.loginMu.Unlock()

	target := buildCallbackRedirect(pl, s.cfg, otc, "")
	http.Redirect(w, r, target, http.StatusFound)
}

func buildCallbackRedirect(pl *pendingLogin, cfg ServiceConfig, oneTimeCode, errCode string) string {
	var base string
	switch pl.redirectKind {
	case RedirectKindLoopback:
		base = fmt.Sprintf("http://127.0.0.1:%d/cb", pl.loopbackPort)
	case RedirectKindH5:
		base = cfg.H5CallbackPath
	case RedirectKindReauth:
		base = cfg.H5ReauthPath
	default:
		base = appSchemeCallbackBase
	}
	vals := url.Values{}
	vals.Set("state", pl.state)
	if oneTimeCode != "" {
		vals.Set("code", oneTimeCode)
	}
	if errCode != "" {
		vals.Set("error", errCode)
	}
	return base + "?" + vals.Encode()
}

func (s *Service) prunePendingLocked(now time.Time) {
	for k, v := range s.pendingLogins {
		if now.After(v.expiresAt) {
			delete(s.pendingLogins, k)
		}
	}
	for k, v := range s.pendingCodes {
		if now.After(v.expiresAt) {
			delete(s.pendingCodes, k)
		}
	}
}

// DeviceInfo carries facts a client reports about its device at login or refresh (auth.proto).
type DeviceInfo struct {
	DeviceID        string
	ClientKind      ClientKind
	AppVersion      string
	BuildNumber     string
	OSVersion       string
	DeviceName      string
	Language        string
	ReauthPublicKey []byte
	PushToken       string
	PushProvider    string
	LoopbackPort    int32
}

// CompleteLoginInput carries parameters for AuthService.CompleteLogin.
type CompleteLoginInput struct {
	OneTimeCode  string
	DeviceInfo   DeviceInfo
	CodeVerifier string
}

// PrivacyState reflects the member's privacy notice acknowledgement state (§2.2 step 8).
type PrivacyState struct {
	CurrentVersion int32
	AckedVersion   int32
}

// CompleteLoginResult is returned by CompleteLogin.
type CompleteLoginResult struct {
	AccessToken      string
	AccessExpiresAt  int64
	RefreshToken     string
	RefreshExpiresAt int64
	MemberID         string
	DeviceID         string
	Privacy          PrivacyState
	ReauthAt         *int64
}

// CompleteLogin redeems a single-use one_time_code from /auth/feishu/callback, resolves and activates
// the provisioned member, stores the Feishu user token in the token broker, registers/updates the
// device, and issues access (15 m) and refresh (30 d) tokens (Dev Plan §2.2 step 4, Master Plan C7).
func (s *Service) CompleteLogin(ctx context.Context, in CompleteLoginInput) (CompleteLoginResult, error) {
	if in.OneTimeCode == "" {
		return CompleteLoginResult{}, newError(ErrInvalidArgument, "one_time_code is required", nil)
	}
	now := s.now().UTC()
	nowMs := now.UnixMilli()

	s.loginMu.Lock()
	s.prunePendingLocked(now)
	pc, ok := s.pendingCodes[in.OneTimeCode]
	if ok {
		delete(s.pendingCodes, in.OneTimeCode)
	}
	s.loginMu.Unlock()
	if !ok || now.After(pc.expiresAt) {
		return CompleteLoginResult{}, newError(ErrTokenExpired, "one_time_code is invalid or expired", nil)
	}
	if pc.clientChal != "" && !VerifyS256(in.CodeVerifier, pc.clientChal) {
		return CompleteLoginResult{}, newError(ErrTokenExpired, "PKCE code_verifier does not match challenge", nil)
	}

	reauthPubB64 := ""
	if len(in.DeviceInfo.ReauthPublicKey) > 0 {
		if err := validateP256SPKI(in.DeviceInfo.ReauthPublicKey); err != nil {
			return CompleteLoginResult{}, err
		}
		reauthPubB64 = base64.StdEncoding.EncodeToString(in.DeviceInfo.ReauthPublicKey)
	}

	clientKind := resolveClientKind(in.DeviceInfo.ClientKind, pc.platform, pc.redirectKind)
	requestedDeviceID := strings.TrimSpace(in.DeviceInfo.DeviceID)
	if requestedDeviceID == "" {
		requestedDeviceID = pc.deviceID
	}
	if requestedDeviceID != "" && !validDeviceID(requestedDeviceID) {
		return CompleteLoginResult{}, newError(ErrInvalidArgument, "device_id may contain only [A-Za-z0-9_-] (max 64 chars)", nil)
	}

	var (
		memberID        string
		deviceID        string
		activated       bool
		autoProvisioned bool
		notProvisioned  bool
		deactivated     bool
		refreshToken    string
		refreshExp      = now.Add(s.cfg.RefreshTokenTTL)
		privacyState    PrivacyState
		reauthAtMs      *int64
		reauthAtTime    *time.Time
		hasReauthKeyOut bool
	)

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		m, found, err := lookupMemberByFeishuTx(ctx, w, pc.userInfo.OpenID, pc.userInfo.UnionID)
		if err != nil {
			return err
		}
		if !found {
			if !s.isSyncedDepartment(pc.userInfo.DepartmentID) {
				notProvisioned = true
				return nil
			}
			// Auto-provision user belonging to a configured synced department (WP-181 step 3).
			autoProvisioned = true
			activated = true
			memberID = "mem_" + ulid.Make().String()
			name := firstNonEmpty(pc.userInfo.Name, pc.userInfo.OpenID)
			lang := NormalizeLocale(firstNonEmpty(in.DeviceInfo.Language, pc.userInfo.Locale))
			if _, err := w.ExecContext(ctx, `
				INSERT INTO member (
					id, feishu_open_id, feishu_union_id, name, language, git_email,
					status, provisioned_by, provisioned_at, department_id, crash_reports, version
				) VALUES (?, ?, ?, ?, ?, ?, 'active', 'feishu-department-sync', ?, ?, 1, 1)`,
				memberID, pc.userInfo.OpenID, nullStr(pc.userInfo.UnionID), name, lang,
				nullStr(pc.userInfo.Email), nowMs, nullStr(pc.userInfo.DepartmentID)); err != nil {
				return fmt.Errorf("auto-provision synced department member: %w", err)
			}
			if _, err := w.ExecContext(ctx, `
				INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason)
				VALUES (?, 'member', 'all', 'feishu-department-sync', ?, 'synced department base role')`,
				memberID, nowMs); err != nil {
				return fmt.Errorf("insert base role for synced department member: %w", err)
			}
			provM, err := loadMember(ctx, w, memberID, nowMs)
			if err != nil {
				return err
			}
			if err := appendMemberLifecycleEvent(ctx, w, "member.provisioned", provM, "feishu-department-sync"); err != nil {
				return err
			}
			if err := appendMemberLifecycleEvent(ctx, w, "member.activated", provM, memberID); err != nil {
				return err
			}
		} else {
			memberID = m.ID
			if m.Status == "deactivated" {
				deactivated = true
				return nil
			}

			// Activate invited member on first sign-in (Dev Plan §2.2 step 3, C7, WP-181 step 3).
			if m.Status == "invited" {
				activated = true
				name := pc.userInfo.Name
				if name == "" {
					name = m.Name
				}
				unionID := nullStr(firstNonEmpty(pc.userInfo.UnionID, m.FeishuUnionID))
				deptID := nullStr(firstNonEmpty(pc.userInfo.DepartmentID, m.DepartmentID))
				gitEmail := nullStr(firstNonEmpty(m.GitEmail, pc.userInfo.Email))
				if _, err := w.ExecContext(ctx, `
					UPDATE member
					SET status = 'active', feishu_open_id = ?, feishu_union_id = ?, name = ?,
					    department_id = ?, git_email = ?, version = version + 1
					WHERE id = ?`,
					pc.userInfo.OpenID, unionID, name, deptID, gitEmail, m.ID); err != nil {
					return fmt.Errorf("activate member: %w", err)
				}
				activatedM, err := loadMember(ctx, w, m.ID, nowMs)
				if err != nil {
					return err
				}
				if err := appendMemberLifecycleEvent(ctx, w, "member.activated", activatedM, m.ID); err != nil {
					return fmt.Errorf("append member.activated: %w", err)
				}
			} else {
				// Active member: fill missing union_id / sync latest Feishu name & department.
				newName := firstNonEmpty(pc.userInfo.Name, m.Name)
				newUnion := firstNonEmpty(pc.userInfo.UnionID, m.FeishuUnionID)
				newDept := firstNonEmpty(pc.userInfo.DepartmentID, m.DepartmentID)
				if newName != m.Name || newUnion != m.FeishuUnionID || newDept != m.DepartmentID {
					if _, err := w.ExecContext(ctx, `
						UPDATE member SET name = ?, feishu_union_id = ?, department_id = ?, version = version + 1
						WHERE id = ?`,
						newName, nullStr(newUnion), nullStr(newDept), m.ID); err != nil {
						return fmt.Errorf("update member from feishu: %w", err)
					}
				}
			}
		}

		// Choose device_id: keep active device of the same member; never recycle a revoked or foreign
		// device_id so old refresh tokens cannot collide with a fresh login session.
		deviceID = requestedDeviceID
		var existingReauthPub string
		if deviceID != "" {
			var ownerID string
			var revokedAt sql.NullInt64
			err := w.QueryRowContext(ctx, `SELECT COALESCE(member_id, ''), revoked_at, COALESCE(reauth_pubkey, '') FROM device WHERE id = ?`, deviceID).
				Scan(&ownerID, &revokedAt, &existingReauthPub)
			switch {
			case err == sql.ErrNoRows:
				// Fresh client-supplied ID; keep it.
			case err != nil:
				return fmt.Errorf("check device: %w", err)
			case ownerID != memberID || revokedAt.Valid:
				if pc.redirectKind == RedirectKindReauth {
					return newError(ErrDeviceRevoked, "cannot re-authenticate a revoked or unknown device", nil)
				}
				deviceID = "dev_" + ulid.Make().String()
				existingReauthPub = ""
			}
		} else {
			deviceID = "dev_" + ulid.Make().String()
		}

		finalReauthPub := reauthPubB64
		if finalReauthPub == "" {
			finalReauthPub = existingReauthPub
		}
		hasReauthKeyOut = finalReauthPub != ""

		var reauthVal any
		if pc.redirectKind == RedirectKindReauth {
			v := nowMs
			reauthAtMs = &v
			t := now
			reauthAtTime = &t
			reauthVal = nowMs
		}

		var refreshHash string
		refreshToken, refreshHash, err = mintRefreshToken(s.refreshKey, deviceID, refreshExp)
		if err != nil {
			return err
		}

		_, err = w.ExecContext(ctx, `
			INSERT INTO device (id, member_id, platform, app_version, refresh_hash, push_token, last_seen, revoked_at, reauth_pubkey, reauth_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				platform = excluded.platform,
				app_version = CASE WHEN excluded.app_version <> '' THEN excluded.app_version ELSE device.app_version END,
				refresh_hash = excluded.refresh_hash,
				push_token = CASE WHEN excluded.push_token <> '' THEN excluded.push_token ELSE device.push_token END,
				last_seen = excluded.last_seen,
				reauth_pubkey = CASE WHEN excluded.reauth_pubkey IS NOT NULL THEN excluded.reauth_pubkey ELSE device.reauth_pubkey END,
				reauth_at = COALESCE(excluded.reauth_at, device.reauth_at)`,
			deviceID, memberID, string(clientKind), in.DeviceInfo.AppVersion, refreshHash,
			nullStr(in.DeviceInfo.PushToken), nowMs, nullStr(finalReauthPub), reauthVal)
		if err != nil {
			return fmt.Errorf("upsert device: %w", err)
		}

		privacyState, err = queryPrivacyState(ctx, w, memberID)
		return err
	})
	if err != nil {
		return CompleteLoginResult{}, err
	}

	if notProvisioned {
		_ = s.deps.Audit.Record(ctx, AuditEvent{
			Action: "auth.not_provisioned",
			Actor:  "feishu:" + pc.userInfo.OpenID,
			Target: pc.userInfo.OpenID,
			Detail: map[string]any{
				"feishu_open_id":  pc.userInfo.OpenID,
				"feishu_union_id": pc.userInfo.UnionID,
				"name":            pc.userInfo.Name,
				"email":           pc.userInfo.Email,
			},
		})
		const (
			msgEN = "Ask an admin to add you to Guild Hall."
			msgZH = "请联系管理员将你加入 Guild Hall。"
		)
		msg := msgEN
		if rawLoc := firstNonEmpty(in.DeviceInfo.Language, pc.userInfo.Locale); rawLoc != "" && NormalizeLocale(rawLoc) == "zh-Hans" {
			msg = msgZH
		}
		return CompleteLoginResult{}, &Error{
			Code:    CodePermissionDenied,
			Reason:  ReasonNotProvisioned,
			Message: msg,
			Params: map[string]string{
				"message_en": msgEN,
				"message_zh": msgZH,
			},
		}
	}
	if deactivated {
		_ = s.deps.Audit.Record(ctx, AuditEvent{
			Action: "auth.login_denied",
			Actor:  memberID,
			Target: memberID,
			Detail: map[string]any{"reason": ReasonMemberDeactivated},
		})
		return CompleteLoginResult{}, newError(ErrMemberDeactivated, "This account has been deactivated", nil)
	}

	// Store the member's Feishu user token in the token broker (Dev Plan §2.2 step 3, C7/C8).
	if err := s.deps.TokenBroker.StoreFeishuUserToken(ctx, memberID, pc.feishuToken); err != nil {
		return CompleteLoginResult{}, fmt.Errorf("identity: store feishu user token: %w", err)
	}

	rolesVer := s.recordActiveDevice(deviceID, memberID, clientKind, in.DeviceInfo.DeviceName, reauthAtTime, hasReauthKeyOut)
	accessExp := now.Add(s.cfg.AccessTokenTTL)
	accessToken := mintAccessToken(s.accessKey, deviceID, accessExp, rolesVer)

	if autoProvisioned {
		_ = s.deps.Audit.Record(ctx, AuditEvent{
			Action: "member.provisioned",
			Actor:  "feishu-department-sync",
			Target: memberID,
			Detail: map[string]any{
				"feishu_open_id":  pc.userInfo.OpenID,
				"feishu_union_id": pc.userInfo.UnionID,
				"department_id":   pc.userInfo.DepartmentID,
				"status":          "active",
			},
		})
	}
	if activated {
		_ = s.deps.Audit.Record(ctx, AuditEvent{
			Action: "member.activated",
			Actor:  memberID,
			Target: memberID,
			Detail: map[string]any{"device_id": deviceID, "client_kind": string(clientKind)},
		})
		_ = s.deps.Publisher.Publish(ctx, "hub", "member.activated", map[string]any{"member_id": memberID, "activated_at": nowMs})
	}
	auditAction := "auth.login"
	if pc.redirectKind == RedirectKindReauth {
		auditAction = "auth.reauth"
	}
	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: auditAction,
		Actor:  memberID,
		Target: deviceID,
		Detail: map[string]any{"client_kind": string(clientKind), "device_id": deviceID},
	})

	return CompleteLoginResult{
		AccessToken:      accessToken,
		AccessExpiresAt:  accessExp.UnixMilli(),
		RefreshToken:     refreshToken,
		RefreshExpiresAt: refreshExp.UnixMilli(),
		MemberID:         memberID,
		DeviceID:         deviceID,
		Privacy:          privacyState,
		ReauthAt:         reauthAtMs,
	}, nil
}

// RefreshInput carries parameters for AuthService.Refresh.
type RefreshInput struct {
	RefreshToken string
	DeviceID     string
	DeviceInfo   *DeviceInfo
}

// RefreshResult is returned by Refresh.
type RefreshResult struct {
	AccessToken      string
	AccessExpiresAt  int64
	RefreshToken     string
	RefreshExpiresAt int64
}

type refreshOutcome int

const (
	refreshOK refreshOutcome = iota
	refreshReused
	refreshRevoked
	refreshExpired
	refreshDeactivated
	refreshNotActive
)

// Refresh rotates the device's refresh token and mints a fresh access token. Reusing a previously
// rotated refresh token revokes the device immediately (Dev Plan §2.2 step 6, Master Plan C1).
func (s *Service) Refresh(ctx context.Context, in RefreshInput) (RefreshResult, error) {
	parsed, ok := parseAndVerifyRefreshToken(s.refreshKey, in.RefreshToken)
	if !ok {
		// Unauthenticated/forged token: never revoke an innocent device.
		return RefreshResult{}, newError(ErrTokenExpired, "invalid refresh token", nil)
	}
	if in.DeviceID != "" && in.DeviceID != parsed.deviceID {
		return RefreshResult{}, newError(ErrTokenExpired, "refresh token does not match device_id", nil)
	}
	presentedHash := hashToken(in.RefreshToken)
	now := s.now().UTC()
	nowMs := now.UnixMilli()
	refreshExp := now.Add(s.cfg.RefreshTokenTTL)

	var (
		outcome      refreshOutcome
		memberID     string
		clientKind   ClientKind
		newRefresh   string
		deviceName   string
		reauthPubB64 string
	)
	if in.DeviceInfo != nil {
		deviceName = in.DeviceInfo.DeviceName
		if len(in.DeviceInfo.ReauthPublicKey) > 0 {
			if err := validateP256SPKI(in.DeviceInfo.ReauthPublicKey); err != nil {
				return RefreshResult{}, err
			}
			reauthPubB64 = base64.StdEncoding.EncodeToString(in.DeviceInfo.ReauthPublicKey)
		}
	}

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var (
			storedHash   sql.NullString
			revokedAt    sql.NullInt64
			platform     string
			memberStatus string
		)
		err := w.QueryRowContext(ctx, `
			SELECT d.member_id, d.platform, d.refresh_hash, d.revoked_at, COALESCE(m.status, '')
			FROM device d
			LEFT JOIN member m ON m.id = d.member_id
			WHERE d.id = ?`, parsed.deviceID).
			Scan(&memberID, &platform, &storedHash, &revokedAt, &memberStatus)
		if err == sql.ErrNoRows {
			outcome = refreshRevoked
			return nil
		}
		if err != nil {
			return fmt.Errorf("read device for refresh: %w", err)
		}
		clientKind = ClientKind(platform)
		if revokedAt.Valid {
			outcome = refreshRevoked
			return nil
		}

		// Theft / reuse detection: the token carries a valid hub HMAC for this device, yet its hash
		// does not match the current active refresh_hash -> it was already rotated! Revoke at once.
		if !storedHash.Valid || !equalHash(storedHash.String, presentedHash) {
			if _, err := w.ExecContext(ctx, `UPDATE device SET revoked_at = ?, refresh_hash = NULL WHERE id = ?`,
				nowMs, parsed.deviceID); err != nil {
				return fmt.Errorf("revoke device on refresh reuse: %w", err)
			}
			outcome = refreshReused
			return nil // commit the revocation!
		}

		if nowMs > parsed.expiresMs {
			outcome = refreshExpired
			return nil
		}
		if memberStatus == "deactivated" {
			outcome = refreshDeactivated
			return nil
		}
		if memberStatus != "active" {
			outcome = refreshNotActive
			return nil
		}

		var newHash string
		newRefresh, newHash, err = mintRefreshToken(s.refreshKey, parsed.deviceID, refreshExp)
		if err != nil {
			return err
		}

		appVer := ""
		pushTok := ""
		if in.DeviceInfo != nil {
			appVer = in.DeviceInfo.AppVersion
			pushTok = in.DeviceInfo.PushToken
		}
		res, err := w.ExecContext(ctx, `
			UPDATE device
			SET refresh_hash = ?,
			    last_seen = ?,
			    app_version = CASE WHEN ? <> '' THEN ? ELSE app_version END,
			    push_token = CASE WHEN ? <> '' THEN ? ELSE push_token END,
			    reauth_pubkey = CASE WHEN ? <> '' THEN ? ELSE reauth_pubkey END
			WHERE id = ? AND revoked_at IS NULL AND refresh_hash = ?`,
			newHash, nowMs, appVer, appVer, pushTok, pushTok, reauthPubB64, reauthPubB64,
			parsed.deviceID, storedHash.String)
		if err != nil {
			return fmt.Errorf("rotate refresh_hash: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			if _, err := w.ExecContext(ctx, `UPDATE device SET revoked_at = ?, refresh_hash = NULL WHERE id = ?`,
				nowMs, parsed.deviceID); err != nil {
				return fmt.Errorf("revoke device after refresh race: %w", err)
			}
			outcome = refreshReused
			return nil
		}
		outcome = refreshOK
		return nil
	})
	if err != nil {
		return RefreshResult{}, err
	}

	switch outcome {
	case refreshReused:
		s.markDeviceRevoked(parsed.deviceID)
		_ = s.deps.Reauthorizer.RevokeDevice(ctx, parsed.deviceID)
		_ = s.deps.Audit.Record(ctx, AuditEvent{
			Action: "auth.refresh_reuse",
			Actor:  memberID,
			Target: parsed.deviceID,
			Detail: map[string]any{"device_id": parsed.deviceID, "action_taken": "device_revoked"},
		})
		return RefreshResult{}, newError(ErrDeviceRevoked, "refresh token reuse detected; device revoked", nil)
	case refreshRevoked:
		s.markDeviceRevoked(parsed.deviceID)
		return RefreshResult{}, newError(ErrDeviceRevoked, "device has been revoked", nil)
	case refreshExpired:
		return RefreshResult{}, newError(ErrTokenExpired, "refresh token expired", nil)
	case refreshDeactivated:
		return RefreshResult{}, newError(ErrMemberDeactivated, "member is deactivated", nil)
	case refreshNotActive:
		return RefreshResult{}, newError(ErrTokenExpired, "member is not active", nil)
	}

	rolesVer := s.refreshCachedDevice(parsed.deviceID, memberID, clientKind, deviceName, reauthPubB64 != "")
	accessExp := now.Add(s.cfg.AccessTokenTTL)
	accessToken := mintAccessToken(s.accessKey, parsed.deviceID, accessExp, rolesVer)

	return RefreshResult{
		AccessToken:      accessToken,
		AccessExpiresAt:  accessExp.UnixMilli(),
		RefreshToken:     newRefresh,
		RefreshExpiresAt: refreshExp.UnixMilli(),
	}, nil
}

// VerifyAccessToken validates a bearer access token without hitting SQLite on the hot path. It
// enforces device revocation, member status, token expiry, and roles_version staleness (Master Plan
// C1). Designed to be called directly by stream (WP-016) and api (WP-017).
func (s *Service) VerifyAccessToken(ctx context.Context, rawToken string) (Session, error) {
	parsed, ok := parseAccessToken(rawToken)
	if !ok {
		return Session{}, newError(ErrTokenExpired, "malformed access token", nil)
	}

	s.mu.RLock()
	_, isRevoked := s.revokedDevices[parsed.deviceID]
	dev, hasDev := s.devices[parsed.deviceID]
	var (
		memberStatus string
		rolesVer     int64
		devCopy      cachedDevice
	)
	if hasDev {
		devCopy = *dev
		memberStatus = s.memberStatus[dev.memberID]
		rolesVer = s.memberVersions[dev.memberID]
	}
	s.mu.RUnlock()

	if isRevoked {
		return Session{}, newError(ErrDeviceRevoked, "device revoked", nil)
	}
	if !hasDev {
		loaded, revoked, found, err := s.loadDeviceFallback(ctx, parsed.deviceID)
		if err != nil {
			return Session{}, fmt.Errorf("identity: verify token lookup: %w", err)
		}
		if revoked {
			return Session{}, newError(ErrDeviceRevoked, "device revoked", nil)
		}
		if !found {
			return Session{}, newError(ErrTokenExpired, "unknown device", nil)
		}
		devCopy = loaded.dev
		memberStatus = loaded.memberStatus
		rolesVer = loaded.rolesVersion
	}

	if memberStatus == "deactivated" {
		return Session{}, newError(ErrMemberDeactivated, "member is deactivated", nil)
	}
	if memberStatus != "active" {
		return Session{}, newError(ErrTokenExpired, "member is not active", nil)
	}
	if s.now().UTC().UnixMilli() > parsed.expiresMs {
		return Session{}, newError(ErrTokenExpired, "access token expired", nil)
	}
	if rolesVer <= 0 {
		rolesVer = 1
	}
	wantMAC := computeAccessMAC(s.accessKey, parsed.deviceID, parsed.expiresMs, rolesVer)
	if !hmac.Equal(parsed.mac, wantMAC) {
		return Session{}, newError(ErrTokenExpired, "access token invalid or roles changed", nil)
	}
	return Session{
		MemberID:     devCopy.memberID,
		DeviceID:     parsed.deviceID,
		RolesVersion: rolesVer,
		ClientKind:   devCopy.clientKind,
		ExpiresAt:    time.UnixMilli(parsed.expiresMs).UTC(),
		ReauthAt:     devCopy.reauthAt,
	}, nil
}

type loadedDevice struct {
	dev          cachedDevice
	memberStatus string
	rolesVersion int64
}

func (s *Service) loadDeviceFallback(ctx context.Context, deviceID string) (loadedDevice, bool, bool, error) {
	var (
		memberID, platform, reauthPub, mStatus string
		revokedAt, reauthAt                    sql.NullInt64
		found                                  bool
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx, `
			SELECT d.member_id, d.platform, d.revoked_at, d.reauth_at, COALESCE(d.reauth_pubkey, ''), COALESCE(m.status, '')
			FROM device d
			LEFT JOIN member m ON m.id = d.member_id
			WHERE d.id = ?`, deviceID).
			Scan(&memberID, &platform, &revokedAt, &reauthAt, &reauthPub, &mStatus)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil || !found {
		return loadedDevice{}, false, false, err
	}
	if revokedAt.Valid {
		s.markDeviceRevoked(deviceID)
		return loadedDevice{}, true, true, nil
	}
	var reauthTime *time.Time
	if reauthAt.Valid {
		t := time.UnixMilli(reauthAt.Int64).UTC()
		reauthTime = &t
	}
	s.mu.Lock()
	if s.memberVersions[memberID] == 0 {
		s.memberVersions[memberID] = 1
	}
	s.memberStatus[memberID] = mStatus
	cd := &cachedDevice{
		memberID:     memberID,
		clientKind:   ClientKind(platform),
		reauthAt:     reauthTime,
		hasReauthKey: reauthPub != "",
	}
	s.devices[deviceID] = cd
	ver := s.memberVersions[memberID]
	s.mu.Unlock()
	return loadedDevice{dev: *cd, memberStatus: mStatus, rolesVersion: ver}, false, true, nil
}

// Device represents one signed-in or revoked device row (auth.proto).
type Device struct {
	ID           string
	MemberID     string
	ClientKind   ClientKind
	AppVersion   string
	DeviceName   string
	LastSeen     *int64
	RevokedAt    *int64
	IsCurrent    bool
	HasReauthKey bool
}

// Logout revokes the caller's current device session (AuthService.Logout).
func (s *Service) Logout(ctx context.Context, sess Session) error {
	if sess.MemberID == "" || sess.DeviceID == "" {
		return newError(ErrTokenExpired, "authenticated session required", nil)
	}
	nowMs := s.now().UTC().UnixMilli()
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			UPDATE device SET revoked_at = COALESCE(revoked_at, ?), refresh_hash = NULL
			WHERE id = ? AND member_id = ?`, nowMs, sess.DeviceID, sess.MemberID)
		return err
	})
	if err != nil {
		return fmt.Errorf("identity: logout: %w", err)
	}
	s.markDeviceRevoked(sess.DeviceID)
	_ = s.deps.Reauthorizer.RevokeDevice(ctx, sess.DeviceID)
	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: "auth.logout",
		Actor:  sess.MemberID,
		Target: sess.DeviceID,
		Detail: map[string]any{"device_id": sess.DeviceID},
	})
	return nil
}

// ListDevices returns devices belonging to targetMemberID (or the caller if empty). Listing another
// member's devices requires admin or super_admin.
func (s *Service) ListDevices(ctx context.Context, sess Session, targetMemberID string) ([]Device, error) {
	if sess.MemberID == "" {
		return nil, newError(ErrTokenExpired, "authenticated session required", nil)
	}
	if targetMemberID == "" {
		targetMemberID = sess.MemberID
	}
	if targetMemberID != sess.MemberID {
		grants, err := s.RolesOf(ctx, sess.MemberID)
		if err != nil {
			return nil, err
		}
		if !isAdminLevel(grants) {
			return nil, newError(ErrRoleDenied, "listing another member's devices requires admin", nil)
		}
	}

	var out []Device
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT id, COALESCE(member_id, ''), platform, COALESCE(app_version, ''),
			       last_seen, revoked_at, COALESCE(reauth_pubkey, '')
			FROM device
			WHERE member_id = ?
			ORDER BY COALESCE(last_seen, 0) DESC, id ASC`, targetMemberID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				d         Device
				platform  string
				lastSeen  sql.NullInt64
				revokedAt sql.NullInt64
				reauthPub string
			)
			if err := rows.Scan(&d.ID, &d.MemberID, &platform, &d.AppVersion, &lastSeen, &revokedAt, &reauthPub); err != nil {
				return err
			}
			d.ClientKind = ClientKind(platform)
			if lastSeen.Valid {
				v := lastSeen.Int64
				d.LastSeen = &v
			}
			if revokedAt.Valid {
				v := revokedAt.Int64
				d.RevokedAt = &v
			}
			d.IsCurrent = d.ID == sess.DeviceID
			d.HasReauthKey = reauthPub != ""
			d.DeviceName = s.cachedDeviceName(d.ID)
			out = append(out, d)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("identity: list devices: %w", err)
	}
	return out, nil
}

// RevokeDevice revokes deviceID (own device, or any member's device for admin/super_admin).
func (s *Service) RevokeDevice(ctx context.Context, sess Session, deviceID string) (Device, error) {
	if sess.MemberID == "" {
		return Device{}, newError(ErrTokenExpired, "authenticated session required", nil)
	}
	if deviceID == "" {
		return Device{}, newError(ErrInvalidArgument, "device_id is required", nil)
	}
	nowMs := s.now().UTC().UnixMilli()
	var out Device

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var (
			platform, appVer, reauthPub string
			lastSeen, revokedAt         sql.NullInt64
		)
		err := w.QueryRowContext(ctx, `
			SELECT id, COALESCE(member_id, ''), platform, COALESCE(app_version, ''),
			       last_seen, revoked_at, COALESCE(reauth_pubkey, '')
			FROM device WHERE id = ?`, deviceID).
			Scan(&out.ID, &out.MemberID, &platform, &appVer, &lastSeen, &revokedAt, &reauthPub)
		if err == sql.ErrNoRows {
			return newError(ErrNotFound, fmt.Sprintf("device %q not found", deviceID), nil)
		}
		if err != nil {
			return fmt.Errorf("read device: %w", err)
		}
		if out.MemberID != sess.MemberID {
			grants, err := queryRoleGrants(ctx, w, ListRolesFilter{MemberID: sess.MemberID}, nowMs)
			if err != nil {
				return err
			}
			if !isAdminLevel(grants) {
				return newError(ErrRoleDenied, "revoking another member's device requires admin", nil)
			}
		}
		finalRevokedAt := nowMs
		if revokedAt.Valid {
			finalRevokedAt = revokedAt.Int64
		} else {
			if _, err := w.ExecContext(ctx, `UPDATE device SET revoked_at = ?, refresh_hash = NULL WHERE id = ?`,
				nowMs, deviceID); err != nil {
				return fmt.Errorf("revoke device: %w", err)
			}
		}
		out.ClientKind = ClientKind(platform)
		out.AppVersion = appVer
		if lastSeen.Valid {
			v := lastSeen.Int64
			out.LastSeen = &v
		}
		out.RevokedAt = &finalRevokedAt
		out.IsCurrent = out.ID == sess.DeviceID
		out.HasReauthKey = reauthPub != ""
		out.DeviceName = s.cachedDeviceName(out.ID)
		return nil
	})
	if err != nil {
		return Device{}, err
	}

	s.markDeviceRevoked(deviceID)
	_ = s.deps.Reauthorizer.RevokeDevice(ctx, deviceID)
	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: "auth.device_revoked",
		Actor:  sess.MemberID,
		Target: deviceID,
		Detail: map[string]any{"device_id": deviceID, "owner_member_id": out.MemberID},
	})
	return out, nil
}

// Member represents a row in table member (Dev Plan §3.5, 0003_v6.sql).
type Member struct {
	ID             string
	Name           string
	Status         string // invited | active | deactivated
	FeishuOpenID   string
	FeishuUnionID  string
	Language       string
	GitName        string
	GitEmail       string
	GitHubLogin    string
	DepartmentID   string
	DepartmentName string
	ProvisionedBy  string
	ProvisionedAt  *int64
	DeactivatedAt  *int64
	DeactivatedBy  string
	LastSignInAt   *int64
	CrashReports   bool
	Version        int64
	FocusUntil     *int64
	Roles          []RoleGrant
	ProjectIDs     []string
	IsOwner        bool
}

// ProvisionFromFeishuInput creates a provisioned member row from Feishu contact data (WP-015 step 2).
type ProvisionFromFeishuInput struct {
	ActorID    string
	Contact    FeishuUserInfo
	Language   string
	Status     string // default "invited"; may be "active" when bootstrapped
	ProjectIDs []string
}

// ProvisionMemberFromFeishu creates a member row from Feishu contact data with the base member role
// grant (R29, R31) and audits member.provisioned.
func (s *Service) ProvisionMemberFromFeishu(ctx context.Context, in ProvisionFromFeishuInput) (Member, error) {
	openID := strings.TrimSpace(in.Contact.OpenID)
	name := strings.TrimSpace(in.Contact.Name)
	if openID == "" || name == "" {
		return Member{}, newError(ErrInvalidArgument, "feishu open_id and name are required", nil)
	}
	status := in.Status
	if status == "" {
		status = "invited"
	}
	if status != "invited" && status != "active" {
		return Member{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid initial member status %q", status), nil)
	}
	lang := NormalizeLocale(firstNonEmpty(in.Language, in.Contact.Locale))
	actor := in.ActorID
	if actor == "" {
		actor = "system"
	}
	nowMs := s.now().UTC().UnixMilli()
	memID := "mem_" + ulid.Make().String()

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		if _, found, err := lookupMemberByFeishuTx(ctx, w, openID, in.Contact.UnionID); err != nil {
			return err
		} else if found {
			return newError(ErrAlreadyExists, fmt.Sprintf("member for Feishu user %q already exists", openID), nil)
		}
		_, err := w.ExecContext(ctx, `
			INSERT INTO member (
				id, feishu_open_id, feishu_union_id, name, language, git_email,
				status, provisioned_by, provisioned_at, department_id, crash_reports, version
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 1)`,
			memID, openID, nullStr(in.Contact.UnionID), name, lang, nullStr(in.Contact.Email),
			status, actor, nowMs, nullStr(in.Contact.DepartmentID))
		if err != nil {
			return fmt.Errorf("insert member: %w", err)
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason)
			VALUES (?, 'member', 'all', ?, ?, 'base member role')`,
			memID, actor, nowMs); err != nil {
			return fmt.Errorf("insert base member grant: %w", err)
		}
		for _, pid := range in.ProjectIDs {
			pid = strings.TrimSpace(pid)
			if pid == "" {
				continue
			}
			if _, err := w.ExecContext(ctx, `INSERT OR IGNORE INTO project_member (project_id, member_id) VALUES (?, ?)`, pid, memID); err != nil {
				return fmt.Errorf("insert project_member: %w", err)
			}
		}
		evBytes, err := json.Marshal(map[string]any{"member_id": memID, "feishu_open_id": openID, "status": status})
		if err != nil {
			return err
		}
		_, err = w.AppendEvent(ctx, "hub", "member.provisioned", evBytes)
		return err
	})
	if err != nil {
		return Member{}, err
	}

	s.mu.Lock()
	s.memberStatus[memID] = status
	s.memberVersions[memID] = 1
	s.mu.Unlock()

	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: "member.provisioned",
		Actor:  actor,
		Target: memID,
		Detail: map[string]any{"feishu_open_id": openID, "status": status},
	})
	return s.GetMember(ctx, memID)
}

// GetMember loads a member with their active grants, project memberships, and owner status.
func (s *Service) GetMember(ctx context.Context, memberID string) (Member, error) {
	if memberID == "" {
		return Member{}, newError(ErrInvalidArgument, "member_id is required", nil)
	}
	var m Member
	nowMs := s.now().UTC().UnixMilli()
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		m, err = loadMember(ctx, r, memberID, nowMs)
		return err
	})
	if err != nil {
		return Member{}, err
	}
	return m, nil
}

// GetMeResult is returned by GetMe (MeService.GetMe).
type GetMeResult struct {
	Member                   Member
	Roles                    []RoleGrant
	IsOwner                  bool
	Privacy                  PrivacyState
	CrashReports             bool
	CrashReportsAdminEnabled bool
	Clock24h                 bool
}

// GetMe returns the signed-in member's profile, active roles, owner designation, and privacy state.
func (s *Service) GetMe(ctx context.Context, sess Session) (GetMeResult, error) {
	if sess.MemberID == "" {
		return GetMeResult{}, newError(ErrTokenExpired, "authenticated session required", nil)
	}
	nowMs := s.now().UTC().UnixMilli()
	var (
		m       Member
		privacy PrivacyState
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		m, err = loadMember(ctx, r, sess.MemberID, nowMs)
		if err != nil {
			return err
		}
		privacy, err = queryPrivacyState(ctx, r, sess.MemberID)
		return err
	})
	if err != nil {
		return GetMeResult{}, err
	}
	return GetMeResult{
		Member:                   m,
		Roles:                    m.Roles,
		IsOwner:                  m.IsOwner,
		Privacy:                  privacy,
		CrashReports:             m.CrashReports,
		CrashReportsAdminEnabled: s.deps.CrashReportsAdmin.CrashReportsAdminEnabled(ctx),
		Clock24h:                 true,
	}, nil
}

// InitOwnerInput specifies parameters for guildctl init hub bootstrapping (Dev Plan §6.4 step 11, WP-015).
type InitOwnerInput struct {
	OrgName       string
	OrgKind       string // "company" (default) | "personal"
	FeishuOpenID  string
	FeishuUnionID string
	Name          string
	Email         string
	DepartmentID  string
	Language      string
}

// InitOwnerResult describes the initialized hub owner and organization.
type InitOwnerResult struct {
	OrganizationID string
	Organization   string
	Member         Member
	OwnerSince     int64
}

// InitOwner bootstraps an empty hub: creates the first organization (if OrgName is set), creates the
// first member (provisioned_by = 'guildctl-init'), inserts the hub_owner row (id = 1), and grants
// base member + super_admin ONLY — never release_manager or executive (WP-015 Acceptance, R29).
func (s *Service) InitOwner(ctx context.Context, in InitOwnerInput) (InitOwnerResult, error) {
	openID := strings.TrimSpace(in.FeishuOpenID)
	name := strings.TrimSpace(in.Name)
	if openID == "" || name == "" {
		return InitOwnerResult{}, newError(ErrInvalidArgument, "feishu_open_id and name are required for init", nil)
	}
	orgKind := strings.TrimSpace(in.OrgKind)
	if orgKind == "" {
		orgKind = "company"
	}
	if orgKind != "company" && orgKind != "personal" {
		return InitOwnerResult{}, newError(ErrInvalidArgument, fmt.Sprintf("org_kind must be company or personal, got %q", orgKind), nil)
	}
	orgName := strings.TrimSpace(in.OrgName)
	lang := NormalizeLocale(in.Language)
	nowMs := s.now().UTC().UnixMilli()
	memID := "mem_" + ulid.Make().String()
	var orgID string

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var existingOwner string
		err := w.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&existingOwner)
		if err == nil {
			return newError(ErrAlreadyInitialized, fmt.Sprintf("hub already initialized with owner %s", existingOwner), nil)
		}
		if err != sql.ErrNoRows {
			return fmt.Errorf("check hub_owner: %w", err)
		}

		if orgName != "" {
			orgID = "org_" + ulid.Make().String()
			if _, err := w.ExecContext(ctx, `
				INSERT INTO organization (id, name, kind, created_at)
				VALUES (?, ?, ?, ?)`, orgID, orgName, orgKind, nowMs); err != nil {
				return fmt.Errorf("insert organization: %w", err)
			}
		}

		if _, err := w.ExecContext(ctx, `
			INSERT INTO member (
				id, feishu_open_id, feishu_union_id, name, language, git_email,
				status, provisioned_by, provisioned_at, department_id, crash_reports, version
			) VALUES (?, ?, ?, ?, ?, ?, 'active', 'guildctl-init', ?, ?, 1, 1)`,
			memID, openID, nullStr(in.FeishuUnionID), name, lang, nullStr(in.Email),
			nowMs, nullStr(in.DepartmentID)); err != nil {
			return fmt.Errorf("insert owner member: %w", err)
		}

		if _, err := w.ExecContext(ctx, `
			INSERT INTO hub_owner (id, member_id, since, transferred_from)
			VALUES (1, ?, ?, NULL)`, memID, nowMs); err != nil {
			return fmt.Errorf("insert hub_owner: %w", err)
		}

		// Base member role (R29: every account holds member) + super_admin only.
		// No release_manager, executive, admin, or project role is granted at init (WP-015 Acceptance).
		if _, err := w.ExecContext(ctx, `
			INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES
			  (?, 'member', 'all', 'guildctl-init', ?, 'base member role'),
			  (?, 'super_admin', 'all', 'guildctl-init', ?, 'guildctl init: hub owner')`,
			memID, nowMs, memID, nowMs); err != nil {
			return fmt.Errorf("insert owner role grants: %w", err)
		}
		return nil
	})
	if err != nil {
		return InitOwnerResult{}, err
	}

	s.mu.Lock()
	s.memberStatus[memID] = "active"
	s.memberVersions[memID] = 1
	s.mu.Unlock()

	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: "hub.initialized",
		Actor:  "guildctl-init",
		Target: memID,
		Detail: map[string]any{
			"member_id":       memID,
			"organization_id": orgID,
			"roles":           []string{string(RoleMember), string(RoleSuperAdmin)},
		},
	})

	m, err := s.GetMember(ctx, memID)
	if err != nil {
		return InitOwnerResult{}, err
	}
	return InitOwnerResult{
		OrganizationID: orgID,
		Organization:   orgName,
		Member:         m,
		OwnerSince:     nowMs,
	}, nil
}

// OrgSyncReport summarizes one Feishu organization directory sync pass.
type OrgSyncReport struct {
	Checked     int
	Updated     int
	Deactivated int
	OwnerAlerts int
}

// SyncFeishuOrg updates names and departments of existing members from Feishu and deactivates
// resigned/deleted non-owner members. Per v6 (Dev Plan §3.4 identity, Master Plan C7), org sync
// NEVER creates new members and NEVER grants roles automatically.
func (s *Service) SyncFeishuOrg(ctx context.Context) (OrgSyncReport, error) {
	if s.deps.Feishu == nil {
		return OrgSyncReport{}, newError(ErrFeishuUnreachable, "Feishu client is not configured", nil)
	}
	users, err := s.deps.Feishu.ListOrgUsers(ctx)
	if err != nil {
		_ = s.deps.Alerts.Raise(ctx, Alert{
			Kind:      "feishu_sync_failed",
			Severity:  "warning",
			Subject:   "feishu_org_sync",
			DedupeKey: "feishu_sync_failed",
			Detail:    map[string]any{"error": err.Error()},
		})
		return OrgSyncReport{}, fmt.Errorf("identity: feishu org sync: %w", err)
	}

	byOpenID := make(map[string]FeishuUserInfo, len(users))
	byUnionID := make(map[string]FeishuUserInfo, len(users))
	for _, u := range users {
		if u.OpenID != "" {
			byOpenID[u.OpenID] = u
		}
		if u.UnionID != "" {
			byUnionID[u.UnionID] = u
		}
	}

	nowMs := s.now().UTC().UnixMilli()
	var (
		report             OrgSyncReport
		revokedDeviceIDs   []string
		deactivatedMembers []string
		ownerLeftMemberID  string
	)

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		var ownerID string
		if err := w.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&ownerID); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("read hub_owner: %w", err)
		}

		rows, err := w.QueryContext(ctx, `
			SELECT id, feishu_open_id, COALESCE(feishu_union_id, ''), name, COALESCE(department_id, ''), status
			FROM member
			WHERE status IN ('invited', 'active')`)
		if err != nil {
			return fmt.Errorf("list active members: %w", err)
		}
		type existingMember struct {
			id, openID, unionID, name, deptID, status string
		}
		var existing []existingMember
		for rows.Next() {
			var em existingMember
			if err := rows.Scan(&em.id, &em.openID, &em.unionID, &em.name, &em.deptID, &em.status); err != nil {
				_ = rows.Close()
				return err
			}
			existing = append(existing, em)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		for _, em := range existing {
			report.Checked++
			fu, ok := byOpenID[em.openID]
			if !ok && em.unionID != "" {
				fu, ok = byUnionID[em.unionID]
			}
			if !ok {
				continue
			}

			if fu.IsResigned || fu.IsDeleted {
				// R29/C7: nobody (including org sync) can deactivate the hub owner.
				if em.id == ownerID {
					ownerLeftMemberID = em.id
					report.OwnerAlerts++
					continue
				}
				if _, err := w.ExecContext(ctx, `
					UPDATE member
					SET status = 'deactivated', deactivated_at = ?, deactivated_by = 'guildhall-hub', version = version + 1
					WHERE id = ?`, nowMs, em.id); err != nil {
					return fmt.Errorf("deactivate leaver %s: %w", em.id, err)
				}
				if _, err := w.ExecContext(ctx, `DELETE FROM role_grant WHERE member_id = ?`, em.id); err != nil {
					return fmt.Errorf("revoke grants for leaver %s: %w", em.id, err)
				}
				dRows, err := w.QueryContext(ctx, `SELECT id FROM device WHERE member_id = ? AND revoked_at IS NULL`, em.id)
				if err != nil {
					return err
				}
				for dRows.Next() {
					var did string
					if err := dRows.Scan(&did); err != nil {
						_ = dRows.Close()
						return err
					}
					revokedDeviceIDs = append(revokedDeviceIDs, did)
				}
				if err := dRows.Close(); err != nil {
					return err
				}
				if _, err := w.ExecContext(ctx, `UPDATE device SET revoked_at = ?, refresh_hash = NULL WHERE member_id = ? AND revoked_at IS NULL`,
					nowMs, em.id); err != nil {
					return fmt.Errorf("revoke devices for leaver %s: %w", em.id, err)
				}
				evBytes, err := json.Marshal(map[string]any{"member_id": em.id, "reason": "feishu_leaver"})
				if err != nil {
					return err
				}
				if _, err := w.AppendEvent(ctx, "hub", "member.deactivated", evBytes); err != nil {
					return err
				}
				deactivatedMembers = append(deactivatedMembers, em.id)
				report.Deactivated++
				continue
			}

			newName := firstNonEmpty(fu.Name, em.name)
			newDept := fu.DepartmentID
			newUnion := firstNonEmpty(fu.UnionID, em.unionID)
			if newName != em.name || newDept != em.deptID || newUnion != em.unionID {
				if _, err := w.ExecContext(ctx, `
					UPDATE member SET name = ?, department_id = ?, feishu_union_id = ?, version = version + 1
					WHERE id = ?`, newName, nullStr(newDept), nullStr(newUnion), em.id); err != nil {
					return fmt.Errorf("sync member %s: %w", em.id, err)
				}
				report.Updated++
			}
		}
		return nil
	})
	if err != nil {
		return OrgSyncReport{}, fmt.Errorf("identity: apply org sync: %w", err)
	}

	for _, did := range revokedDeviceIDs {
		s.markDeviceRevoked(did)
		_ = s.deps.Reauthorizer.RevokeDevice(ctx, did)
	}
	for _, mid := range deactivatedMembers {
		s.mu.Lock()
		s.memberStatus[mid] = "deactivated"
		s.memberVersions[mid]++
		ver := s.memberVersions[mid]
		s.mu.Unlock()
		_ = s.deps.Reauthorizer.ReauthorizeMember(ctx, mid, ver)
		_ = s.deps.TokenBroker.DeleteFeishuUserToken(ctx, mid)
		_ = s.deps.Audit.Record(ctx, AuditEvent{
			Action: "member.deactivated",
			Actor:  "guildhall-hub",
			Target: mid,
			Detail: map[string]any{"reason": "feishu_leaver"},
		})
		_ = s.deps.Alerts.Raise(ctx, Alert{
			Kind:      "member_left",
			Severity:  "info",
			Subject:   mid,
			DedupeKey: "member_left:" + mid,
			Detail:    map[string]any{"member_id": mid},
		})
	}
	if ownerLeftMemberID != "" {
		_ = s.deps.Audit.Record(ctx, AuditEvent{
			Action: "member.deactivate_refused",
			Actor:  "guildhall-hub",
			Target: ownerLeftMemberID,
			Detail: map[string]any{"reason": "owner_cannot_be_deactivated"},
		})
		_ = s.deps.Alerts.Raise(ctx, Alert{
			Kind:      "feishu_sync_failed",
			Severity:  "warning",
			Subject:   ownerLeftMemberID,
			DedupeKey: "owner_left_feishu:" + ownerLeftMemberID,
			Detail:    map[string]any{"member_id": ownerLeftMemberID, "message": "hub owner reported resigned in Feishu; transfer ownership first"},
		})
	}
	return report, nil
}

// RunOrgSync runs SyncFeishuOrg on cfg.OrgSyncInterval (default 30 min) until ctx is cancelled.
func (s *Service) RunOrgSync(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.OrgSyncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.SyncFeishuOrg(ctx); err != nil && ctx.Err() == nil {
				s.deps.Logger.Warn("feishu org sync failed", "err", err)
			}
		}
	}
}

// RolesVersion returns the member's current in-memory roles_version (for tests and stream/api).
func (s *Service) RolesVersion(memberID string) int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if v := s.memberVersions[memberID]; v > 0 {
		return v
	}
	return 1
}

func (s *Service) bumpRolesVersion(memberID string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.memberVersions[memberID] <= 0 {
		s.memberVersions[memberID] = 1
	}
	s.memberVersions[memberID]++
	return s.memberVersions[memberID]
}

func (s *Service) recordActiveDevice(deviceID, memberID string, kind ClientKind, name string, reauthAt *time.Time, hasReauthKey bool) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.revokedDevices, deviceID)
	s.memberStatus[memberID] = "active"
	if s.memberVersions[memberID] <= 0 {
		s.memberVersions[memberID] = 1
	}
	existing := s.devices[deviceID]
	if name == "" && existing != nil {
		name = existing.deviceName
	}
	if reauthAt == nil && existing != nil {
		reauthAt = existing.reauthAt
	}
	s.devices[deviceID] = &cachedDevice{
		memberID:     memberID,
		clientKind:   kind,
		deviceName:   name,
		reauthAt:     reauthAt,
		hasReauthKey: hasReauthKey,
	}
	return s.memberVersions[memberID]
}

func (s *Service) refreshCachedDevice(deviceID, memberID string, kind ClientKind, name string, addedReauthKey bool) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.revokedDevices, deviceID)
	s.memberStatus[memberID] = "active"
	if s.memberVersions[memberID] <= 0 {
		s.memberVersions[memberID] = 1
	}
	cd, ok := s.devices[deviceID]
	if !ok {
		cd = &cachedDevice{memberID: memberID, clientKind: kind}
		s.devices[deviceID] = cd
	}
	if name != "" {
		cd.deviceName = name
	}
	if addedReauthKey {
		cd.hasReauthKey = true
	}
	return s.memberVersions[memberID]
}

func (s *Service) markDeviceRevoked(deviceID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.devices, deviceID)
	s.revokedDevices[deviceID] = struct{}{}
}

func (s *Service) cachedDeviceName(deviceID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if cd, ok := s.devices[deviceID]; ok {
		return cd.deviceName
	}
	return ""
}

func lookupMemberByFeishuTx(ctx context.Context, q sqlQuerier, openID, unionID string) (Member, bool, error) {
	var (
		m                             Member
		uID, deptID, gitEmail, provBy sql.NullString
		provAt, deactAt, focusUntil   sql.NullInt64
		crashReports                  int
	)
	query := `
		SELECT id, name, status, feishu_open_id, feishu_union_id, language,
		       COALESCE(git_name, ''), git_email, COALESCE(github_login, ''),
		       department_id, provisioned_by, provisioned_at, deactivated_at,
		       COALESCE(deactivated_by, ''), crash_reports, version, focus_until
		FROM member WHERE feishu_open_id = ?`
	err := q.QueryRowContext(ctx, query, openID).Scan(
		&m.ID, &m.Name, &m.Status, &m.FeishuOpenID, &uID, &m.Language,
		&m.GitName, &gitEmail, &m.GitHubLogin,
		&deptID, &provBy, &provAt, &deactAt,
		&m.DeactivatedBy, &crashReports, &m.Version, &focusUntil,
	)
	if err == sql.ErrNoRows && unionID != "" {
		err = q.QueryRowContext(ctx, strings.Replace(query, "feishu_open_id = ?", "feishu_union_id = ?", 1), unionID).Scan(
			&m.ID, &m.Name, &m.Status, &m.FeishuOpenID, &uID, &m.Language,
			&m.GitName, &gitEmail, &m.GitHubLogin,
			&deptID, &provBy, &provAt, &deactAt,
			&m.DeactivatedBy, &crashReports, &m.Version, &focusUntil,
		)
	}
	if err == sql.ErrNoRows {
		return Member{}, false, nil
	}
	if err != nil {
		return Member{}, false, fmt.Errorf("lookup member by feishu: %w", err)
	}
	m.FeishuUnionID = uID.String
	m.GitEmail = gitEmail.String
	m.DepartmentID = deptID.String
	m.ProvisionedBy = provBy.String
	m.CrashReports = crashReports != 0
	if provAt.Valid {
		v := provAt.Int64
		m.ProvisionedAt = &v
	}
	if deactAt.Valid {
		v := deactAt.Int64
		m.DeactivatedAt = &v
	}
	if focusUntil.Valid {
		v := focusUntil.Int64
		m.FocusUntil = &v
	}
	return m, true, nil
}

func loadMember(ctx context.Context, q sqlQuerier, memberID string, nowMs int64) (Member, error) {
	var (
		m                           Member
		uID, deptID, gitEmail, prov sql.NullString
		provAt, deactAt, focusUntil sql.NullInt64
		crashReports                int
	)
	err := q.QueryRowContext(ctx, `
		SELECT id, name, status, feishu_open_id, feishu_union_id, language,
		       COALESCE(git_name, ''), git_email, COALESCE(github_login, ''),
		       department_id, provisioned_by, provisioned_at, deactivated_at,
		       COALESCE(deactivated_by, ''), crash_reports, version, focus_until
		FROM member WHERE id = ?`, memberID).Scan(
		&m.ID, &m.Name, &m.Status, &m.FeishuOpenID, &uID, &m.Language,
		&m.GitName, &gitEmail, &m.GitHubLogin,
		&deptID, &prov, &provAt, &deactAt,
		&m.DeactivatedBy, &crashReports, &m.Version, &focusUntil,
	)
	if err == sql.ErrNoRows {
		return Member{}, newError(ErrNotFound, fmt.Sprintf("member %q not found", memberID), nil)
	}
	if err != nil {
		return Member{}, fmt.Errorf("load member %s: %w", memberID, err)
	}
	m.FeishuUnionID = uID.String
	m.GitEmail = gitEmail.String
	m.DepartmentID = deptID.String
	m.ProvisionedBy = prov.String
	m.CrashReports = crashReports != 0
	if provAt.Valid {
		v := provAt.Int64
		m.ProvisionedAt = &v
	}
	if deactAt.Valid {
		v := deactAt.Int64
		m.DeactivatedAt = &v
	}
	if focusUntil.Valid {
		v := focusUntil.Int64
		m.FocusUntil = &v
	}

	grants, err := queryRoleGrants(ctx, q, ListRolesFilter{MemberID: memberID}, nowMs)
	if err != nil {
		return Member{}, err
	}
	m.Roles = grants

	pRows, err := q.QueryContext(ctx, `SELECT project_id FROM project_member WHERE member_id = ? ORDER BY project_id`, memberID)
	if err != nil {
		return Member{}, err
	}
	defer func() { _ = pRows.Close() }()
	for pRows.Next() {
		var pid string
		if err := pRows.Scan(&pid); err != nil {
			return Member{}, err
		}
		m.ProjectIDs = append(m.ProjectIDs, pid)
	}
	if err := pRows.Err(); err != nil {
		return Member{}, err
	}

	var ownerID string
	err = q.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&ownerID)
	if err != nil && err != sql.ErrNoRows {
		return Member{}, err
	}
	m.IsOwner = ownerID != "" && ownerID == memberID

	var lastSignIn sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT MAX(last_seen) FROM device WHERE member_id = ?`, memberID).Scan(&lastSignIn); err != nil && err != sql.ErrNoRows {
		return Member{}, err
	}
	if lastSignIn.Valid {
		v := lastSignIn.Int64
		m.LastSignInAt = &v
	}
	return m, nil
}

func (s *Service) isSyncedDepartment(deptID string) bool {
	deptID = strings.TrimSpace(deptID)
	if deptID == "" || len(s.cfg.SyncedDepartments) == 0 {
		return false
	}
	for _, d := range s.cfg.SyncedDepartments {
		if strings.TrimSpace(d) == deptID {
			return true
		}
	}
	return false
}

func appendMemberLifecycleEvent(ctx context.Context, w *store.Writer, eventType string, m Member, by string) error {
	mp := &v1.MemberPayload{
		Member: MemberToProto(m),
		By:     by,
	}
	ev := &v1.Event{}
	switch eventType {
	case "member.provisioned":
		ev.Payload = &v1.Event_MemberProvisioned{MemberProvisioned: mp}
	case "member.activated":
		ev.Payload = &v1.Event_MemberActivated{MemberActivated: mp}
	case "member.deactivated":
		ev.Payload = &v1.Event_MemberDeactivated{MemberDeactivated: mp}
	case "member.reactivated":
		ev.Payload = &v1.Event_MemberReactivated{MemberReactivated: mp}
	case "member.updated":
		ev.Payload = &v1.Event_MemberUpdated{MemberUpdated: mp}
	default:
		return fmt.Errorf("identity: unsupported member lifecycle event %q", eventType)
	}
	raw, err := proto.Marshal(ev)
	if err != nil {
		return fmt.Errorf("marshal %s event: %w", eventType, err)
	}
	if _, err := w.AppendEvent(ctx, "hub", eventType, raw); err != nil {
		return fmt.Errorf("append %s event: %w", eventType, err)
	}
	return nil
}

// NotifyMemberProvisioned registers a newly provisioned member in the in-memory hot-path cache.
// Called by internal/members after committing a ProvisionMember transaction.
func (s *Service) NotifyMemberProvisioned(memberID, status string) {
	if memberID == "" {
		return
	}
	s.mu.Lock()
	s.memberStatus[memberID] = status
	if s.memberVersions[memberID] <= 0 {
		s.memberVersions[memberID] = 1
	}
	s.mu.Unlock()
}

// NotifyMemberDeactivated synchronizes the in-memory auth/device cache, revokes sockets for
// revokedDeviceIDs, bumps roles_version, reauthorizes live transports, and deletes the member's
// Feishu user token. Called by internal/members after committing a DeactivateMember transaction.
func (s *Service) NotifyMemberDeactivated(ctx context.Context, memberID string, revokedDeviceIDs []string) {
	for _, did := range revokedDeviceIDs {
		s.markDeviceRevoked(did)
		_ = s.deps.Reauthorizer.RevokeDevice(ctx, did)
	}
	s.mu.Lock()
	s.memberStatus[memberID] = "deactivated"
	if s.memberVersions[memberID] <= 0 {
		s.memberVersions[memberID] = 1
	}
	s.memberVersions[memberID]++
	newVer := s.memberVersions[memberID]
	s.mu.Unlock()

	_ = s.deps.Reauthorizer.ReauthorizeMember(ctx, memberID, newVer)
	_ = s.deps.TokenBroker.DeleteFeishuUserToken(ctx, memberID)
}

// NotifyMemberReactivated updates the in-memory status cache, bumps roles_version, and notifies
// live transports after a member is reactivated (WP-181).
func (s *Service) NotifyMemberReactivated(ctx context.Context, memberID, status string) {
	if memberID == "" {
		return
	}
	if status == "" {
		status = "active"
	}
	s.mu.Lock()
	s.memberStatus[memberID] = status
	if s.memberVersions[memberID] <= 0 {
		s.memberVersions[memberID] = 1
	}
	s.memberVersions[memberID]++
	newVer := s.memberVersions[memberID]
	s.mu.Unlock()

	_ = s.deps.Reauthorizer.ReauthorizeMember(ctx, memberID, newVer)
}

// NotifyMemberRolesChanged bumps roles_version and triggers live stream reauthorization for
// memberID (used after UpdateMember project/department edits and ownership transfer).
func (s *Service) NotifyMemberRolesChanged(ctx context.Context, memberID string) {
	if memberID == "" {
		return
	}
	newVer := s.bumpRolesVersion(memberID)
	_ = s.deps.Reauthorizer.ReauthorizeMember(ctx, memberID, newVer)
}

// NotifyRoleChange forwards a role-change notice (such as release_manager granted during
// provisioning) to the configured Notifier port.
func (s *Service) NotifyRoleChange(ctx context.Context, notice RoleNotice) {
	_ = s.deps.Notifier.NotifyRoleChanged(ctx, notice)
}

func queryPrivacyState(ctx context.Context, q sqlQuerier, memberID string) (PrivacyState, error) {
	var cur, acked sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT MAX(version) FROM privacy_notice`).Scan(&cur); err != nil {
		return PrivacyState{}, fmt.Errorf("read privacy_notice max version: %w", err)
	}
	if err := q.QueryRowContext(ctx, `SELECT MAX(version) FROM privacy_ack WHERE member_id = ?`, memberID).Scan(&acked); err != nil {
		return PrivacyState{}, fmt.Errorf("read privacy_ack max version: %w", err)
	}
	return PrivacyState{
		CurrentVersion: int32(cur.Int64),   //nolint:gosec // small version number
		AckedVersion:   int32(acked.Int64), //nolint:gosec // small version number
	}, nil
}

func validateP256SPKI(der []byte) error {
	pub, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return newError(ErrInvalidArgument, "reauth_public_key must be valid SPKI DER", err)
	}
	ecPub, ok := pub.(*ecdsa.PublicKey)
	if !ok || ecPub.Curve != elliptic.P256() {
		return newError(ErrInvalidArgument, "reauth_public_key must be an ECDSA P-256 public key", nil)
	}
	return nil
}

func resolveClientKind(infoKind, startKind ClientKind, rk RedirectKind) ClientKind {
	if ValidClientKind(infoKind) {
		return infoKind
	}
	if ValidClientKind(startKind) {
		return startKind
	}
	if rk == RedirectKindH5 || rk == RedirectKindReauth {
		return ClientKindH5
	}
	return ClientKindMacOS
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func nullStr(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}
