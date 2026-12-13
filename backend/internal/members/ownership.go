package members

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// DefaultOwnershipSweepInterval is the periodic interval for expiring lapsed 24 h transfers.
const DefaultOwnershipSweepInterval = time.Minute

// OwnershipTransferState values matching table `ownership_transfer.state` (0003_v6.sql).
const (
	OwnershipTransferPending   = "pending"
	OwnershipTransferAccepted  = "accepted"
	OwnershipTransferCancelled = "cancelled"
	OwnershipTransferExpired   = "expired"
)

// OwnershipTransfer represents one row of table `ownership_transfer` (R29, WP-181 step 6).
type OwnershipTransfer struct {
	ID         string
	FromID     string
	FromName   string
	ToID       string
	ToName     string
	StartedAt  int64
	ExpiresAt  int64
	State      string
	ResolvedAt *int64
}

// HubOwner represents the single row of table `hub_owner` (R29, Master Plan 8.5).
type HubOwner struct {
	MemberID        string
	MemberName      string
	Since           int64
	TransferredFrom string
}

// StartOwnershipTransferInput specifies AdminService.StartOwnershipTransfer (hub_owner only).
type StartOwnershipTransferInput struct {
	ActorID    string
	ClientKind identity.ClientKind
	ToMemberID string
}

// AcceptOwnershipTransferInput specifies AdminService.AcceptOwnershipTransfer (target only, within 24 h).
type AcceptOwnershipTransferInput struct {
	ActorID    string
	ClientKind identity.ClientKind
	TransferID string
}

// AcceptOwnershipTransferResult is returned by AcceptOwnershipTransfer.
type AcceptOwnershipTransferResult struct {
	Owner    HubOwner
	Transfer OwnershipTransfer
}

// CancelOwnershipTransferInput specifies cancellation of a pending ownership transfer by the owner.
type CancelOwnershipTransferInput struct {
	ActorID    string
	ClientKind identity.ClientKind
	TransferID string
	Reason     string
}

