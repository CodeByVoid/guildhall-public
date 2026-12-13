package signer

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

// DevinfoTokenMinter mints a narrowed `contents: read` token for `guild-devinfo` (R10).
type DevinfoTokenMinter interface {
	MintDevinfoReadToken(ctx context.Context, actor string) (secrets.Secret, error)
}

// BrokerDevinfoMinter adapts *tokens.Broker to DevinfoTokenMinter, strictly enforcing
// R10 two-app isolation: always GitHubAppDevinfo + PurposeDevinfoRead (`contents: read` only).
type BrokerDevinfoMinter struct {
	Broker *tokens.Broker
	Repo   string // defaults to tokens.DefaultDevinfoRepo ("guild-devinfo")
}

// MintDevinfoReadToken mints a short-lived `contents: read` installation token on guild-devinfo.
func (m BrokerDevinfoMinter) MintDevinfoReadToken(ctx context.Context, actor string) (secrets.Secret, error) {
	if m.Broker == nil {
		return secrets.Secret{}, nil
	}
	repo := strings.TrimSpace(m.Repo)
	if repo == "" {
		repo = tokens.DefaultDevinfoRepo
	}
	if actor == "" {
		actor = "guildsign"
	}
	handout, err := m.Broker.MintGitHubAppToken(ctx, tokens.GitHubMintRequest{
		App:     tokens.GitHubAppDevinfo,
		Purpose: tokens.PurposeDevinfoRead,
		Repo:    repo,
		Actor:   actor,
	})
	if err != nil {
		return secrets.Secret{}, fmt.Errorf("signer: mint devinfo read token: %w", err)
	}
	defer handout.Zero()
	raw := handout.Token.Bytes()
	defer secrets.ZeroBytes(raw)
	return secrets.NewSecretBytes(raw), nil
}

// StaticDevinfoMinter returns a fixed read-only token in hermetic tests.
type StaticDevinfoMinter struct {
	Token secrets.Secret
}

// MintDevinfoReadToken returns a fresh copy of Token.
func (m StaticDevinfoMinter) MintDevinfoReadToken(_ context.Context, _ string) (secrets.Secret, error) {
	if m.Token.IsEmpty() {
		return secrets.Secret{}, nil
	}
	b := m.Token.Bytes()
	defer secrets.ZeroBytes(b)
	return secrets.NewSecretBytes(b), nil
}

// HubOptions configures the guildd-side HubService (component C17).
type HubOptions struct {
	Store              *store.Store
	Audit              *audit.Log
	Settings           *settings.Registry // read via settings.Get[T] ONLY (Dev Plan §1 boundary)
	TokenBroker        *tokens.Broker     // optional; wrapped into BrokerDevinfoMinter when DevinfoTokenMinter is nil
	DevinfoTokenMinter DevinfoTokenMinter // optional override
	DevinfoRepo        string             // default "guild-devinfo"
	RegistryFetcher    RepoFetcher        // optional; reads registry/apps/<key>.yaml at pinned commit for allowlist derivation
	MasterKey          []byte             // optional 32-byte hub master key used to derive ticket Ed25519 key
	TicketPrivateKey   ed25519.PrivateKey // optional explicit Ed25519 private key
	SignerdToken       secrets.Secret     // optional bearer token of guildsign; hashed in memory
	SignerdTokenHash   [32]byte           // optional pre-computed SHA-256 hash of guildsign bearer token
	RequireBearerAuth  bool               // when true (or when SignerdToken/Hash set), enforces bearer auth
	TicketTTL          time.Duration      // default DefaultTicketTTL (10m)
	Alerts             AlertRaiser        // optional alert hook (never writes table `alert` directly)
	Logger             *slog.Logger
	Now                func() time.Time
}

// HubService implements the guildd side of C17 (`signer`):
//   - Ed25519 single-use signing tickets (`signing_tickets`)
//   - Connect `InternalSignerService.GetSigningJob` (bearer-authenticated for `guildsign`)
//   - `devinfo_pins`, `build_counters`, `signing_session`, and `signing_events` persistence
//   - Hash-chained `signing.decrypt` / `signing.cleanup` audit entries (paths ONLY, never values)
type HubService struct {
	store       *store.Store
	audit       *audit.Log
	settingsReg *settings.Registry
	minter      DevinfoTokenMinter
	fetcher     RepoFetcher
	ticketPub   ed25519.PublicKey
	ticketPriv  ed25519.PrivateKey
	tokenHash   [32]byte
	hasToken    bool
	ticketTTL   time.Duration
	alerts      AlertRaiser
	logger      *slog.Logger
	now         func() time.Time
}

var _ guildhallv1connect.InternalSignerServiceHandler = (*HubService)(nil)

