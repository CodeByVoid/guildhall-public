package preview

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Service manages P2 static web preview environments backed by SQLite (`build_job`, `thread`),
// `internal/blob` (`ClassPreview`), and `internal/buildq` (`package-preview` at `background` priority).
type Service struct {
	cfg           Config
	retentionDays int
	store         *store.Store
	blobs         *blob.Store
	buildq        BuildSubmitter
	branches      BranchStateProvider
	access        ThreadAccessChecker
	audit         AuditSink
	txAudit       TxAuditSink
	now           func() time.Time
	log           *slog.Logger
}

// New constructs a preview Service enforcing limits.Caps retention rules.
func New(cfg Config, deps Deps) (*Service, error) {
	if deps.Store == nil {
		return nil, newError(ErrInvalidArgument, "store is required", nil)
	}
	if deps.Blobs == nil {
		return nil, newError(ErrInvalidArgument, "blob store is required", nil)
	}
	normCfg, retDays := cfg.normalized()
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	var txAud TxAuditSink
	if ta, ok := deps.Audit.(TxAuditSink); ok {
		txAud = ta
	}
	return &Service{
		cfg:           normCfg,
		retentionDays: retDays,
		store:         deps.Store,
		blobs:         deps.Blobs,
		buildq:        deps.BuildQueue,
		branches:      deps.Branches,
		access:        deps.AccessCheck,
		audit:         deps.Audit,
		txAudit:       txAud,
		now:           nowFn,
		log:           logger,
	}, nil
}

// Caps returns the immutable hub profile & disk-class limits struct governing this service.
func (s *Service) Caps() limits.Caps { return s.cfg.Caps }

// RetentionDays returns the effective post-branch-close retention period in days
// (7 on disk-normal, 3 on disk-small per Master Plan 12.5 & WP-128).
func (s *Service) RetentionDays() int { return s.retentionDays }

// PreviewURL returns the canonical preview URL for threadID (always ending in "/").
func (s *Service) PreviewURL(threadID string) string {
	rel := "/preview/" + strings.TrimSpace(threadID) + "/"
	base := strings.TrimRight(strings.TrimSpace(s.cfg.BaseURL), "/")
	if base == "" {
		return rel
	}
	return base + rel
}

// SubmitPreviewBuild submits a `package-preview` job to the global build queue strictly at
// `background` priority (Dev Plan §22 WP-128 step 1).
func (s *Service) SubmitPreviewBuild(ctx context.Context, in SubmitPreviewInput) (*buildq.Job, error) {
	if s.buildq == nil {
		return nil, newError(ErrInvalidArgument, "build queue is not configured", nil)
	}
	threadID := strings.TrimSpace(in.ThreadID)
	if threadID == "" {
		return nil, newError(ErrInvalidArgument, "thread_id is required", nil)
	}
	cmd := strings.TrimSpace(in.Cmd)
	if cmd == "" {
		return nil, newError(ErrInvalidArgument, "cmd is required", nil)
	}

	tr, err := s.authorizeThread(ctx, in.ActorID, threadID)
	if err != nil {
		return nil, err
	}

	projectID := firstNonEmpty(strings.TrimSpace(in.ProjectID), tr.projectID)
	branch := firstNonEmpty(strings.TrimSpace(in.Branch), tr.branch)
	repoID := firstNonEmpty(strings.TrimSpace(in.RepositoryID), tr.repoID)
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = "Preview build"
		if branch != "" {
			title = "Preview build · " + branch
		}
	}

	spec := buildq.SubmitSpec{
		IdempotencyKey: strings.TrimSpace(in.IdempotencyKey),
		Kind:           buildq.KindPackagePreview,
		Priority:       buildq.PriorityBackground,
		ProjectID:      projectID,
		ThreadID:       threadID,
		InitiatorID:    strings.TrimSpace(in.ActorID),
		RepositoryID:   repoID,
		RepoPath:       strings.TrimSpace(in.RepoPath),
		WorkDir:        strings.TrimSpace(in.WorkDir),
		Branch:         branch,
		SrcCommit:      strings.TrimSpace(in.CommitSHA),
		Cmd:            cmd,
		CwdRel:         strings.TrimSpace(in.CwdRel),
		Toolchain:      strings.TrimSpace(in.Toolchain),
		TimeoutS:       in.TimeoutS,
		Title:          title,
	}
	job, err := s.buildq.Submit(ctx, spec)
	if err != nil {
		return nil, fmt.Errorf("preview: submit package-preview job: %w", err)
	}
	return job, nil
}

