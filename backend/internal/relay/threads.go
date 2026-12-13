package relay

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// CreateThread implements ThreadService.CreateThread.
// Creates a shared project thread or a private scratch/project thread (budget_cap_micro = NULL per R50).
func (s *Service) CreateThread(ctx context.Context, req *v1.CreateThreadRequest) (*v1.CreateThreadResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil {
		return nil, toConnectError(errInvalidArgument("request is required"))
	}

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}

	projectID := strings.TrimSpace(req.GetProjectId())
	title := strings.TrimSpace(req.GetTitle())
	repoID := strings.TrimSpace(req.GetRepositoryId())
	backendOverride := strings.TrimSpace(req.GetBackendOverride())

	vis := req.GetVisibility()
	if vis == v1.ThreadVisibility_THREAD_VISIBILITY_UNSPECIFIED {
		if projectID == "" {
			vis = v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE
		} else {
			vis = v1.ThreadVisibility_THREAD_VISIBILITY_SHARED
		}
	}
	if vis != v1.ThreadVisibility_THREAD_VISIBILITY_SHARED && vis != v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE {
		return nil, toConnectError(errInvalidArgument("invalid thread visibility"))
	}
	if vis == v1.ThreadVisibility_THREAD_VISIBILITY_SHARED && projectID == "" {
		return nil, toConnectError(errInvalidArgument("shared thread requires project_id"))
	}

	visDB := "shared"
	if vis == v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE {
		visDB = "private"
	}

	// Verify project / repository existence and permissions.
	if projectID != "" {
		exists, err := s.projectExists(ctx, projectID)
		if err != nil {
			return nil, toConnectError(err)
		}
		if !exists {
			return nil, toConnectError(errNotFound("project"))
		}
		dec := s.policy.Evaluate(ctx, policy.Request{
			Actors: []policy.Actor{actor},
			Action: "thread.ask_shared",
			Target: policy.Target{
				Kind:             "project",
				ID:               projectID,
				ProjectID:        projectID,
				ThreadVisibility: "shared",
			},
		})
		if dec.Effect != policy.EffectAllow {
			return nil, toConnectError(errPermissionRole("caller is not allowed to create threads in this project"))
		}
	} else {
		// Private scratch thread: verify active member can create private threads.
		dec := s.policy.Evaluate(ctx, policy.Request{
			Actors: []policy.Actor{actor},
			Action: "thread.private",
			Target: policy.Target{
				Kind:             "thread",
				ThreadVisibility: "private",
				ThreadCreatorID:  actor.MemberID,
			},
		})
		if !dec.Allowed {
			return nil, toConnectError(decisionToError(dec))
		}
	}

	if repoID != "" {
		if err := s.verifyRepository(ctx, repoID, projectID); err != nil {
			return nil, toConnectError(err)
		}
	}

	threadID := newID("thr")
	nowMs := s.now().UTC().UnixMilli()
	tr := threadRow{
		id:              threadID,
		projectID:       projectID,
		visibility:      visDB,
		creatorID:       sess.MemberID,
		title:           title,
		status:          "idle",
		backendOverride: backendOverride,
		repositoryID:    repoID,
		budgetCapMicro:  nil, // R50: always Unlimited (NULL) by default
		lastSeq:         0,
		createdAt:       nowMs,
		updatedAt:       nowMs,
	}
	thProto := tr.toProto(0)

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO thread (
				id, project_id, visibility, creator_id, title, status,
				backend_override, repository_id, branch, worktree_path,
				parent_thread_id, parent_seq, budget_cap_micro, last_seq,
				executor_session, catch_up_card_id, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, 'idle', ?, ?, NULL, NULL, NULL, NULL, NULL, 0, NULL, NULL, ?, ?)`,
			threadID, nullIfEmpty(projectID), visDB, sess.MemberID, nullIfEmpty(title),
			nullIfEmpty(backendOverride), nullIfEmpty(repoID), nowMs, nowMs,
		); err != nil {
			return fmt.Errorf("relay: insert thread: %w", err)
		}

		if visDB == "shared" && projectID != "" {
			if _, err := appendTypedEvent(ctx, w, "project:"+projectID, "thread.updated", &v1.ThreadPayload{
				Thread: thProto,
			}, req.GetIdempotencyKey()); err != nil {
				return err
			}
			return s.auditInTx(ctx, w, sess.MemberID, "thread.created", threadID, map[string]any{
				"thread_id":  threadID,
				"visibility": "shared",
				"project_id": projectID,
				"title":      title,
			})
		}

		// Private thread: emit on creator's `me` topic only; NEVER log title in audit (C3 Observability).
		if _, err := appendTypedEvent(ctx, w, "me:"+sess.MemberID, "thread.updated", &v1.ThreadPayload{
			Thread: thProto,
		}, req.GetIdempotencyKey()); err != nil {
			return err
		}
		return s.auditInTx(ctx, w, sess.MemberID, "thread.private_created", threadID, map[string]any{
			"thread_id":  threadID,
			"visibility": "private",
			"project_id": projectID,
		})
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	if s.audit != nil {
		api.MarkAuditRecorded(ctx)
	}

	var firstMsgProto *v1.Message
	if fm := req.GetFirstMessage(); fm != nil && (strings.TrimSpace(fm.GetText()) != "" || len(fm.GetAttachments()) > 0) {
		firstReq := proto.Clone(fm).(*v1.SendMessageRequest)
		firstReq.Thread = threadID
		if strings.TrimSpace(firstReq.GetClientMsgId()) == "" {
			if k := strings.TrimSpace(req.GetIdempotencyKey()); k != "" {
				firstReq.ClientMsgId = k
			} else {
				firstReq.ClientMsgId = newID("cmsg")
			}
		}
		sendResp, serr := s.SendMessage(ctx, firstReq)
		if serr != nil {
			return nil, serr
		}
		firstMsgProto = sendResp.GetMessage()
		if updated, uerr := s.loadThreadWithQueueCount(ctx, threadID); uerr == nil {
			thProto = updated
		}
	}

	return &v1.CreateThreadResponse{
		Thread:       thProto,
		FirstMessage: firstMsgProto,
	}, nil
}

// GetThread implements ThreadService.GetThread.
// Private threads are strictly creator-only for every role (permission_denied/private_thread).
func (s *Service) GetThread(ctx context.Context, req *v1.GetThreadRequest) (*v1.GetThreadResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil || strings.TrimSpace(req.GetThreadId()) == "" {
		return nil, toConnectError(errInvalidArgument("thread_id is required"))
	}
	threadID := strings.TrimSpace(req.GetThreadId())

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}
	tr, err := s.loadThread(ctx, threadID)
	if err != nil {
		return nil, toConnectError(err)
	}

	// Private-thread hard invariant FIRST; shared threads allow metadata-only for non-member admins (Master Plan 8.2).
	eff, err := s.authorizeThread(ctx, actor, tr, accessMetadata)
	if err != nil {
		return nil, toConnectError(err)
	}

	var (
		qCount    int
		catchUp   *v1.CatchUpCard
		decisions []*v1.Decision
	)
	err = s.store.Read(ctx, func(r *store.Reader) error {
		var rerr error
		qCount, rerr = countQueuedMessages(ctx, r, threadID)
		if rerr != nil {
			return rerr
		}
		if eff == policy.EffectAllow || eff == policy.EffectReadOnly {
			catchUp, rerr = loadCatchUpCard(ctx, r, tr)
			if rerr != nil {
				return rerr
			}
			decisions, rerr = loadDecisions(ctx, r, threadID)
			if rerr != nil {
				return rerr
			}
		}
		return nil
	})
	if err != nil {
		return nil, toConnectError(err)
	}

	return &v1.GetThreadResponse{
		Thread:    tr.toProto(int32(qCount)), //nolint:gosec // bounded queue count
		CatchUp:   catchUp,
		Decisions: decisions,
	}, nil
}

// ListThreads implements ThreadService.ListThreads.
// Invariant: NEVER returns another member's private thread under any role (including admin, super_admin, owner).
func (s *Service) ListThreads(ctx context.Context, req *v1.ListThreadsRequest) (*v1.ListThreadsResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil {
		req = &v1.ListThreadsRequest{}
	}

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}

	projectID := strings.TrimSpace(req.GetProjectId())
	queryFilter := strings.ToLower(strings.TrimSpace(req.GetQuery()))
	pageSize := int(req.GetPageSize())
	if pageSize <= 0 {
		pageSize = DefaultListThreadsPageSize
	}
	if pageSize > MaxListThreadsPageSize {
		pageSize = MaxListThreadsPageSize
	}

	var (
		hasCursor   bool
		cursorUpdAt int64
		cursorID    string
	)
	if tok := strings.TrimSpace(req.GetPageToken()); tok != "" {
		u, id, ok := decodeThreadPageToken(tok)
		if !ok {
			return nil, toConnectError(errInvalidArgument("invalid page_token"))
		}
		hasCursor = true
		cursorUpdAt = u
		cursorID = id
	}

	statusSet := make(map[string]struct{}, len(req.GetStatus()))
	for _, st := range req.GetStatus() {
		if dbVal, ok := threadStatusToDB(st); ok {
			statusSet[dbVal] = struct{}{}
		}
	}

	isExec, isAdmin := s.hasExecutiveOrAdminRole(actor)
	allowedProjects := s.accessibleProjectSet(actor)

	// If filtering by a specific non-private project, check project existence & visibility.
	if projectID != "" && !req.GetPrivateOnly() {
		exists, err := s.projectExists(ctx, projectID)
		if err != nil {
			return nil, toConnectError(err)
		}
		if !exists {
			return nil, toConnectError(errNotFound("project"))
		}
		if !isExec && !isAdmin && !allowedProjects[projectID] {
			return nil, toConnectError(errPermissionRole("caller does not have access to this project"))
		}
	}

	var matched []threadRow
	err = s.store.Read(ctx, func(r *store.Reader) error {
		var (
			sb   strings.Builder
			args []any
		)
		sb.WriteString(`
			SELECT t.id, t.project_id, p.org_id, t.visibility, t.creator_id,
			       t.title, t.status, t.backend_override, t.repository_id, t.branch,
			       t.parent_thread_id, t.parent_seq, t.budget_cap_micro, t.last_seq,
			       t.catch_up_card_id, t.created_at, t.updated_at
			FROM thread t
			LEFT JOIN project p ON p.id = t.project_id
			WHERE `)

		if req.GetPrivateOnly() {
			// Strictly caller's own private threads only.
			sb.WriteString(`t.visibility = 'private' AND t.creator_id = ?`)
			args = append(args, actor.MemberID)
			if projectID != "" {
				sb.WriteString(` AND t.project_id = ?`)
				args = append(args, projectID)
			}
		} else if projectID != "" {
			// Shared threads in projectID + caller's own private threads in projectID.
			sb.WriteString(`t.project_id = ? AND (t.visibility = 'shared' OR (t.visibility = 'private' AND t.creator_id = ?))`)
			args = append(args, projectID, actor.MemberID)
		} else {
			// All shared threads the caller may view + caller's own private threads.
			if isExec || isAdmin {
				sb.WriteString(`(t.visibility = 'shared' OR (t.visibility = 'private' AND t.creator_id = ?))`)
				args = append(args, actor.MemberID)
			} else if len(allowedProjects) > 0 {
				placeholders := make([]string, 0, len(allowedProjects))
				for pid := range allowedProjects {
					placeholders = append(placeholders, "?")
					args = append(args, pid)
				}
				sb.WriteString(`((t.visibility = 'shared' AND t.project_id IN (`)
				sb.WriteString(strings.Join(placeholders, ","))
				sb.WriteString(`)) OR (t.visibility = 'private' AND t.creator_id = ?))`)
				args = append(args, actor.MemberID)
			} else {
				sb.WriteString(`(t.visibility = 'private' AND t.creator_id = ?)`)
				args = append(args, actor.MemberID)
			}
		}

		if hasCursor {
			sb.WriteString(` AND (COALESCE(t.updated_at, 0) < ? OR (COALESCE(t.updated_at, 0) = ? AND t.id < ?))`)
			args = append(args, cursorUpdAt, cursorUpdAt, cursorID)
		}

		sb.WriteString(` ORDER BY COALESCE(t.updated_at, 0) DESC, t.id DESC`)

		rows, err := r.QueryContext(ctx, sb.String(), args...)
		if err != nil {
			return fmt.Errorf("relay: list threads: %w", err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var (
				tr              threadRow
				pid, oid, title sql.NullString
				bo, rid, br     sql.NullString
				ptid, cuc       sql.NullString
				pseq, bcap      sql.NullInt64
				cat, uat        sql.NullInt64
			)
			if err := rows.Scan(
				&tr.id, &pid, &oid, &tr.visibility, &tr.creatorID,
				&title, &tr.status, &bo, &rid, &br,
				&ptid, &pseq, &bcap, &tr.lastSeq,
				&cuc, &cat, &uat,
			); err != nil {
				return fmt.Errorf("relay: scan thread list row: %w", err)
			}
			// Defense-in-depth hard invariant: NEVER leak another member's private thread.
			if tr.visibility == "private" && tr.creatorID != actor.MemberID {
				continue
			}
			tr.projectID = pid.String
			tr.orgID = oid.String
			tr.title = title.String
			tr.backendOverride = bo.String
			tr.repositoryID = rid.String
			tr.branch = br.String
			tr.parentThreadID = ptid.String
			tr.parentSeq = pseq.Int64
			if bcap.Valid {
				v := bcap.Int64
				tr.budgetCapMicro = &v
			}
			tr.catchUpCardID = cuc.String
			tr.createdAt = cat.Int64
			tr.updatedAt = uat.Int64

			if len(statusSet) > 0 {
				if _, ok := statusSet[normalizeState(tr.status)]; !ok {
					continue
				}
			}
			if queryFilter != "" && !strings.Contains(strings.ToLower(tr.title), queryFilter) {
				continue
			}
			matched = append(matched, tr)
			if len(matched) > pageSize {
				break
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, toConnectError(err)
	}

	var nextToken string
	if len(matched) > pageSize {
		matched = matched[:pageSize]
		last := matched[len(matched)-1]
		nextToken = encodeThreadPageToken(last.updatedAt, last.id)
	}

	out := make([]*v1.Thread, 0, len(matched))
	if err := s.store.Read(ctx, func(r *store.Reader) error {
		for _, tr := range matched {
			qCount, err := countQueuedMessages(ctx, r, tr.id)
			if err != nil {
				return err
			}
			out = append(out, tr.toProto(int32(qCount))) //nolint:gosec // bounded queue count
		}
		return nil
	}); err != nil {
		return nil, toConnectError(err)
	}

	return &v1.ListThreadsResponse{
		Threads:       out,
		NextPageToken: nextToken,
	}, nil
}

// BranchThread implements ThreadService.BranchThread.
func (s *Service) BranchThread(ctx context.Context, req *v1.BranchThreadRequest) (*v1.BranchThreadResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil || strings.TrimSpace(req.GetFromThread()) == "" {
		return nil, toConnectError(errInvalidArgument("from_thread is required"))
	}
	parentID := strings.TrimSpace(req.GetFromThread())

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}
	parent, err := s.loadThread(ctx, parentID)
	if err != nil {
		return nil, toConnectError(err)
	}
	// Private-thread hard invariant FIRST!
	if _, err := s.authorizeThread(ctx, actor, parent, accessWrite); err != nil {
		return nil, toConnectError(err)
	}

	fromSeq := req.GetFromSeq()
	if fromSeq == 0 {
		fromSeq = parent.lastSeq
	}
	if fromSeq < 0 || fromSeq > parent.lastSeq {
		return nil, toConnectError(errInvalidArgument("from_seq is out of range for parent thread"))
	}

	vis := req.GetVisibility()
	if vis == v1.ThreadVisibility_THREAD_VISIBILITY_UNSPECIFIED {
		vis = threadVisibilityToProto(parent.visibility)
	}
	if parent.visibility == "private" && vis == v1.ThreadVisibility_THREAD_VISIBILITY_SHARED {
		return nil, toConnectError(errInvalidArgument("cannot branch a private thread directly into a shared thread; use MoveToProject with confirmation"))
	}
	if vis == v1.ThreadVisibility_THREAD_VISIBILITY_SHARED && parent.projectID == "" {
		return nil, toConnectError(errInvalidArgument("shared branched thread requires a project"))
	}
	visDB := "shared"
	if vis == v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE {
		visDB = "private"
	}

	title := strings.TrimSpace(req.GetTitle())
	if title == "" {
		if parent.title != "" {
			title = parent.title + " (branch)"
		} else {
			title = "Branch"
		}
	}

	newThreadID := newID("thr")
	nowMs := s.now().UTC().UnixMilli()
	child := threadRow{
		id:              newThreadID,
		projectID:       parent.projectID,
		visibility:      visDB,
		creatorID:       sess.MemberID,
		title:           title,
		status:          "idle",
		backendOverride: parent.backendOverride,
		repositoryID:    parent.repositoryID,
		branch:          parent.branch,
		parentThreadID:  parent.id,
		parentSeq:       fromSeq,
		budgetCapMicro:  nil, // R50: Unlimited by default
		lastSeq:         0,
		createdAt:       nowMs,
		updatedAt:       nowMs,
	}
	childProto := child.toProto(0)

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO thread (
				id, project_id, visibility, creator_id, title, status,
				backend_override, repository_id, branch, worktree_path,
				parent_thread_id, parent_seq, budget_cap_micro, last_seq,
				executor_session, catch_up_card_id, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, 'idle', ?, ?, ?, NULL, ?, ?, NULL, 0, NULL, NULL, ?, ?)`,
			newThreadID, nullIfEmpty(child.projectID), visDB, sess.MemberID, nullIfEmpty(title),
			nullIfEmpty(child.backendOverride), nullIfEmpty(child.repositoryID), nullIfEmpty(child.branch),
			parent.id, fromSeq, nowMs, nowMs,
		); err != nil {
			return fmt.Errorf("relay: insert branched thread: %w", err)
		}

		if visDB == "shared" && child.projectID != "" {
			if _, err := appendTypedEvent(ctx, w, "project:"+child.projectID, "thread.updated", &v1.ThreadPayload{
				Thread: childProto,
			}, req.GetIdempotencyKey()); err != nil {
				return err
			}
			return s.auditInTx(ctx, w, sess.MemberID, "thread.branched", newThreadID, map[string]any{
				"thread_id":        newThreadID,
				"parent_thread_id": parent.id,
				"parent_seq":       fromSeq,
				"visibility":       "shared",
				"project_id":       child.projectID,
			})
		}
		if _, err := appendTypedEvent(ctx, w, "me:"+sess.MemberID, "thread.updated", &v1.ThreadPayload{
			Thread: childProto,
		}, req.GetIdempotencyKey()); err != nil {
			return err
		}
		return s.auditInTx(ctx, w, sess.MemberID, "thread.branched", newThreadID, map[string]any{
			"thread_id":        newThreadID,
			"parent_thread_id": parent.id,
			"parent_seq":       fromSeq,
			"visibility":       "private",
		})
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	if s.audit != nil {
		api.MarkAuditRecorded(ctx)
	}
	return &v1.BranchThreadResponse{Thread: childProto}, nil
}