// StartOwnershipTransfer starts a 24-hour hub ownership transfer from the current hub_owner to an
// active super_admin target. It blocks concurrent pending transfers with
// `failed_precondition/ownership_transfer_pending`, creates a P09 Inbox notification and `me` event
// plus a bilingual Feishu DM card, emits `ownership.transfer_started`, and records an audit row.
func (s *Service) StartOwnershipTransfer(ctx context.Context, in StartOwnershipTransferInput) (OwnershipTransfer, error) {
	if strings.TrimSpace(in.ActorID) == "" {
		return OwnershipTransfer{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if strings.TrimSpace(in.ToMemberID) == "" {
		return OwnershipTransfer{}, newError(ErrInvalidArgument, "to_member_id is required", nil)
	}
	if isMobileOrH5Client(in.ClientKind) {
		err := newError(ErrDesktopRequired, "starting an ownership transfer requires a desktop client", nil)
		s.auditRefusal(ctx, "ownership.transfer_refused", in.ActorID, in.ToMemberID, err)
		return OwnershipTransfer{}, err
	}

	now := s.now().UTC()
	nowMs := now.UnixMilli()
	expiresAt := now.Add(s.cfg.OwnershipTransferTTL)
	expiresMs := expiresAt.UnixMilli()

	var (
		created        OwnershipTransfer
		expiredStale   []OwnershipTransfer
		targetOpenID   string
		targetLang     string
		transferCard   map[string]any
		transferCardID = "otr_" + ulid.Make().String()
	)

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		actorStatus, _, _, _, err := loadActorAuthorityTx(ctx, w, in.ActorID, nowMs)
		if err != nil {
			return err
		}
		if actorStatus != "active" {
			return newError(ErrMemberDeactivated, "caller account is not active", nil)
		}

		var ownerID string
		if err := w.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&ownerID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return newError(ErrOwnerOnly, "hub has no configured owner", nil)
			}
			return fmt.Errorf("read hub_owner: %w", err)
		}
		if ownerID != in.ActorID {
			return newError(ErrOwnerOnly, "only the current hub owner may start an ownership transfer", nil)
		}

		// Expire any stale pending transfer that already passed its 24 h deadline so it does not
		// falsely block a fresh transfer.
		stale, err := expirePendingTransfersTx(ctx, w, nowMs)
		if err != nil {
			return err
		}
		expiredStale = stale

		// Enforce single concurrent pending transfer (WP-181 step 6, contracts/errors.md).
		var pendingID string
		err = w.QueryRowContext(ctx, `SELECT id FROM ownership_transfer WHERE state = 'pending' LIMIT 1`).Scan(&pendingID)
		if err == nil && pendingID != "" {
			return newError(ErrOwnershipTransferPending, fmt.Sprintf("ownership transfer %s is already pending", pendingID), nil)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check pending ownership_transfer: %w", err)
		}

		if in.ToMemberID == in.ActorID {
			return newError(ErrTransferTargetInvalid, "cannot transfer ownership to yourself", nil)
		}
		target, err := loadMemberTx(ctx, w, in.ToMemberID, nowMs)
		if err != nil {
			return err
		}
		if target.Status != "active" || !hasActiveRoleScope(target.Roles, identity.RoleSuperAdmin, identity.ScopeAll) {
			return newError(ErrTransferTargetInvalid, "ownership transfer target must be an active super_admin", nil)
		}

		var fromName string
		if err := w.QueryRowContext(ctx, `SELECT name FROM member WHERE id = ?`, in.ActorID).Scan(&fromName); err != nil {
			return fmt.Errorf("read owner display name: %w", err)
		}

		if _, err := w.ExecContext(ctx, `
			INSERT INTO ownership_transfer (id, from_member_id, to_member_id, started_at, expires_at, state, resolved_at)
			VALUES (?, ?, ?, ?, ?, 'pending', NULL)`,
			transferCardID, in.ActorID, in.ToMemberID, nowMs, expiresMs); err != nil {
			return fmt.Errorf("insert ownership_transfer: %w", err)
		}

		created = OwnershipTransfer{
			ID:        transferCardID,
			FromID:    in.ActorID,
			FromName:  fromName,
			ToID:      target.ID,
			ToName:    target.Name,
			StartedAt: nowMs,
			ExpiresAt: expiresMs,
			State:     OwnershipTransferPending,
		}

		// Create P09 Inbox notification row + `me:<target>` notification.added event.
		ntfID := "ntf_" + ulid.Make().String()
		if _, err := w.ExecContext(ctx, `
			INSERT INTO notification (id, member_id, kind, ref, state, held_until, at)
			VALUES (?, ?, 'ownership_transfer', ?, 'unread', NULL, ?)`,
			ntfID, target.ID, transferCardID, nowMs); err != nil {
			return fmt.Errorf("insert ownership transfer notification: %w", err)
		}
		ntfProto := &v1.Notification{
			Id:       ntfID,
			Kind:     "ownership_transfer",
			Ref:      transferCardID,
			State:    v1.NotificationState_NOTIFICATION_STATE_UNREAD,
			At:       nowMs,
			TitleKey: "owner.transfer.card",
			Params: map[string]string{
				"owner": fromName,
				"hours": fmt.Sprintf("%d", int(s.cfg.OwnershipTransferTTL.Hours())),
			},
			Link: "guildhall://admin/ownership/" + transferCardID,
		}
		if err := appendNotificationEventTx(ctx, w, "me:"+target.ID, "notification.added", ntfProto); err != nil {
			return err
		}

		// Emit ownership.transfer_started on `hub` and `me:<target>` (stream.proto:419).
		if err := appendOwnershipEventTx(ctx, w, "hub", "ownership.transfer_started", created); err != nil {
			return err
		}
		if err := appendOwnershipEventTx(ctx, w, "me:"+target.ID, "ownership.transfer_started", created); err != nil {
			return err
		}

		targetOpenID = target.FeishuOpenID
		targetLang = target.Language
		transferCard = BuildOwnershipTransferCard(targetLang, s.cfg.DeepLinks, OwnershipTransferCardData{
			TransferID: transferCardID,
			FromName:   fromName,
			ExpiresAt:  expiresAt,
		})
		if s.deps.Outbox != nil && targetOpenID != "" {
			if err := s.deps.Outbox.PlanNoticeCard(
				ctx, w, "ownership_transfer", transferCardID, in.ActorID, targetOpenID, targetLang, transferCard,
				"ownership_transfer:"+transferCardID,
			); err != nil {
				return fmt.Errorf("plan ownership transfer card outbox intent: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		s.auditRefusal(ctx, "ownership.transfer_refused", in.ActorID, in.ToMemberID, err)
		return OwnershipTransfer{}, err
	}

	s.auditExpiredTransfers(ctx, expiredStale)

	if s.deps.Cards != nil && s.deps.Outbox == nil && targetOpenID != "" && transferCard != nil {
		if _, serr := s.deps.Cards.SendCard(ctx, targetOpenID, targetLang, transferCard, "otr_"+transferCardID); serr != nil {
			s.deps.Logger.Warn("members: failed to send Feishu ownership transfer card",
				"transfer_id", transferCardID, "target_id", in.ToMemberID, "err", serr)
		}
	}

	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: "ownership.transfer_started",
		Actor:  in.ActorID,
		Target: created.ID,
		Detail: map[string]any{
			"transfer_id":    created.ID,
			"from_member_id": created.FromID,
			"to_member_id":   created.ToID,
			"expires_at":     created.ExpiresAt,
		},
	})
	return created, nil
}

