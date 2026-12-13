package git

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// CommitRecord mirrors a row in SQLite table `commit_record` (migration 0001_init.sql).
type CommitRecord struct {
	SHA          string
	RepositoryID string
	ThreadID     string
	TurnID       string
	InitiatorID  string
	CosenderIDs  []string
	FencingToken int64
	PushedAt     *int64 // ms UTC; nil until pushed
}

// RecordCommitRequest records a commit made during an active turn into SQLite `commit_record`
// after verifying its Master Plan 9.2 trailers and (when locks is wired) the branch fencing token.
type RecordCommitRequest struct {
	SHA          string
	RepositoryID string
	ThreadID     string
	TurnID       string
	Branch       string
	FencingToken int64
	// TurnContext optionally supplies the expected TurnCommitContext directly; when nil, it is
	// loaded and HMAC-verified from $GH/run/turns/<TurnID>/commit-context.json.
	TurnContext *TurnCommitContext
}

// VerifyPushRequest supplies inputs for pre-push verification (Master Plan 9.2, C10).
type VerifyPushRequest struct {
	RepositoryID string
	ThreadID     string // optional: when set, every commit_record in range must match ThreadID
	Branch       string
	FencingToken int64
	RemoteName   string // defaults to "origin"
}

// VerifyPushResult reports the verified commits that are ready to push.
type VerifyPushResult struct {
	RepositoryID string
	Branch       string
	RangeSHAs    []string
	Records      []CommitRecord
}

