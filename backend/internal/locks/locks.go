package locks

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Fixed lock parameters (Master Plan 11.2, C18; Dev Plan §0.2 item 11).
const (
	DefaultLease               = 60 * time.Second
	DefaultHeartbeat           = 15 * time.Second
	DefaultExecutorSilenceKill = 10 * time.Minute
)

// Canonical resource naming helpers (Master Plan C18).
func BranchResource(repositoryID, branch string) string {
	return "branch:" + repositoryID + ":" + branch
}

func RepoResource(repositoryID string) string {
	return "repo:" + repositoryID
}

func DevinfoResource(teamID string) string {
	return "devinfo:" + teamID
}

func ArchiveResource(project string) string {
	return "archive:" + project
}

// Holder identifies the owner of a lock inside this guildd boot (Master Plan 11.2, C18).
type Holder struct {
	TurnID string // turn ID, job ID, or system operation ID
	PID    int    // executor PID, or 0 for in-process operations
}

// Lock is a snapshot of a held or expired lock row (matches admin.proto Lock).
type Lock struct {
	Resource       string
	HolderTurnID   string
	HolderBootID   string
	HolderPID      int
	FencingToken   int64
	LeaseExpiresAt int64 // ms UTC (display)
	HeartbeatAt    int64 // ms UTC (display)
	Expired        bool
}

// Options configures a Manager. Zero values select spec defaults.
type Options struct {
	Lease     time.Duration // default 60 s
	Heartbeat time.Duration // default 15 s
	Clock     Clock         // default real wall + monotonic clock
	Audit     AuditSink     // optional
	Metrics   Metrics       // optional
	Logger    *slog.Logger  // default slog.Default()
}

type monoLease struct {
	token      int64
	expiresAt  time.Duration
	holderTurn string
}

type waiter struct {
	ch chan struct{}
}

// Manager coordinates branch, repository, devinfo and archive locks for one guildd boot.
type Manager struct {
	store     *store.Store
	bootID    string
	lease     time.Duration
	heartbeat time.Duration
	clock     Clock
	audit     AuditSink
	metrics   Metrics
	log       *slog.Logger

	// opMu keeps the SQLite lock table and the in-memory monotonic lease map strictly consistent.
	// External ports (audit, metrics) are never invoked while holding opMu.
	opMu   sync.RWMutex
	leases map[string]monoLease

	waitMu  sync.Mutex
	waiters map[string][]*waiter
}