// AcceptOwnershipTransfer completes a pending ownership transfer when invoked by the target
// super_admin before its 24 h expiry. Atomically moves `hub_owner` with `transferred_from` set,
// keeps the previous owner as `super_admin`, bumps roles_version & reauthorizes both accounts,
// emits `ownership.transferred`, and records an audit row.
func (s *Service) AcceptOwnershipTransfer(ctx context.Context, in AcceptOwnershipTransferInput) (AcceptOwnershipTransferResult, error) {
	if strings.TrimSpace(in.ActorID) == "" {
		return AcceptOwnershipTransferResult{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if strings.TrimSpace(in.TransferID) == "" {
		return AcceptOwnershipTransferResult{}, newError(ErrInvalidArgument, "transfer_id is required", nil)
	}

	nowMs := s.now().UTC().UnixMilli()
	var (
		justExpired *OwnershipTransfer
		accepted    OwnershipTransfer
		newOwner    HubOwner
	)

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		tr, err := loadOwnershipTransferTx(ctx, w, in.TransferID)
		if err != nil {
			return err
		}

		// Hard invariant (R29/R30): initiator cannot accept/confirm their own transfer.
		if in.ActorID == tr.FromID {
			return newError(ErrSelfConfirm, "the initiating owner cannot accept their own ownership transfer", nil)
		}
		if in.ActorID != tr.ToID {
			return newError(ErrRoleDenied, "only the transfer target may accept this ownership transfer", nil)
		}

		target, err := loadMemberTx(ctx, w, in.ActorID, nowMs)
		if err != nil {
			return err
		}
		if target.Status != "active" {
			return newError(ErrMemberDeactivated, "caller account is not active", nil)
		}

		if tr.State == OwnershipTransferExpired {
			return newError(ErrTransferExpired, "ownership transfer passed its 24 h expiry", nil)
		}
		if tr.State == OwnershipTransferPending && nowMs >= tr.ExpiresAt {
			if err := markTransferExpiredTx(ctx, w, &tr, nowMs); err != nil {
				return err
			}
			cp := tr
			justExpired = &cp
			return nil // commit the expiry transition cleanly before returning ErrTransferExpired
		}
		if tr.State != OwnershipTransferPending {
			return newError(ErrInvalidArgument, fmt.Sprintf("ownership transfer %s is already %s", tr.ID, tr.State), nil)
		}

		if !hasActiveRoleScope(target.Roles, identity.RoleSuperAdmin, identity.ScopeAll) {
			return newError(ErrTransferTargetInvalid, "transfer target must still hold an active super_admin role", nil)
		}

		var currentOwner string
		if err := w.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&currentOwner); err != nil {
			return fmt.Errorf("read hub_owner: %w", err)
		}
		if currentOwner != tr.FromID {
			return newError(ErrInvalidArgument, "hub owner changed since transfer was initiated", nil)
		}

		res, err := w.ExecContext(ctx, `
			UPDATE ownership_transfer
			SET state = 'accepted', resolved_at = ?
			WHERE id = ? AND state = 'pending'`, nowMs, tr.ID)
		if err != nil {
			return fmt.Errorf("accept ownership_transfer %s: %w", tr.ID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return newError(ErrInvalidArgument, fmt.Sprintf("ownership transfer %s is no longer pending", tr.ID), nil)
		}

		// Move hub_owner to target, setting transferred_from = old owner.
		// The old owner's `super_admin` grant in `role_grant` is preserved untouched (WP-181 step 6).
		if _, err := w.ExecContext(ctx, `
			UPDATE hub_owner
			SET member_id = ?, since = ?, transferred_from = ?
			WHERE id = 1`, tr.ToID, nowMs, tr.FromID); err != nil {
			return fmt.Errorf("update hub_owner: %w", err)
		}

		if err := markTransferNotificationReadTx(ctx, w, tr.ToID, tr.ID, nowMs); err != nil {
			return err
		}

		resolved := nowMs
		tr.State = OwnershipTransferAccepted
		tr.ResolvedAt = &resolved
		accepted = tr
		newOwner = HubOwner{
			MemberID:        tr.ToID,
			MemberName:      target.Name,
			Since:           nowMs,
			TransferredFrom: tr.FromID,
		}

		if err := appendOwnershipEventTx(ctx, w, "hub", "ownership.transferred", accepted); err != nil {
			return err
		}
		if err := appendOwnershipEventTx(ctx, w, "me:"+tr.ToID, "ownership.transferred", accepted); err != nil {
			return err
		}
		if err := appendOwnershipEventTx(ctx, w, "me:"+tr.FromID, "ownership.transferred", accepted); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		s.auditRefusal(ctx, "ownership.transfer_accept_refused", in.ActorID, in.TransferID, err)
		return AcceptOwnershipTransferResult{}, err
	}

	if justExpired != nil {
		s.auditExpiredTransfers(ctx, []OwnershipTransfer{*justExpired})
		return AcceptOwnershipTransferResult{}, newError(ErrTransferExpired, "ownership transfer passed its 24 h expiry", nil)
	}

	// Bump roles_version and reauthorize both old and new owners (Master Plan C7).
	s.identity.NotifyMemberRolesChanged(ctx, accepted.FromID)
	s.identity.NotifyMemberRolesChanged(ctx, accepted.ToID)

	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: "ownership.transferred",
		Actor:  accepted.ToID,
		Target: accepted.ID,
		Detail: map[string]any{
			"transfer_id":    accepted.ID,
			"from_member_id": accepted.FromID,
			"to_member_id":   accepted.ToID,
			"since":          newOwner.Since,
		},
	})

	return AcceptOwnershipTransferResult{
		Owner:    newOwner,
		Transfer: accepted,
	}, nil
}