// RenameThread implements ThreadService.RenameThread.
func (s *Service) RenameThread(ctx context.Context, req *v1.RenameThreadRequest) (*v1.RenameThreadResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil || strings.TrimSpace(req.GetThreadId()) == "" {
		return nil, toConnectError(errInvalidArgument("thread_id is required"))
	}
	title := strings.TrimSpace(req.GetTitle())
	if title == "" {
		return nil, toConnectError(errInvalidArgument("title is required"))
	}
	threadID := strings.TrimSpace(req.GetThreadId())

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}
	tr, err := s.loadThread(ctx, threadID)
	if err != nil {
		return nil, toConnectError(err)
	}
	if _, err := s.authorizeThread(ctx, actor, tr, accessWrite); err != nil {
		return nil, toConnectError(err)
	}
	if isArchivedStatus(tr.status) {
		return nil, toConnectError(errInvalidArgument("archived threads are read-only"))
	}

	nowMs := s.now().UTC().UnixMilli()
	topic := "thread:" + threadID
	var updatedProto *v1.Thread

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		cur, found, err := queryThreadByID(ctx, w, threadID)
		if err != nil {
			return err
		}
		if !found {
			return errNotFound("thread")
		}
		cur.title = title
		cur.updatedAt = nowMs

		qCount, err := countQueuedMessages(ctx, w, threadID)
		if err != nil {
			return err
		}
		thProto := cur.toProto(int32(qCount)) //nolint:gosec // bounded queue count
		evSeq, err := appendTypedEvent(ctx, w, topic, "thread.renamed", &v1.ThreadPayload{
			Thread: thProto,
		}, req.GetIdempotencyKey())
		if err != nil {
			return err
		}
		thProto.LastSeq = evSeq
		updatedProto = thProto

		if _, err := w.ExecContext(ctx,
			`UPDATE thread SET title = ?, last_seq = ?, updated_at = ? WHERE id = ?`,
			title, evSeq, nowMs, threadID); err != nil {
			return fmt.Errorf("relay: rename thread %s: %w", threadID, err)
		}

		if cur.visibility == "shared" && cur.projectID != "" {
			if _, err := appendTypedEvent(ctx, w, "project:"+cur.projectID, "thread.renamed", &v1.ThreadPayload{
				Thread: thProto,
			}, ""); err != nil {
				return err
			}
			return s.auditInTx(ctx, w, sess.MemberID, "thread.renamed", threadID, map[string]any{
				"thread_id": threadID,
				"title":     title,
			})
		}
		if _, err := appendTypedEvent(ctx, w, "me:"+cur.creatorID, "thread.updated", &v1.ThreadPayload{
			Thread: thProto,
		}, ""); err != nil {
			return err
		}
		// Never record private thread title in audit.
		return s.auditInTx(ctx, w, sess.MemberID, "thread.renamed", threadID, map[string]any{
			"thread_id":  threadID,
			"visibility": "private",
		})
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	if s.audit != nil {
		api.MarkAuditRecorded(ctx)
	}
	return &v1.RenameThreadResponse{Thread: updatedProto}, nil
}