// New constructs a lock Manager bound to st and the current process bootID.
func New(st *store.Store, bootID string, opts Options) (*Manager, error) {
	if st == nil {
		return nil, errors.New("locks: store is required")
	}
	if bootID == "" {
		return nil, errors.New("locks: bootID is required")
	}
	lease := opts.Lease
	if lease <= 0 {
		lease = DefaultLease
	}
	hb := opts.Heartbeat
	if hb <= 0 {
		hb = DefaultHeartbeat
	}
	if hb >= lease {
		return nil, fmt.Errorf("locks: heartbeat (%s) must be shorter than lease (%s)", hb, lease)
	}
	clk := opts.Clock
	if clk == nil {
		clk = newRealClock()
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Manager{
		store:     st,
		bootID:    bootID,
		lease:     lease,
		heartbeat: hb,
		clock:     clk,
		audit:     opts.Audit,
		metrics:   opts.Metrics,
		log:       logger,
		leases:    make(map[string]monoLease),
		waiters:   make(map[string][]*waiter),
	}, nil
}

// BootID returns the guildd boot ID this manager stamps on acquired locks.
func (m *Manager) BootID() string { return m.bootID }

// Lease returns the configured lease duration (60 s by default).
func (m *Manager) Lease() time.Duration { return m.lease }

// HeartbeatInterval returns the configured heartbeat interval (15 s by default).
func (m *Manager) HeartbeatInterval() time.Duration { return m.heartbeat }

type lockRow struct {
	resource       string
	holderTurnID   sql.NullString
	holderBootID   sql.NullString
	holderPID      sql.NullInt64
	fencingToken   int64
	leaseExpiresAt sql.NullInt64
	heartbeatAt    sql.NullInt64
}

func scanLockRow(scanner interface{ Scan(...any) error }) (lockRow, error) {
	var r lockRow
	err := scanner.Scan(
		&r.resource, &r.holderTurnID, &r.holderBootID, &r.holderPID,
		&r.fencingToken, &r.leaseExpiresAt, &r.heartbeatAt,
	)
	return r, err
}

// isExpiredLocked reports whether a held row has expired. Caller must hold opMu (read or write).
func (m *Manager) isExpiredLocked(r lockRow, nowWall time.Time, nowMono time.Duration) bool {
	if !r.holderTurnID.Valid || r.holderTurnID.String == "" {
		return true
	}
	// Any lock held by a different boot ID belongs to a dead process and is expired at once.
	if !r.holderBootID.Valid || r.holderBootID.String != m.bootID {
		return true
	}
	// Within this boot, monotonic time governs lease expiry so wall-clock skew cannot interfere.
	if ml, ok := m.leases[r.resource]; ok && ml.token == r.fencingToken {
		return nowMono >= ml.expiresAt
	}
	// Fallback when a row with the current boot ID was seeded directly into SQLite.
	if !r.leaseExpiresAt.Valid {
		return true
	}
	return nowWall.UnixMilli() >= r.leaseExpiresAt.Int64
}

// Acquire takes resource for holder if it is free or its lease has expired, returning the new
// monotonically increasing fencing token. If held by an active lease, Acquire returns *HeldError
// (wrapping ErrLockHeld, reason lock_held).
func (m *Manager) Acquire(ctx context.Context, resource string, holder Holder) (int64, error) {
	if resource == "" {
		return 0, errors.New("locks: Acquire requires a non-empty resource")
	}
	if holder.TurnID == "" {
		return 0, errors.New("locks: Acquire requires holder.TurnID")
	}

	m.opMu.Lock()
	var (
		token       int64
		expiredPrev bool
		heldCount   int
	)
	nowWall := m.clock.Now()
	nowMono := m.clock.Monotonic()
	nowMs := nowWall.UnixMilli()
	expMs := nowWall.Add(m.lease).UnixMilli()

	err := m.store.Tx(ctx, func(w *store.Writer) error {
		row, err := scanLockRow(w.QueryRowContext(ctx, `
			SELECT resource, holder_turn_id, holder_boot_id, holder_pid,
			       fencing_token, lease_expires_at, heartbeat_at
			FROM lock WHERE resource = ?`, resource))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("locks: read %q: %w", resource, err)
		}

		var prevToken int64
		if err == nil {
			prevToken = row.fencingToken
			if row.holderTurnID.Valid && row.holderTurnID.String != "" {
				if !m.isExpiredLocked(row, nowWall, nowMono) {
					return &HeldError{
						Resource:       resource,
						HolderTurnID:   row.holderTurnID.String,
						HolderBootID:   row.holderBootID.String,
						HolderPID:      int(row.holderPID.Int64),
						FencingToken:   row.fencingToken,
						LeaseExpiresAt: row.leaseExpiresAt.Int64,
					}
				}
				expiredPrev = true
			}
		}

		token = prevToken + 1
		_, err = w.ExecContext(ctx, `
			INSERT INTO lock (resource, holder_turn_id, holder_boot_id, holder_pid,
			                  fencing_token, lease_expires_at, heartbeat_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(resource) DO UPDATE SET
				holder_turn_id   = excluded.holder_turn_id,
				holder_boot_id   = excluded.holder_boot_id,
				holder_pid       = excluded.holder_pid,
				fencing_token    = excluded.fencing_token,
				lease_expires_at = excluded.lease_expires_at,
				heartbeat_at     = excluded.heartbeat_at`,
			resource, holder.TurnID, m.bootID, holder.PID, token, expMs, nowMs)
		if err != nil {
			return fmt.Errorf("locks: acquire %q: %w", resource, err)
		}
		return nil
	})
	if err == nil {
		m.leases[resource] = monoLease{
			token:      token,
			expiresAt:  nowMono + m.lease,
			holderTurn: holder.TurnID,
		}
		heldCount = len(m.leases)
	}
	m.opMu.Unlock()

	if err != nil {
		return 0, err
	}
	if m.metrics != nil {
		if expiredPrev {
			m.metrics.IncExpired()
		}
		m.metrics.SetLocksHeld(heldCount)
	}
	return token, nil
}