// CancelOwnershipTransfer lets the initiating hub_owner cancel a pending transfer before acceptance.
func (s *Service) CancelOwnershipTransfer(ctx context.Context, in CancelOwnershipTransferInput) (OwnershipTransfer, error) {
	in.Reason = strings.TrimSpace(in.Reason)
	if strings.TrimSpace(in.ActorID) == "" {
		return OwnershipTransfer{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if strings.TrimSpace(in.TransferID) == "" {
		return OwnershipTransfer{}, newError(ErrInvalidArgument, "transfer_id is required", nil)
	}
	if isMobileOrH5Client(in.ClientKind) {
		return OwnershipTransfer{}, newError(ErrDesktopRequired, "cancelling an ownership transfer requires a desktop client", nil)
	}

	nowMs := s.now().UTC().UnixMilli()
	var cancelled OwnershipTransfer

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		tr, err := loadOwnershipTransferTx(ctx, w, in.TransferID)
		if err != nil {
			return err
		}
		if tr.FromID != in.ActorID {
			return newError(ErrOwnerOnly, "only the initiating owner may cancel this ownership transfer", nil)
		}
		if tr.State != OwnershipTransferPending {
			return newError(ErrInvalidArgument, fmt.Sprintf("ownership transfer %s is already %s", tr.ID, tr.State), nil)
		}
		if _, err := w.ExecContext(ctx, `
			UPDATE ownership_transfer SET state = 'cancelled', resolved_at = ?
			WHERE id = ? AND state = 'pending'`, nowMs, tr.ID); err != nil {
			return fmt.Errorf("cancel ownership_transfer %s: %w", tr.ID, err)
		}
		if err := markTransferNotificationReadTx(ctx, w, tr.ToID, tr.ID, nowMs); err != nil {
			return err
		}
		resolved := nowMs
		tr.State = OwnershipTransferCancelled
		tr.ResolvedAt = &resolved
		cancelled = tr
		return appendOwnershipTerminalEventTx(ctx, w, "ownership.transfer_cancelled", cancelled)
	})
	if err != nil {
		return OwnershipTransfer{}, err
	}

	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: "ownership.transfer_cancelled",
		Actor:  in.ActorID,
		Target: cancelled.ID,
		Detail: map[string]any{
			"transfer_id":    cancelled.ID,
			"from_member_id": cancelled.FromID,
			"to_member_id":   cancelled.ToID,
			"reason":         in.Reason,
		},
	})
	return cancelled, nil
}