// MarkDone implements ThreadService.MarkDone.
func (s *Service) MarkDone(ctx context.Context, req *v1.MarkDoneRequest) (*v1.MarkDoneResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil || strings.TrimSpace(req.GetThreadId()) == "" {
		return nil, toConnectError(errInvalidArgument("thread_id is required"))
	}
	threadID := strings.TrimSpace(req.GetThreadId())

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}
	tr, err := s.loadThread(ctx, threadID)
	if err != nil {
		return nil, toConnectError(err)
	}
	if _, err := s.authorizeThread(ctx, actor, tr, accessWrite); err != nil {
		return nil, toConnectError(err)
	}
	if isArchivedStatus(tr.status) {
		return nil, toConnectError(errInvalidArgument("archived threads cannot be marked done"))
	}

	nowMs := s.now().UTC().UnixMilli()
	topic := "thread:" + threadID
	var updatedProto *v1.Thread

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		cur, found, err := queryThreadByID(ctx, w, threadID)
		if err != nil {
			return err
		}
		if !found {
			return errNotFound("thread")
		}
		qCount, err := countQueuedMessages(ctx, w, threadID)
		if err != nil {
			return err
		}
		if normalizeState(cur.status) == "done" {
			updatedProto = cur.toProto(int32(qCount)) //nolint:gosec // bounded queue count
			return nil
		}
		cur.status = "done"
		cur.updatedAt = nowMs
		thProto := cur.toProto(int32(qCount)) //nolint:gosec // bounded queue count
		evSeq, err := appendTypedEvent(ctx, w, topic, "thread.status", &v1.ThreadPayload{
			Thread: thProto,
		}, req.GetIdempotencyKey())
		if err != nil {
			return err
		}
		thProto.LastSeq = evSeq
		updatedProto = thProto

		if _, err := w.ExecContext(ctx,
			`UPDATE thread SET status = 'done', last_seq = ?, updated_at = ? WHERE id = ?`,
			evSeq, nowMs, threadID); err != nil {
			return fmt.Errorf("relay: mark thread done %s: %w", threadID, err)
		}
		if cur.visibility == "shared" && cur.projectID != "" {
			if _, err := appendTypedEvent(ctx, w, "project:"+cur.projectID, "thread.status", &v1.ThreadPayload{
				Thread: thProto,
			}, ""); err != nil {
				return err
			}
		} else if cur.visibility == "private" {
			if _, err := appendTypedEvent(ctx, w, "me:"+cur.creatorID, "thread.updated", &v1.ThreadPayload{
				Thread: thProto,
			}, ""); err != nil {
				return err
			}
		}
		return s.auditInTx(ctx, w, sess.MemberID, "thread.marked_done", threadID, map[string]any{
			"thread_id": threadID,
		})
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	if s.audit != nil {
		api.MarkAuditRecorded(ctx)
	}
	return &v1.MarkDoneResponse{Thread: updatedProto}, nil
}