// WaitAcquire acquires resource, queueing FIFO in memory when held until the lock is released,
// expires, or ctx is cancelled. onWaiting is called each time WaitAcquire enters a wait.
func (m *Manager) WaitAcquire(ctx context.Context, resource string, holder Holder, onWaiting func(HeldError)) (int64, error) {
	started := m.clock.Monotonic()
	for {
		tok, err := m.Acquire(ctx, resource, holder)
		if err == nil {
			if m.metrics != nil {
				if waited := m.clock.Monotonic() - started; waited > 0 {
					m.metrics.ObserveWait(waited)
				}
			}
			return tok, nil
		}
		var held *HeldError
		if !errors.As(err, &held) {
			return 0, err
		}
		w := m.enqueueWaiter(resource)
		if onWaiting != nil {
			onWaiting(*held)
		}
		// Re-check once after registering so a Release racing with Acquire cannot be missed.
		if tok, err := m.Acquire(ctx, resource, holder); err == nil {
			m.removeWaiter(resource, w)
			return tok, nil
		} else if !errors.Is(err, ErrLockHeld) {
			m.removeWaiter(resource, w)
			return 0, err
		}

		waitUntil := m.remainingLease(resource, held.FencingToken)
		if waitUntil <= 0 {
			waitUntil = 50 * time.Millisecond
		}
		timer := time.NewTimer(waitUntil)
		select {
		case <-ctx.Done():
			timer.Stop()
			m.removeWaiter(resource, w)
			return 0, ctx.Err()
		case <-w.ch:
			timer.Stop()
		case <-timer.C:
			m.removeWaiter(resource, w)
		}
	}
}

func (m *Manager) remainingLease(resource string, token int64) time.Duration {
	m.opMu.RLock()
	defer m.opMu.RUnlock()
	if ml, ok := m.leases[resource]; ok && ml.token == token {
		if rem := ml.expiresAt - m.clock.Monotonic(); rem > 0 {
			return rem
		}
	}
	return 0
}

func (m *Manager) enqueueWaiter(resource string) *waiter {
	w := &waiter{ch: make(chan struct{}, 1)}
	m.waitMu.Lock()
	m.waiters[resource] = append(m.waiters[resource], w)
	m.waitMu.Unlock()
	return w
}

func (m *Manager) removeWaiter(resource string, target *waiter) {
	m.waitMu.Lock()
	defer m.waitMu.Unlock()
	q := m.waiters[resource]
	for i, w := range q {
		if w == target {
			q = append(q[:i], q[i+1:]...)
			break
		}
	}
	if len(q) == 0 {
		delete(m.waiters, resource)
	} else {
		m.waiters[resource] = q
	}
}

// notifyNextWaiter wakes the head FIFO waiter for resource, if any.
func (m *Manager) notifyNextWaiter(resource string) {
	m.waitMu.Lock()
	q := m.waiters[resource]
	if len(q) == 0 {
		m.waitMu.Unlock()
		return
	}
	head := q[0]
	if len(q) == 1 {
		delete(m.waiters, resource)
	} else {
		m.waiters[resource] = q[1:]
	}
	m.waitMu.Unlock()
	select {
	case head.ch <- struct{}{}:
	default:
	}
}