// SweepExpiredOwnershipTransfers marks every pending ownership transfer past its 24 h expiry as
// `expired`, clears its P09 inbox notification, emits expiry events, and writes audit rows.
func (s *Service) SweepExpiredOwnershipTransfers(ctx context.Context) ([]OwnershipTransfer, error) {
	nowMs := s.now().UTC().UnixMilli()
	var expired []OwnershipTransfer

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var err error
		expired, err = expirePendingTransfersTx(ctx, w, nowMs)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("members: sweep expired ownership transfers: %w", err)
	}

	s.auditExpiredTransfers(ctx, expired)
	return expired, nil
}

// RunOwnershipTransferSweeper runs SweepExpiredOwnershipTransfers on interval (default 1 min)
// until ctx is cancelled.
func (s *Service) RunOwnershipTransferSweeper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultOwnershipSweepInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.SweepExpiredOwnershipTransfers(ctx); err != nil && ctx.Err() == nil {
				s.deps.Logger.Warn("members: periodic ownership transfer sweep failed", "err", err)
			}
		}
	}
}

// GetHubOwner returns the current hub_owner row (or ErrNotFound if hub is uninitialized).
func (s *Service) GetHubOwner(ctx context.Context) (HubOwner, error) {
	var owner HubOwner
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var tf sql.NullString
		err := r.QueryRowContext(ctx, `
			SELECT ho.member_id, COALESCE(m.name, ''), ho.since, ho.transferred_from
			FROM hub_owner ho
			LEFT JOIN member m ON m.id = ho.member_id
			WHERE ho.id = 1`).Scan(&owner.MemberID, &owner.MemberName, &owner.Since, &tf)
		if errors.Is(err, sql.ErrNoRows) {
			return newError(ErrNotFound, "hub owner not initialized", nil)
		}
		if err != nil {
			return fmt.Errorf("read hub_owner: %w", err)
		}
		owner.TransferredFrom = tf.String
		return nil
	})
	if err != nil {
		return HubOwner{}, err
	}
	return owner, nil
}

// GetOwnershipTransfer fetches a transfer row by ID.
func (s *Service) GetOwnershipTransfer(ctx context.Context, transferID string) (OwnershipTransfer, error) {
	if strings.TrimSpace(transferID) == "" {
		return OwnershipTransfer{}, newError(ErrInvalidArgument, "transfer_id is required", nil)
	}
	var tr OwnershipTransfer
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		tr, err = loadOwnershipTransferTx(ctx, r, transferID)
		return err
	})
	return tr, err
}