// NewHubService initializes HubService backed by SQLite store opts.Store.
func NewHubService(opts HubOptions) (*HubService, error) {
	if opts.Store == nil {
		return nil, wrapWireError(ErrInvalidArgument, "store is required", nil)
	}

	var pub ed25519.PublicKey
	var priv ed25519.PrivateKey
	var err error
	switch {
	case len(opts.TicketPrivateKey) == ed25519.PrivateKeySize:
		priv = make(ed25519.PrivateKey, ed25519.PrivateKeySize)
		copy(priv, opts.TicketPrivateKey)
		pub = priv.Public().(ed25519.PublicKey)
	case len(opts.MasterKey) >= 16:
		pub, priv, err = DeriveTicketKeypair(opts.MasterKey)
		if err != nil {
			return nil, err
		}
	default:
		pub, priv, err = GenerateTicketKeypair()
		if err != nil {
			return nil, err
		}
	}

	var tokenHash [32]byte
	hasToken := false
	if !opts.SignerdToken.IsEmpty() {
		raw := opts.SignerdToken.Bytes()
		tokenHash = sha256.Sum256(raw)
		secrets.ZeroBytes(raw)
		hasToken = true
	} else if opts.SignerdTokenHash != ([32]byte{}) {
		tokenHash = opts.SignerdTokenHash
		hasToken = true
	} else if opts.RequireBearerAuth {
		return nil, wrapWireError(ErrInvalidArgument, "SignerdToken or SignerdTokenHash is required when RequireBearerAuth is true", nil)
	}

	minter := opts.DevinfoTokenMinter
	if minter == nil && opts.TokenBroker != nil {
		minter = BrokerDevinfoMinter{
			Broker: opts.TokenBroker,
			Repo:   opts.DevinfoRepo,
		}
	}

	ttl := opts.TicketTTL
	if ttl <= 0 {
		ttl = DefaultTicketTTL
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &HubService{
		store:       opts.Store,
		audit:       opts.Audit,
		settingsReg: opts.Settings,
		minter:      minter,
		fetcher:     opts.RegistryFetcher,
		ticketPub:   pub,
		ticketPriv:  priv,
		tokenHash:   tokenHash,
		hasToken:    hasToken,
		ticketTTL:   ttl,
		alerts:      opts.Alerts,
		logger:      logger,
		now:         nowFn,
	}, nil
}

// TicketPublicKey returns the Ed25519 public key used to verify signing tickets.
func (s *HubService) TicketPublicKey() ed25519.PublicKey {
	out := make(ed25519.PublicKey, len(s.ticketPub))
	copy(out, s.ticketPub)
	return out
}

// context key for direct Go tests passing bearer auth without HTTP headers.
type ctxSignerdTokenKey struct{}

// WithSignerdBearerToken attaches a signerd bearer token onto ctx for direct Connect handler calls.
func WithSignerdBearerToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, ctxSignerdTokenKey{}, token)
}

func (s *HubService) verifyBearerToken(raw string) error {
	if !s.hasToken {
		return nil
	}
	tok := strings.TrimSpace(raw)
	if tok == "" {
		return ErrUnauthenticated
	}
	sum := sha256.Sum256([]byte(tok))
	if subtle.ConstantTimeCompare(sum[:], s.tokenHash[:]) != 1 {
		return ErrUnauthenticated
	}
	return nil
}

func extractBearerFromHeader(hdr string) string {
	hdr = strings.TrimSpace(hdr)
	if tok, ok := strings.CutPrefix(hdr, "Bearer "); ok {
		return strings.TrimSpace(tok)
	}
	if tok, ok := strings.CutPrefix(hdr, "bearer "); ok {
		return strings.TrimSpace(tok)
	}
	return ""
}

func (s *HubService) authenticateConnectCall(ctx context.Context) error {
	if !s.hasToken {
		return nil
	}
	if call, ok := connect.CallInfoForServerContext(ctx); ok {
		if tok := extractBearerFromHeader(call.RequestHeader().Get("Authorization")); tok != "" {
			return s.verifyBearerToken(tok)
		}
	}
	if tok, ok := ctx.Value(ctxSignerdTokenKey{}).(string); ok && tok != "" {
		return s.verifyBearerToken(tok)
	}
	return ErrUnauthenticated
}

// ---------- devinfo_pins ----------

