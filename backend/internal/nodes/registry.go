package nodes

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	connect "connectrpc.com/connect/v2"
	"github.com/oklog/ulid/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

// Compile-time conformance check: Manager implements buildq.NodeDirectory cleanly.
var _ buildq.NodeDirectory = (*Manager)(nil)

// Manager owns the build-node registry, dedicated Hub Node CA, TLS 1.3 / mTLS listener,
// live node channel sessions, single-slot remote job dispatch, and heartbeat/alert evaluation.
type Manager struct {
	cfg              Config
	store            *store.Store
	secrets          SecretStore
	blobs            BlobStore
	audit            AuditSink
	txAudit          TxAuditSink
	alerts           AlertRaiser
	jobs             JobCallbacks
	pinnedJobCounter PinnedJobCounter
	repos            RepoResolver
	roles            RoleChecker
	peerChecker      PeerChecker
	logger           *slog.Logger
	now              func() time.Time

	ca        *HubCA
	bundleDir string

	mu                 sync.Mutex
	sessions           map[string]*nodeSession // nodeID -> live WebSocket session
	rawConns           map[string]map[net.Conn]struct{}
	activeJobs         map[string]*activeNodeJob // jobID -> active dispatched job
	nodeRunningJob     map[string]string         // nodeID -> running/in-grace jobID
	interruptedJobs    map[string]*activeNodeJob // jobID -> interrupted job (for late result capture)
	revokedCerts       map[string]struct{}       // certSHA256 -> revoked cache
	consumedTokens     map[string]int64          // tokenHash -> consumed at ms (for 409 token_used)
	enrollFailures     map[string]*enrollFailRec // remoteIP -> rate-limit state
	offlineAlerts      map[string]int64          // nodeID -> last alert raised ms
	offlineAlertSev    map[string]string         // nodeID -> last offline alert severity
	healthAlerts       map[string]int64          // dedupeKey -> last health alert raised ms
	healthAlertSev     map[string]string         // dedupeKey -> last health alert severity
	requiredToolchains map[string][]string       // os -> required capability tokens (WP-190)

	srvMu      sync.Mutex
	listener   net.Listener
	httpServer *http.Server
	boundAddr  string
	bgCancel   context.CancelFunc
	bgWG       sync.WaitGroup
	closed     bool
}

type enrollFailRec struct {
	timestamps   []int64
	blockedUntil int64
}