// GetPendingOwnershipTransfer returns the currently active (unexpired) pending ownership transfer,
// or nil if none is pending.
func (s *Service) GetPendingOwnershipTransfer(ctx context.Context) (*OwnershipTransfer, error) {
	nowMs := s.now().UTC().UnixMilli()
	var out *OwnershipTransfer
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var id string
		err := r.QueryRowContext(ctx,
			`SELECT id FROM ownership_transfer WHERE state = 'pending' AND expires_at > ? LIMIT 1`, nowMs).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		tr, err := loadOwnershipTransferTx(ctx, r, id)
		if err != nil {
			return err
		}
		out = &tr
		return nil
	})
	return out, err
}

// ---------- ownership transfer SQL & event helpers ----------

func loadOwnershipTransferTx(ctx context.Context, q sqlQuerier, transferID string) (OwnershipTransfer, error) {
	var (
		tr       OwnershipTransfer
		resolved sql.NullInt64
	)
	err := q.QueryRowContext(ctx, `
		SELECT ot.id, ot.from_member_id, COALESCE(fm.name, ''), ot.to_member_id, COALESCE(tm.name, ''),
		       ot.started_at, ot.expires_at, ot.state, ot.resolved_at
		FROM ownership_transfer ot
		LEFT JOIN member fm ON fm.id = ot.from_member_id
		LEFT JOIN member tm ON tm.id = ot.to_member_id
		WHERE ot.id = ?`, transferID).Scan(
		&tr.ID, &tr.FromID, &tr.FromName, &tr.ToID, &tr.ToName,
		&tr.StartedAt, &tr.ExpiresAt, &tr.State, &resolved,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return OwnershipTransfer{}, newError(ErrNotFound, fmt.Sprintf("ownership transfer %q not found", transferID), nil)
	}
	if err != nil {
		return OwnershipTransfer{}, fmt.Errorf("load ownership_transfer %s: %w", transferID, err)
	}
	if resolved.Valid {
		v := resolved.Int64
		tr.ResolvedAt = &v
	}
	return tr, nil
}

