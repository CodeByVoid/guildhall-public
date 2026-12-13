//go:build cgo

package devinfo

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// PinRepository persists and queries `devinfo_pins` and verifies `build_job` history in SQLite
// (migration 0002_v5.sql, Dev Plan §21.12, Master Plan Part 22.14).
type PinRepository struct {
	store *store.Store
}

// NewPinRepository returns a SQLite-backed PinRepository.
func NewPinRepository(st *store.Store) (*PinRepository, error) {
	if st == nil {
		return nil, errors.New("devinfo: store is required for PinRepository")
	}
	return &PinRepository{store: st}, nil
}

// GetPin returns the pinned devinfo commit and match_commits map for teamID (defaults to "default").
// Returns ErrPinNotFound when no pin exists yet.
func (r *PinRepository) GetPin(ctx context.Context, teamID string) (PinRecord, error) {
	tid := normalizeTeamID(teamID)
	var (
		rec        PinRecord
		matchRaw   sql.NullString
		memberName sql.NullString
	)
	err := r.store.Read(ctx, func(rd *store.Reader) error {
		return rd.QueryRowContext(ctx, `
			SELECT p.team_id, p.commit_sha, p.pinned_by, p.pinned_at, p.verify_job_id, p.match_commits,
			       COALESCE(m.name, '')
			FROM devinfo_pins p
			LEFT JOIN member m ON m.id = p.pinned_by
			WHERE p.team_id = ?`, tid).Scan(
			&rec.TeamID, &rec.CommitSHA, &rec.PinnedBy, &rec.PinnedAt, &rec.VerifyJobID, &matchRaw, &memberName,
		)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return PinRecord{}, ErrPinNotFound
	}
	if err != nil {
		return PinRecord{}, fmt.Errorf("devinfo: read pin for team %q: %w", tid, err)
	}
	if memberName.Valid {
		rec.PinnedByName = memberName.String
	}
	if matchRaw.Valid && strings.TrimSpace(matchRaw.String) != "" {
		var mc map[string]string
		if uerr := json.Unmarshal([]byte(matchRaw.String), &mc); uerr != nil {
			return PinRecord{}, fmt.Errorf("devinfo: decode match_commits for team %q: %w", tid, uerr)
		}
		rec.MatchCommits = mc
	}
	return rec, nil
}

// GetPinTx reads the existing pin inside an open store write transaction.
func (r *PinRepository) GetPinTx(ctx context.Context, w *store.Writer, teamID string) (PinRecord, error) {
	tid := normalizeTeamID(teamID)
	var (
		rec        PinRecord
		matchRaw   sql.NullString
		memberName sql.NullString
	)
	err := w.QueryRowContext(ctx, `
		SELECT p.team_id, p.commit_sha, p.pinned_by, p.pinned_at, p.verify_job_id, p.match_commits,
		       COALESCE(m.name, '')
		FROM devinfo_pins p
		LEFT JOIN member m ON m.id = p.pinned_by
		WHERE p.team_id = ?`, tid).Scan(
		&rec.TeamID, &rec.CommitSHA, &rec.PinnedBy, &rec.PinnedAt, &rec.VerifyJobID, &matchRaw, &memberName,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return PinRecord{}, ErrPinNotFound
	}
	if err != nil {
		return PinRecord{}, fmt.Errorf("devinfo: read pin tx for team %q: %w", tid, err)
	}
	if memberName.Valid {
		rec.PinnedByName = memberName.String
	}
	if matchRaw.Valid && strings.TrimSpace(matchRaw.String) != "" {
		var mc map[string]string
		if uerr := json.Unmarshal([]byte(matchRaw.String), &mc); uerr != nil {
			return PinRecord{}, fmt.Errorf("devinfo: decode match_commits tx for team %q: %w", tid, uerr)
		}
		rec.MatchCommits = mc
	}
	return rec, nil
}

// ListPins returns all rows in `devinfo_pins` ordered by team_id.
func (r *PinRepository) ListPins(ctx context.Context) ([]PinRecord, error) {
	var out []PinRecord
	err := r.store.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `
			SELECT p.team_id, p.commit_sha, p.pinned_by, p.pinned_at, p.verify_job_id, p.match_commits,
			       COALESCE(m.name, '')
			FROM devinfo_pins p
			LEFT JOIN member m ON m.id = p.pinned_by
			ORDER BY p.team_id ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var (
				rec        PinRecord
				matchRaw   sql.NullString
				memberName sql.NullString
			)
			if err := rows.Scan(&rec.TeamID, &rec.CommitSHA, &rec.PinnedBy, &rec.PinnedAt, &rec.VerifyJobID, &matchRaw, &memberName); err != nil {
				return err
			}
			if memberName.Valid {
				rec.PinnedByName = memberName.String
			}
			if matchRaw.Valid && strings.TrimSpace(matchRaw.String) != "" {
				var mc map[string]string
				if uerr := json.Unmarshal([]byte(matchRaw.String), &mc); uerr != nil {
					return fmt.Errorf("decode match_commits for %q: %w", rec.TeamID, uerr)
				}
				rec.MatchCommits = mc
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("devinfo: list pins: %w", err)
	}
	return out, nil
}

// UpsertPin persists pin in its own SQLite transaction.
func (r *PinRepository) UpsertPin(ctx context.Context, pin PinRecord) error {
	return r.store.Tx(ctx, func(w *store.Writer) error {
		return r.UpsertPinTx(ctx, w, pin)
	})
}

// UpsertPinTx persists pin atomically inside w.
func (r *PinRepository) UpsertPinTx(ctx context.Context, w *store.Writer, pin PinRecord) error {
	tid := normalizeTeamID(pin.TeamID)
	commitSHA := strings.TrimSpace(pin.CommitSHA)
	pinnedBy := strings.TrimSpace(pin.PinnedBy)
	verifyJobID := strings.TrimSpace(pin.VerifyJobID)
	if commitSHA == "" || pinnedBy == "" || verifyJobID == "" {
		return errors.New("devinfo: commit_sha, pinned_by, and verify_job_id are required to upsert devinfo_pins")
	}

	var matchJSON sql.NullString
	if len(pin.MatchCommits) > 0 {
		raw, err := json.Marshal(pin.MatchCommits)
		if err != nil {
			return fmt.Errorf("devinfo: marshal match_commits: %w", err)
		}
		matchJSON = sql.NullString{String: string(raw), Valid: true}
	}

	_, err := w.ExecContext(ctx, `
		INSERT INTO devinfo_pins (team_id, commit_sha, pinned_by, pinned_at, verify_job_id, match_commits)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(team_id) DO UPDATE SET
			commit_sha = excluded.commit_sha,
			pinned_by = excluded.pinned_by,
			pinned_at = excluded.pinned_at,
			verify_job_id = excluded.verify_job_id,
			match_commits = excluded.match_commits`,
		tid, commitSHA, pinnedBy, pin.PinnedAt, verifyJobID, matchJSON,
	)
	if err != nil {
		return fmt.Errorf("devinfo: upsert devinfo_pins for %q: %w", tid, err)
	}
	return nil
}

// LatestVerifyStatus hydrates VerifyStatus from persisted `build_job` rows of kind `devinfo_verify`
// so verify state and timestamps survive guildd restarts without requiring extra schema migrations.
func (r *PinRepository) LatestVerifyStatus(ctx context.Context) (VerifyStatus, error) {
	var st VerifyStatus
	err := r.store.Read(ctx, func(rd *store.Reader) error {
		// Latest overall devinfo_verify job (for state, message, and last_verify_at).
		var (
			id      string
			state   string
			enqAt   int64
			endedAt sql.NullInt64
			summary sql.NullString
			commit  sql.NullString
		)
		err := rd.QueryRowContext(ctx, `
			SELECT id, state, enqueued_at, ended_at, summary, COALESCE(devinfo_commit, src_commit, '')
			FROM build_job
			WHERE kind = 'devinfo_verify'
			ORDER BY enqueued_at DESC, id DESC
			LIMIT 1`).Scan(&id, &state, &enqAt, &endedAt, &summary, &commit)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			st.LastJobID = id
			st.LatestRemoteCommit = commit.String
			if summary.Valid {
				st.Message = summary.String
			}
			ts := enqAt
			if endedAt.Valid && endedAt.Int64 > 0 {
				ts = endedAt.Int64
			}
			st.LastVerifyAt = &ts
			switch state {
			case "Succeeded":
				st.State = VerifyStatePassed
			case "Running", "Preparing", "Queued":
				st.State = VerifyStateRunning
			default:
				st.State = VerifyStateFailed
			}
		}

		// Latest deep verify job (`cmd LIKE '%--deep%'`).
		var deepEnd sql.NullInt64
		var deepEnq int64
		derr := rd.QueryRowContext(ctx, `
			SELECT enqueued_at, ended_at
			FROM build_job
			WHERE kind = 'devinfo_verify' AND cmd LIKE '%--deep%'
			ORDER BY enqueued_at DESC, id DESC
			LIMIT 1`).Scan(&deepEnq, &deepEnd)
		if derr != nil && !errors.Is(derr, sql.ErrNoRows) {
			return derr
		}
		if derr == nil {
			ts := deepEnq
			if deepEnd.Valid && deepEnd.Int64 > 0 {
				ts = deepEnd.Int64
			}
			st.LastDeepVerifyAt = &ts
		}
		return nil
	})
	if err != nil {
		return VerifyStatus{}, fmt.Errorf("devinfo: load verify status: %w", err)
	}
	return st, nil
}

// LookupMember implements MemberLookup against SQLite table `member`.
func (r *PinRepository) LookupMember(ctx context.Context, memberID string) (MemberIdentity, error) {
	mid := strings.TrimSpace(memberID)
	if mid == "" {
		return MemberIdentity{}, nil
	}
	var (
		out      MemberIdentity
		gitName  sql.NullString
		gitEmail sql.NullString
		ghLogin  sql.NullString
	)
	err := r.store.Read(ctx, func(rd *store.Reader) error {
		return rd.QueryRowContext(ctx, `
			SELECT id, name, feishu_open_id, git_name, git_email, github_login
			FROM member
			WHERE id = ?`, mid).Scan(
			&out.MemberID, &out.Name, &out.FeishuOpenID, &gitName, &gitEmail, &ghLogin,
		)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return MemberIdentity{MemberID: mid}, nil
	}
	if err != nil {
		return MemberIdentity{}, fmt.Errorf("devinfo: lookup member %q: %w", mid, err)
	}
	if gitName.Valid {
		out.GitName = gitName.String
	}
	if gitEmail.Valid {
		out.GitEmail = gitEmail.String
	}
	if ghLogin.Valid {
		out.GitHubLogin = ghLogin.String
	}
	return out, nil
}