// Heartbeat extends the lease for resource if token still matches an active, unexpired lease in
// this boot. Expired or mismatched tokens fail with ErrStaleFencingToken (stale_fencing_token).
func (m *Manager) Heartbeat(ctx context.Context, resource string, token int64) error {
	if resource == "" || token <= 0 {
		return fmt.Errorf("locks: %w: invalid resource or token", ErrStaleFencingToken)
	}

	m.opMu.Lock()
	nowWall := m.clock.Now()
	nowMono := m.clock.Monotonic()
	nowMs := nowWall.UnixMilli()
	expMs := nowWall.Add(m.lease).UnixMilli()
	var holderTurn string

	err := m.store.Tx(ctx, func(w *store.Writer) error {
		row, err := scanLockRow(w.QueryRowContext(ctx, `
			SELECT resource, holder_turn_id, holder_boot_id, holder_pid,
			       fencing_token, lease_expires_at, heartbeat_at
			FROM lock WHERE resource = ?`, resource))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("locks: %w: %q not held", ErrStaleFencingToken, resource)
		}
		if err != nil {
			return fmt.Errorf("locks: read %q: %w", resource, err)
		}
		if row.fencingToken != token || m.isExpiredLocked(row, nowWall, nowMono) {
			return fmt.Errorf("locks: %w: %q token %d expired or superseded", ErrStaleFencingToken, resource, token)
		}
		holderTurn = row.holderTurnID.String
		_, err = w.ExecContext(ctx, `
			UPDATE lock SET lease_expires_at = ?, heartbeat_at = ?
			WHERE resource = ? AND fencing_token = ? AND holder_boot_id = ?`,
			expMs, nowMs, resource, token, m.bootID)
		if err != nil {
			return fmt.Errorf("locks: heartbeat %q: %w", resource, err)
		}
		return nil
	})
	if err == nil {
		m.leases[resource] = monoLease{
			token:      token,
			expiresAt:  nowMono + m.lease,
			holderTurn: holderTurn,
		}
	}
	m.opMu.Unlock()
	return err
}

// RunHeartbeat renews resource every HeartbeatInterval until ctx ends or Heartbeat returns an
// error. When a renewal fails (e.g. ErrStaleFencingToken), onLost is called if non-nil and
// RunHeartbeat returns.
func (m *Manager) RunHeartbeat(ctx context.Context, resource string, token int64, onLost func(error)) {
	t := time.NewTicker(m.heartbeat)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := m.Heartbeat(ctx, resource, token); err != nil {
				if ctx.Err() != nil {
					return
				}
				if onLost != nil {
					onLost(err)
				}
				return
			}
		}
	}
}

// Release frees resource if token matches an active, unexpired lease. The row's fencing_token
// watermark is retained so the next acquisition strictly advances fencing_token+1.
func (m *Manager) Release(ctx context.Context, resource string, token int64) error {
	if resource == "" || token <= 0 {
		return fmt.Errorf("locks: %w: invalid resource or token", ErrStaleFencingToken)
	}

	m.opMu.Lock()
	nowWall := m.clock.Now()
	nowMono := m.clock.Monotonic()
	var heldCount int

	err := m.store.Tx(ctx, func(w *store.Writer) error {
		row, err := scanLockRow(w.QueryRowContext(ctx, `
			SELECT resource, holder_turn_id, holder_boot_id, holder_pid,
			       fencing_token, lease_expires_at, heartbeat_at
			FROM lock WHERE resource = ?`, resource))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("locks: %w: %q not held", ErrStaleFencingToken, resource)
		}
		if err != nil {
			return fmt.Errorf("locks: read %q: %w", resource, err)
		}
		if row.fencingToken != token || m.isExpiredLocked(row, nowWall, nowMono) {
			return fmt.Errorf("locks: %w: %q token %d expired or superseded", ErrStaleFencingToken, resource, token)
		}
		_, err = w.ExecContext(ctx, `
			UPDATE lock
			SET holder_turn_id = NULL, holder_boot_id = NULL, holder_pid = NULL,
			    lease_expires_at = NULL, heartbeat_at = NULL
			WHERE resource = ? AND fencing_token = ?`,
			resource, token)
		if err != nil {
			return fmt.Errorf("locks: release %q: %w", resource, err)
		}
		return nil
	})
	if err == nil {
		delete(m.leases, resource)
		heldCount = len(m.leases)
	}
	m.opMu.Unlock()

	if err != nil {
		return err
	}
	if m.metrics != nil {
		m.metrics.SetLocksHeld(heldCount)
	}
	m.notifyNextWaiter(resource)
	return nil
}

