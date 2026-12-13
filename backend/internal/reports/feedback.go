package reports

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	connect "connectrpc.com/connect/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Canonical P11 feedback rating values persisted in SQLite `feedback.rating` (Master Plan 2.1 P11, WP-202).
const (
	RatingThumbsDown = -1
	RatingThumbsUp   = 1

	DefaultFeedbackSampleLimit = 20
	MaxFeedbackNoteBytes       = 4096
)

// SubmitFeedbackInput persists a member's thumbs up/down rating and optional comment on an
// assistant message/turn (`feedback` table).
type SubmitFeedbackInput struct {
	MemberID  string
	MessageID string
	Rating    int    // RatingThumbsUp (+1) or RatingThumbsDown (-1)
	Note      string // optional comment
}

// FeedbackRecord is one persisted row in SQLite table `feedback`.
type FeedbackRecord struct {
	MessageID string `json:"message_id"`
	ThreadID  string `json:"thread_id"`
	ProjectID string `json:"project_id,omitempty"`
	MemberID  string `json:"member_id"`
	Rating    int    `json:"rating"`
	Note      string `json:"note,omitempty"`
}

// WeeklyFeedbackSampleInput configures the deterministic P11 weekly quality sample query.
type WeeklyFeedbackSampleInput struct {
	AsOf      time.Time // defaults to Service clock; samples the 7-day window ending at AsOf
	WeekStart time.Time // optional explicit inclusive lower bound
	WeekEnd   time.Time // optional explicit exclusive upper bound
	ProjectID string    // optional project filter
	Limit     int       // defaults to DefaultFeedbackSampleLimit (20)
}

// FeedbackSampleItem is one anonymized, secret-scrubbed entry in a P11 weekly quality review sample.
// Strictly excludes private threads (D2) and strips member identity (Dev Plan §0.2 item 5).
type FeedbackSampleItem struct {
	MessageID      string `json:"message_id"`
	ThreadID       string `json:"thread_id"`
	ProjectID      string `json:"project_id,omitempty"`
	TurnID         string `json:"turn_id,omitempty"`
	Backend        string `json:"backend,omitempty"`
	Model          string `json:"model,omitempty"`
	Rating         int    `json:"rating"`
	Note           string `json:"note,omitempty"`
	MessageExcerpt string `json:"message_excerpt,omitempty"`
	CreatedAt      int64  `json:"created_at"`
}

// WeeklyFeedbackSampleResult summarizes P11 weekly answer feedback across shared threads.
type WeeklyFeedbackSampleResult struct {
	WeekKey         string               `json:"week_key"`
	WindowStart     int64                `json:"window_start"`
	WindowEnd       int64                `json:"window_end"`
	TotalCount      int                  `json:"total_count"`
	ThumbsUpCount   int                  `json:"thumbs_up_count"`
	ThumbsDownCount int                  `json:"thumbs_down_count"`
	PositiveRate    float64              `json:"positive_rate"`
	Samples         []FeedbackSampleItem `json:"samples"`
}