// RecordCommit verifies sha's Master Plan 9.2 trailers against the turn context, checks the branch
// fencing token (when LockChecker is configured), persists a `commit_record` row in SQLite, and
// emits the `git.commit_recorded` audit event (Master Plan 9.2, C10, C11).
func (s *Service) RecordCommit(ctx context.Context, req RecordCommitRequest) (CommitRecord, error) {
	shaInput := strings.TrimSpace(req.SHA)
	if shaInput == "" {
		return CommitRecord{}, fmt.Errorf("%w: SHA is required", ErrInvalidArgument)
	}
	if !turnIDPattern.MatchString(req.TurnID) {
		return CommitRecord{}, fmt.Errorf("%w: valid TurnID is required", ErrInvalidArgument)
	}

	var tc TurnCommitContext
	if req.TurnContext != nil {
		tc = *req.TurnContext
		if err := tc.Validate(); err != nil {
			return CommitRecord{}, err
		}
	} else {
		loaded, err := s.loadTurnCommitContext(req.TurnID)
		if err != nil {
			return CommitRecord{}, err
		}
		tc = loaded
	}

	repoID := strings.TrimSpace(req.RepositoryID)
	if repoID == "" {
		repoID = tc.RepositoryID
	}
	threadID := strings.TrimSpace(req.ThreadID)
	if threadID == "" {
		threadID = tc.ThreadID
	}
	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		branch = tc.Branch
	}
	fencingToken := req.FencingToken
	if fencingToken <= 0 {
		fencingToken = tc.FencingToken
	}

	repo, err := s.GetRepository(ctx, repoID)
	if err != nil {
		return CommitRecord{}, err
	}

	// Verify fencing token before recording when a LockChecker is configured and branch is known.
	if s.locks != nil && branch != "" {
		if err := s.locks.Check(ctx, locks.BranchResource(repo.ID, branch), fencingToken); err != nil {
			return CommitRecord{}, err
		}
	}

	// Verify commit exists in the repository and resolve full 40-char SHA.
	resolved, err := s.runGitUnbounded(ctx, repo.BarePath, "rev-parse", "--verify", shaInput+"^{commit}")
	if err != nil {
		return CommitRecord{}, fmt.Errorf("git: resolve commit %q: %w", shaInput, err)
	}
	fullSHA := strings.TrimSpace(resolved)

	// Verify the commit's actual message carries the exact Master Plan 9.2 trailers for this turn.
	msg, err := s.runGitUnbounded(ctx, repo.BarePath, "log", "-1", "--format=%B", fullSHA)
	if err != nil {
		return CommitRecord{}, fmt.Errorf("git: read commit message %s: %w", fullSHA, err)
	}
	if err := VerifyCommitMessageTrailers(msg, tc); err != nil {
		return CommitRecord{}, err
	}

	cosenderIDs := make([]string, 0, len(tc.Cosenders))
	seenCo := make(map[string]struct{}, len(tc.Cosenders))
	for _, cs := range tc.Cosenders {
		id := strings.TrimSpace(cs.MemberID)
		if id == "" {
			id = strings.TrimSpace(cs.Email)
		}
		if id == "" || id == tc.InitiatorID {
			continue
		}
		if _, dup := seenCo[id]; dup {
			continue
		}
		seenCo[id] = struct{}{}
		cosenderIDs = append(cosenderIDs, id)
	}
	cosendersJSON, err := json.Marshal(cosenderIDs)
	if err != nil {
		return CommitRecord{}, fmt.Errorf("git: marshal cosender_ids: %w", err)
	}

	rec := CommitRecord{
		SHA:          fullSHA,
		RepositoryID: repo.ID,
		ThreadID:     threadID,
		TurnID:       tc.TurnID,
		InitiatorID:  tc.InitiatorID,
		CosenderIDs:  cosenderIDs,
		FencingToken: fencingToken,
	}

	var existedSame bool
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		var (
			oldRepo   sql.NullString
			oldThread sql.NullString
			oldTurn   sql.NullString
		)
		qerr := w.QueryRowContext(ctx, `
			SELECT repository_id, thread_id, turn_id
			FROM commit_record WHERE sha = ?`, fullSHA).Scan(&oldRepo, &oldThread, &oldTurn)
		if qerr == nil {
			if oldRepo.String == rec.RepositoryID && oldThread.String == rec.ThreadID && oldTurn.String == rec.TurnID {
				existedSame = true
				return nil
			}
			return fmt.Errorf("%w: commit %s already recorded for turn %s", ErrInvalidArgument, fullSHA, oldTurn.String)
		}
		if !errors.Is(qerr, sql.ErrNoRows) {
			return fmt.Errorf("git: check existing commit_record %s: %w", fullSHA, qerr)
		}

		_, err := w.ExecContext(ctx, `
			INSERT INTO commit_record (sha, repository_id, thread_id, turn_id, initiator_id, cosender_ids, fencing_token, pushed_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, NULL)`,
			rec.SHA, rec.RepositoryID, rec.ThreadID, rec.TurnID, rec.InitiatorID, string(cosendersJSON), rec.FencingToken)
		if err != nil {
			return fmt.Errorf("git: insert commit_record %s: %w", fullSHA, err)
		}
		return nil
	})
	if err != nil {
		return CommitRecord{}, err
	}

	if !existedSame {
		s.recordAudit(ctx, AuditEvent{
			Actor:      "guildhall-hub",
			OnBehalfOf: rec.InitiatorID,
			Action:     "git.commit_recorded",
			Target:     rec.SHA,
			Detail: map[string]any{
				"repository_id":  rec.RepositoryID,
				"thread_id":      rec.ThreadID,
				"turn_id":        rec.TurnID,
				"initiator_id":   rec.InitiatorID,
				"cosender_ids":   rec.CosenderIDs,
				"fencing_token":  rec.FencingToken,
				"branch":         branch,
				"cosender_count": len(rec.CosenderIDs),
			},
		})
	}

	return rec, nil
}

// InternalHandler returns the loopback HTTP handler serving `/internal/git/v1/RecordCommit`
// called by the post-commit hook (Master Plan C10).
func (s *Service) InternalHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/git/v1/RecordCommit", s.handleRecordCommitHTTP)
	return mux
}