// Check verifies at the last moment before a write (commit verification, push intent, worktree
// reset; Dev Plan §16.3) that token is the live, unexpired fencing token for resource. Stale or
// expired tokens fail with ErrStaleFencingToken (stale_fencing_token) and audit lock.stale_token.
func (m *Manager) Check(ctx context.Context, resource string, token int64) error {
	if resource == "" || token <= 0 {
		m.recordStaleToken(ctx, resource, token, 0, "invalid")
		return fmt.Errorf("locks: %w: invalid resource or token", ErrStaleFencingToken)
	}

	m.opMu.RLock()
	nowWall := m.clock.Now()
	nowMono := m.clock.Monotonic()
	var (
		row   lockRow
		found = true
	)
	err := m.store.Read(ctx, func(rd *store.Reader) error {
		var qerr error
		row, qerr = scanLockRow(rd.QueryRowContext(ctx, `
			SELECT resource, holder_turn_id, holder_boot_id, holder_pid,
			       fencing_token, lease_expires_at, heartbeat_at
			FROM lock WHERE resource = ?`, resource))
		if errors.Is(qerr, sql.ErrNoRows) {
			found = false
			return nil
		}
		return qerr
	})
	if err != nil {
		m.opMu.RUnlock()
		return fmt.Errorf("locks: check %q: %w", resource, err)
	}
	valid := found && row.fencingToken == token && !m.isExpiredLocked(row, nowWall, nowMono)
	m.opMu.RUnlock()

	if valid {
		return nil
	}
	reason := "not_held"
	if found && row.holderTurnID.Valid && row.holderTurnID.String != "" {
		if row.fencingToken != token {
			reason = "superseded"
		} else {
			reason = "expired"
		}
	}
	m.recordStaleToken(ctx, resource, token, row.fencingToken, reason)
	return fmt.Errorf("locks: %w: %q token %d (%s)", ErrStaleFencingToken, resource, token, reason)
}

func (m *Manager) recordStaleToken(ctx context.Context, resource string, presented, current int64, reason string) {
	if m.metrics != nil {
		m.metrics.IncStaleToken()
	}
	m.log.Warn("stale fencing token refused", "resource", resource,
		"presented_token", presented, "current_token", current, "reason", reason)
	if m.audit != nil {
		if err := m.audit.Record(ctx, AuditEvent{
			Action: "lock.stale_token",
			Actor:  "system",
			Target: resource,
			Detail: map[string]any{
				"resource":        resource,
				"presented_token": presented,
				"current_token":   current,
				"reason":          reason,
			},
		}); err != nil {
			m.log.Error("locks: audit lock.stale_token failed", "resource", resource, "err", err)
		}
	}
}

// ExpireBootLocks expires every lock held by a previous guildd boot ID (Master Plan 11.2, 11.4
// step 2). Fencing tokens are preserved so new acquisitions advance monotonically.
func (m *Manager) ExpireBootLocks(ctx context.Context) (int, error) {
	m.opMu.Lock()
	var expired int64
	err := m.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx, `
			UPDATE lock
			SET holder_turn_id = NULL, holder_boot_id = NULL, holder_pid = NULL,
			    lease_expires_at = NULL, heartbeat_at = NULL
			WHERE holder_turn_id IS NOT NULL
			  AND (holder_boot_id IS NULL OR holder_boot_id <> ?)`, m.bootID)
		if err != nil {
			return fmt.Errorf("locks: expire previous boot locks: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("locks: rows affected: %w", err)
		}
		expired = n
		return nil
	})
	m.opMu.Unlock()
	if err != nil {
		return 0, err
	}
	if m.metrics != nil {
		for range expired {
			m.metrics.IncExpired()
		}
	}
	return int(expired), nil
}

