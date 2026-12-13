package reports

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// FocusStatus describes a member's P15 focus / notification-hold status (Master Plan 2.1 P15, WP-202).
type FocusStatus struct {
	MemberID              string `json:"member_id"`
	Active                bool   `json:"active"`
	FocusUntil            *int64 `json:"focus_until,omitempty"` // ms UTC; nil when not focused
	ReleasedNotifications int64  `json:"released_notifications,omitempty"`
}

// FocusNotificationInput creates one notification row subject to P15 focus status hold rules.
type FocusNotificationInput struct {
	MemberID   string
	Kind       string // e.g. "tag", "needs_input", "job_ended", "alert_routed"
	Ref        string
	IsCritical bool // true for P0 / critical alerts -> ALWAYS bypasses focus hold!
	At         time.Time
}

// NotificationRecord represents one persisted row in SQLite table `notification`.
type NotificationRecord struct {
	ID        string `json:"id"`
	MemberID  string `json:"member_id"`
	Kind      string `json:"kind"`
	Ref       string `json:"ref"`
	State     string `json:"state"` // "unread" | "held" | "read"
	HeldUntil *int64 `json:"held_until,omitempty"`
	At        int64  `json:"at"`
}

// SetFocusUntil enables P15 focus status for memberID until `until`, holding non-critical
// notifications while ALWAYS allowing P0 / critical alerts through (Master Plan 2.1 P15, WP-202).
// Passing a zero time delegates cleanly to ClearFocus.
func (s *Service) SetFocusUntil(ctx context.Context, memberID string, until time.Time) (FocusStatus, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return FocusStatus{}, errUnauthenticated("member_id is required")
	}
	if until.IsZero() {
		return s.ClearFocus(ctx, memberID)
	}
	now := s.clock.Now().UTC()
	untilUTC := until.UTC()
	if !untilUTC.After(now) {
		return FocusStatus{}, errInvalidArgument("focus_until must be in the future (use ClearFocus to clear)")
	}
	untilMs := untilUTC.UnixMilli()

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var oldFocus sql.NullInt64
		qerr := w.QueryRowContext(ctx, `SELECT focus_until FROM member WHERE id = ?`, memberID).Scan(&oldFocus)
		if errors.Is(qerr, sql.ErrNoRows) {
			return errNotFound("member")
		}
		if qerr != nil {
			return fmt.Errorf("reports: load member %s focus_until: %w", memberID, qerr)
		}
		if _, err := w.ExecContext(ctx, `UPDATE member SET focus_until = ? WHERE id = ?`, untilMs, memberID); err != nil {
			return fmt.Errorf("reports: update member %s focus_until: %w", memberID, err)
		}
		var oldVal any
		if oldFocus.Valid && oldFocus.Int64 > 0 {
			oldVal = oldFocus.Int64
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  memberID,
			Action: "member.focus_updated",
			Target: memberID,
			Details: map[string]any{
				"old_focus_until": oldVal,
				"new_focus_until": untilMs,
			},
		})
	})
	if err != nil {
		return FocusStatus{}, err
	}
	return FocusStatus{
		MemberID:   memberID,
		Active:     true,
		FocusUntil: &untilMs,
	}, nil
}

// ClearFocus clears memberID's P15 focus status (`member.focus_until = NULL`) and atomically
// releases any currently `held` notifications back to `unread`.
func (s *Service) ClearFocus(ctx context.Context, memberID string) (FocusStatus, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return FocusStatus{}, errUnauthenticated("member_id is required")
	}

	var released int64
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var oldFocus sql.NullInt64
		qerr := w.QueryRowContext(ctx, `SELECT focus_until FROM member WHERE id = ?`, memberID).Scan(&oldFocus)
		if errors.Is(qerr, sql.ErrNoRows) {
			return errNotFound("member")
		}
		if qerr != nil {
			return fmt.Errorf("reports: load member %s focus_until: %w", memberID, qerr)
		}
		if _, err := w.ExecContext(ctx, `UPDATE member SET focus_until = NULL WHERE id = ?`, memberID); err != nil {
			return fmt.Errorf("reports: clear member %s focus_until: %w", memberID, err)
		}
		res, err := w.ExecContext(ctx, `
			UPDATE notification
			SET state = 'unread', held_until = NULL
			WHERE member_id = ? AND LOWER(state) = 'held'`, memberID,
		)
		if err != nil {
			return fmt.Errorf("reports: release held notifications for %s: %w", memberID, err)
		}
		released, _ = res.RowsAffected()

		var oldVal any
		if oldFocus.Valid && oldFocus.Int64 > 0 {
			oldVal = oldFocus.Int64
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  memberID,
			Action: "member.focus_updated",
			Target: memberID,
			Details: map[string]any{
				"old_focus_until":        oldVal,
				"new_focus_until":        nil,
				"released_notifications": released,
			},
		})
	})
	if err != nil {
		return FocusStatus{}, err
	}
	return FocusStatus{
		MemberID:              memberID,
		Active:                false,
		FocusUntil:            nil,
		ReleasedNotifications: released,
	}, nil
}