// GetDevinfoPin loads the active devinfo pin for teamID (defaults to DefaultTeamID).
func (s *HubService) GetDevinfoPin(ctx context.Context, teamID string) (DevinfoPin, error) {
	if strings.TrimSpace(teamID) == "" {
		teamID = DefaultTeamID
	}
	var pin DevinfoPin
	var matchJSON sql.NullString
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT team_id, commit_sha, pinned_by, pinned_at, verify_job_id, match_commits
			   FROM devinfo_pins WHERE team_id = ?`,
			teamID,
		).Scan(&pin.TeamID, &pin.CommitSHA, &pin.PinnedBy, &pin.PinnedAt, &pin.VerifyJobID, &matchJSON)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return DevinfoPin{}, ErrDevinfoPinMissing
	}
	if err != nil {
		return DevinfoPin{}, fmt.Errorf("signer: query devinfo_pins: %w", err)
	}
	if matchJSON.Valid && strings.TrimSpace(matchJSON.String) != "" {
		var mc map[string]string
		if jErr := json.Unmarshal([]byte(matchJSON.String), &mc); jErr == nil {
			pin.MatchCommits = mc
		}
	}
	return pin, nil
}

// SetDevinfoPin inserts or updates `devinfo_pins` atomically with a `devinfo.pin_changed` audit row.
func (s *HubService) SetDevinfoPin(ctx context.Context, pin DevinfoPin) error {
	if strings.TrimSpace(pin.TeamID) == "" {
		pin.TeamID = DefaultTeamID
	}
	if err := ValidateCommitSHA(pin.CommitSHA); err != nil {
		return err
	}
	if strings.TrimSpace(pin.PinnedBy) == "" {
		pin.PinnedBy = "system"
	}
	if pin.PinnedAt == 0 {
		pin.PinnedAt = s.now().UTC().UnixMilli()
	}
	var matchJSON sql.NullString
	if len(pin.MatchCommits) > 0 {
		raw, err := json.Marshal(pin.MatchCommits)
		if err != nil {
			return fmt.Errorf("signer: encode match_commits: %w", err)
		}
		matchJSON = sql.NullString{String: string(raw), Valid: true}
	}

	return s.store.Tx(ctx, func(w *store.Writer) error {
		var oldCommit string
		_ = w.QueryRowContext(ctx, `SELECT commit_sha FROM devinfo_pins WHERE team_id = ?`, pin.TeamID).Scan(&oldCommit)

		_, err := w.ExecContext(ctx,
			`INSERT INTO devinfo_pins (team_id, commit_sha, pinned_by, pinned_at, verify_job_id, match_commits)
			 VALUES (?, ?, ?, ?, ?, ?)
			 ON CONFLICT(team_id) DO UPDATE SET
			   commit_sha = excluded.commit_sha,
			   pinned_by = excluded.pinned_by,
			   pinned_at = excluded.pinned_at,
			   verify_job_id = excluded.verify_job_id,
			   match_commits = excluded.match_commits`,
			pin.TeamID, pin.CommitSHA, pin.PinnedBy, pin.PinnedAt, pin.VerifyJobID, matchJSON,
		)
		if err != nil {
			return fmt.Errorf("signer: upsert devinfo_pins: %w", err)
		}
		if s.audit != nil {
			if _, aerr := s.audit.AppendTx(ctx, w, audit.Entry{
				Actor:  pin.PinnedBy,
				Action: AuditActionPinChanged,
				Target: pin.TeamID,
				Details: map[string]any{
					"old_commit":    oldCommit,
					"new_commit":    pin.CommitSHA,
					"verify_job_id": pin.VerifyJobID,
				},
				At: pin.PinnedAt,
			}); aerr != nil {
				return fmt.Errorf("signer: audit devinfo.pin_changed: %w", aerr)
			}
		}
		return nil
	})
}

// ---------- build_counters ----------

// NextBuildNumber atomically allocates the next monotonic build number for counterKey
// and records it on build_job.build_number (Master Plan Part 22.9). Numbers are never reused.
func (s *HubService) NextBuildNumber(ctx context.Context, counterKey, jobID string) (int64, error) {
	counterKey = strings.TrimSpace(counterKey)
	if counterKey == "" {
		return 0, wrapWireError(ErrInvalidArgument, "counter_key is required", nil)
	}
	nowMs := s.now().UTC().UnixMilli()
	var issued int64
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var cur int64
		err := w.QueryRowContext(ctx, `SELECT next_value FROM build_counters WHERE counter_key = ?`, counterKey).Scan(&cur)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			issued = 1
			_, err = w.ExecContext(ctx,
				`INSERT INTO build_counters (counter_key, next_value, updated_at) VALUES (?, ?, ?)`,
				counterKey, issued+1, nowMs,
			)
		case err != nil:
			return err
		default:
			issued = cur
			_, err = w.ExecContext(ctx,
				`UPDATE build_counters SET next_value = ?, updated_at = ? WHERE counter_key = ?`,
				issued+1, nowMs, counterKey,
			)
		}
		if err != nil {
			return err
		}
		if strings.TrimSpace(jobID) != "" {
			_, err = w.ExecContext(ctx, `UPDATE build_job SET build_number = ? WHERE id = ?`, issued, jobID)
			return err
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("signer: allocate build number for %s: %w", counterKey, err)
	}
	return issued, nil
}

// ---------- signing_tickets ----------

// IssueTicket mints a single-use Ed25519-signed signing ticket (`stk_<ulid>`) persisted in `signing_tickets`.
func (s *HubService) IssueTicket(ctx context.Context, in IssueTicketInput) (IssuedTicket, error) {
	if err := ValidateJobID(in.JobID); err != nil {
		return IssuedTicket{}, err
	}
	if !IsSigningJobKind(in.Kind) {
		return IssuedTicket{}, wrapWireError(ErrSigningNotAllowed, fmt.Sprintf("cannot issue signing ticket for non-signing kind %q", in.Kind), nil)
	}
	if err := ValidateCommitSHA(in.DevinfoCommit); err != nil {
		return IssuedTicket{}, err
	}
	for _, f := range in.Files {
		if err := ValidateDevinfoPath(f); err != nil {
			return IssuedTicket{}, err
		}
	}

	now := s.now().UTC()
	ttl := in.TTL
	if ttl <= 0 {
		ttl = s.ticketTTL
	}
	expires := now.Add(ttl)

	purpose := strings.TrimSpace(in.Purpose)
	if purpose == "" {
		purpose = in.Kind
	}

	claims := TicketClaims{
		ID:            NewTicketID(now),
		JobID:         in.JobID,
		AppKey:        strings.TrimSpace(in.AppKey),
		Kind:          strings.ToLower(strings.TrimSpace(in.Kind)),
		Platform:      strings.ToLower(strings.TrimSpace(in.Platform)),
		Purpose:       purpose,
		Files:         append([]string(nil), in.Files...),
		DevinfoCommit: in.DevinfoCommit,
		MatchCommit:   in.MatchCommit,
		NodeID:        in.NodeID,
		InitiatorID:   in.InitiatorID,
		IssuedAt:      now.UnixMilli(),
		ExpiresAt:     expires.UnixMilli(),
	}

	tok, err := SignTicketToken(claims, s.ticketPriv)
	if err != nil {
		return IssuedTicket{}, err
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT INTO signing_tickets (id, job_id, issued_at, expires_at, redeemed_at) VALUES (?, ?, ?, ?, NULL)`,
			claims.ID, claims.JobID, claims.IssuedAt, claims.ExpiresAt,
		)
		return err
	})
	if err != nil {
		return IssuedTicket{}, fmt.Errorf("signer: persist signing ticket: %w", err)
	}

	return IssuedTicket{
		Claims: claims,
		Token:  tok,
	}, nil
}