func (s *Service) handleRecordCommitHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	token, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok || strings.TrimSpace(token) == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	var payload struct {
		SHA          string `json:"sha"`
		TurnID       string `json:"turn_id"`
		RepositoryID string `json:"repository_id,omitempty"`
		ThreadID     string `json:"thread_id,omitempty"`
		Branch       string `json:"branch,omitempty"`
		FencingToken int64  `json:"fencing_token,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	if !s.VerifyTurnToken(payload.TurnID, strings.TrimSpace(token)) {
		http.Error(w, "invalid turn token", http.StatusUnauthorized)
		return
	}

	rec, err := s.RecordCommit(r.Context(), RecordCommitRequest{
		SHA:          payload.SHA,
		TurnID:       payload.TurnID,
		RepositoryID: payload.RepositoryID,
		ThreadID:     payload.ThreadID,
		Branch:       payload.Branch,
		FencingToken: payload.FencingToken,
	})
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ErrInvalidArgument), errors.Is(err, ErrInvalidTrailer):
			status = http.StatusBadRequest
		case errors.Is(err, ErrNotFound):
			status = http.StatusNotFound
		case errors.Is(err, locks.ErrStaleFencingToken):
			status = http.StatusPreconditionFailed
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":            true,
		"sha":           rec.SHA,
		"turn_id":       rec.TurnID,
		"fencing_token": rec.FencingToken,
	})
}

// GetCommitRecord retrieves a single commit_record row by SHA.
func (s *Service) GetCommitRecord(ctx context.Context, sha string) (CommitRecord, error) {
	var (
		rec       CommitRecord
		cosenders sql.NullString
		pushedAt  sql.NullInt64
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `
			SELECT sha, COALESCE(repository_id, ''), COALESCE(thread_id, ''),
			       COALESCE(turn_id, ''), COALESCE(initiator_id, ''),
			       cosender_ids, COALESCE(fencing_token, 0), pushed_at
			FROM commit_record WHERE sha = ?`, sha).Scan(
			&rec.SHA, &rec.RepositoryID, &rec.ThreadID, &rec.TurnID,
			&rec.InitiatorID, &cosenders, &rec.FencingToken, &pushedAt)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return CommitRecord{}, fmt.Errorf("%w: commit_record %s", ErrNotFound, sha)
	}
	if err != nil {
		return CommitRecord{}, fmt.Errorf("git: get commit_record %s: %w", sha, err)
	}
	if cosenders.Valid && strings.TrimSpace(cosenders.String) != "" {
		_ = json.Unmarshal([]byte(cosenders.String), &rec.CosenderIDs)
	}
	if pushedAt.Valid {
		v := pushedAt.Int64
		rec.PushedAt = &v
	}
	return rec, nil
}

// ListCommitRecords returns all commit_record rows for repoID (filtered by threadID when non-empty).
func (s *Service) ListCommitRecords(ctx context.Context, repoID, threadID string) ([]CommitRecord, error) {
	var out []CommitRecord
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var (
			rows *sql.Rows
			err  error
		)
		if strings.TrimSpace(threadID) != "" {
			rows, err = r.QueryContext(ctx, `
				SELECT sha, COALESCE(repository_id, ''), COALESCE(thread_id, ''),
				       COALESCE(turn_id, ''), COALESCE(initiator_id, ''),
				       cosender_ids, COALESCE(fencing_token, 0), pushed_at
				FROM commit_record
				WHERE repository_id = ? AND thread_id = ?
				ORDER BY rowid`, repoID, threadID)
		} else {
			rows, err = r.QueryContext(ctx, `
				SELECT sha, COALESCE(repository_id, ''), COALESCE(thread_id, ''),
				       COALESCE(turn_id, ''), COALESCE(initiator_id, ''),
				       cosender_ids, COALESCE(fencing_token, 0), pushed_at
				FROM commit_record
				WHERE repository_id = ?
				ORDER BY rowid`, repoID)
		}
		if err != nil {
			return fmt.Errorf("git: list commit_record: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				rec       CommitRecord
				cosenders sql.NullString
				pushedAt  sql.NullInt64
			)
			if err := rows.Scan(&rec.SHA, &rec.RepositoryID, &rec.ThreadID, &rec.TurnID,
				&rec.InitiatorID, &cosenders, &rec.FencingToken, &pushedAt); err != nil {
				return fmt.Errorf("git: scan commit_record: %w", err)
			}
			if cosenders.Valid && strings.TrimSpace(cosenders.String) != "" {
				_ = json.Unmarshal([]byte(cosenders.String), &rec.CosenderIDs)
			}
			if pushedAt.Valid {
				v := pushedAt.Int64
				rec.PushedAt = &v
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// MarkCommitsPushed sets commit_record.pushed_at for the given SHAs once a push succeeds.
func (s *Service) MarkCommitsPushed(ctx context.Context, shas []string, at time.Time) error {
	if len(shas) == 0 {
		return nil
	}
	ms := at.UnixMilli()
	return s.store.Tx(ctx, func(w *store.Writer) error {
		for _, sha := range shas {
			if _, err := w.ExecContext(ctx, `
				UPDATE commit_record SET pushed_at = ?
				WHERE sha = ? AND pushed_at IS NULL`, ms, sha); err != nil {
				return fmt.Errorf("git: mark commit %s pushed: %w", sha, err)
			}
		}
		return nil
	})
}

// VerifyBeforePush enforces Master Plan 9.2 and C10's server-side push gate:
//  1. Checks the branch lock fencing token via locks.Check (`stale_fencing_token` if stale).
//  2. Computes the unpushed commit range on `branch` relative to `<remote>/<branch>` (or all
//     remote refs for a new branch).
//  3. Verifies every commit in the range that is not already reachable from a remote ref has a
//     matching SQLite `commit_record` AND carries valid, untampered Master Plan 9.2 trailers
//     matching that record (`unrecorded_commit` listing offending SHAs if not).
func (s *Service) VerifyBeforePush(ctx context.Context, req VerifyPushRequest) (VerifyPushResult, error) {
	if strings.TrimSpace(req.RepositoryID) == "" || strings.TrimSpace(req.Branch) == "" {
		return VerifyPushResult{}, fmt.Errorf("%w: RepositoryID and Branch are required", ErrInvalidArgument)
	}
	repo, err := s.GetRepository(ctx, req.RepositoryID)
	if err != nil {
		return VerifyPushResult{}, err
	}

	// Step 1: Fencing token check immediately before push (Master Plan C10, Dev Plan §16.3).
	if s.locks != nil {
		if err := s.locks.Check(ctx, locks.BranchResource(repo.ID, req.Branch), req.FencingToken); err != nil {
			return VerifyPushResult{}, err
		}
	}

	remote := strings.TrimSpace(req.RemoteName)
	if remote == "" {
		remote = "origin"
	}

	localRef := "refs/heads/" + req.Branch
	if _, err := s.runGitUnbounded(ctx, repo.BarePath, "show-ref", "--verify", "--quiet", localRef); err != nil {
		return VerifyPushResult{}, fmt.Errorf("%w: local branch %s in repository %s", ErrNotFound, req.Branch, repo.ID)
	}

	// Step 2: Determine push commit range.
	shas, err := s.unpushedCommitRange(ctx, repo.BarePath, remote, req.Branch)
	if err != nil {
		return VerifyPushResult{}, err
	}

	// Step 3: Verify every commit in the range against commit_record and actual commit trailers.
	var (
		badSHAs []string
		reasons = make(map[string]string)
		records = make([]CommitRecord, 0, len(shas))
	)
	for _, sha := range shas {
		// Commits already reachable from any remote ref do not need a Guild Hall commit_record (C10).
		if s.isReachableFromRemote(ctx, repo.BarePath, remote, sha) {
			continue
		}
		rec, rerr := s.GetCommitRecord(ctx, sha)
		if rerr != nil {
			if errors.Is(rerr, ErrNotFound) {
				badSHAs = append(badSHAs, sha)
				reasons[sha] = "missing commit_record"
				continue
			}
			return VerifyPushResult{}, rerr
		}
		if rec.RepositoryID != repo.ID {
			badSHAs = append(badSHAs, sha)
			reasons[sha] = fmt.Sprintf("repository_id mismatch (%s != %s)", rec.RepositoryID, repo.ID)
			continue
		}
		if req.ThreadID != "" && rec.ThreadID != req.ThreadID {
			badSHAs = append(badSHAs, sha)
			reasons[sha] = fmt.Sprintf("thread_id mismatch (%s != %s)", rec.ThreadID, req.ThreadID)
			continue
		}

		// Re-verify the commit's actual git trailers against commit_record (catches --no-verify
		// or tampered history even if a stale/forged commit_record existed).
		if verr := s.verifyStoredCommitTrailers(ctx, repo.BarePath, sha, rec); verr != nil {
			badSHAs = append(badSHAs, sha)
			reasons[sha] = verr.Error()
			continue
		}
		records = append(records, rec)
	}

	if len(badSHAs) > 0 {
		return VerifyPushResult{}, &UnrecordedCommitError{
			RepositoryID: repo.ID,
			Branch:       req.Branch,
			SHAs:         badSHAs,
			Reasons:      reasons,
		}
	}

	return VerifyPushResult{
		RepositoryID: repo.ID,
		Branch:       req.Branch,
		RangeSHAs:    shas,
		Records:      records,
	}, nil
}

func (s *Service) unpushedCommitRange(ctx context.Context, barePath, remote, branch string) ([]string, error) {
	localRef := "refs/heads/" + branch
	remoteBranchRef := "refs/remotes/" + remote + "/" + branch

	var out string
	var err error
	if _, checkErr := s.runGitUnbounded(ctx, barePath, "show-ref", "--verify", "--quiet", remoteBranchRef); checkErr == nil {
		out, err = s.runGitUnbounded(ctx, barePath, "rev-list", remoteBranchRef+".."+localRef)
	} else {
		// New branch: all commits on localRef not reachable from any remote ref on remote.
		out, err = s.runGitUnbounded(ctx, barePath, "rev-list", localRef, "--not", "--remotes="+remote)
	}
	if err != nil {
		return nil, fmt.Errorf("git: compute push range for %s: %w", branch, err)
	}
	var shas []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if sha := strings.TrimSpace(line); sha != "" {
			shas = append(shas, sha)
		}
	}
	return shas, nil
}

func (s *Service) isReachableFromRemote(ctx context.Context, barePath, remote, sha string) bool {
	out, err := s.runGitUnbounded(ctx, barePath, "for-each-ref", "--contains", sha, "refs/remotes/"+remote+"/")
	return err == nil && strings.TrimSpace(out) != ""
}

func (s *Service) verifyStoredCommitTrailers(ctx context.Context, barePath, sha string, rec CommitRecord) error {
	msg, err := s.runGitUnbounded(ctx, barePath, "log", "-1", "--format=%B", sha)
	if err != nil {
		return fmt.Errorf("read commit message: %w", err)
	}
	body := cleanCommitMessageLines(msg)
	paraStart := finalParagraphStart(body)
	if paraStart <= 0 {
		return fmt.Errorf("missing trailer block")
	}
	for _, line := range body[:paraStart] {
		if isAttributionTrailerLine(line) {
			return fmt.Errorf("misplaced attribution trailer in commit body")
		}
	}

	var (
		initiatedBy []string
		threadVals  []string
		turnVals    []string
		backendVals []string
		coAuthors   []string
	)
	for _, line := range body[paraStart:] {
		m := trailerLineRe.FindStringSubmatch(line)
		if m == nil {
			return fmt.Errorf("malformed trailer line %q", line)
		}
		key, val := m[1], strings.TrimSpace(m[2])
		if !isAttributionTrailerLine(line) {
			continue
		}
		switch key {
		case TrailerInitiatedBy:
			initiatedBy = append(initiatedBy, val)
		case TrailerThread:
			threadVals = append(threadVals, val)
		case TrailerTurn:
			turnVals = append(turnVals, val)
		case TrailerBackend:
			backendVals = append(backendVals, val)
		case TrailerCoAuthoredBy:
			coAuthors = append(coAuthors, val)
		default:
			return fmt.Errorf("unexpected or mis-cased Guild Hall trailer key %q", key)
		}
	}

	if len(initiatedBy) != 1 || initiatedBy[0] == "" {
		return fmt.Errorf("invalid %s trailer count (%d)", TrailerInitiatedBy, len(initiatedBy))
	}
	if len(threadVals) != 1 {
		return fmt.Errorf("invalid %s trailer count (%d)", TrailerThread, len(threadVals))
	}
	if len(turnVals) != 1 || turnVals[0] != rec.TurnID {
		return fmt.Errorf("%s mismatch (got %v, want %s)", TrailerTurn, turnVals, rec.TurnID)
	}
	if len(backendVals) != 1 || backendVals[0] == "" {
		return fmt.Errorf("invalid %s trailer count (%d)", TrailerBackend, len(backendVals))
	}

	wantThreadSuffix := "(" + rec.ThreadID + ")"
	if !strings.HasSuffix(threadVals[0], wantThreadSuffix) {
		return fmt.Errorf("%s mismatch (got %q, want suffix %q)", TrailerThread, threadVals[0], wantThreadSuffix)
	}
	// If the thread is private in SQLite, ensure the trailer never leaked a non-"private" slug.
	if isPriv, ok := s.lookupThreadPrivate(ctx, rec.ThreadID); ok && isPriv {
		wantPrivate := "private (" + rec.ThreadID + ")"
		if threadVals[0] != wantPrivate {
			return fmt.Errorf("private thread %s trailer mismatch (got %q, want %q)", TrailerThread, threadVals[0], wantPrivate)
		}
	}

	// If initiator member row exists in SQLite with git_email/feishu_open_id, verify exact value.
	if wantInit, ok := s.lookupMemberInitiatedBy(ctx, rec.InitiatorID); ok && initiatedBy[0] != wantInit {
		return fmt.Errorf("%s mismatch (got %q, want %q)", TrailerInitiatedBy, initiatedBy[0], wantInit)
	}

	// Verify co-sender count and identities (when member rows exist).
	if len(coAuthors) != len(rec.CosenderIDs) {
		return fmt.Errorf("%s count mismatch (got %d, want %d)", TrailerCoAuthoredBy, len(coAuthors), len(rec.CosenderIDs))
	}
	for _, cid := range rec.CosenderIDs {
		if wantCo, ok := s.lookupMemberCoAuthor(ctx, cid); ok {
			if !slices.Contains(coAuthors, wantCo) {
				return fmt.Errorf("missing expected %s %q", TrailerCoAuthoredBy, wantCo)
			}
		}
	}
	return nil
}

func (s *Service) lookupThreadPrivate(ctx context.Context, threadID string) (bool, bool) {
	var vis string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT visibility FROM thread WHERE id = ?`, threadID).Scan(&vis)
	})
	if err != nil {
		return false, false
	}
	return vis == "private", true
}

func (s *Service) lookupMemberInitiatedBy(ctx context.Context, memberID string) (string, bool) {
	var (
		email  sql.NullString
		openID sql.NullString
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT git_email, feishu_open_id FROM member WHERE id = ?`, memberID).Scan(&email, &openID)
	})
	if err != nil {
		return "", false
	}
	tc := TurnCommitContext{
		InitiatorID:           memberID,
		InitiatorEmail:        email.String,
		InitiatorFeishuOpenID: openID.String,
	}
	return tc.FormatInitiatedBy(), true
}

func (s *Service) lookupMemberCoAuthor(ctx context.Context, memberID string) (string, bool) {
	var (
		name    sql.NullString
		gitName sql.NullString
		email   sql.NullString
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT name, git_name, git_email FROM member WHERE id = ?`, memberID).Scan(&name, &gitName, &email)
	})
	if err != nil || strings.TrimSpace(email.String) == "" {
		return "", false
	}
	display := strings.TrimSpace(gitName.String)
	if display == "" {
		display = strings.TrimSpace(name.String)
	}
	if display == "" {
		return "", false
	}
	return fmt.Sprintf("%s <%s>", display, strings.TrimSpace(email.String)), true
}