// MoveToProject implements ThreadService.MoveToProject (Master Plan 8.1, C3).
// One-way conversion of a creator's private thread into a shared thread in a project they belong to.
// Requires confirm=true and writes an audited `thread.moved_to_project` entry.
func (s *Service) MoveToProject(ctx context.Context, req *v1.MoveToProjectRequest) (*v1.MoveToProjectResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil || strings.TrimSpace(req.GetThread()) == "" || strings.TrimSpace(req.GetProject()) == "" {
		return nil, toConnectError(errInvalidArgument("thread and project are required"))
	}
	threadID := strings.TrimSpace(req.GetThread())
	targetProjectID := strings.TrimSpace(req.GetProject())

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}
	tr, err := s.loadThread(ctx, threadID)
	if err != nil {
		return nil, toConnectError(err)
	}

	// Private-thread hard invariant FIRST! Even admin, super_admin, and owner get private_thread
	// on another member's private thread.
	if tr.visibility == "private" && actor.MemberID != tr.creatorID {
		return nil, toConnectError(errPrivateThread())
	}
	// Check access if already shared before returning the one-way rejection.
	if tr.visibility != "private" {
		if _, err := s.authorizeThread(ctx, actor, tr, accessWrite); err != nil {
			return nil, toConnectError(err)
		}
		return nil, toConnectError(errInvalidArgument("thread is already shared; MoveToProject is one-way from private to shared"))
	}
	if _, err := s.authorizeThread(ctx, actor, tr, accessWrite); err != nil {
		return nil, toConnectError(err)
	}
	if !req.GetConfirm() {
		return nil, toConnectError(errInvalidArgument(
			"confirm=true is required to convert a private thread into a shared project thread",
			&v1.FieldError{Field: "confirm", Reason: "confirmation_required", Message: "explicit confirmation is required"},
		))
	}

	// Verify target project exists and creator belongs to it (Master Plan 8.1).
	exists, err := s.projectExists(ctx, targetProjectID)
	if err != nil {
		return nil, toConnectError(err)
	}
	if !exists {
		return nil, toConnectError(errNotFound("project"))
	}
	projDec := s.policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "thread.ask_shared",
		Target: policy.Target{
			Kind:             "project",
			ID:               targetProjectID,
			ProjectID:        targetProjectID,
			ThreadVisibility: "shared",
		},
	})
	if projDec.Effect != policy.EffectAllow {
		return nil, toConnectError(errPermissionRole("creator must be a member of the target project"))
	}

	nowMs := s.now().UTC().UnixMilli()
	topic := "thread:" + threadID
	var movedProto *v1.Thread

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		cur, found, err := queryThreadByID(ctx, w, threadID)
		if err != nil {
			return err
		}
		if !found {
			return errNotFound("thread")
		}
		if cur.visibility != "private" {
			return errInvalidArgument("thread is already shared; MoveToProject is one-way from private to shared")
		}
		oldProjectID := cur.projectID
		cur.visibility = "shared"
		cur.projectID = targetProjectID
		cur.updatedAt = nowMs

		qCount, err := countQueuedMessages(ctx, w, threadID)
		if err != nil {
			return err
		}
		thProto := cur.toProto(int32(qCount)) //nolint:gosec // bounded queue count
		evSeq, err := appendTypedEvent(ctx, w, topic, "thread.moved_to_project", &v1.ThreadPayload{
			Thread: thProto,
		}, req.GetIdempotencyKey())
		if err != nil {
			return err
		}
		thProto.LastSeq = evSeq
		movedProto = thProto

		if _, err := w.ExecContext(ctx,
			`UPDATE thread SET visibility = 'shared', project_id = ?, last_seq = ?, updated_at = ? WHERE id = ?`,
			targetProjectID, evSeq, nowMs, threadID); err != nil {
			return fmt.Errorf("relay: move thread %s to project %s: %w", threadID, targetProjectID, err)
		}

		if _, err := appendTypedEvent(ctx, w, "project:"+targetProjectID, "thread.moved_to_project", &v1.ThreadPayload{
			Thread: thProto,
		}, ""); err != nil {
			return err
		}

		return s.auditInTx(ctx, w, sess.MemberID, "thread.moved_to_project", threadID, map[string]any{
			"thread_id":      threadID,
			"old_visibility": "private",
			"new_visibility": "shared",
			"old_project_id": oldProjectID,
			"new_project_id": targetProjectID,
		})
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	if s.audit != nil {
		api.MarkAuditRecorded(ctx)
	}
	return &v1.MoveToProjectResponse{Thread: movedProto}, nil
}

