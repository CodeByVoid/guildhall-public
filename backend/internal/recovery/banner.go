package recovery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// SideEffectSummary describes one external side effect shown inside an Interrupted thread banner
// (Master Plan 11.3, 11.4, Part 20 C19; P05 Thread UI & RPCs).
type SideEffectSummary struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Target     string `json:"target"`
	State      string `json:"state"` // "Confirmed" | "Uncertain" | "Planned" | "Failed"
	OriginKind string `json:"origin_kind,omitempty"`
	OriginID   string `json:"origin_id,omitempty"`
	Attempts   int    `json:"attempts"`
	Result     string `json:"result,omitempty"`
	CreatedAt  int64  `json:"created_at"`
	UpdatedAt  int64  `json:"updated_at"`
}

// InterruptedBanner is the deterministic per-thread summary consumed by P05 Thread UI and RPCs
// whenever a thread is Interrupted and waiting for a person to press Continue or Restart.
type InterruptedBanner struct {
	ThreadID           string              `json:"thread_id"`
	TurnID             string              `json:"turn_id,omitempty"`
	Reason             string              `json:"reason,omitempty"`
	InterruptedAt      int64               `json:"interrupted_at,omitempty"`
	Confirmed          []SideEffectSummary `json:"confirmed"`
	Uncertain          []SideEffectSummary `json:"uncertain"`
	Planned            []SideEffectSummary `json:"planned"`
	ConfirmedIDs       []string            `json:"confirmed_ids"`
	UncertainIDs       []string            `json:"uncertain_ids"`
	HeldQueuedMessages int                 `json:"held_queued_messages"`
	RequiresResolution bool                `json:"requires_resolution"`
}

// ToThreadInterruptedProto converts the banner into the canonical wire protobuf ThreadInterrupted
// event payload consumed by stream reducers and native clients (P05 Thread UI).
func (b InterruptedBanner) ToThreadInterruptedProto() *v1.ThreadInterrupted {
	confirmed := append([]string(nil), b.ConfirmedIDs...)
	uncertain := append([]string(nil), b.UncertainIDs...)
	return &v1.ThreadInterrupted{
		ThreadId:  b.ThreadID,
		Confirmed: confirmed,
		Uncertain: uncertain,
	}
}

// FormatResumeNote formats a deterministic, identity-free system note listing what external side
// effects were confirmed versus uncertain before interruption (Master Plan 11.4, AGENTS.md §3).
// It never includes sender names or user identifiers.
func (b InterruptedBanner) FormatResumeNote() string {
	var sb strings.Builder
	sb.WriteString("Previous turn was interrupted")
	if b.Reason != "" {
		fmt.Fprintf(&sb, " (reason: %s)", b.Reason)
	}
	sb.WriteString(".\n")

	if len(b.Confirmed) == 0 {
		sb.WriteString("Confirmed side effects: none.\n")
	} else {
		sb.WriteString("Confirmed side effects (already completed — do not repeat):\n")
		for _, se := range b.Confirmed {
			fmt.Fprintf(&sb, "- %s (%s -> %s)\n", se.ID, se.Kind, se.Target)
		}
	}

	if len(b.Uncertain) == 0 {
		sb.WriteString("Uncertain side effects: none.\n")
	} else {
		sb.WriteString("Uncertain side effects (status unverified — await human resolution before repeating):\n")
		for _, se := range b.Uncertain {
			fmt.Fprintf(&sb, "- %s (%s -> %s)\n", se.ID, se.Kind, se.Target)
		}
	}

	if len(b.Planned) > 0 {
		sb.WriteString("Planned side effects (not executed):\n")
		for _, se := range b.Planned {
			fmt.Fprintf(&sb, "- %s (%s -> %s)\n", se.ID, se.Kind, se.Target)
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

// BuildInterruptedBanner builds the deterministic Interrupted banner (Confirmed vs Uncertain
// side-effect lists + held queued messages count) for threadID.
func BuildInterruptedBanner(ctx context.Context, st *store.Store, threadID string) (InterruptedBanner, error) {
	if st == nil {
		return InterruptedBanner{}, errors.New("recovery: store is required")
	}
	tid := strings.TrimSpace(threadID)
	if tid == "" {
		return InterruptedBanner{}, errors.New("recovery: thread_id is required")
	}
	var banner InterruptedBanner
	err := st.Read(ctx, func(rd *store.Reader) error {
		var berr error
		banner, berr = queryInterruptedBanner(ctx, rd, tid, "", false)
		return berr
	})
	return banner, err
}

// BuildAllInterruptedBanners returns deterministic Interrupted banners for every currently
// Interrupted thread in SQLite, sorted by thread_id.
func BuildAllInterruptedBanners(ctx context.Context, st *store.Store) ([]InterruptedBanner, error) {
	if st == nil {
		return nil, errors.New("recovery: store is required")
	}
	var banners []InterruptedBanner
	err := st.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `
			SELECT id FROM thread
			WHERE LOWER(status) = 'interrupted'
			ORDER BY id ASC`)
		if err != nil {
			return fmt.Errorf("recovery: query interrupted threads: %w", err)
		}
		defer func() { _ = rows.Close() }()

		var threadIDs []string
		for rows.Next() {
			var tid string
			if err := rows.Scan(&tid); err != nil {
				return fmt.Errorf("recovery: scan interrupted thread: %w", err)
			}
			threadIDs = append(threadIDs, tid)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("recovery: iterate interrupted threads: %w", err)
		}
		_ = rows.Close()

		banners = make([]InterruptedBanner, 0, len(threadIDs))
		for _, tid := range threadIDs {
			b, err := queryInterruptedBanner(ctx, rd, tid, "", false)
			if err != nil {
				return err
			}
			banners = append(banners, b)
		}
		return nil
	})
	return banners, err
}

type sqlQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// queryInterruptedBanner builds an InterruptedBanner using q (either *store.Reader or *store.Writer).
// When treatExecutingAsUncertain is true (used inside Step 3 before Step 5 executes), Executing
// side_effect rows are classified into Uncertain because Step 5 deterministically moves every
// Executing row to Uncertain before listeners open.
func queryInterruptedBanner(
	ctx context.Context,
	q sqlQueryer,
	threadID string,
	turnID string,
	treatExecutingAsUncertain bool,
) (InterruptedBanner, error) {
	b := InterruptedBanner{
		ThreadID:     threadID,
		TurnID:       turnID,
		Confirmed:    []SideEffectSummary{},
		Uncertain:    []SideEffectSummary{},
		Planned:      []SideEffectSummary{},
		ConfirmedIDs: []string{},
		UncertainIDs: []string{},
	}

	// Look up the interrupted turn metadata if turnID was not already supplied.
	var (
		reason sql.NullString
		ended  sql.NullInt64
	)
	if b.TurnID == "" {
		err := q.QueryRowContext(ctx, `
			SELECT id, end_reason, ended_at
			FROM turn
			WHERE thread_id = ? AND state = 'Interrupted'
			ORDER BY COALESCE(ended_at, 0) DESC, COALESCE(started_at, 0) DESC, id DESC
			LIMIT 1`, threadID).Scan(&b.TurnID, &reason, &ended)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return InterruptedBanner{}, fmt.Errorf("recovery: query interrupted turn for %s: %w", threadID, err)
		}
	} else {
		err := q.QueryRowContext(ctx, `
			SELECT end_reason, ended_at
			FROM turn
			WHERE id = ?`, b.TurnID).Scan(&reason, &ended)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return InterruptedBanner{}, fmt.Errorf("recovery: query turn %s metadata: %w", b.TurnID, err)
		}
	}
	b.Reason = reason.String
	if ended.Valid {
		b.InterruptedAt = ended.Int64
	}

	// Query side effects for this thread deterministically (created_at ASC, id ASC).
	// When we know the interrupted turn ID, scope Confirmed/Planned items to this turn (or rows
	// without an origin_id) while always surfacing every Uncertain/Executing item on the thread so
	// no unresolved side effect is ever hidden from a person.
	var (
		rows *sql.Rows
		err  error
	)
	if b.TurnID != "" {
		rows, err = q.QueryContext(ctx, `
			SELECT id, kind, target, state, origin_kind, origin_id, attempts, result, created_at, updated_at
			FROM side_effect
			WHERE thread_id = ?
			  AND (origin_id = ? OR origin_id IS NULL OR origin_id = '' OR state IN ('Uncertain', 'Executing'))
			ORDER BY COALESCE(created_at, 0) ASC, id ASC`, threadID, b.TurnID)
	} else {
		rows, err = q.QueryContext(ctx, `
			SELECT id, kind, target, state, origin_kind, origin_id, attempts, result, created_at, updated_at
			FROM side_effect
			WHERE thread_id = ?
			ORDER BY COALESCE(created_at, 0) ASC, id ASC`, threadID)
	}
	if err != nil {
		return InterruptedBanner{}, fmt.Errorf("recovery: query side_effects for thread %s: %w", threadID, err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			se         SideEffectSummary
			originKind sql.NullString
			originID   sql.NullString
			result     sql.NullString
			createdAt  sql.NullInt64
			updatedAt  sql.NullInt64
		)
		if err := rows.Scan(
			&se.ID, &se.Kind, &se.Target, &se.State,
			&originKind, &originID, &se.Attempts, &result, &createdAt, &updatedAt,
		); err != nil {
			return InterruptedBanner{}, fmt.Errorf("recovery: scan side_effect for thread %s: %w", threadID, err)
		}
		se.OriginKind = originKind.String
		se.OriginID = originID.String
		se.Result = result.String
		if createdAt.Valid {
			se.CreatedAt = createdAt.Int64
		}
		if updatedAt.Valid {
			se.UpdatedAt = updatedAt.Int64
		}

		switch se.State {
		case "Confirmed":
			b.Confirmed = append(b.Confirmed, se)
			b.ConfirmedIDs = append(b.ConfirmedIDs, se.ID)
		case "Uncertain":
			b.Uncertain = append(b.Uncertain, se)
			b.UncertainIDs = append(b.UncertainIDs, se.ID)
		case "Executing":
			if treatExecutingAsUncertain {
				se.State = "Uncertain"
				b.Uncertain = append(b.Uncertain, se)
				b.UncertainIDs = append(b.UncertainIDs, se.ID)
			}
		case "Planned":
			b.Planned = append(b.Planned, se)
		}
	}
	if err := rows.Err(); err != nil {
		return InterruptedBanner{}, fmt.Errorf("recovery: iterate side_effects for thread %s: %w", threadID, err)
	}
	_ = rows.Close()

	var heldMsgs int
	if err := q.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM message
		WHERE thread_id = ? AND LOWER(state) = 'queued'`, threadID).Scan(&heldMsgs); err != nil {
		return InterruptedBanner{}, fmt.Errorf("recovery: count queued messages for thread %s: %w", threadID, err)
	}
	b.HeldQueuedMessages = heldMsgs
	b.RequiresResolution = len(b.Uncertain) > 0
	return b, nil
}