// PublishDir walks in.RootDir (refusing symlinks that escape RootDir), uploads every regular file
// to internal/blob as ClassPreview, and publishes the preview manifest for in.ThreadID.
func (s *Service) PublishDir(ctx context.Context, in PublishDirInput) (Info, error) {
	root := filepath.Clean(strings.TrimSpace(in.RootDir))
	if root == "" || root == "." {
		return Info{}, newError(ErrInvalidArgument, "root_dir is required", nil)
	}
	info, err := os.Stat(root)
	if err != nil {
		return Info{}, newError(ErrInvalidArgument, fmt.Sprintf("stat preview root_dir: %v", err), err)
	}
	if !info.IsDir() {
		return Info{}, newError(ErrInvalidArgument, "root_dir must be a directory", nil)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return Info{}, fmt.Errorf("preview: resolve root_dir: %w", err)
	}

	var files []PublishFile
	var totalBytes int64
	walkErr := filepath.WalkDir(realRoot, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return newError(ErrInvalidPath, fmt.Sprintf("symlinks are not allowed in preview bundles: %s", d.Name()), nil)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(realRoot, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if _, err := sanitizeRelPath(rel); err != nil {
			return err
		}
		if len(files) >= s.cfg.MaxFiles {
			return newError(ErrInvalidArgument, fmt.Sprintf("preview exceeds max file count (%d)", s.cfg.MaxFiles), nil)
		}
		raw, err := os.ReadFile(p) //nolint:gosec // walking caller-supplied build output directory verified under realRoot
		if err != nil {
			return fmt.Errorf("preview: read file %s: %w", rel, err)
		}
		totalBytes += int64(len(raw))
		if totalBytes > s.cfg.MaxTotalBytes {
			return newError(ErrInvalidArgument, fmt.Sprintf("preview exceeds max size (%d bytes)", s.cfg.MaxTotalBytes), nil)
		}
		files = append(files, PublishFile{
			Path: rel,
			Data: raw,
		})
		return nil
	})
	if walkErr != nil {
		return Info{}, walkErr
	}
	return s.PublishFiles(ctx, PublishPreviewInput{
		ThreadID:   in.ThreadID,
		ProjectID:  in.ProjectID,
		JobID:      in.JobID,
		ActorID:    in.ActorID,
		Branch:     in.Branch,
		CommitSHA:  in.CommitSHA,
		EntryPoint: in.EntryPoint,
		Files:      files,
	})
}