// ReleaseExpired implements AdminService.ReleaseExpiredLock (Master Plan 11.2, C18). It refuses
// any lock with a live heartbeat (ErrLockHeld); only expired locks can be released this way.
func (m *Manager) ReleaseExpired(ctx context.Context, actor, resource string, expectedToken int64) error {
	if resource == "" {
		return errors.New("locks: ReleaseExpired requires a non-empty resource")
	}

	m.opMu.Lock()
	nowWall := m.clock.Now()
	nowMono := m.clock.Monotonic()
	var prev lockRow
	var heldCount int

	err := m.store.Tx(ctx, func(w *store.Writer) error {
		row, err := scanLockRow(w.QueryRowContext(ctx, `
			SELECT resource, holder_turn_id, holder_boot_id, holder_pid,
			       fencing_token, lease_expires_at, heartbeat_at
			FROM lock WHERE resource = ?`, resource))
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (!row.holderTurnID.Valid || row.holderTurnID.String == "")) {
			return fmt.Errorf("locks: %w: %q", ErrNotFound, resource)
		}
		if err != nil {
			return fmt.Errorf("locks: read %q: %w", resource, err)
		}
		if expectedToken > 0 && row.fencingToken != expectedToken {
			return fmt.Errorf("locks: %w: %q has token %d, want %d", ErrStaleFencingToken, resource, row.fencingToken, expectedToken)
		}
		if !m.isExpiredLocked(row, nowWall, nowMono) {
			return &HeldError{
				Resource:       resource,
				HolderTurnID:   row.holderTurnID.String,
				HolderBootID:   row.holderBootID.String,
				HolderPID:      int(row.holderPID.Int64),
				FencingToken:   row.fencingToken,
				LeaseExpiresAt: row.leaseExpiresAt.Int64,
			}
		}
		prev = row
		_, err = w.ExecContext(ctx, `
			UPDATE lock
			SET holder_turn_id = NULL, holder_boot_id = NULL, holder_pid = NULL,
			    lease_expires_at = NULL, heartbeat_at = NULL
			WHERE resource = ? AND fencing_token = ?`,
			resource, row.fencingToken)
		if err != nil {
			return fmt.Errorf("locks: release expired %q: %w", resource, err)
		}
		return nil
	})
	if err == nil {
		delete(m.leases, resource)
		heldCount = len(m.leases)
	}
	m.opMu.Unlock()

	if err != nil {
		return err
	}
	if m.metrics != nil {
		m.metrics.SetLocksHeld(heldCount)
	}
	if m.audit != nil {
		if actor == "" {
			actor = "system"
		}
		if aerr := m.audit.Record(ctx, AuditEvent{
			Action: "lock.force_released",
			Actor:  actor,
			Target: resource,
			Detail: map[string]any{
				"resource":       resource,
				"fencing_token":  prev.fencingToken,
				"holder_turn_id": prev.holderTurnID.String,
				"holder_boot_id": prev.holderBootID.String,
			},
		}); aerr != nil {
			return fmt.Errorf("locks: audit lock.force_released: %w", aerr)
		}
	}
	m.notifyNextWaiter(resource)
	return nil
}

// List returns all currently held or expired (unreleased) locks ordered by resource.
func (m *Manager) List(ctx context.Context) ([]Lock, error) {
	m.opMu.RLock()
	defer m.opMu.RUnlock()

	nowWall := m.clock.Now()
	nowMono := m.clock.Monotonic()
	var out []Lock
	err := m.store.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `
			SELECT resource, holder_turn_id, holder_boot_id, holder_pid,
			       fencing_token, lease_expires_at, heartbeat_at
			FROM lock
			WHERE holder_turn_id IS NOT NULL
			ORDER BY resource`)
		if err != nil {
			return fmt.Errorf("locks: list: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			r, err := scanLockRow(rows)
			if err != nil {
				return fmt.Errorf("locks: scan: %w", err)
			}
			out = append(out, Lock{
				Resource:       r.resource,
				HolderTurnID:   r.holderTurnID.String,
				HolderBootID:   r.holderBootID.String,
				HolderPID:      int(r.holderPID.Int64),
				FencingToken:   r.fencingToken,
				LeaseExpiresAt: r.leaseExpiresAt.Int64,
				HeartbeatAt:    r.heartbeatAt.Int64,
				Expired:        m.isExpiredLocked(r, nowWall, nowMono),
			})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