// SubmitFeedback validates and upserts a member's thumbs rating (+1 / -1) and optional note on an
// assistant message (`kind = 'agent'` or `'assistant'`), enforcing D2 private-thread creator-only
// isolation and auditing `feedback.submitted` without leaking private-thread note text.
func (s *Service) SubmitFeedback(ctx context.Context, in SubmitFeedbackInput) (FeedbackRecord, error) {
	memberID := strings.TrimSpace(in.MemberID)
	msgID := strings.TrimSpace(in.MessageID)
	note := strings.TrimSpace(in.Note)

	if memberID == "" {
		return FeedbackRecord{}, errUnauthenticated("member_id is required")
	}
	if msgID == "" {
		return FeedbackRecord{}, errInvalidArgument("message_id is required")
	}
	if in.Rating != RatingThumbsUp && in.Rating != RatingThumbsDown {
		return FeedbackRecord{}, errInvalidArgument("rating must be 1 (thumbs up) or -1 (thumbs down)")
	}
	if len(note) > MaxFeedbackNoteBytes {
		return FeedbackRecord{}, errInvalidArgument(fmt.Sprintf("feedback note exceeds %d bytes", MaxFeedbackNoteBytes))
	}

	var (
		threadID   string
		projectID  string
		visibility string
		creatorID  string
		msgKind    string
		found      bool
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		qerr := r.QueryRowContext(ctx, `
			SELECT m.thread_id, COALESCE(t.project_id, ''), t.visibility, t.creator_id, LOWER(COALESCE(m.kind, ''))
			FROM message m
			INNER JOIN thread t ON t.id = m.thread_id
			WHERE m.id = ?`, msgID,
		).Scan(&threadID, &projectID, &visibility, &creatorID, &msgKind)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return fmt.Errorf("reports: load message %s for feedback: %w", msgID, qerr)
		}
		found = true
		return nil
	})
	if err != nil {
		return FeedbackRecord{}, err
	}
	if !found {
		return FeedbackRecord{}, errNotFound("message")
	}

	// Hard D2 invariant: private thread messages are strictly creator-only.
	if strings.EqualFold(visibility, "private") {
		if memberID != creatorID {
			return FeedbackRecord{}, errPrivateThread()
		}
	} else if s.deps.Authorizer != nil {
		allowed, aerr := s.deps.Authorizer.CanAccessSharedThread(ctx, memberID, projectID, threadID, false)
		if aerr != nil {
			return FeedbackRecord{}, aerr
		}
		if !allowed {
			return FeedbackRecord{}, &Error{Code: connect.CodePermissionDenied, Reason: api.ReasonRole, Message: "caller may not rate messages in this thread"}
		}
	}

	if msgKind != "agent" && msgKind != "assistant" {
		return FeedbackRecord{}, errInvalidArgument("feedback ratings apply only to assistant messages")
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO feedback (message_id, member_id, rating, note)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(message_id, member_id) DO UPDATE SET
				rating = excluded.rating,
				note = excluded.note`,
			msgID, memberID, in.Rating, nullIfEmptyStr(note),
		); err != nil {
			return fmt.Errorf("reports: upsert feedback: %w", err)
		}
		details := map[string]any{
			"message_id": msgID,
			"thread_id":  threadID,
			"rating":     in.Rating,
			"has_note":   note != "",
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:   memberID,
			Action:  "feedback.submitted",
			Target:  msgID,
			Details: details,
		})
	})
	if err != nil {
		return FeedbackRecord{}, err
	}

	return FeedbackRecord{
		MessageID: msgID,
		ThreadID:  threadID,
		ProjectID: projectID,
		MemberID:  memberID,
		Rating:    in.Rating,
		Note:      note,
	}, nil
}

// GetMessageFeedback returns persisted feedback ratings on messageID, enforcing creator-only
// access on private threads (D2).
func (s *Service) GetMessageFeedback(ctx context.Context, actorID, messageID string) ([]FeedbackRecord, error) {
	actorID = strings.TrimSpace(actorID)
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return nil, errInvalidArgument("message_id is required")
	}

	var out []FeedbackRecord
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var threadID, projectID, visibility, creatorID string
		qerr := r.QueryRowContext(ctx, `
			SELECT m.thread_id, COALESCE(t.project_id, ''), t.visibility, t.creator_id
			FROM message m
			INNER JOIN thread t ON t.id = m.thread_id
			WHERE m.id = ?`, messageID,
		).Scan(&threadID, &projectID, &visibility, &creatorID)
		if errors.Is(qerr, sql.ErrNoRows) {
			return errNotFound("message")
		}
		if qerr != nil {
			return qerr
		}
		if strings.EqualFold(visibility, "private") && (actorID == "" || actorID != creatorID) {
			return errPrivateThread()
		}

		rows, err := r.QueryContext(ctx, `
			SELECT message_id, member_id, rating, COALESCE(note, '')
			FROM feedback
			WHERE message_id = ?
			ORDER BY member_id ASC`, messageID,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var rec FeedbackRecord
			if serr := rows.Scan(&rec.MessageID, &rec.MemberID, &rec.Rating, &rec.Note); serr != nil {
				return serr
			}
			rec.ThreadID = threadID
			rec.ProjectID = projectID
			out = append(out, rec)
		}
		return rows.Err()
	})
	return out, err
}

// WeeklyFeedbackSample returns a deterministic weekly quality sample of assistant answer feedback
// strictly over SHARED threads (`t.visibility = 'shared'`). Private threads NEVER appear in P11
// weekly quality samples (D2). Negative ratings (thumbs down) are prioritized first, followed by
// deterministic hash ordering on (weekKey, messageID, memberID) for reproducible sampling.
func (s *Service) WeeklyFeedbackSample(ctx context.Context, in WeeklyFeedbackSampleInput) (WeeklyFeedbackSampleResult, error) {
	asOf := in.AsOf
	if asOf.IsZero() {
		asOf = s.clock.Now()
	}
	weekEnd := in.WeekEnd
	if weekEnd.IsZero() {
		weekEnd = asOf
	}
	weekStart := in.WeekStart
	if weekStart.IsZero() {
		weekStart = weekEnd.AddDate(0, 0, -7)
	}
	limit := in.Limit
	if limit <= 0 || limit > 200 {
		limit = DefaultFeedbackSampleLimit
	}

	y, wk := weekEnd.In(s.cfg.Location).ISOWeek()
	weekKey := fmt.Sprintf("%04d-W%02d", y, wk)
	startMs := weekStart.UTC().UnixMilli()
	endMs := weekEnd.UTC().UnixMilli()

	type candidate struct {
		item     FeedbackSampleItem
		sortHash uint64
	}
	var all []candidate
	var upCount, downCount int

	err := s.store.Read(ctx, func(r *store.Reader) error {
		q := `
			SELECT f.message_id, f.member_id, f.rating, COALESCE(f.note, ''),
			       m.thread_id, COALESCE(t.project_id, ''), COALESCE(m.turn_id, ''),
			       COALESCE(m.text, ''), COALESCE(m.created_at, 0),
			       COALESCE(tr.backend, ''), COALESCE(tr.model, '')
			FROM feedback f
			INNER JOIN message m ON m.id = f.message_id
			INNER JOIN thread t ON t.id = m.thread_id
			LEFT JOIN turn tr ON tr.id = m.turn_id
			WHERE t.visibility = 'shared'
			  AND COALESCE(m.created_at, 0) >= ?
			  AND COALESCE(m.created_at, 0) < ?`
		args := []any{startMs, endMs}
		if pid := strings.TrimSpace(in.ProjectID); pid != "" {
			q += ` AND t.project_id = ?`
			args = append(args, pid)
		}
		q += ` ORDER BY m.created_at ASC, f.message_id ASC, f.member_id ASC`

		rows, err := r.QueryContext(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("reports: p11 weekly feedback sample query: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				msgID, memberID, note, threadID, projectID, turnID, text, backend, model string
				rating                                                                   int
				createdAt                                                                int64
			)
			if serr := rows.Scan(&msgID, &memberID, &rating, &note, &threadID, &projectID, &turnID,
				&text, &createdAt, &backend, &model); serr != nil {
				return serr
			}
			if rating > 0 {
				upCount++
			} else if rating < 0 {
				downCount++
			}
			excerpt := s.filter.FilterText(text)
			if len(excerpt) > 240 {
				excerpt = excerpt[:240] + "…"
			}
			sum := sha256.Sum256([]byte(weekKey + ":" + msgID + ":" + memberID))
			all = append(all, candidate{
				item: FeedbackSampleItem{
					MessageID:      msgID,
					ThreadID:       threadID,
					ProjectID:      projectID,
					TurnID:         turnID,
					Backend:        backend,
					Model:          model,
					Rating:         rating,
					Note:           s.filter.FilterText(note),
					MessageExcerpt: excerpt,
					CreatedAt:      createdAt,
				},
				sortHash: binary.BigEndian.Uint64(sum[:8]),
			})
		}
		return rows.Err()
	})
	if err != nil {
		return WeeklyFeedbackSampleResult{}, err
	}

	// Deterministic quality sampling: thumbs-down items first, then deterministic hash order.
	sort.Slice(all, func(i, j int) bool {
		if all[i].item.Rating != all[j].item.Rating {
			return all[i].item.Rating < all[j].item.Rating
		}
		if all[i].sortHash != all[j].sortHash {
			return all[i].sortHash < all[j].sortHash
		}
		return all[i].item.MessageID < all[j].item.MessageID
	})

	sampleCount := min(len(all), limit)
	samples := make([]FeedbackSampleItem, sampleCount)
	for i := range sampleCount {
		samples[i] = all[i].item
	}

	total := upCount + downCount
	var posRate float64
	if total > 0 {
		posRate = float64(upCount) / float64(total)
	}
	return WeeklyFeedbackSampleResult{
		WeekKey:         weekKey,
		WindowStart:     startMs,
		WindowEnd:       endMs,
		TotalCount:      total,
		ThumbsUpCount:   upCount,
		ThumbsDownCount: downCount,
		PositiveRate:    posRate,
		Samples:         samples,
	}, nil
}