// GetHistory implements ThreadService.GetHistory.
// Returns older messages before `before_seq` (or the most recent messages when before_seq <= 0)
// in ascending seq order. Enforces private-thread creator-only isolation.
func (s *Service) GetHistory(ctx context.Context, req *v1.GetHistoryRequest) (*v1.GetHistoryResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil || strings.TrimSpace(req.GetThread()) == "" {
		return nil, toConnectError(errInvalidArgument("thread is required"))
	}
	threadID := strings.TrimSpace(req.GetThread())

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}
	tr, err := s.loadThread(ctx, threadID)
	if err != nil {
		return nil, toConnectError(err)
	}
	// Private-thread hard invariant FIRST; shared history requires read access (not metadata-only).
	if _, err := s.authorizeThread(ctx, actor, tr, accessRead); err != nil {
		return nil, toConnectError(err)
	}

	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = DefaultHistoryLimit
	}
	if limit > MaxHistoryLimit {
		limit = MaxHistoryLimit
	}
	beforeSeq := req.GetBeforeSeq()

	var (
		msgs    []*v1.Message
		hasMore bool
	)
	err = s.store.Read(ctx, func(r *store.Reader) error {
		var (
			rows *sql.Rows
			qerr error
		)
		if beforeSeq > 0 {
			rows, qerr = r.QueryContext(ctx, `
				SELECT id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at
				FROM message
				WHERE thread_id = ? AND seq < ?
				ORDER BY seq DESC
				LIMIT ?`, threadID, beforeSeq, limit+1)
		} else {
			rows, qerr = r.QueryContext(ctx, `
				SELECT id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at
				FROM message
				WHERE thread_id = ?
				ORDER BY seq DESC
				LIMIT ?`, threadID, limit+1)
		}
		if qerr != nil {
			return fmt.Errorf("relay: query history for %s: %w", threadID, qerr)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			m, serr := scanMessageRow(rows)
			if serr != nil {
				return fmt.Errorf("relay: scan history message: %w", serr)
			}
			msgs = append(msgs, m.toProto())
		}
		return rows.Err()
	})
	if err != nil {
		return nil, toConnectError(err)
	}

	if len(msgs) > limit {
		hasMore = true
		msgs = msgs[:limit]
	}
	slices.Reverse(msgs)

	return &v1.GetHistoryResponse{
		Messages: msgs,
		HasMore:  hasMore,
	}, nil
}