// RedeemTicket cryptographically verifies token and atomically redeems it once in `signing_tickets`.
// Expired, forged, unknown, job-mismatched, or already-redeemed tickets are refused with
// ErrSigningTicketInvalid and audited (without ever recording the ticket token itself).
func (s *HubService) RedeemTicket(ctx context.Context, token string, expectedJobID string) (TicketClaims, error) {
	now := s.now().UTC()
	claims, failReason, err := VerifyTicketToken(token, s.ticketPub, now)
	if err != nil {
		s.recordTicketRejection(ctx, claims.ID, expectedJobID, failReason)
		return TicketClaims{}, err
	}
	if expectedJobID != "" && claims.JobID != expectedJobID {
		s.recordTicketRejection(ctx, claims.ID, expectedJobID, "job_mismatch")
		return TicketClaims{}, wrapWireError(ErrSigningTicketInvalid, "signing ticket does not match requested job", nil)
	}

	nowMs := now.UnixMilli()
	var rejectReason string
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		res, execErr := w.ExecContext(ctx,
			`UPDATE signing_tickets
			    SET redeemed_at = ?
			  WHERE id = ? AND job_id = ? AND redeemed_at IS NULL AND expires_at >= ?`,
			nowMs, claims.ID, claims.JobID, nowMs,
		)
		if execErr != nil {
			return execErr
		}
		affected, _ := res.RowsAffected()
		if affected == 1 {
			return nil
		}

		// Inspect why the atomic redemption failed so audit logs record the exact safe reason.
		var expiresAt int64
		var redeemedAt sql.NullInt64
		qErr := w.QueryRowContext(ctx,
			`SELECT expires_at, redeemed_at FROM signing_tickets WHERE id = ?`,
			claims.ID,
		).Scan(&expiresAt, &redeemedAt)
		switch {
		case errors.Is(qErr, sql.ErrNoRows):
			rejectReason = "unknown"
		case qErr != nil:
			return qErr
		case redeemedAt.Valid:
			rejectReason = "reused"
		case nowMs > expiresAt:
			rejectReason = "expired"
		default:
			rejectReason = "invalid"
		}
		return ErrSigningTicketInvalid
	})
	if err != nil {
		if errors.Is(err, ErrSigningTicketInvalid) {
			s.recordTicketRejection(ctx, claims.ID, claims.JobID, rejectReason)
			return TicketClaims{}, wrapWireError(ErrSigningTicketInvalid, fmt.Sprintf("signing ticket rejected (%s)", rejectReason), nil)
		}
		return TicketClaims{}, fmt.Errorf("signer: redeem signing ticket: %w", err)
	}
	return claims, nil
}

func (s *HubService) recordTicketRejection(ctx context.Context, ticketID, jobID, reason string) {
	if s.audit != nil {
		_, _ = s.audit.Append(ctx, audit.Entry{
			Actor:  "guildsign",
			Action: AuditActionTicketRejected,
			Target: jobID,
			Details: map[string]any{
				"ticket_id": ticketID,
				"job_id":    jobID,
				"reason":    reason,
			},
			At: s.now().UTC().UnixMilli(),
		})
	}
	if s.alerts != nil && (reason == "forged" || reason == "reused") {
		_ = s.alerts.RaiseAlert(ctx, AlertEvent{
			Kind:       AlertKindTicketInvalid,
			Severity:   "critical",
			Source:     "signer",
			SubjectRef: jobID,
			TitleKey:   "alert.signing.ticketInvalid",
			Params: map[string]any{
				"job_id": jobID,
				"reason": reason,
			},
			DedupeKey: "signing_ticket_invalid:" + jobID + ":" + reason,
		})
	}
}

// ---------- InternalSignerService.GetSigningJob ----------

type storedJobSigning struct {
	AppKey        string   `json:"app_key,omitempty"`
	Platform      string   `json:"platform,omitempty"`
	Channel       string   `json:"channel,omitempty"`
	Method        string   `json:"method,omitempty"`
	DevinfoCommit string   `json:"devinfo_commit,omitempty"`
	Label         string   `json:"label,omitempty"`
	Files         []string `json:"files,omitempty"`
}