// New initializes a build-node Manager, validates the listen address, loads or creates the
// Hub Node CA encrypted via deps.Secrets, and hydrates the revoked certificate cache from SQLite.
func New(ctx context.Context, cfg Config, deps Deps) (*Manager, error) {
	if deps.Store == nil {
		return nil, errors.New("nodes: store is required")
	}
	if deps.Secrets == nil {
		return nil, errors.New("nodes: secret store is required")
	}
	cfg = cfg.withDefaults()
	if err := validateListenAddr(cfg.ListenAddr, cfg.AllowTailnetBind); err != nil {
		return nil, err
	}

	now := deps.Now
	if now == nil {
		now = time.Now
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	aud := deps.Audit
	if aud == nil {
		aud = nopAuditSink{}
	}
	var txAud TxAuditSink
	if ta, ok := aud.(TxAuditSink); ok {
		txAud = ta
	}
	alerts := deps.Alerts
	if alerts == nil {
		alerts = nopAlertRaiser{}
	}
	jobs := deps.Jobs
	if jobs == nil {
		jobs = JobCallbackFuncs{}
	}

	ca, err := LoadOrInitCA(ctx, deps.Secrets, cfg, now)
	if err != nil {
		return nil, err
	}

	bundleDir := strings.TrimSpace(cfg.BundleDir)
	if bundleDir == "" {
		bundleDir = filepath.Join(filepath.Dir(deps.Store.Path()), "node-bundles")
	}
	if err := os.MkdirAll(bundleDir, 0o750); err != nil {
		return nil, fmt.Errorf("nodes: create bundle dir %s: %w", bundleDir, err)
	}

	reqToolchains := cloneRequiredToolchains(cfg.RequiredToolchains)
	if len(reqToolchains) == 0 && strings.TrimSpace(cfg.ToolchainLockPath) != "" {
		if loaded, lerr := loadRequiredToolchainsFromLockfile(cfg.ToolchainLockPath); lerr == nil {
			reqToolchains = loaded
		} else {
			logger.Warn("nodes: load toolchain lockfile failed", "path", cfg.ToolchainLockPath, "err", lerr)
		}
	}

	m := &Manager{
		cfg:                cfg,
		store:              deps.Store,
		secrets:            deps.Secrets,
		blobs:              deps.Blobs,
		audit:              aud,
		txAudit:            txAud,
		alerts:             alerts,
		jobs:               jobs,
		pinnedJobCounter:   deps.PinnedJobCounter,
		repos:              deps.Repos,
		roles:              deps.Roles,
		peerChecker:        deps.PeerChecker,
		logger:             logger,
		now:                now,
		ca:                 ca,
		bundleDir:          bundleDir,
		sessions:           make(map[string]*nodeSession),
		rawConns:           make(map[string]map[net.Conn]struct{}),
		activeJobs:         make(map[string]*activeNodeJob),
		nodeRunningJob:     make(map[string]string),
		interruptedJobs:    make(map[string]*activeNodeJob),
		revokedCerts:       make(map[string]struct{}),
		consumedTokens:     make(map[string]int64),
		enrollFailures:     make(map[string]*enrollFailRec),
		offlineAlerts:      make(map[string]int64),
		offlineAlertSev:    make(map[string]string),
		healthAlerts:       make(map[string]int64),
		healthAlertSev:     make(map[string]string),
		requiredToolchains: reqToolchains,
	}

	if err := m.loadRevokedCache(ctx); err != nil {
		return nil, err
	}
	return m, nil
}

// CA returns the Hub Node CA used by this Manager.
func (m *Manager) CA() *HubCA { return m.ca }

// HubPin returns the canonical hub CA SPKI SHA-256 pin (`sha256:<hex>`).
func (m *Manager) HubPin() string { return "sha256:" + m.ca.CASPKISHA256() }

// Addr returns the bound listener address (e.g. "127.0.0.1:8483" or ephemeral port in tests),
// or the configured ListenAddr if Start has not been called yet.
func (m *Manager) Addr() string {
	m.srvMu.Lock()
	defer m.srvMu.Unlock()
	if m.boundAddr != "" {
		return m.boundAddr
	}
	return m.cfg.ListenAddr
}

// BaseURL returns "https://<Addr>" for reaching the node channel listener.
func (m *Manager) BaseURL() string {
	return "https://" + m.Addr()
}

// WebSocketURL returns "wss://<Addr>/node/v1/ws" for dialing the mTLS node channel.
func (m *Manager) WebSocketURL() string {
	return "wss://" + m.Addr() + PathWS
}

func (m *Manager) loadRevokedCache(ctx context.Context) error {
	return m.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT cert_sha256 FROM build_node_revoked`)
		if err != nil {
			return fmt.Errorf("nodes: load build_node_revoked: %w", err)
		}
		defer func() { _ = rows.Close() }()
		m.mu.Lock()
		defer m.mu.Unlock()
		for rows.Next() {
			var sha string
			if err := rows.Scan(&sha); err != nil {
				return fmt.Errorf("nodes: scan revoked cert: %w", err)
			}
			if sha != "" {
				m.revokedCerts[strings.ToLower(strings.TrimSpace(sha))] = struct{}{}
			}
		}
		return rows.Err()
	})
}

func (m *Manager) requireAdmin(ctx context.Context, actor string) error {
	if m.roles == nil {
		return nil
	}
	ok, err := m.roles.HasRole(ctx, actor, identity.RoleAdmin, "all")
	if err != nil {
		return fmt.Errorf("nodes: check admin role: %w", err)
	}
	if ok {
		return nil
	}
	okSuper, err := m.roles.HasRole(ctx, actor, identity.RoleSuperAdmin, "all")
	if err != nil {
		return fmt.Errorf("nodes: check super_admin role: %w", err)
	}
	if okSuper {
		return nil
	}
	return ErrPermissionDenied
}

func (m *Manager) requireSuperAdmin(ctx context.Context, actor string) error {
	if m.roles == nil {
		return nil
	}
	ok, err := m.roles.HasRole(ctx, actor, identity.RoleSuperAdmin, "all")
	if err != nil {
		return fmt.Errorf("nodes: check super_admin role: %w", err)
	}
	if !ok {
		return ErrSuperAdminOnly
	}
	return nil
}

// CreateBuildNode creates a pending build node row, generates a cryptographically random
// 30-minute one-time enrollment token (storing only its SHA-256 hash), audits node.created,
// emits node.state, and returns the OS-specific install command with the hub CA SHA-256 pin.
// Alias for CreateBuildNodeToken matching WP-115 naming.
func (m *Manager) CreateBuildNode(ctx context.Context, actor string, req *v1.CreateBuildNodeTokenRequest) (*v1.CreateBuildNodeTokenResponse, error) {
	return m.CreateBuildNodeToken(ctx, actor, req)
}

// CreateBuildNodeToken implements AdminService.CreateBuildNodeToken (R15, Dev Plan §20.4, WP-115).
func (m *Manager) CreateBuildNodeToken(ctx context.Context, actor string, req *v1.CreateBuildNodeTokenRequest) (*v1.CreateBuildNodeTokenResponse, error) {
	if req == nil {
		return nil, invalidArg("request is required")
	}
	if err := m.requireAdmin(ctx, actor); err != nil {
		return nil, err
	}

	name := strings.TrimSpace(req.GetName())
	if err := validateNodeName(name); err != nil {
		return nil, err
	}
	osStr, ok := osFromProto(req.GetOs())
	if !ok {
		return nil, invalidArg("os must be macos, windows, or linux")
	}
	ownerID := strings.TrimSpace(req.GetOwnerMemberId())
	if ownerID == "" {
		ownerID = strings.TrimSpace(actor)
	}
	if ownerID == "" {
		return nil, invalidArg("owner_member_id is required")
	}

	labels := sanitizeLabels(req.GetLabels())
	oneTimeToken, tokenHash, err := generateEnrollmentToken()
	if err != nil {
		return nil, fmt.Errorf("nodes: generate enrollment token: %w", err)
	}

	nowMs := m.now().UTC().UnixMilli()
	expiresAt := m.now().UTC().Add(m.cfg.TokenTTL).UnixMilli()
	nodeID := NodeIDPrefix + ulid.Make().String()

	enabledTrue := true
	step2 := int32(2)
	meta := NodeHealthMeta{
		Enabled:   &enabledTrue,
		Labels:    labels,
		SetupStep: &step2,
	}
	healthJSON := marshalNodeHealthMeta(meta)

	var created NodeRecord
	auditEv := AuditEvent{
		Actor:  actor,
		Action: "node.created",
		Target: nodeID,
		Details: map[string]any{
			"node_id":          nodeID,
			"name":             name,
			"os":               osStr,
			"owner_member_id":  ownerID,
			"labels":           labels,
			"token_expires_at": expiresAt,
		},
	}

	err = m.store.Tx(ctx, func(w *store.Writer) error {
		var existingID string
		qerr := w.QueryRowContext(ctx, `SELECT id FROM build_nodes WHERE lower(name) = lower(?)`, name).Scan(&existingID)
		if qerr == nil {
			return ErrNodeNameTaken
		}
		if !errors.Is(qerr, sql.ErrNoRows) {
			return fmt.Errorf("nodes: check unique name: %w", qerr)
		}

		// Resolve owner name (also validates foreign key early with a clear error).
		var ownerName string
		if oerr := w.QueryRowContext(ctx, `SELECT name FROM member WHERE id = ?`, ownerID).Scan(&ownerName); oerr != nil {
			if errors.Is(oerr, sql.ErrNoRows) {
				return invalidArg(fmt.Sprintf("owner member %q does not exist", ownerID))
			}
			return fmt.Errorf("nodes: lookup owner member: %w", oerr)
		}

		if _, err := w.ExecContext(ctx, `
			INSERT INTO build_nodes (
				id, name, owner_member_id, os, capabilities_json, trusted_signing,
				token_hash, last_seen_at, state, arch, version, token_expires_at,
				cert_sha256, cert_not_after, boot_id, resources_json,
				created_by, created_at, version_row, health_json
			) VALUES (?, ?, ?, ?, '[]', 0, ?, NULL, ?, NULL, NULL, ?, NULL, NULL, NULL, NULL, ?, ?, 1, ?)`,
			nodeID, name, ownerID, osStr, tokenHash, StatePending, expiresAt, actor, nowMs, healthJSON,
		); err != nil {
			if isUniqueConstraintErr(err) {
				return ErrNodeNameTaken
			}
			return fmt.Errorf("nodes: insert build_nodes %s: %w", nodeID, err)
		}

		created = NodeRecord{
			ID:             nodeID,
			Name:           name,
			OwnerMemberID:  ownerID,
			OwnerName:      ownerName,
			OS:             osStr,
			State:          StatePending,
			Capabilities:   []string{},
			TrustedSigning: false,
			TokenExpiresAt: &expiresAt,
			CreatedBy:      actor,
			CreatedAt:      nowMs,
			VersionRow:     1,
			Meta:           meta,
		}

		if err := appendNodeStateEventTx(ctx, w, created.ToProto(), req.GetIdempotencyKey()); err != nil {
			return err
		}
		if m.txAudit != nil {
			if err := m.txAudit.RecordTx(ctx, w, auditEv); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if m.txAudit == nil {
		if aerr := m.audit.Record(ctx, auditEv); aerr != nil {
			m.logger.Warn("nodes: audit node.created failed", "node_id", nodeID, "err", aerr)
		}
	}

	installCmd, runbookLink := m.renderInstallCommand(osStr, name, oneTimeToken)
	return &v1.CreateBuildNodeTokenResponse{
		Node:           created.ToProto(),
		OneTimeToken:   oneTimeToken,
		InstallCommand: installCmd,
		TokenExpiresAt: expiresAt,
		RunbookLink:    runbookLink,
	}, nil
}

// ListBuildNodes implements AdminService.ListBuildNodes (R15, §20.4).
func (m *Manager) ListBuildNodes(ctx context.Context, req *v1.ListBuildNodesRequest) (*v1.ListBuildNodesResponse, error) {
	records, err := m.listNodeRecords(ctx)
	if err != nil {
		return nil, err
	}
	var stateFilter map[string]struct{}
	if req != nil && len(req.GetState()) > 0 {
		stateFilter = make(map[string]struct{}, len(req.GetState()))
		for _, st := range req.GetState() {
			if s, ok := stateFromProto(st); ok {
				stateFilter[s] = struct{}{}
			}
		}
	}
	out := make([]*v1.BuildNode, 0, len(records))
	for _, rec := range records {
		if len(stateFilter) > 0 {
			if _, ok := stateFilter[rec.State]; !ok {
				continue
			}
		}
		out = append(out, rec.ToProto())
	}
	return &v1.ListBuildNodesResponse{Nodes: out}, nil
}

// GetBuildNode implements AdminService.GetBuildNode (R15, §20.4).
func (m *Manager) GetBuildNode(ctx context.Context, req *v1.GetBuildNodeRequest) (*v1.GetBuildNodeResponse, error) {
	if req == nil || strings.TrimSpace(req.GetId()) == "" {
		return nil, invalidArg("node id is required")
	}
	rec, err := m.GetNodeRecord(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	return &v1.GetBuildNodeResponse{Node: rec.ToProto()}, nil
}

// ListNodes implements buildq.NodeDirectory (backend/internal/buildq/ports.go).
func (m *Manager) ListNodes(ctx context.Context) ([]buildq.NodeInfo, error) {
	records, err := m.listNodeRecords(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]buildq.NodeInfo, 0, len(records))
	for _, rec := range records {
		out = append(out, rec.ToNodeInfo())
	}
	return out, nil
}

// GetNodeRecord loads a single NodeRecord enriched with live runtime session state.
func (m *Manager) GetNodeRecord(ctx context.Context, nodeID string) (NodeRecord, error) {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return NodeRecord{}, invalidArg("node id is required")
	}
	var rec NodeRecord
	var found bool
	err := m.store.Read(ctx, func(r *store.Reader) error {
		row := r.QueryRowContext(ctx, selectBuildNodeSQL+` WHERE n.id = ?`, nodeID)
		parsed, serr := scanBuildNodeRow(row)
		if errors.Is(serr, sql.ErrNoRows) {
			return nil
		}
		if serr != nil {
			return fmt.Errorf("nodes: query node %s: %w", nodeID, serr)
		}
		rec = parsed
		found = true
		return nil
	})
	if err != nil {
		return NodeRecord{}, err
	}
	if !found {
		return NodeRecord{}, notFoundErr(nodeID)
	}
	m.enrichLiveState(&rec)
	return rec, nil
}

// UpdateBuildNode implements AdminService.UpdateBuildNode (R15, §20.4).
func (m *Manager) UpdateBuildNode(ctx context.Context, actor string, req *v1.UpdateBuildNodeRequest) (*v1.UpdateBuildNodeResponse, error) {
	if req == nil || strings.TrimSpace(req.GetId()) == "" {
		return nil, invalidArg("node id is required")
	}
	in := UpdateNodeInput{
		NodeID:          req.GetId(),
		ExpectedVersion: req.GetExpectedVersion(),
		SetLabels:       req.GetSetLabels(),
		Labels:          req.GetLabels(),
		SetPinnedKinds:  req.GetSetPinnedKinds(),
		IdempotencyKey:  req.GetIdempotencyKey(),
	}
	if req.Name != nil {
		v := req.GetName()
		in.Name = &v
	}
	if req.Enabled != nil {
		v := req.GetEnabled()
		in.Enabled = &v
	}
	if req.Overflow != nil {
		v := req.GetOverflow()
		in.Overflow = &v
	}
	if req.GetSetPinnedKinds() {
		kinds := make([]buildq.Kind, 0, len(req.GetPinnedKinds()))
		for _, k := range req.GetPinnedKinds() {
			if bk := kindFromProto(k); bk != "" {
				kinds = append(kinds, bk)
			}
		}
		in.PinnedKinds = kinds
	}

	rec, err := m.UpdateNode(ctx, actor, in)
	if err != nil {
		return nil, err
	}
	return &v1.UpdateBuildNodeResponse{Node: rec.ToProto()}, nil
}

// SetNodeTrustedSigning implements AdminService.SetNodeTrustedSigning (R3, R9, R15).
func (m *Manager) SetNodeTrustedSigning(ctx context.Context, actor string, req *v1.SetNodeTrustedSigningRequest) (*v1.SetNodeTrustedSigningResponse, error) {
	if req == nil || strings.TrimSpace(req.GetId()) == "" {
		return nil, invalidArg("node id is required")
	}
	ts := req.GetTrustedSigning()
	rec, err := m.UpdateNode(ctx, actor, UpdateNodeInput{
		NodeID:         req.GetId(),
		TrustedSigning: &ts,
		IdempotencyKey: req.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, err
	}
	return &v1.SetNodeTrustedSigningResponse{Node: rec.ToProto()}, nil
}

// DrainBuildNode implements AdminService.DrainBuildNode (R15, R36, §20.4, §20.19).
// enable=false drains the node; enable=true undrains/re-enables the node.
func (m *Manager) DrainBuildNode(ctx context.Context, actor string, req *v1.DrainBuildNodeRequest) (*v1.DrainBuildNodeResponse, error) {
	if req == nil || strings.TrimSpace(req.GetNodeId()) == "" {
		return nil, invalidArg("node_id is required")
	}
	drain := !req.GetEnable()
	rec, err := m.UpdateNode(ctx, actor, UpdateNodeInput{
		NodeID:         req.GetNodeId(),
		Drain:          &drain,
		IdempotencyKey: req.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, err
	}
	return &v1.DrainBuildNodeResponse{Node: rec.ToProto()}, nil
}

// UpdateNode updates editable build-node properties atomically with optimistic concurrency,
// stream event emission, audit logging, and live NodeDrain signaling when draining.
func (m *Manager) UpdateNode(ctx context.Context, actor string, in UpdateNodeInput) (NodeRecord, error) {
	nodeID := strings.TrimSpace(in.NodeID)
	if nodeID == "" {
		return NodeRecord{}, invalidArg("node id is required")
	}
	if in.TrustedSigning != nil {
		if err := m.requireSuperAdmin(ctx, actor); err != nil {
			return NodeRecord{}, err
		}
	} else {
		if err := m.requireAdmin(ctx, actor); err != nil {
			return NodeRecord{}, err
		}
	}

	var newName string
	if in.Name != nil {
		newName = strings.TrimSpace(*in.Name)
		if err := validateNodeName(newName); err != nil {
			return NodeRecord{}, err
		}
	}

	var (
		updated      NodeRecord
		sendDrainMsg bool
		auditEvents  []AuditEvent
	)

	err := m.store.Tx(ctx, func(w *store.Writer) error {
		row := w.QueryRowContext(ctx, selectBuildNodeSQL+` WHERE n.id = ?`, nodeID)
		cur, serr := scanBuildNodeRow(row)
		if errors.Is(serr, sql.ErrNoRows) {
			return notFoundErr(nodeID)
		}
		if serr != nil {
			return fmt.Errorf("nodes: load node %s: %w", nodeID, serr)
		}
		if cur.State == StateRevoked {
			return &WireError{
				Code:    connect.CodeFailedPrecondition,
				Reason:  ReasonNodeOffline,
				Message: "cannot modify a revoked build node",
			}
		}
		if in.ExpectedVersion > 0 && cur.VersionRow != in.ExpectedVersion {
			return ErrVersionConflict
		}

		changes := make(map[string]any)
		next := cur

		if in.Name != nil && newName != cur.Name {
			var clashID string
			cerr := w.QueryRowContext(ctx, `SELECT id FROM build_nodes WHERE lower(name) = lower(?) AND id <> ?`, newName, nodeID).Scan(&clashID)
			if cerr == nil {
				return ErrNodeNameTaken
			}
			if !errors.Is(cerr, sql.ErrNoRows) {
				return fmt.Errorf("nodes: check rename uniqueness: %w", cerr)
			}
			changes["name"] = map[string]any{"old": cur.Name, "new": newName}
			next.Name = newName
		}

		if in.SetLabels {
			sanitized := sanitizeLabels(in.Labels)
			changes["labels"] = sanitized
			next.Meta.Labels = sanitized
		}

		if in.SetPinnedKinds {
			kindsStr := make([]string, 0, len(in.PinnedKinds))
			seen := make(map[buildq.Kind]struct{}, len(in.PinnedKinds))
			for _, k := range in.PinnedKinds {
				nk := buildq.NormalizeKind(k)
				if !nk.Valid() || nk.IsHubOnly() {
					return invalidArg(fmt.Sprintf("invalid or hub-only job kind %q for build node", k))
				}
				if _, dup := seen[nk]; dup {
					continue
				}
				seen[nk] = struct{}{}
				kindsStr = append(kindsStr, string(nk))
			}
			changes["pinned_kinds"] = kindsStr
			next.Meta.PinnedKinds = kindsStr
		}

		if in.Overflow != nil {
			changes["overflow"] = map[string]any{"old": cur.Meta.Overflow, "new": *in.Overflow}
			next.Meta.Overflow = *in.Overflow
		}

		if in.TrustedSigning != nil {
			if *in.TrustedSigning && cur.OS == OSLinux {
				return wrapWire(ErrSigningNotAllowed, "linux nodes cannot be enabled for trusted signing (linux_node_no_signing)", nil)
			}
			oldTS := cur.TrustedSigning
			next.TrustedSigning = *in.TrustedSigning
			changes["trusted_signing"] = map[string]any{"old": oldTS, "new": *in.TrustedSigning}
			auditEvents = append(auditEvents, AuditEvent{
				Actor:  actor,
				Action: "node.trusted_signing_changed",
				Target: nodeID,
				Details: map[string]any{
					"node_id": nodeID,
					"old":     oldTS,
					"new":     *in.TrustedSigning,
				},
			})
		}

		// Handle Drain or Enabled transitions.
		m.mu.Lock()
		connected := m.sessions[nodeID] != nil
		runningJobID := m.nodeRunningJob[nodeID]
		m.mu.Unlock()

		if in.Drain != nil {
			if *in.Drain {
				f := false
				next.Meta.Enabled = &f
				next.Meta.Drained = true
				if next.State == StateOnline {
					next.State = StateDraining
				} else if next.State != StatePending && next.State != StateRevoked {
					next.State = StateDisabled
				}
				sendDrainMsg = connected
				changes["drain"] = true
				auditEvents = append(auditEvents, AuditEvent{
					Actor:  actor,
					Action: "node.drained",
					Target: nodeID,
					Details: map[string]any{
						"node_id":        nodeID,
						"state":          next.State,
						"running_job_id": runningJobID,
					},
				})
			} else {
				t := true
				next.Meta.Enabled = &t
				next.Meta.Drained = false
				if next.State == StateDraining || next.State == StateDisabled {
					if connected {
						next.State = StateOnline
					} else if next.LastSeenAt != nil {
						next.State = StateOffline
					} else {
						next.State = StateRegistered
					}
				}
				changes["drain"] = false
				auditEvents = append(auditEvents, AuditEvent{
					Actor:  actor,
					Action: "node.enabled",
					Target: nodeID,
					Details: map[string]any{
						"node_id": nodeID,
						"state":   next.State,
					},
				})
			}
		}

		if in.Enabled != nil {
			en := *in.Enabled
			next.Meta.Enabled = &en
			if !en {
				// Master Plan C15 & WP-190 step 4: UpdateBuildNode{enabled: false} behaves like Drain —
				// lets any running job finish cleanly, offers zero new jobs, and audits `node.drained`.
				next.Meta.Drained = true
				if next.State == StateOnline {
					next.State = StateDraining
					sendDrainMsg = connected
				} else if next.State != StatePending && next.State != StateRevoked {
					next.State = StateDisabled
				}
				changes["enabled"] = false
				auditEvents = append(auditEvents, AuditEvent{
					Actor:  actor,
					Action: "node.drained",
					Target: nodeID,
					Details: map[string]any{
						"node_id":        nodeID,
						"state":          next.State,
						"running_job_id": runningJobID,
					},
				})
			} else {
				next.Meta.Drained = false
				if next.State == StateDisabled || next.State == StateDraining {
					if connected {
						next.State = StateOnline
					} else if next.LastSeenAt != nil {
						next.State = StateOffline
					} else {
						next.State = StateRegistered
					}
				}
				changes["enabled"] = true
				auditEvents = append(auditEvents, AuditEvent{
					Actor:  actor,
					Action: "node.enabled",
					Target: nodeID,
					Details: map[string]any{
						"node_id": nodeID,
						"state":   next.State,
					},
				})
			}
		}

		next.VersionRow = cur.VersionRow + 1
		healthJSON := marshalNodeHealthMeta(next.Meta)

		if _, err := w.ExecContext(ctx, `
			UPDATE build_nodes
			SET name = ?, trusted_signing = ?, state = ?, version_row = ?, health_json = ?
			WHERE id = ? AND version_row = ?`,
			next.Name, boolToInt(next.TrustedSigning), next.State, next.VersionRow, healthJSON,
			nodeID, cur.VersionRow,
		); err != nil {
			if isUniqueConstraintErr(err) {
				return ErrNodeNameTaken
			}
			return fmt.Errorf("nodes: update build_nodes %s: %w", nodeID, err)
		}

		if len(auditEvents) == 0 {
			auditEvents = append(auditEvents, AuditEvent{
				Actor:   actor,
				Action:  "node.updated",
				Target:  nodeID,
				Details: changes,
			})
		}

		m.enrichLiveState(&next)
		updated = next

		if err := appendNodeStateEventTx(ctx, w, updated.ToProto(), in.IdempotencyKey); err != nil {
			return err
		}
		if m.txAudit != nil {
			for _, ev := range auditEvents {
				if err := m.txAudit.RecordTx(ctx, w, ev); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return NodeRecord{}, err
	}
	if m.txAudit == nil {
		for _, ev := range auditEvents {
			if aerr := m.audit.Record(ctx, ev); aerr != nil {
				m.logger.Warn("nodes: audit update failed", "node_id", nodeID, "action", ev.Action, "err", aerr)
			}
		}
	}

	if sendDrainMsg {
		m.sendDrainToSession(nodeID, "admin drained node")
	}

	return updated, nil
}

// RevokeBuildNode implements AdminService.RevokeBuildNode (R15, §20.4, R20.8, WP-115).
// Persists state='revoked' and build_node_revoked, emits node.state & audit node.revoked,
// immediately sends NodeRevoked and drops all active connections for the node, refuses all
// future mTLS connections using that certificate, and interrupts any running job.
func (m *Manager) RevokeBuildNode(ctx context.Context, actor string, req *v1.RevokeBuildNodeRequest) (*v1.RevokeBuildNodeResponse, error) {
	if req == nil || strings.TrimSpace(req.GetId()) == "" {
		return nil, invalidArg("node id is required")
	}
	if err := m.requireAdmin(ctx, actor); err != nil {
		return nil, err
	}
	nodeID := strings.TrimSpace(req.GetId())
	reason := strings.TrimSpace(req.GetReason())
	if reason == "" {
		reason = "revoked by admin"
	}
	nowMs := m.now().UTC().UnixMilli()

	var (
		revokedRec NodeRecord
		certSHA    string
	)
	auditEv := AuditEvent{
		Actor:  actor,
		Action: "node.revoked",
		Target: nodeID,
		Details: map[string]any{
			"node_id": nodeID,
			"reason":  reason,
		},
	}

	err := m.store.Tx(ctx, func(w *store.Writer) error {
		row := w.QueryRowContext(ctx, selectBuildNodeSQL+` WHERE n.id = ?`, nodeID)
		cur, serr := scanBuildNodeRow(row)
		if errors.Is(serr, sql.ErrNoRows) {
			return notFoundErr(nodeID)
		}
		if serr != nil {
			return fmt.Errorf("nodes: load node %s for revoke: %w", nodeID, serr)
		}

		certSHA = strings.ToLower(strings.TrimSpace(cur.CertSHA256))
		auditEv.Details["cert_sha256"] = certSHA

		f := false
		cur.Meta.Enabled = &f
		cur.Meta.Drained = true
		cur.State = StateRevoked
		cur.VersionRow++
		healthJSON := marshalNodeHealthMeta(cur.Meta)

		if _, err := w.ExecContext(ctx, `
			UPDATE build_nodes
			SET state = ?, token_hash = NULL, version_row = ?, health_json = ?
			WHERE id = ?`,
			StateRevoked, cur.VersionRow, healthJSON, nodeID,
		); err != nil {
			return fmt.Errorf("nodes: revoke build_nodes %s: %w", nodeID, err)
		}

		if certSHA != "" {
			if _, err := w.ExecContext(ctx, `
				INSERT OR REPLACE INTO build_node_revoked (cert_sha256, node_id, revoked_by, reason, at)
				VALUES (?, ?, ?, ?, ?)`,
				certSHA, nodeID, actor, reason, nowMs,
			); err != nil {
				return fmt.Errorf("nodes: insert build_node_revoked %s: %w", nodeID, err)
			}
		}

		cur.RunningJobID = ""
		revokedRec = cur

		if err := appendNodeStateEventTx(ctx, w, revokedRec.ToProto(), req.GetIdempotencyKey()); err != nil {
			return err
		}
		if m.txAudit != nil {
			if err := m.txAudit.RecordTx(ctx, w, auditEv); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if m.txAudit == nil {
		if aerr := m.audit.Record(ctx, auditEv); aerr != nil {
			m.logger.Warn("nodes: audit node.revoked failed", "node_id", nodeID, "err", aerr)
		}
	}

	// Update in-memory revocation cache immediately before dropping sockets so any instant reconnect fails.
	m.mu.Lock()
	if certSHA != "" {
		m.revokedCerts[certSHA] = struct{}{}
	}
	delete(m.offlineAlerts, nodeID)
	delete(m.offlineAlertSev, nodeID)
	for _, suffix := range []string{":disk", ":toolchain", ":failures"} {
		key := "node_unhealthy:" + nodeID + suffix
		delete(m.healthAlerts, key)
		delete(m.healthAlertSev, key)
	}
	m.mu.Unlock()

	// Immediately notify and close any live WebSocket session and tracked TLS connections.
	m.dropNodeConnections(nodeID, reason)

	// Interrupt any running job on this revoked node (never auto-replay).
	m.interruptNodeJob(ctx, nodeID, ReasonNodeCertRevoked)

	return &v1.RevokeBuildNodeResponse{Node: revokedRec.ToProto()}, nil
}

// DeleteBuildNode implements AdminService.DeleteBuildNode (R15, §20.4).
// Only revoked or pending rows may be deleted; build_node_revoked entries are preserved forever.
func (m *Manager) DeleteBuildNode(ctx context.Context, actor string, req *v1.DeleteBuildNodeRequest) (*v1.DeleteBuildNodeResponse, error) {
	if req == nil || strings.TrimSpace(req.GetId()) == "" {
		return nil, invalidArg("node id is required")
	}
	if err := m.requireAdmin(ctx, actor); err != nil {
		return nil, err
	}
	nodeID := strings.TrimSpace(req.GetId())

	auditEv := AuditEvent{
		Actor:   actor,
		Action:  "node.deleted",
		Target:  nodeID,
		Details: map[string]any{"node_id": nodeID},
	}

	err := m.store.Tx(ctx, func(w *store.Writer) error {
		row := w.QueryRowContext(ctx, selectBuildNodeSQL+` WHERE n.id = ?`, nodeID)
		cur, serr := scanBuildNodeRow(row)
		if errors.Is(serr, sql.ErrNoRows) {
			return notFoundErr(nodeID)
		}
		if serr != nil {
			return fmt.Errorf("nodes: load node %s for delete: %w", nodeID, serr)
		}
		if cur.State != StateRevoked && cur.State != StatePending {
			return &WireError{
				Code:    connect.CodeFailedPrecondition,
				Reason:  ReasonNodeOffline,
				Message: "only revoked or pending build nodes can be deleted",
			}
		}
		if confirm := strings.TrimSpace(req.GetConfirmName()); confirm != "" && confirm != cur.Name {
			return invalidArg("confirm_name does not match node name")
		}
		auditEv.Details["name"] = cur.Name
		auditEv.Details["state"] = cur.State

		if _, err := w.ExecContext(ctx, `DELETE FROM build_nodes WHERE id = ?`, nodeID); err != nil {
			return fmt.Errorf("nodes: delete build_nodes %s: %w", nodeID, err)
		}

		var count int32
		if err := w.QueryRowContext(ctx, `SELECT COUNT(*) FROM build_nodes`).Scan(&count); err != nil {
			return fmt.Errorf("nodes: count build_nodes: %w", err)
		}
		encoded, err := stream.EncodePayload("nodes.changed", &v1.ListChanged{Count: count}, req.GetIdempotencyKey())
		if err != nil {
			return err
		}
		if _, err := w.AppendEvent(ctx, "hub", "nodes.changed", encoded); err != nil {
			return fmt.Errorf("nodes: append nodes.changed: %w", err)
		}
		if m.txAudit != nil {
			if err := m.txAudit.RecordTx(ctx, w, auditEv); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if m.txAudit == nil {
		if aerr := m.audit.Record(ctx, auditEv); aerr != nil {
			m.logger.Warn("nodes: audit node.deleted failed", "node_id", nodeID, "err", aerr)
		}
	}
	return &v1.DeleteBuildNodeResponse{}, nil
}

func (m *Manager) listNodeRecords(ctx context.Context) ([]NodeRecord, error) {
	var records []NodeRecord
	err := m.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, selectBuildNodeSQL+` ORDER BY n.created_at ASC`)
		if err != nil {
			return fmt.Errorf("nodes: query build_nodes: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			rec, serr := scanBuildNodeRow(rows)
			if serr != nil {
				return fmt.Errorf("nodes: scan build_nodes: %w", serr)
			}
			records = append(records, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	for i := range records {
		m.enrichLiveState(&records[i])
	}
	// Sort Online first, then by name (Dev Plan §20.12).
	slices.SortFunc(records, func(a, b NodeRecord) int {
		ra, rb := stateSortRank(a.State), stateSortRank(b.State)
		if ra != rb {
			if ra < rb {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return records, nil
}

func stateSortRank(state string) int {
	switch state {
	case StateOnline:
		return 0
	case StateDraining:
		return 1
	case StateRegistered:
		return 2
	case StateOffline:
		return 3
	case StateDisabled:
		return 4
	case StatePending:
		return 5
	case StateRevoked:
		return 6
	default:
		return 7
	}
}

func (m *Manager) enrichLiveState(rec *NodeRecord) {
	m.mu.Lock()
	jobID := m.nodeRunningJob[rec.ID]
	sess := m.sessions[rec.ID]
	m.mu.Unlock()

	if jobID != "" {
		rec.RunningJobID = jobID
	}
	if sess != nil {
		if rk := sess.getReadyKinds(); len(rk) > 0 {
			rec.Meta.ReadyKinds = rk
		}
	}
}

func (m *Manager) renderInstallCommand(osStr, name, token string) (installCmd string, runbookLink string) {
	hubURL := strings.TrimSpace(m.cfg.HubPublicURL)
	if hubURL == "" {
		hubURL = m.BaseURL()
	}
	dlBase := strings.TrimSpace(m.cfg.HubDownloadBaseURL)
	if dlBase == "" {
		dlBase = hubURL
	}
	pinHex := m.ca.CASPKISHA256()
	safeName := strings.ReplaceAll(name, `"`, `\"`)

	switch osStr {
	case OSWindows:
		installCmd = fmt.Sprintf(
			`C:\GuildNode\bin\guild-buildd.exe --node register --hub %s --token %s --ca-sha256 %s --name "%s"`,
			hubURL, token, pinHex, safeName,
		)
		runbookLink = dlBase + "/docs/ops/node-setup/windows"
	case OSLinux:
		installCmd = fmt.Sprintf(
			`./guild-buildd --node register --hub %s --token %s --ca-sha256 %s --name "%s" && sudo ./guild-buildd --node service install --user guildnode`,
			hubURL, token, pinHex, safeName,
		)
		runbookLink = dlBase + "/docs/ops/node-setup/linux"
	default: // macOS
		installCmd = fmt.Sprintf(
			`./guild-buildd --node register --hub %s --token %s --ca-sha256 %s --name "%s" && ./guild-buildd --node service install`,
			hubURL, token, pinHex, safeName,
		)
		runbookLink = dlBase + "/docs/ops/node-setup/macos"
	}
	return installCmd, runbookLink
}

func generateEnrollmentToken() (raw string, hashHex string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	enc := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(buf)
	raw = TokenPrefix + strings.ToLower(enc)
	sum := sha256.Sum256([]byte(raw))
	return raw, hex.EncodeToString(sum[:]), nil
}

func hashTokenHex(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func constantTimeEqualString(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func validateNodeName(name string) error {
	if len(name) < 1 || len(name) > 40 {
		return invalidArg("node name must be 1 to 40 characters")
	}
	for _, r := range name {
		ok := (r >= 'a' && r <= 'z') ||
			(r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') ||
			r == ' ' || r == '-' || r == '_' || r == '.' || r == '\''
		if !ok {
			return invalidArg("node name contains disallowed characters")
		}
	}
	return nil
}

func sanitizeLabels(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		s := strings.TrimSpace(raw)
		if s == "" || len(s) > 64 {
			continue
		}
		key := strings.ToLower(s)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, s)
	}
	return out
}

func appendNodeStateEventTx(ctx context.Context, w *store.Writer, nodePB *v1.BuildNode, idempotencyKey string) error {
	encoded, err := stream.EncodePayload("node.state", &v1.NodeStatePayload{Node: nodePB}, idempotencyKey)
	if err != nil {
		return fmt.Errorf("nodes: encode node.state: %w", err)
	}
	if _, err := w.AppendEvent(ctx, "hub", "node.state", encoded); err != nil {
		return fmt.Errorf("nodes: append node.state: %w", err)
	}
	return nil
}

const selectBuildNodeSQL = `
	SELECT
		n.id, n.name, n.owner_member_id, COALESCE(m.name, ''),
		n.os, n.capabilities_json, n.trusted_signing,
		n.last_seen_at, n.state, n.arch, n.version, n.token_expires_at,
		n.cert_sha256, n.cert_not_after, n.boot_id, n.resources_json,
		n.created_by, n.created_at, n.version_row, n.health_json
	FROM build_nodes n
	LEFT JOIN member m ON m.id = n.owner_member_id`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanBuildNodeRow(sc rowScanner) (NodeRecord, error) {
	var (
		rec        NodeRecord
		capsJSON   string
		trustedInt int
		lastSeen   sql.NullInt64
		arch       sql.NullString
		version    sql.NullString
		tokenExp   sql.NullInt64
		certSHA    sql.NullString
		certNotAft sql.NullInt64
		bootID     sql.NullString
		resJSON    sql.NullString
		createdBy  sql.NullString
		healthJSON sql.NullString
	)
	if err := sc.Scan(
		&rec.ID, &rec.Name, &rec.OwnerMemberID, &rec.OwnerName,
		&rec.OS, &capsJSON, &trustedInt,
		&lastSeen, &rec.State, &arch, &version, &tokenExp,
		&certSHA, &certNotAft, &bootID, &resJSON,
		&createdBy, &rec.CreatedAt, &rec.VersionRow, &healthJSON,
	); err != nil {
		return NodeRecord{}, err
	}
	rec.TrustedSigning = trustedInt != 0
	if lastSeen.Valid {
		v := lastSeen.Int64
		rec.LastSeenAt = &v
	}
	rec.Arch = arch.String
	rec.Version = version.String
	if tokenExp.Valid {
		v := tokenExp.Int64
		rec.TokenExpiresAt = &v
	}
	rec.CertSHA256 = certSHA.String
	if certNotAft.Valid {
		v := certNotAft.Int64
		rec.CertNotAfter = &v
	}
	rec.BootID = bootID.String
	rec.CreatedBy = createdBy.String

	if strings.TrimSpace(capsJSON) != "" {
		var caps []string
		if err := json.Unmarshal([]byte(capsJSON), &caps); err == nil {
			rec.Capabilities = caps
		}
	}
	if rec.Capabilities == nil {
		rec.Capabilities = []string{}
	}
	if resJSON.Valid && strings.TrimSpace(resJSON.String) != "" {
		var res NodeResources
		if err := json.Unmarshal([]byte(resJSON.String), &res); err == nil {
			rec.Resources = &res
		}
	}
	rec.Meta = parseNodeHealthMeta(healthJSON.String)
	return rec, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func isUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed")
}