// ---------- Helpers ----------

func (s *Service) projectExists(ctx context.Context, projectID string) (bool, error) {
	var exists bool
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var dummy int
		qerr := r.QueryRowContext(ctx, `SELECT 1 FROM project WHERE id = ?`, projectID).Scan(&dummy)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		exists = true
		return nil
	})
	return exists, err
}

func (s *Service) verifyRepository(ctx context.Context, repoID, projectID string) error {
	var (
		repoProj sql.NullString
		found    bool
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		qerr := r.QueryRowContext(ctx, `SELECT project_id FROM repository WHERE id = ?`, repoID).Scan(&repoProj)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		found = true
		return nil
	})
	if err != nil {
		return err
	}
	if !found {
		return errNotFound("repository")
	}
	if projectID != "" && repoProj.Valid && repoProj.String != "" && repoProj.String != projectID {
		return errInvalidArgument("repository does not belong to the specified project")
	}
	return nil
}

func (s *Service) loadThreadWithQueueCount(ctx context.Context, threadID string) (*v1.Thread, error) {
	var out *v1.Thread
	err := s.store.Read(ctx, func(r *store.Reader) error {
		tr, found, err := queryThreadByID(ctx, r, threadID)
		if err != nil {
			return err
		}
		if !found {
			return errNotFound("thread")
		}
		qCount, err := countQueuedMessages(ctx, r, threadID)
		if err != nil {
			return err
		}
		out = tr.toProto(int32(qCount)) //nolint:gosec // bounded queue count
		return nil
	})
	return out, err
}

func (s *Service) accessibleProjectSet(actor policy.Actor) map[string]bool {
	set := make(map[string]bool, len(actor.ProjectIDs))
	for _, pid := range actor.ProjectIDs {
		if pid != "" {
			set[pid] = true
		}
	}
	nowMs := s.now().UTC().UnixMilli()
	for _, g := range actor.Roles {
		if policy.IsExpiredGrant(g, nowMs) {
			continue
		}
		if pid, ok := strings.CutPrefix(g.Scope, "project:"); ok && pid != "" {
			set[pid] = true
		}
		if deptID, ok := strings.CutPrefix(g.Scope, "department:"); ok && deptID != "" {
			for _, pid := range actor.DeptProjectIDs[deptID] {
				if pid != "" {
					set[pid] = true
				}
			}
		}
	}
	return set
}

func encodeThreadPageToken(updatedAt int64, id string) string {
	raw := strconv.FormatInt(updatedAt, 10) + ":" + id
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeThreadPageToken(tok string) (int64, string, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		return 0, "", false
	}
	parts := strings.SplitN(string(raw), ":", 2)
	if len(parts) != 2 || parts[1] == "" {
		return 0, "", false
	}
	u, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, "", false
	}
	return u, parts[1], true
}