// GetSigningJob implements guildhall.v1.InternalSignerService/GetSigningJob (R4, R9, Dev Plan §21.2).
// Answers ONLY for a signing job actively running in the hub slot or on a trusted signing node.
func (s *HubService) GetSigningJob(ctx context.Context, req *v1.GetSigningJobRequest) (*v1.GetSigningJobResponse, error) {
	if err := s.authenticateConnectCall(ctx); err != nil {
		return nil, ToConnectError(err)
	}
	spec, err := s.GetSigningJobSpec(ctx, req.GetJobId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	return spec.ToProto(), nil
}

// GetSigningJobSpec performs full server-side validation for one signing job and returns its
// pinned commit, exact file allowlist, build number, and Windows signing provider.
func (s *HubService) GetSigningJobSpec(ctx context.Context, jobID string) (SigningJobSpec, error) {
	if err := ValidateJobID(jobID); err != nil {
		return SigningJobSpec{}, err
	}

	var (
		kind          string
		projectID     sql.NullString
		initiatorID   sql.NullString
		state         string
		srcCommit     sql.NullString
		route         sql.NullString
		nodeID        sql.NullString
		needsSigning  int
		signingJSON   sql.NullString
		jobDevinfoSHA sql.NullString
		buildNumber   sql.NullInt64
	)

	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT kind, project_id, initiator_id, state, src_commit, route, node_id,
			        needs_signing, signing, devinfo_commit, build_number
			   FROM build_job
			  WHERE id = ?`,
			jobID,
		).Scan(&kind, &projectID, &initiatorID, &state, &srcCommit, &route, &nodeID,
			&needsSigning, &signingJSON, &jobDevinfoSHA, &buildNumber)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return SigningJobSpec{}, wrapWireError(ErrNotFound, fmt.Sprintf("build job %q not found", jobID), nil)
	}
	if err != nil {
		return SigningJobSpec{}, fmt.Errorf("signer: query build_job %s: %w", jobID, err)
	}

	// 1. Must be a signing job kind.
	normKind := strings.ToLower(strings.TrimSpace(kind))
	if !IsSigningJobKind(normKind) {
		return SigningJobSpec{}, wrapWireError(ErrSigningNotAllowed, fmt.Sprintf("job %s kind %q is not a signing job", jobID, kind), nil)
	}
	if normKind == "package" && needsSigning == 0 {
		return SigningJobSpec{}, wrapWireError(ErrSigningNotAllowed, fmt.Sprintf("package job %s does not have needs_signing enabled", jobID), nil)
	}

	// 2. Must be actively running in the hub slot or assigned active slot (Preparing / Running).
	if state != "Running" && state != "Preparing" {
		return SigningJobSpec{}, wrapWireError(ErrSigningNotAllowed, fmt.Sprintf("job %s is in state %q (must be Preparing or Running)", jobID, state), nil)
	}

	// 3. Target execution slot verification (R4, R9).
	routeVal := strings.TrimSpace(route.String)
	nodeVal := strings.TrimSpace(nodeID.String)
	if nodeVal == "" && strings.HasPrefix(routeVal, "node:") {
		nodeVal = strings.TrimPrefix(routeVal, "node:")
	}
	if strings.HasPrefix(routeVal, "cloud:") {
		return SigningJobSpec{}, wrapWireError(ErrSigningNotAllowedHere, "signing jobs never execute on cloud runners", nil)
	}
	if nodeVal != "" {
		// R9: upload jobs never run on a node.
		if normKind == "upload" {
			return SigningJobSpec{}, wrapWireError(ErrSigningNotAllowedHere, "upload jobs may only run on the hub", nil)
		}
		if err := s.verifyTrustedSigningNode(ctx, nodeVal); err != nil {
			return SigningJobSpec{}, err
		}
	} else if routeVal != "" && routeVal != "hub" {
		return SigningJobSpec{}, wrapWireError(ErrSigningNotAllowedHere, fmt.Sprintf("route %q is not an active hub or trusted node slot", routeVal), nil)
	}

	// 4. Resolve pinned devinfo commit from `devinfo_pins`.
	pin, err := s.GetDevinfoPin(ctx, DefaultTeamID)
	if err != nil {
		return SigningJobSpec{}, err
	}
	devinfoCommit := strings.TrimSpace(jobDevinfoSHA.String)
	if devinfoCommit == "" {
		devinfoCommit = pin.CommitSHA
	}

	// 5. Read Windows signing provider via settings.Get[string] (Dev Plan §1 package boundary).
	winProvider := devinfo.WindowsProviderNone
	if s.settingsReg != nil {
		if v, serr := settings.Get[string](ctx, s.settingsReg, settings.KeyWindowsSigningProvider); serr == nil && strings.TrimSpace(v) != "" {
			winProvider = strings.TrimSpace(v)
		}
	}

	// 6. Parse job signing JSON metadata.
	var meta storedJobSigning
	if signingJSON.Valid && strings.TrimSpace(signingJSON.String) != "" {
		if jErr := json.Unmarshal([]byte(signingJSON.String), &meta); jErr != nil {
			return SigningJobSpec{}, fmt.Errorf("signer: parse build_job.signing json: %w", jErr)
		}
	}

	// 7. Compute exact file allowlist from pinned registry (preferred) or validated metadata.
	var files []string
	if s.fetcher != nil && meta.AppKey != "" {
		readTok, err := s.MintDevinfoReadToken(ctx, "guildsign")
		if err != nil {
			return SigningJobSpec{}, err
		}
		defer readTok.Zero()

		snap, err := s.fetcher.FetchCommit(ctx, devinfoCommit, readTok)
		if err != nil {
			return SigningJobSpec{}, err
		}
		appReg, err := LoadAppRegistry(snap, meta.AppKey)
		if err != nil {
			return SigningJobSpec{}, err
		}
		teamReg, err := LoadTeamRegistry(snap)
		if err != nil {
			return SigningJobSpec{}, err
		}
		files, err = DeriveAllowlist(AllowlistInput{
			App:             appReg,
			Team:            teamReg,
			Kind:            normKind,
			Platform:        meta.Platform,
			ExportMethod:    meta.Method,
			WindowsProvider: winProvider,
			FileExists:      snap.Exists,
		})
		if err != nil {
			return SigningJobSpec{}, err
		}
	} else if len(meta.Files) > 0 {
		for _, f := range meta.Files {
			if err := ValidateDevinfoPath(f); err != nil {
				return SigningJobSpec{}, err
			}
			files = append(files, f)
		}
	}

	return SigningJobSpec{
		JobID:           jobID,
		AppKey:          meta.AppKey,
		Kind:            normKind,
		Platform:        meta.Platform,
		CommitSHA:       srcCommit.String,
		RepoID:          projectID.String,
		DevinfoCommit:   devinfoCommit,
		ExportMethod:    meta.Method,
		Files:           files,
		BuildNumber:     buildNumber.Int64,
		NodeID:          nodeVal,
		WindowsProvider: winProvider,
		InitiatorID:     initiatorID.String,
		Purpose:         normKind,
	}, nil
}

func (s *HubService) verifyTrustedSigningNode(ctx context.Context, nodeID string) error {
	var trusted int
	var nodeState string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT trusted_signing, state FROM build_nodes WHERE id = ?`,
			nodeID,
		).Scan(&trusted, &nodeState)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return wrapWireError(ErrSigningNodeNotTrusted, fmt.Sprintf("build node %q is unknown", nodeID), nil)
	}
	if err != nil {
		return fmt.Errorf("signer: query build_nodes %s: %w", nodeID, err)
	}
	if trusted != 1 {
		return wrapWireError(ErrSigningNodeNotTrusted, fmt.Sprintf("build node %q is not marked trusted_signing", nodeID), nil)
	}
	if nodeState != "online" && nodeState != "busy" {
		return wrapWireError(ErrSigningNodeNotTrusted, fmt.Sprintf("trusted signing node %q is not online (state=%s)", nodeID, nodeState), nil)
	}
	return nil
}

// MintDevinfoReadToken mints a narrowed `contents: read` token for `guild-devinfo` (R10).
func (s *HubService) MintDevinfoReadToken(ctx context.Context, actor string) (secrets.Secret, error) {
	if s.minter == nil {
		return secrets.Secret{}, nil
	}
	return s.minter.MintDevinfoReadToken(ctx, actor)
}

// ---------- signing_session lifecycle ----------