// GetFocusStatus reads memberID's effective P15 focus status at `now` (defaults to Service clock).
func (s *Service) GetFocusStatus(ctx context.Context, memberID string, now time.Time) (FocusStatus, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return FocusStatus{}, errInvalidArgument("member_id is required")
	}
	if now.IsZero() {
		now = s.clock.Now()
	}
	nowMs := now.UTC().UnixMilli()

	var focusUntil sql.NullInt64
	err := s.store.Read(ctx, func(r *store.Reader) error {
		qerr := r.QueryRowContext(ctx, `SELECT focus_until FROM member WHERE id = ?`, memberID).Scan(&focusUntil)
		if errors.Is(qerr, sql.ErrNoRows) {
			return errNotFound("member")
		}
		return qerr
	})
	if err != nil {
		return FocusStatus{}, err
	}
	if focusUntil.Valid && focusUntil.Int64 > nowMs {
		v := focusUntil.Int64
		return FocusStatus{
			MemberID:   memberID,
			Active:     true,
			FocusUntil: &v,
		}, nil
	}
	return FocusStatus{
		MemberID: memberID,
		Active:   false,
	}, nil
}

// IsNotificationHeld reports whether a notification for memberID at `now` should be held by P15
// focus status.
//
// Hard invariant (WP-202, Master Plan 2.1 P15): when isCritical is true (P0 / critical alerts),
// notifications are NEVER held — IsNotificationHeld ALWAYS returns (false, 0, nil).
func (s *Service) IsNotificationHeld(ctx context.Context, memberID string, now time.Time, isCritical bool) (held bool, heldUntil int64, err error) {
	if isCritical {
		return false, 0, nil
	}
	st, err := s.GetFocusStatus(ctx, memberID, now)
	if err != nil {
		return false, 0, err
	}
	if st.Active && st.FocusUntil != nil {
		return true, *st.FocusUntil, nil
	}
	return false, 0, nil
}

// QueueNotificationWithFocus inserts a notification row applying P15 focus hold rules:
//   - Critical (P0) notifications ALWAYS bypass focus and are inserted with `state = 'unread'`.
//   - Non-critical notifications during an active focus window are inserted with `state = 'held'`
//     and `held_until = focus_until`.
//   - Non-critical notifications outside a focus window are inserted with `state = 'unread'`.
func (s *Service) QueueNotificationWithFocus(ctx context.Context, in FocusNotificationInput) (NotificationRecord, error) {
	memberID := strings.TrimSpace(in.MemberID)
	kind := strings.TrimSpace(in.Kind)
	if memberID == "" {
		return NotificationRecord{}, errInvalidArgument("member_id is required")
	}
	if kind == "" {
		return NotificationRecord{}, errInvalidArgument("kind is required")
	}
	at := in.At
	if at.IsZero() {
		at = s.clock.Now()
	}
	atMs := at.UTC().UnixMilli()

	held, heldUntil, err := s.IsNotificationHeld(ctx, memberID, at, in.IsCritical)
	if err != nil {
		return NotificationRecord{}, err
	}

	id := "ntf_" + ulid.Make().String()
	state := "unread"
	var heldArg any
	var heldPtr *int64
	if held {
		state = "held"
		heldArg = heldUntil
		v := heldUntil
		heldPtr = &v
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO notification (id, member_id, kind, ref, state, held_until, at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, memberID, kind, strings.TrimSpace(in.Ref), state, heldArg, atMs,
		)
		return err
	})
	if err != nil {
		return NotificationRecord{}, fmt.Errorf("reports: insert focus notification: %w", err)
	}
	return NotificationRecord{
		ID:        id,
		MemberID:  memberID,
		Kind:      kind,
		Ref:       strings.TrimSpace(in.Ref),
		State:     state,
		HeldUntil: heldPtr,
		At:        atMs,
	}, nil
}

// ReleaseExpiredHeldNotifications transitions all `held` notifications whose `held_until <= now`
// back to `unread` and clears `held_until`.
func (s *Service) ReleaseExpiredHeldNotifications(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = s.clock.Now()
	}
	nowMs := now.UTC().UnixMilli()
	var released int64
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx, `
			UPDATE notification
			SET state = 'unread', held_until = NULL
			WHERE LOWER(state) = 'held' AND held_until IS NOT NULL AND held_until <= ?`,
			nowMs,
		)
		if err != nil {
			return fmt.Errorf("reports: release expired held notifications: %w", err)
		}
		released, _ = res.RowsAffected()
		return nil
	})
	return released, err
}