// PublishFiles stores every file and the preview Manifest in internal/blob (`ClassPreview`),
// atomically updates blob reference counts, supersedes any older active preview for threadID,
// and persists the artifact index on the corresponding `package-preview` build_job row.
func (s *Service) PublishFiles(ctx context.Context, in PublishPreviewInput) (Info, error) {
	threadID := strings.TrimSpace(in.ThreadID)
	if threadID == "" {
		return Info{}, newError(ErrInvalidArgument, "thread_id is required", nil)
	}
	if len(in.Files) == 0 {
		return Info{}, newError(ErrInvalidArgument, "at least one preview file is required", nil)
	}
	if len(in.Files) > s.cfg.MaxFiles {
		return Info{}, newError(ErrInvalidArgument, fmt.Sprintf("preview exceeds max file count (%d)", s.cfg.MaxFiles), nil)
	}

	tr, err := s.loadThread(ctx, threadID)
	if err != nil {
		return Info{}, err
	}

	entryPoint := strings.TrimSpace(in.EntryPoint)
	if entryPoint == "" {
		entryPoint = DefaultEntryPoint
	}
	cleanEntry, err := sanitizeRelPath(entryPoint)
	if err != nil {
		return Info{}, newError(ErrInvalidPath, "invalid entry_point", err)
	}

	jobID := strings.TrimSpace(in.JobID)
	if jobID == "" {
		jobID = "job_" + ulid.Make().String()
	}

	manifestFiles := make(map[string]ManifestFile, len(in.Files))
	var totalBytes int64
	blobShas := make([]string, 0, len(in.Files)+1)

	for _, f := range in.Files {
		cleanPath, perr := sanitizeRelPath(f.Path)
		if perr != nil {
			return Info{}, perr
		}
		var body io.Reader
		var sniff []byte
		if f.Data != nil {
			sniff = f.Data
			if len(sniff) > 512 {
				sniff = sniff[:512]
			}
			body = bytes.NewReader(f.Data)
		} else if f.Body != nil {
			raw, rerr := io.ReadAll(io.LimitReader(f.Body, s.cfg.MaxTotalBytes+1))
			if rerr != nil {
				return Info{}, fmt.Errorf("preview: read file %s: %w", cleanPath, rerr)
			}
			sniff = raw
			if len(sniff) > 512 {
				sniff = sniff[:512]
			}
			body = bytes.NewReader(raw)
		} else {
			body = bytes.NewReader(nil)
		}

		meta, perr := s.blobs.Put(ctx, body, blob.PutOptions{Class: blob.ClassPreview})
		if perr != nil {
			return Info{}, fmt.Errorf("preview: store blob %s: %w", cleanPath, perr)
		}
		totalBytes += meta.Size
		if totalBytes > s.cfg.MaxTotalBytes {
			return Info{}, newError(ErrInvalidArgument, fmt.Sprintf("preview exceeds max size (%d bytes)", s.cfg.MaxTotalBytes), nil)
		}
		ct := detectPreviewContentType(cleanPath, f.ContentType, sniff)
		manifestFiles[cleanPath] = ManifestFile{
			Path:        cleanPath,
			SHA256:      meta.SHA256,
			SizeBytes:   meta.Size,
			ContentType: ct,
		}
		blobShas = append(blobShas, meta.SHA256)
	}

	if _, ok := manifestFiles[cleanEntry]; !ok {
		return Info{}, newError(ErrInvalidArgument, fmt.Sprintf("preview bundle is missing entry_point %q", cleanEntry), nil)
	}

	nowMs := s.now().UTC().UnixMilli()
	projectID := firstNonEmpty(strings.TrimSpace(in.ProjectID), tr.projectID)
	branch := firstNonEmpty(strings.TrimSpace(in.Branch), tr.branch)
	commitSHA := strings.TrimSpace(in.CommitSHA)

	manifest := Manifest{
		Version:    1,
		PreviewID:  "prv_" + ulid.Make().String(),
		ThreadID:   threadID,
		ProjectID:  projectID,
		JobID:      jobID,
		Branch:     branch,
		CommitSHA:  commitSHA,
		EntryPoint: cleanEntry,
		CreatedAt:  nowMs,
		Files:      manifestFiles,
		TotalBytes: totalBytes,
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return Info{}, fmt.Errorf("preview: marshal manifest: %w", err)
	}
	manifestMeta, err := s.blobs.Put(ctx, bytes.NewReader(manifestBytes), blob.PutOptions{Class: blob.ClassPreview})
	if err != nil {
		return Info{}, fmt.Errorf("preview: store manifest blob: %w", err)
	}
	blobShas = append(blobShas, manifestMeta.SHA256)

	// Build build_job.artifacts list: manifest entry first, then deterministic sorted file entries.
	artifacts := make([]buildq.Artifact, 0, len(manifestFiles)+1)
	artifacts = append(artifacts, buildq.Artifact{
		Name:           ManifestArtifactName,
		SHA256:         manifestMeta.SHA256,
		SizeBytes:      manifestMeta.Size,
		RetentionClass: blob.ClassPreview,
	})
	sortedPaths := make([]string, 0, len(manifestFiles))
	for p := range manifestFiles {
		sortedPaths = append(sortedPaths, p)
	}
	sort.Strings(sortedPaths)
	for _, p := range sortedPaths {
		mf := manifestFiles[p]
		artifacts = append(artifacts, buildq.Artifact{
			Name:           mf.Path,
			SHA256:         mf.SHA256,
			SizeBytes:      mf.SizeBytes,
			RetentionClass: blob.ClassPreview,
		})
	}
	artifactsJSON, err := json.Marshal(artifacts)
	if err != nil {
		return Info{}, fmt.Errorf("preview: marshal build artifacts: %w", err)
	}

	summary := fmt.Sprintf("preview published (%d files, %d bytes)", len(manifestFiles), totalBytes)

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		// 1. AddRef on all new preview blobs BEFORE superseding older previews so shared
		// content-addressed blobs across rebuilds never drop to 0 refs.
		for _, sha := range uniqueStrings(blobShas) {
			if err := s.blobs.AddRef(ctx, w, sha); err != nil {
				return fmt.Errorf("preview: add ref %s: %w", sha, err)
			}
		}

		// 2. Find any prior active preview build_jobs for this thread to supersede.
		priorJobs, err := queryActivePreviewJobsSQL(ctx, w, threadID)
		if err != nil {
			return err
		}

		// 3. Upsert/update the build_job row with the preview manifest + file artifacts.
		var exists int
		qerr := w.QueryRowContext(ctx, `SELECT 1 FROM build_job WHERE id = ?`, jobID).Scan(&exists)
		if errors.Is(qerr, sql.ErrNoRows) {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO build_job (
					id, kind, project_id, thread_id, initiator_id, priority, state,
					enqueued_at, started_at, ended_at, cmd, src_commit, timeout_s,
					exit_code, summary, artifacts, resource_class, route
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'package-preview', ?, 1200, 0, ?, ?, 'light', 'hub')`,
				jobID, string(buildq.KindPackagePreview), nullIfEmpty(projectID), threadID,
				nullIfEmpty(strings.TrimSpace(in.ActorID)), string(buildq.PriorityBackground),
				string(buildq.StateSucceeded), nowMs, nowMs, nowMs,
				nullIfEmpty(commitSHA), summary, string(artifactsJSON),
			); err != nil {
				return fmt.Errorf("preview: insert build_job %s: %w", jobID, err)
			}
		} else if qerr != nil {
			return fmt.Errorf("preview: check build_job %s: %w", jobID, qerr)
		} else {
			if _, err := w.ExecContext(ctx, `
				UPDATE build_job
				SET state = ?, ended_at = COALESCE(ended_at, ?),
				    src_commit = COALESCE(NULLIF(?, ''), src_commit),
				    summary = ?, artifacts = ?, end_reason = NULL
				WHERE id = ?`,
				string(buildq.StateSucceeded), nowMs, commitSHA, summary, string(artifactsJSON), jobID,
			); err != nil {
				return fmt.Errorf("preview: update build_job %s: %w", jobID, err)
			}
		}

		// 4. Supersede prior previews for this thread and release their blob refs.
		for _, prev := range priorJobs {
			if prev.jobID == jobID {
				continue
			}
			if _, err := w.ExecContext(ctx, `
				UPDATE build_job SET end_reason = ? WHERE id = ? AND COALESCE(end_reason, '') = ''`,
				EndReasonSuperseded, prev.jobID,
			); err != nil {
				return fmt.Errorf("preview: supersede prior job %s: %w", prev.jobID, err)
			}
			for _, sha := range uniqueStrings(artifactSHAs(prev.artifacts)) {
				if rerr := s.blobs.ReleaseRef(ctx, w, sha); rerr != nil && !errors.Is(rerr, blob.ErrNotFound) {
					return fmt.Errorf("preview: release prior blob ref %s: %w", sha, rerr)
				}
			}
		}

		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  firstNonEmpty(strings.TrimSpace(in.ActorID), "system"),
			Action: "preview.published",
			Target: threadID,
			Details: map[string]any{
				"thread_id":    threadID,
				"project_id":   projectID,
				"job_id":       jobID,
				"preview_id":   manifest.PreviewID,
				"commit_sha":   commitSHA,
				"file_count":   len(manifestFiles),
				"total_bytes":  totalBytes,
				"manifest_sha": manifestMeta.SHA256,
			},
		})
	})
	if err != nil {
		return Info{}, err
	}

	bState := s.resolveBranchState(ctx, tr)
	expiresAt := s.computeExpiresAt(bState)
	return Info{
		ThreadID:      threadID,
		ProjectID:     projectID,
		JobID:         jobID,
		URL:           s.PreviewURL(threadID),
		CommitSHA:     commitSHA,
		Branch:        branch,
		Status:        StatusReady,
		CreatedAt:     nowMs,
		ExpiresAt:     expiresAt,
		RetentionDays: s.retentionDays,
		FileCount:     len(manifestFiles),
		TotalBytes:    totalBytes,
		EntryPoint:    cleanEntry,
	}, nil
}

// GetPreview returns the current preview environment status, URL, commit SHA, and expiry time
// for threadID. Strictly enforces creator-only access on private threads (D2).
func (s *Service) GetPreview(ctx context.Context, actorID, threadID string) (Info, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return Info{}, newError(ErrInvalidArgument, "thread_id is required", nil)
	}
	tr, err := s.authorizeThread(ctx, actorID, threadID)
	if err != nil {
		return Info{}, err
	}

	job, found, err := s.loadLatestPreviewJob(ctx, threadID)
	if err != nil {
		return Info{}, err
	}
	if !found {
		return Info{
			ThreadID:      threadID,
			ProjectID:     tr.projectID,
			Branch:        tr.branch,
			Status:        StatusNone,
			RetentionDays: s.retentionDays,
		}, nil
	}

	bState := s.resolveBranchState(ctx, tr)
	expiresAt := s.computeExpiresAt(bState)
	nowMs := s.now().UTC().UnixMilli()

	// Active/in-flight package-preview job.
	switch buildq.State(job.state) {
	case buildq.StateQueued, buildq.StateHeld, buildq.StatePreparing, buildq.StateRunning:
		return Info{
			ThreadID:      threadID,
			ProjectID:     tr.projectID,
			JobID:         job.jobID,
			CommitSHA:     job.commitSHA,
			Branch:        tr.branch,
			Status:        StatusBuilding,
			CreatedAt:     job.enqueuedAt,
			RetentionDays: s.retentionDays,
		}, nil
	case buildq.StateFailed, buildq.StateCancelled, buildq.StateTimedOut, buildq.StateInterrupted:
		return Info{
			ThreadID:      threadID,
			ProjectID:     tr.projectID,
			JobID:         job.jobID,
			CommitSHA:     job.commitSHA,
			Branch:        tr.branch,
			Status:        StatusFailed,
			CreatedAt:     job.endedAtOrEnqueued(),
			RetentionDays: s.retentionDays,
		}, nil
	}

	info := Info{
		ThreadID:      threadID,
		ProjectID:     tr.projectID,
		JobID:         job.jobID,
		CommitSHA:     job.commitSHA,
		Branch:        tr.branch,
		CreatedAt:     job.endedAtOrEnqueued(),
		ExpiresAt:     expiresAt,
		RetentionDays: s.retentionDays,
	}

	if job.endReason == EndReasonExpired || (expiresAt != nil && nowMs >= *expiresAt) {
		info.Status = StatusExpired
		return info, nil
	}

	manifest, ok, err := s.loadManifest(ctx, job.artifacts)
	if err != nil {
		return Info{}, err
	}
	if !ok {
		info.Status = StatusExpired
		return info, nil
	}

	info.Status = StatusReady
	info.URL = s.PreviewURL(threadID)
	info.CommitSHA = firstNonEmpty(manifest.CommitSHA, job.commitSHA)
	info.Branch = firstNonEmpty(manifest.Branch, tr.branch)
	info.CreatedAt = manifest.CreatedAt
	info.FileCount = len(manifest.Files)
	info.TotalBytes = manifest.TotalBytes
	info.EntryPoint = manifest.EntryPoint
	return info, nil
}

// ResolveFile authorizes actorID on threadID, verifies the preview is live and unexpired, validates
// relPath against traversal attacks, and opens the immutable content-addressed blob file.
func (s *Service) ResolveFile(ctx context.Context, actorID, threadID, relPath string) (ResolvedFile, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return ResolvedFile{}, newError(ErrInvalidArgument, "thread_id is required", nil)
	}
	tr, err := s.authorizeThread(ctx, actorID, threadID)
	if err != nil {
		return ResolvedFile{}, err
	}

	job, found, err := s.loadLatestSucceededPreviewJob(ctx, threadID)
	if err != nil {
		return ResolvedFile{}, err
	}
	if !found {
		return ResolvedFile{}, newError(ErrNotFound, "no preview published for thread", nil)
	}

	bState := s.resolveBranchState(ctx, tr)
	expiresAt := s.computeExpiresAt(bState)
	if job.endReason == EndReasonExpired || (expiresAt != nil && s.now().UTC().UnixMilli() >= *expiresAt) {
		return ResolvedFile{}, newError(ErrExpired, "preview has expired after branch retention period", nil)
	}

	manifest, ok, err := s.loadManifest(ctx, job.artifacts)
	if err != nil {
		return ResolvedFile{}, err
	}
	if !ok {
		return ResolvedFile{}, newError(ErrNotFound, "preview manifest not found", nil)
	}

	target := relPath
	if target == "" || target == "/" {
		target = manifest.EntryPoint
	} else {
		clean, perr := sanitizeRelPath(target)
		if perr != nil {
			return ResolvedFile{}, perr
		}
		target = clean
	}

	entry, exists := manifest.Files[target]
	if !exists {
		return ResolvedFile{}, newError(ErrNotFound, fmt.Sprintf("preview file %q not found", target), nil)
	}

	f, meta, err := s.blobs.OpenFile(ctx, entry.SHA256)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return ResolvedFile{}, newError(ErrNotFound, "preview blob not found", err)
		}
		return ResolvedFile{}, fmt.Errorf("preview: open blob %s: %w", entry.SHA256, err)
	}

	ct := entry.ContentType
	if ct == "" {
		ct = detectPreviewContentType(entry.Path, "", nil)
	}
	return ResolvedFile{
		ThreadID:    threadID,
		JobID:       job.jobID,
		Path:        entry.Path,
		SHA256:      meta.SHA256,
		SizeBytes:   meta.Size,
		ContentType: ct,
		CreatedAt:   meta.CreatedAt,
		File:        f,
	}, nil
}

// SweepRetention evaluates every active `package-preview` job against Master Plan 12.5 & WP-128:
//   - Keeps previews while the thread's branch is open (or state unknown -> fail-closed).
//   - Once closed/merged/done, keeps previews for `RetentionDays()` (7 days on `disk-normal`,
//     3 days on `disk-small`, from `limits.Caps`).
//   - Past expiry, releases all preview blob references inside `store.Tx` so `internal/cleanup`
//     blob GC cleanly deletes unreferenced blobs, and marks the preview `preview_expired`.
func (s *Service) SweepRetention(ctx context.Context) (SweepResult, error) {
	var jobs []previewJobRow
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var qerr error
		jobs, qerr = queryAllActivePreviewJobsSQL(ctx, r)
		return qerr
	})
	if err != nil {
		return SweepResult{}, err
	}

	now := s.now().UTC()
	nowMs := now.UnixMilli()
	var res SweepResult

	for _, job := range jobs {
		res.Evaluated++
		tr, terr := s.loadThread(ctx, job.threadID)
		if terr != nil {
			if errors.Is(terr, ErrNotFound) {
				// Orphaned preview for a deleted thread -> expire after retention period since creation.
				closedAt := time.UnixMilli(job.endedAtOrEnqueued()).UTC()
				if now.Sub(closedAt) < time.Duration(s.retentionDays)*24*time.Hour {
					res.KeptWithinGrace++
					continue
				}
			} else {
				return res, terr
			}
		} else {
			bState := s.resolveBranchState(ctx, tr)
			if !bState.Known || bState.Open {
				res.KeptOpen++
				continue
			}
			expiresAt := s.computeExpiresAt(bState)
			if expiresAt == nil || nowMs < *expiresAt {
				res.KeptWithinGrace++
				continue
			}
		}

		shas := uniqueStrings(artifactSHAs(job.artifacts))
		released := 0
		txErr := s.store.Tx(ctx, func(w *store.Writer) error {
			execRes, uerr := w.ExecContext(ctx, `
				UPDATE build_job
				SET end_reason = ?
				WHERE id = ? AND COALESCE(end_reason, '') = ''`,
				EndReasonExpired, job.jobID,
			)
			if uerr != nil {
				return fmt.Errorf("preview: mark expired %s: %w", job.jobID, uerr)
			}
			n, _ := execRes.RowsAffected()
			if n == 0 {
				return nil
			}
			for _, sha := range shas {
				if rerr := s.blobs.ReleaseRef(ctx, w, sha); rerr != nil {
					if errors.Is(rerr, blob.ErrNotFound) {
						continue
					}
					return fmt.Errorf("preview: release ref %s: %w", sha, rerr)
				}
				released++
			}
			return s.recordAuditTx(ctx, w, AuditEvent{
				Actor:  "system",
				Action: "preview.expired",
				Target: job.threadID,
				Details: map[string]any{
					"thread_id":      job.threadID,
					"job_id":         job.jobID,
					"retention_days": s.retentionDays,
					"disk_class":     string(s.cfg.Caps.DiskClass()),
					"released_blobs": released,
				},
			})
		})
		if txErr != nil {
			return res, txErr
		}
		res.Expired++
		res.ReleasedBlobs += released
		res.ExpiredJobIDs = append(res.ExpiredJobIDs, job.jobID)
	}
	return res, nil
}

// ---------- internal helpers ----------

type threadRow struct {
	id         string
	projectID  string
	visibility string
	creatorID  string
	status     string
	repoID     string
	branch     string
	updatedAt  int64
}

type previewJobRow struct {
	jobID      string
	threadID   string
	projectID  string
	state      string
	commitSHA  string
	endReason  string
	enqueuedAt int64
	endedAt    sql.NullInt64
	artifacts  []buildq.Artifact
}

func (j previewJobRow) endedAtOrEnqueued() int64 {
	if j.endedAt.Valid && j.endedAt.Int64 > 0 {
		return j.endedAt.Int64
	}
	return j.enqueuedAt
}

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *Service) loadThread(ctx context.Context, threadID string) (threadRow, error) {
	var tr threadRow
	var found bool
	err := s.store.Read(ctx, func(r *store.Reader) error {
		qerr := r.QueryRowContext(ctx, `
			SELECT id, COALESCE(project_id, ''), visibility, creator_id, status,
			       COALESCE(repository_id, ''), COALESCE(branch, ''), COALESCE(updated_at, 0)
			FROM thread WHERE id = ?`, threadID,
		).Scan(&tr.id, &tr.projectID, &tr.visibility, &tr.creatorID, &tr.status, &tr.repoID, &tr.branch, &tr.updatedAt)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return fmt.Errorf("preview: load thread %s: %w", threadID, qerr)
		}
		found = true
		return nil
	})
	if err != nil {
		return threadRow{}, err
	}
	if !found {
		return threadRow{}, newError(ErrNotFound, fmt.Sprintf("thread %s not found", threadID), nil)
	}
	return tr, nil
}

// authorizeThread enforces D2 private-thread creator-only isolation FIRST for every role
// (owner and super_admin included), then optional shared-thread membership authorization.
func (s *Service) authorizeThread(ctx context.Context, actorID, threadID string) (threadRow, error) {
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		return threadRow{}, ErrUnauthenticated
	}
	tr, err := s.loadThread(ctx, threadID)
	if err != nil {
		return threadRow{}, err
	}
	if strings.EqualFold(tr.visibility, "private") {
		if actorID != tr.creatorID {
			return threadRow{}, ErrPrivateThread
		}
		return tr, nil
	}
	if s.access != nil {
		ok, aerr := s.access.CanAccessSharedThread(ctx, actorID, tr.projectID, tr.id)
		if aerr != nil {
			return threadRow{}, aerr
		}
		if !ok {
			return threadRow{}, ErrAccessDenied
		}
	}
	return tr, nil
}

func (s *Service) resolveBranchState(ctx context.Context, tr threadRow) BranchState {
	if s.branches != nil {
		st, err := s.branches.BranchState(ctx, tr.id, tr.branch)
		if err == nil && st.Known {
			return st
		}
	}
	// Fallback from SQLite thread status & pr_record.
	statusLow := strings.ToLower(strings.TrimSpace(tr.status))
	if statusLow == "done" || statusLow == "archived" {
		closedAt := time.UnixMilli(tr.updatedAt).UTC()
		if tr.updatedAt <= 0 {
			closedAt = s.now().UTC()
		}
		return BranchState{Known: true, Open: false, ClosedAt: &closedAt}
	}

	var openPRs, closedPRs int
	_ = s.store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `SELECT LOWER(COALESCE(state, '')) FROM pr_record WHERE thread_id = ?`, tr.id)
		if qerr != nil {
			return nil
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var st string
			if rows.Scan(&st) == nil {
				switch st {
				case "open":
					openPRs++
				case "merged", "closed":
					closedPRs++
				}
			}
		}
		return nil
	})
	if openPRs == 0 && closedPRs > 0 {
		closedAt := time.UnixMilli(tr.updatedAt).UTC()
		if tr.updatedAt <= 0 {
			closedAt = s.now().UTC()
		}
		return BranchState{Known: true, Open: false, ClosedAt: &closedAt}
	}
	return BranchState{Known: true, Open: true}
}

func (s *Service) computeExpiresAt(bState BranchState) *int64 {
	if !bState.Known || bState.Open || bState.ClosedAt == nil {
		return nil
	}
	exp := bState.ClosedAt.UTC().Add(time.Duration(s.retentionDays) * 24 * time.Hour).UnixMilli()
	return &exp
}

func (s *Service) loadLatestPreviewJob(ctx context.Context, threadID string) (previewJobRow, bool, error) {
	var row previewJobRow
	var found bool
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var artRaw sql.NullString
		qerr := r.QueryRowContext(ctx, `
			SELECT id, COALESCE(thread_id, ''), COALESCE(project_id, ''), state,
			       COALESCE(src_commit, ''), COALESCE(end_reason, ''),
			       enqueued_at, ended_at, artifacts
			FROM build_job
			WHERE kind = ? AND thread_id = ? AND COALESCE(end_reason, '') <> ?
			ORDER BY COALESCE(ended_at, enqueued_at) DESC, rowid DESC
			LIMIT 1`,
			string(buildq.KindPackagePreview), threadID, EndReasonSuperseded,
		).Scan(&row.jobID, &row.threadID, &row.projectID, &row.state,
			&row.commitSHA, &row.endReason, &row.enqueuedAt, &row.endedAt, &artRaw)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return fmt.Errorf("preview: query latest preview job: %w", qerr)
		}
		if artRaw.Valid && strings.TrimSpace(artRaw.String) != "" {
			_ = json.Unmarshal([]byte(artRaw.String), &row.artifacts)
		}
		found = true
		return nil
	})
	return row, found, err
}

func (s *Service) loadLatestSucceededPreviewJob(ctx context.Context, threadID string) (previewJobRow, bool, error) {
	var row previewJobRow
	var found bool
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var artRaw sql.NullString
		qerr := r.QueryRowContext(ctx, `
			SELECT id, COALESCE(thread_id, ''), COALESCE(project_id, ''), state,
			       COALESCE(src_commit, ''), COALESCE(end_reason, ''),
			       enqueued_at, ended_at, artifacts
			FROM build_job
			WHERE kind = ? AND thread_id = ? AND state = ? AND COALESCE(end_reason, '') <> ?
			ORDER BY COALESCE(ended_at, enqueued_at) DESC, rowid DESC
			LIMIT 1`,
			string(buildq.KindPackagePreview), threadID, string(buildq.StateSucceeded), EndReasonSuperseded,
		).Scan(&row.jobID, &row.threadID, &row.projectID, &row.state,
			&row.commitSHA, &row.endReason, &row.enqueuedAt, &row.endedAt, &artRaw)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return fmt.Errorf("preview: query latest succeeded preview job: %w", qerr)
		}
		if artRaw.Valid && strings.TrimSpace(artRaw.String) != "" {
			_ = json.Unmarshal([]byte(artRaw.String), &row.artifacts)
		}
		found = true
		return nil
	})
	return row, found, err
}

func queryActivePreviewJobsSQL(ctx context.Context, q sqlQuerier, threadID string) ([]previewJobRow, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, COALESCE(thread_id, ''), COALESCE(project_id, ''), state,
		       COALESCE(src_commit, ''), COALESCE(end_reason, ''),
		       enqueued_at, ended_at, artifacts
		FROM build_job
		WHERE kind = ? AND thread_id = ? AND state = ? AND COALESCE(end_reason, '') = ''
		ORDER BY COALESCE(ended_at, enqueued_at) ASC, rowid ASC`,
		string(buildq.KindPackagePreview), threadID, string(buildq.StateSucceeded),
	)
	if err != nil {
		return nil, fmt.Errorf("preview: query active preview jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanPreviewJobRows(rows)
}

func queryAllActivePreviewJobsSQL(ctx context.Context, q sqlQuerier) ([]previewJobRow, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, COALESCE(thread_id, ''), COALESCE(project_id, ''), state,
		       COALESCE(src_commit, ''), COALESCE(end_reason, ''),
		       enqueued_at, ended_at, artifacts
		FROM build_job
		WHERE kind = ? AND state = ? AND COALESCE(end_reason, '') = '' AND COALESCE(thread_id, '') <> ''
		ORDER BY COALESCE(ended_at, enqueued_at) ASC, rowid ASC`,
		string(buildq.KindPackagePreview), string(buildq.StateSucceeded),
	)
	if err != nil {
		return nil, fmt.Errorf("preview: query all active preview jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanPreviewJobRows(rows)
}

func scanPreviewJobRows(rows *sql.Rows) ([]previewJobRow, error) {
	var out []previewJobRow
	for rows.Next() {
		var row previewJobRow
		var artRaw sql.NullString
		if err := rows.Scan(&row.jobID, &row.threadID, &row.projectID, &row.state,
			&row.commitSHA, &row.endReason, &row.enqueuedAt, &row.endedAt, &artRaw); err != nil {
			return nil, fmt.Errorf("preview: scan preview job: %w", err)
		}
		if artRaw.Valid && strings.TrimSpace(artRaw.String) != "" {
			_ = json.Unmarshal([]byte(artRaw.String), &row.artifacts)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Service) loadManifest(ctx context.Context, artifacts []buildq.Artifact) (Manifest, bool, error) {
	var manifestSHA string
	for _, a := range artifacts {
		if a.Name == ManifestArtifactName && blob.ValidSHA256(a.SHA256) {
			manifestSHA = a.SHA256
			break
		}
	}
	if manifestSHA == "" {
		return Manifest{}, false, nil
	}
	f, _, err := s.blobs.OpenFile(ctx, manifestSHA)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return Manifest{}, false, nil
		}
		return Manifest{}, false, fmt.Errorf("preview: open manifest blob %s: %w", manifestSHA, err)
	}
	defer func() { _ = f.Close() }()
	var m Manifest
	if err := json.NewDecoder(io.LimitReader(f, 16<<20)).Decode(&m); err != nil {
		return Manifest{}, false, fmt.Errorf("preview: decode manifest %s: %w", manifestSHA, err)
	}
	return m, true, nil
}

func (s *Service) recordAuditTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	if s.txAudit != nil {
		return s.txAudit.RecordTx(ctx, w, ev)
	}
	if s.audit != nil {
		w.AfterCommit(func() {
			if err := s.audit.Record(context.Background(), ev); err != nil {
				s.log.Warn("preview: audit record failed", "action", ev.Action, "target", ev.Target, "err", err)
			}
		})
	}
	return nil
}

// sanitizeRelPath strictly validates a relative POSIX file path inside a preview bundle,
// rejecting empty segments, absolute paths, backslashes, NUL bytes, and any ".." traversal.
func sanitizeRelPath(raw string) (string, error) {
	if raw == "" {
		return "", newError(ErrInvalidPath, "path must not be empty", nil)
	}
	if strings.ContainsRune(raw, '\x00') || strings.Contains(raw, `\`) {
		return "", newError(ErrInvalidPath, "path contains forbidden character", nil)
	}
	if strings.HasPrefix(raw, "/") {
		return "", newError(ErrInvalidPath, "path must be relative", nil)
	}
	parts := strings.Split(raw, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", newError(ErrInvalidPath, fmt.Sprintf("invalid path segment %q", seg), nil)
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", newError(ErrInvalidPath, "path escapes preview root", nil)
	}
	return cleaned, nil
}

func detectPreviewContentType(relPath, explicit string, sniff []byte) string {
	if strings.TrimSpace(explicit) != "" {
		if mt, _, err := mime.ParseMediaType(explicit); err == nil && mt != "" {
			return explicit
		}
	}
	ext := strings.ToLower(path.Ext(relPath))
	switch ext {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".json", ".map":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".ico":
		return "image/x-icon"
	case ".woff2":
		return "font/woff2"
	case ".woff":
		return "font/woff"
	case ".wasm":
		return "application/wasm"
	case ".txt":
		return "text/plain; charset=utf-8"
	}
	if ext != "" {
		if ct := mime.TypeByExtension(ext); ct != "" {
			return ct
		}
	}
	if len(sniff) > 0 {
		return http.DetectContentType(sniff)
	}
	return "application/octet-stream"
}

func artifactSHAs(arts []buildq.Artifact) []string {
	out := make([]string, 0, len(arts))
	for _, a := range arts {
		if blob.ValidSHA256(a.SHA256) {
			out = append(out, a.SHA256)
		}
	}
	return out
}

func uniqueStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