// OpenSession inserts or resets a signing_session row in state `open`.
func (s *HubService) OpenSession(ctx context.Context, jobID, nodeID string) (SigningSession, error) {
	if err := ValidateJobID(jobID); err != nil {
		return SigningSession{}, err
	}
	nowMs := s.now().UTC().UnixMilli()
	var nullableNode sql.NullString
	if strings.TrimSpace(nodeID) != "" {
		nullableNode = sql.NullString{String: strings.TrimSpace(nodeID), Valid: true}
	}
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT INTO signing_session (job_id, node_id, state, opened_at, closed_at)
			 VALUES (?, ?, ?, ?, NULL)
			 ON CONFLICT(job_id) DO UPDATE SET
			   node_id = excluded.node_id,
			   state = excluded.state,
			   opened_at = excluded.opened_at,
			   closed_at = NULL`,
			jobID, nullableNode, SessionStateOpen, nowMs,
		)
		return err
	})
	if err != nil {
		return SigningSession{}, fmt.Errorf("signer: open signing_session %s: %w", jobID, err)
	}
	return SigningSession{
		JobID:    jobID,
		NodeID:   strings.TrimSpace(nodeID),
		State:    SessionStateOpen,
		OpenedAt: nowMs,
	}, nil
}

// MarkSessionReady transitions a signing_session row from `open` to `ready`.
func (s *HubService) MarkSessionReady(ctx context.Context, jobID string) error {
	if err := ValidateJobID(jobID); err != nil {
		return err
	}
	return s.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx,
			`UPDATE signing_session SET state = ? WHERE job_id = ? AND state = ?`,
			SessionStateReady, jobID, SessionStateOpen,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return wrapWireError(ErrNotFound, fmt.Sprintf("open signing session %q not found", jobID), nil)
		}
		return nil
	})
}

// CloseSessionInput describes closing a signing_session (`cleaned` or `cleanup_incomplete`).
type CloseSessionInput struct {
	JobID        string   `json:"job_id"`
	State        string   `json:"state"` // cleaned | cleanup_incomplete
	InitiatorID  string   `json:"initiator_id,omitempty"`
	CommitSHA    string   `json:"commit_sha,omitempty"`
	Purpose      string   `json:"purpose,omitempty"`
	ItemsRemoved []string `json:"items_removed,omitempty"`
	ErrorDetail  string   `json:"error_detail,omitempty"`
	Recovered    bool     `json:"recovered,omitempty"`
}

// CloseSession transitions `signing_session` to `cleaned` or `cleanup_incomplete`, inserts a
// `signing_events` row and hash-chained `signing.cleanup` (or `signing.cleanup_recovered`) audit
// record in one SQLite transaction, and raises `signing_cleanup_failed` alert on failure.
func (s *HubService) CloseSession(ctx context.Context, in CloseSessionInput) error {
	if err := ValidateJobID(in.JobID); err != nil {
		return err
	}
	if in.State != SessionStateCleaned && in.State != SessionStateCleanupIncomplete {
		return wrapWireError(ErrInvalidArgument, fmt.Sprintf("invalid close session state %q", in.State), nil)
	}

	now := s.now().UTC()
	nowMs := now.UnixMilli()
	initiator := strings.TrimSpace(in.InitiatorID)
	if initiator == "" {
		initiator = "guildsign"
	}
	purpose := strings.TrimSpace(in.Purpose)
	if purpose == "" {
		purpose = "cleanup"
	}
	result := "ok"
	if in.State == SessionStateCleanupIncomplete {
		result = SessionStateCleanupIncomplete
	}
	action := AuditActionCleanup
	if in.Recovered {
		action = AuditActionCleanupRecovered
	}
	items := in.ItemsRemoved
	if items == nil {
		items = []string{}
	}
	itemsJSON, err := json.Marshal(items)
	if err != nil {
		return fmt.Errorf("signer: encode cleanup items: %w", err)
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		_, uErr := w.ExecContext(ctx,
			`INSERT INTO signing_session (job_id, node_id, state, opened_at, closed_at)
			 VALUES (?, NULL, ?, ?, ?)
			 ON CONFLICT(job_id) DO UPDATE SET
			   state = excluded.state,
			   closed_at = excluded.closed_at`,
			in.JobID, in.State, nowMs, nowMs,
		)
		if uErr != nil {
			return fmt.Errorf("signer: update signing_session %s: %w", in.JobID, uErr)
		}

		evID := NewEventID(now)
		_, eErr := w.ExecContext(ctx,
			`INSERT INTO signing_events (id, job_id, initiator_id, commit_sha, files_json, purpose, result, at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			evID, in.JobID, initiator, in.CommitSHA, string(itemsJSON), purpose, result, nowMs,
		)
		if eErr != nil {
			return fmt.Errorf("signer: insert cleanup signing_events: %w", eErr)
		}

		if s.audit != nil {
			details := map[string]any{
				"job_id":        in.JobID,
				"items_removed": items,
				"result":        result,
			}
			if in.ErrorDetail != "" {
				details["error"] = in.ErrorDetail
			}
			if _, aErr := s.audit.AppendTx(ctx, w, audit.Entry{
				Actor:   "guildsign",
				Action:  action,
				Target:  in.JobID,
				Details: details,
				At:      nowMs,
			}); aErr != nil {
				return fmt.Errorf("signer: append %s audit: %w", action, aErr)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	if in.State == SessionStateCleanupIncomplete && s.alerts != nil {
		_ = s.alerts.RaiseAlert(ctx, AlertEvent{
			Kind:       AlertKindCleanupFailed,
			Severity:   "critical",
			Source:     "signer",
			SubjectRef: in.JobID,
			TitleKey:   "alert.signing.cleanupFailed",
			Params: map[string]any{
				"job_id": in.JobID,
				"error":  in.ErrorDetail,
			},
			DedupeKey: "signing_cleanup_failed:" + in.JobID,
		})
	}
	return nil
}

// GetSession reads a signing_session row by jobID.
func (s *HubService) GetSession(ctx context.Context, jobID string) (SigningSession, error) {
	var sess SigningSession
	var nodeID sql.NullString
	var closedAt sql.NullInt64
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT job_id, node_id, state, opened_at, closed_at FROM signing_session WHERE job_id = ?`,
			jobID,
		).Scan(&sess.JobID, &nodeID, &sess.State, &sess.OpenedAt, &closedAt)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return SigningSession{}, ErrNotFound
	}
	if err != nil {
		return SigningSession{}, fmt.Errorf("signer: query signing_session %s: %w", jobID, err)
	}
	sess.NodeID = nodeID.String
	if closedAt.Valid {
		v := closedAt.Int64
		sess.ClosedAt = &v
	}
	return sess, nil
}

// ListInterruptedSessions returns every signing_session not in `cleaned` state
// (i.e. `open`, `ready`, or `cleanup_incomplete`), ordered by opened_at ascending.
func (s *HubService) ListInterruptedSessions(ctx context.Context) ([]SigningSession, error) {
	var out []SigningSession
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx,
			`SELECT job_id, node_id, state, opened_at, closed_at
			   FROM signing_session
			  WHERE state IN (?, ?, ?)
			  ORDER BY opened_at ASC, job_id ASC`,
			SessionStateOpen, SessionStateReady, SessionStateCleanupIncomplete,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var sess SigningSession
			var nodeID sql.NullString
			var closedAt sql.NullInt64
			if err := rows.Scan(&sess.JobID, &nodeID, &sess.State, &sess.OpenedAt, &closedAt); err != nil {
				return err
			}
			sess.NodeID = nodeID.String
			if closedAt.Valid {
				v := closedAt.Int64
				sess.ClosedAt = &v
			}
			out = append(out, sess)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("signer: list interrupted signing sessions: %w", err)
	}
	return out, nil
}

// ---------- signing_events & hash-chained audit ----------

// RecordEventInput records one signing.decrypt (or signing.cleanup) event and audit row.
// Files MUST contain relative devinfo paths ONLY — never decrypted secret values.
type RecordEventInput struct {
	JobID       string   `json:"job_id"`
	InitiatorID string   `json:"initiator_id"`
	CommitSHA   string   `json:"commit_sha"`
	MatchCommit string   `json:"match_commit,omitempty"`
	Files       []string `json:"files"`
	Purpose     string   `json:"purpose"`
	Result      string   `json:"result"`
	Action      string   `json:"action,omitempty"` // default signing.decrypt
}

// RecordSigningEvent atomically persists a `signing_events` row and a hash-chained `audit` row
// listing file paths ONLY (Master Plan Part 22.13, Dev Plan §21.12).
func (s *HubService) RecordSigningEvent(ctx context.Context, in RecordEventInput) (SigningEvent, error) {
	if err := ValidateJobID(in.JobID); err != nil {
		return SigningEvent{}, err
	}
	action := strings.TrimSpace(in.Action)
	if action == "" {
		action = AuditActionDecrypt
	}
	// Strictly validate that signing.decrypt only ever records clean devinfo secret file paths.
	if action == AuditActionDecrypt {
		for _, f := range in.Files {
			if err := ValidateDevinfoPath(f); err != nil {
				return SigningEvent{}, err
			}
		}
	}

	now := s.now().UTC()
	nowMs := now.UnixMilli()
	initiator := strings.TrimSpace(in.InitiatorID)
	if initiator == "" {
		initiator = "guildsign"
	}
	purpose := strings.TrimSpace(in.Purpose)
	if purpose == "" {
		purpose = "package"
	}
	result := strings.TrimSpace(in.Result)
	if result == "" {
		result = "ok"
	}
	files := append([]string(nil), in.Files...)
	if files == nil {
		files = []string{}
	}
	filesJSON, err := json.Marshal(files)
	if err != nil {
		return SigningEvent{}, fmt.Errorf("signer: encode signing event files: %w", err)
	}

	ev := SigningEvent{
		ID:          NewEventID(now),
		JobID:       in.JobID,
		InitiatorID: initiator,
		CommitSHA:   in.CommitSHA,
		Files:       files,
		Purpose:     purpose,
		Result:      result,
		At:          nowMs,
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT INTO signing_events (id, job_id, initiator_id, commit_sha, files_json, purpose, result, at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			ev.ID, ev.JobID, ev.InitiatorID, ev.CommitSHA, string(filesJSON), ev.Purpose, ev.Result, ev.At,
		)
		if err != nil {
			return fmt.Errorf("signer: insert signing_events: %w", err)
		}
		if s.audit != nil {
			details := map[string]any{
				"job_id":         ev.JobID,
				"initiator":      ev.InitiatorID,
				"devinfo_commit": ev.CommitSHA,
				"files":          ev.Files,
				"purpose":        ev.Purpose,
				"result":         ev.Result,
			}
			if in.MatchCommit != "" {
				details["match_commit"] = in.MatchCommit
			}
			if _, aerr := s.audit.AppendTx(ctx, w, audit.Entry{
				Actor:      "guildsign",
				OnBehalfOf: ev.InitiatorID,
				Action:     action,
				Target:     ev.JobID,
				Details:    details,
				At:         ev.At,
			}); aerr != nil {
				return fmt.Errorf("signer: append %s audit: %w", action, aerr)
			}
		}
		return nil
	})
	if err != nil {
		return SigningEvent{}, err
	}
	return ev, nil
}

// ListSigningEvents returns the most recent signing_events rows (up to limit, default 50).
func (s *HubService) ListSigningEvents(ctx context.Context, limit int) ([]SigningEvent, error) {
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	var out []SigningEvent
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx,
			`SELECT id, job_id, initiator_id, commit_sha, files_json, purpose, result, at
			   FROM signing_events
			  ORDER BY at DESC, id DESC
			  LIMIT ?`,
			limit,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var ev SigningEvent
			var filesRaw string
			if err := rows.Scan(&ev.ID, &ev.JobID, &ev.InitiatorID, &ev.CommitSHA, &filesRaw, &ev.Purpose, &ev.Result, &ev.At); err != nil {
				return err
			}
			_ = json.Unmarshal([]byte(filesRaw), &ev.Files)
			out = append(out, ev)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("signer: list signing_events: %w", err)
	}
	return out, nil
}

// ---------- Internal HTTP + Connect Handler ----------

// InternalHTTPHandler mounts Connect `InternalSignerService` AND internal signer JSON endpoints
// on loopback (`127.0.0.1:8480`) or a hub internal Unix socket, bearer-authenticated as `guildsign`.
func (s *HubService) InternalHTTPHandler() http.Handler {
	mux := http.NewServeMux()

	connectSrv := connect.NewServer()
	guildhallv1connect.RegisterInternalSignerServiceHandler(connectSrv, s)
	connecthttp.Mount(mux, connectSrv)

	mux.HandleFunc("POST /internal/signer/v1/tickets/redeem", s.withSignerdAuth(s.handleRedeemTicket))
	mux.HandleFunc("POST /internal/signer/v1/devinfo-token", s.withSignerdAuth(s.handleDevinfoToken))
	mux.HandleFunc("GET /internal/signer/v1/pin", s.withSignerdAuth(s.handleGetPin))
	mux.HandleFunc("POST /internal/signer/v1/sessions/open", s.withSignerdAuth(s.handleOpenSession))
	mux.HandleFunc("POST /internal/signer/v1/sessions/ready", s.withSignerdAuth(s.handleReadySession))
	mux.HandleFunc("POST /internal/signer/v1/sessions/close", s.withSignerdAuth(s.handleCloseSession))
	mux.HandleFunc("GET /internal/signer/v1/sessions/interrupted", s.withSignerdAuth(s.handleInterruptedSessions))
	mux.HandleFunc("POST /internal/signer/v1/events", s.withSignerdAuth(s.handleRecordEvent))
	return mux
}

func (s *HubService) withSignerdAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := s.verifyBearerToken(extractBearerFromHeader(r.Header.Get("Authorization"))); err != nil {
			writeSignerHTTPError(w, err)
			return
		}
		next(w, r)
	}
}

func (s *HubService) handleRedeemTicket(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
		JobID string `json:"job_id"`
	}
	if err := decodeLimitedJSON(r, 1<<20, &req); err != nil {
		writeSignerHTTPError(w, err)
		return
	}
	claims, err := s.RedeemTicket(r.Context(), req.Token, req.JobID)
	if err != nil {
		writeSignerHTTPError(w, err)
		return
	}
	writeSignerJSON(w, http.StatusOK, claims)
}

func (s *HubService) handleDevinfoToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Actor string `json:"actor"`
	}
	if err := decodeLimitedJSON(r, 64*1024, &req); err != nil {
		writeSignerHTTPError(w, err)
		return
	}
	tok, err := s.MintDevinfoReadToken(r.Context(), req.Actor)
	if err != nil {
		writeSignerHTTPError(w, err)
		return
	}
	defer tok.Zero()
	// Token crosses loopback / Unix socket only to guild-signer for one pinned read fetch.
	w.Header().Set("Cache-Control", "no-store")
	writeSignerJSON(w, http.StatusOK, map[string]string{"token": tok.Value()})
}

func (s *HubService) handleGetPin(w http.ResponseWriter, r *http.Request) {
	teamID := r.URL.Query().Get("team_id")
	pin, err := s.GetDevinfoPin(r.Context(), teamID)
	if err != nil {
		writeSignerHTTPError(w, err)
		return
	}
	writeSignerJSON(w, http.StatusOK, pin)
}

func (s *HubService) handleOpenSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		JobID  string `json:"job_id"`
		NodeID string `json:"node_id"`
	}
	if err := decodeLimitedJSON(r, 64*1024, &req); err != nil {
		writeSignerHTTPError(w, err)
		return
	}
	sess, err := s.OpenSession(r.Context(), req.JobID, req.NodeID)
	if err != nil {
		writeSignerHTTPError(w, err)
		return
	}
	writeSignerJSON(w, http.StatusOK, sess)
}

func (s *HubService) handleReadySession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		JobID string `json:"job_id"`
	}
	if err := decodeLimitedJSON(r, 64*1024, &req); err != nil {
		writeSignerHTTPError(w, err)
		return
	}
	if err := s.MarkSessionReady(r.Context(), req.JobID); err != nil {
		writeSignerHTTPError(w, err)
		return
	}
	writeSignerJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *HubService) handleCloseSession(w http.ResponseWriter, r *http.Request) {
	var req CloseSessionInput
	if err := decodeLimitedJSON(r, 256*1024, &req); err != nil {
		writeSignerHTTPError(w, err)
		return
	}
	if err := s.CloseSession(r.Context(), req); err != nil {
		writeSignerHTTPError(w, err)
		return
	}
	writeSignerJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *HubService) handleInterruptedSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.ListInterruptedSessions(r.Context())
	if err != nil {
		writeSignerHTTPError(w, err)
		return
	}
	writeSignerJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

func (s *HubService) handleRecordEvent(w http.ResponseWriter, r *http.Request) {
	var req RecordEventInput
	if err := decodeLimitedJSON(r, 256*1024, &req); err != nil {
		writeSignerHTTPError(w, err)
		return
	}
	ev, err := s.RecordSigningEvent(r.Context(), req)
	if err != nil {
		writeSignerHTTPError(w, err)
		return
	}
	writeSignerJSON(w, http.StatusOK, ev)
}

func decodeLimitedJSON(r *http.Request, maxBytes int64, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBytes))
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return wrapWireError(ErrInvalidArgument, "invalid JSON request body", err)
	}
	return nil
}

func writeSignerJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeSignerHTTPError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	reason := "internal"
	msg := "internal signer error"
	var we *WireError
	if errors.As(err, &we) {
		reason = we.Reason
		msg = we.Message
		switch we.Code {
		case connect.CodeInvalidArgument:
			status = http.StatusBadRequest
		case connect.CodeUnauthenticated:
			status = http.StatusUnauthorized
		case connect.CodePermissionDenied:
			status = http.StatusForbidden
		case connect.CodeNotFound:
			status = http.StatusNotFound
		case connect.CodeFailedPrecondition:
			status = http.StatusPreconditionFailed
		case connect.CodeUnavailable:
			status = http.StatusServiceUnavailable
		}
	}
	writeSignerJSON(w, status, map[string]string{
		"reason":  reason,
		"message": msg,
	})
}