func expirePendingTransfersTx(ctx context.Context, w *store.Writer, nowMs int64) ([]OwnershipTransfer, error) {
	rows, err := w.QueryContext(ctx, `
		SELECT id FROM ownership_transfer
		WHERE state = 'pending' AND expires_at <= ?
		ORDER BY started_at ASC`, nowMs)
	if err != nil {
		return nil, fmt.Errorf("query expired ownership transfers: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	expired := make([]OwnershipTransfer, 0, len(ids))
	for _, id := range ids {
		tr, err := loadOwnershipTransferTx(ctx, w, id)
		if err != nil {
			return nil, err
		}
		if err := markTransferExpiredTx(ctx, w, &tr, nowMs); err != nil {
			return nil, err
		}
		expired = append(expired, tr)
	}
	return expired, nil
}

func markTransferExpiredTx(ctx context.Context, w *store.Writer, tr *OwnershipTransfer, nowMs int64) error {
	res, err := w.ExecContext(ctx, `
		UPDATE ownership_transfer SET state = 'expired', resolved_at = ?
		WHERE id = ? AND state = 'pending'`, nowMs, tr.ID)
	if err != nil {
		return fmt.Errorf("expire ownership_transfer %s: %w", tr.ID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	resolved := nowMs
	tr.State = OwnershipTransferExpired
	tr.ResolvedAt = &resolved

	if err := markTransferNotificationReadTx(ctx, w, tr.ToID, tr.ID, nowMs); err != nil {
		return err
	}
	return appendOwnershipTerminalEventTx(ctx, w, "ownership.transfer_expired", *tr)
}

func markTransferNotificationReadTx(ctx context.Context, w *store.Writer, memberID, transferID string, nowMs int64) error {
	var ntfID string
	err := w.QueryRowContext(ctx, `
		SELECT id FROM notification
		WHERE member_id = ? AND kind = 'ownership_transfer' AND ref = ?
		ORDER BY at DESC LIMIT 1`, memberID, transferID).Scan(&ntfID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find ownership transfer notification: %w", err)
	}
	if _, err := w.ExecContext(ctx,
		`UPDATE notification SET state = 'read' WHERE id = ?`, ntfID); err != nil {
		return fmt.Errorf("mark notification %s read: %w", ntfID, err)
	}
	return appendNotificationEventTx(ctx, w, "me:"+memberID, "notification.updated", &v1.Notification{
		Id:    ntfID,
		Kind:  "ownership_transfer",
		Ref:   transferID,
		State: v1.NotificationState_NOTIFICATION_STATE_READ,
		At:    nowMs,
	})
}

func (s *Service) auditExpiredTransfers(ctx context.Context, expired []OwnershipTransfer) {
	for _, tr := range expired {
		_ = s.deps.Audit.Record(ctx, AuditEvent{
			Action: "ownership.transfer_expired",
			Actor:  "system",
			Target: tr.ID,
			Detail: map[string]any{
				"transfer_id":    tr.ID,
				"from_member_id": tr.FromID,
				"to_member_id":   tr.ToID,
				"expires_at":     tr.ExpiresAt,
				"reason":         "expired",
			},
		})
	}
}

func hasActiveRoleScope(grants []identity.RoleGrant, role identity.Role, scope string) bool {
	for _, g := range grants {
		if g.Role == role && g.Scope == scope {
			return true
		}
	}
	return false
}

func appendOwnershipEventTx(ctx context.Context, w *store.Writer, topic, eventType string, tr OwnershipTransfer) error {
	op := &v1.OwnershipPayload{
		Transfer: OwnershipTransferToProto(tr),
	}
	ev := &v1.Event{}
	switch eventType {
	case "ownership.transfer_started":
		ev.Payload = &v1.Event_OwnershipTransferStarted{OwnershipTransferStarted: op}
	case "ownership.transferred":
		ev.Payload = &v1.Event_OwnershipTransferred{OwnershipTransferred: op}
	default:
		return fmt.Errorf("members: unsupported typed ownership event %q", eventType)
	}
	raw, err := proto.Marshal(ev)
	if err != nil {
		return fmt.Errorf("marshal %s event: %w", eventType, err)
	}
	if _, err := w.AppendEvent(ctx, topic, eventType, raw); err != nil {
		return fmt.Errorf("append %s event on %s: %w", eventType, topic, err)
	}
	return nil
}

func appendOwnershipTerminalEventTx(ctx context.Context, w *store.Writer, eventType string, tr OwnershipTransfer) error {
	raw, err := json.Marshal(map[string]any{
		"transfer_id":    tr.ID,
		"from_member_id": tr.FromID,
		"to_member_id":   tr.ToID,
		"state":          tr.State,
		"resolved_at":    tr.ResolvedAt,
	})
	if err != nil {
		return err
	}
	if _, err := w.AppendEvent(ctx, "hub", eventType, raw); err != nil {
		return fmt.Errorf("append %s event: %w", eventType, err)
	}
	if _, err := w.AppendEvent(ctx, "me:"+tr.ToID, eventType, raw); err != nil {
		return fmt.Errorf("append %s event on me: %w", eventType, err)
	}
	return nil
}

func appendNotificationEventTx(ctx context.Context, w *store.Writer, topic, eventType string, ntf *v1.Notification) error {
	np := &v1.NotificationPayload{Notification: ntf}
	ev := &v1.Event{}
	switch eventType {
	case "notification.added":
		ev.Payload = &v1.Event_NotificationAdded{NotificationAdded: np}
	case "notification.updated":
		ev.Payload = &v1.Event_NotificationUpdated{NotificationUpdated: np}
	default:
		return fmt.Errorf("members: unsupported notification event %q", eventType)
	}
	raw, err := proto.Marshal(ev)
	if err != nil {
		return fmt.Errorf("marshal %s event: %w", eventType, err)
	}
	if _, err := w.AppendEvent(ctx, topic, eventType, raw); err != nil {
		return fmt.Errorf("append %s event on %s: %w", eventType, topic, err)
	}
	return nil
}
