package archive

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/archive/remote"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/reports"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const defaultReleaseNotesTokenCap = 2000

// stageMeta is stored inside SQLite `stage.required_docs` as a structured JSON envelope
// without modifying frozen migrations 0001..0003. Plain JSON string arrays (e.g. `["PRD.md"]`)
// seeded externally are also accepted transparently by parseStageMeta.
type stageMeta struct {
	Docs             []string                     `json:"docs"`
	DocMeta          map[string]stageDocMeta      `json:"doc_meta,omitempty"`
	Snapshots        map[string]stageSnapshotMeta `json:"snapshots,omitempty"`
	LatestSnapshotID string                       `json:"latest_snapshot_id,omitempty"`
	ReopenHistory    []stageReopenRecord          `json:"reopen_history,omitempty"`
}

type stageDocMeta struct {
	WaiveReason string `json:"waive_reason,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	UploadedBy  string `json:"uploaded_by,omitempty"`
	UploadedAt  int64  `json:"uploaded_at,omitempty"`
}

type stageSnapshotMeta struct {
	ArchiveCommit string `json:"archive_commit,omitempty"`
	Tag           string `json:"tag,omitempty"`
	TarRepoPath   string `json:"tar_repo_path,omitempty"`
	ClosedBy      string `json:"closed_by,omitempty"`
}

type stageReopenRecord struct {
	By     string `json:"by"`
	At     int64  `json:"at"`
	Reason string `json:"reason"`
}

// Service owns project stage archives, deterministic snapshot tarballs, per-project bare Git
// archive repositories (`$GH/archive/<project>.git`), remote archive push orchestration,
// Feishu Doc exports through internal/outbox, and P6 release notes drafts.
type Service struct {
	hubRoot              string
	archiveDir           string
	gitBin               string
	store                *store.Store
	blobs                *blob.Store
	remote               RemotePusher
	outbox               *outbox.Engine
	locks                *locks.Manager
	policy               *policy.Engine
	audit                AuditSink
	filter               *feishu.OutputFilter
	reporter             reports.ReporterRunner
	feishuExporter       FeishuDocExporter
	verifier             TokenVerifier
	idempotency          *api.IdempotencyStore
	releaseNotesTokenCap int
	now                  func() time.Time
	logger               *slog.Logger

	projMuMap sync.Mutex
	projLocks map[string]*sync.Mutex
}

// New constructs a stage archive Service from cfg.
func New(cfg Config) (*Service, error) {
	if cfg.Store == nil {
		return nil, newError(ErrInvalidArgument, "store is required", nil)
	}
	if cfg.Blobs == nil {
		return nil, newError(ErrInvalidArgument, "blob store is required", nil)
	}

	hubRoot := strings.TrimSpace(cfg.HubRoot)
	if hubRoot != "" {
		abs, err := filepath.Abs(hubRoot)
		if err != nil {
			return nil, fmt.Errorf("archive: resolve HubRoot: %w", err)
		}
		hubRoot = abs
	}
	archiveDir := strings.TrimSpace(cfg.ArchiveDir)
	if archiveDir == "" && hubRoot != "" {
		archiveDir = filepath.Join(hubRoot, "archive")
	}
	if archiveDir != "" {
		abs, err := filepath.Abs(archiveDir)
		if err != nil {
			return nil, fmt.Errorf("archive: resolve ArchiveDir: %w", err)
		}
		archiveDir = abs
	}

	gitBin := strings.TrimSpace(cfg.GitBin)
	if gitBin == "" {
		gitBin = "git"
	}
	filter := cfg.Filter
	if filter == nil {
		filter = feishu.NewOutputFilter(nil)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	tokenCap := cfg.ReleaseNotesTokenCap
	if tokenCap <= 0 {
		tokenCap = defaultReleaseNotesTokenCap
	}

	return &Service{
		hubRoot:              hubRoot,
		archiveDir:           archiveDir,
		gitBin:               gitBin,
		store:                cfg.Store,
		blobs:                cfg.Blobs,
		remote:               cfg.Remote,
		outbox:               cfg.Outbox,
		locks:                cfg.Locks,
		policy:               cfg.Policy,
		audit:                cfg.Audit,
		filter:               filter,
		reporter:             cfg.Reporter,
		feishuExporter:       cfg.FeishuDocExporter,
		verifier:             cfg.Verifier,
		idempotency:          cfg.Idempotency,
		releaseNotesTokenCap: tokenCap,
		now:                  nowFn,
		logger:               logger,
		projLocks:            make(map[string]*sync.Mutex),
	}, nil
}

// ArchiveDir returns the configured local archive root directory (`$GH/archive`).
func (s *Service) ArchiveDir() string { return s.archiveDir }

// RegisterOutboxExecutors binds internal/archive's outbox executors onto reg:
//   - `outbox.KindGitArchivePush`: executes `remote.Service.PushProject` cleanly through the outbox
//   - `outbox.KindFeishuDocCreate`: bound when `Config.FeishuDocExporter` is configured
func (s *Service) RegisterOutboxExecutors(reg *outbox.Registry) error {
	if reg == nil {
		return newError(ErrInvalidArgument, "outbox registry is required", nil)
	}
	if err := reg.RegisterExecutor(outbox.KindGitArchivePush, outbox.ExecutorFunc(s.executeGitArchivePush)); err != nil {
		return fmt.Errorf("archive: register %s executor: %w", outbox.KindGitArchivePush, err)
	}
	if s.feishuExporter != nil {
		if err := reg.RegisterExecutor(outbox.KindFeishuDocCreate, outbox.ExecutorFunc(s.executeFeishuDocCreate)); err != nil {
			return fmt.Errorf("archive: register %s executor: %w", outbox.KindFeishuDocCreate, err)
		}
	}
	return nil
}

// RegisterSchedules wires the nightly archive remote push (`archive_remote_push`, 03:40) and
// lag monitor (`archive_lag_check`) into the C20 scheduler (Master Plan C20, C22; WP-301).
func (s *Service) RegisterSchedules(reg ScheduleRegistrar) error {
	if reg == nil {
		return newError(ErrInvalidArgument, "schedule registrar is required", nil)
	}
	if err := reg.RegisterHandler(scheduler.JobArchiveRemotePush, func(ctx context.Context, _ scheduler.RunContext) error {
		results, err := s.PushAll(ctx)
		if err != nil {
			return err
		}
		for _, r := range results {
			if r.Error != "" {
				return fmt.Errorf("archive: nightly push %s failed: %s", r.ProjectID, r.Error)
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("archive: register %s: %w", scheduler.JobArchiveRemotePush, err)
	}
	if err := reg.RegisterHandler(scheduler.JobArchiveLagCheck, func(ctx context.Context, _ scheduler.RunContext) error {
		_, err := s.CheckLag(ctx)
		return err
	}); err != nil {
		return fmt.Errorf("archive: register %s: %w", scheduler.JobArchiveLagCheck, err)
	}
	return nil
}

func (s *Service) executeGitArchivePush(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
	if s.remote == nil {
		return outbox.ExecResult{Summary: StatusMessageNoRemote}, nil
	}
	var payload GitArchivePushPayload
	if err := json.Unmarshal(req.Payload, &payload); err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("archive: decode git.archive_push payload: %w", err)}
	}
	if strings.TrimSpace(payload.ProjectID) == "" {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: newError(ErrInvalidArgument, "project_id is required in git.archive_push payload", nil)}
	}
	actor := strings.TrimSpace(payload.Actor)
	if actor == "" {
		actor = "system"
	}
	res, err := s.remote.PushProject(ctx, remote.PushProjectInput{
		ProjectID:     payload.ProjectID,
		ProjectSlug:   payload.ProjectSlug,
		LocalRepoPath: payload.LocalRepoPath,
		Actor:         actor,
	})
	if err != nil {
		// Return PermanentError so outbox marks this intent Failed without blocking later catch-up pushes
		// on the same target; remote.Service already recorded push failure state and raised archive_push_failed.
		return outbox.ExecResult{}, &outbox.PermanentError{Err: err}
	}
	summary := fmt.Sprintf("pushed %s", res.CommitSHA)
	if res.Branch != "" {
		summary = fmt.Sprintf("pushed %s -> %s", res.CommitSHA, res.Branch)
	}
	return outbox.ExecResult{Summary: summary}, nil
}

// ListStages returns all stages of projectID in canonical order, seeding the six canonical stages
// and their default required documents on first access if not yet initialized.
func (s *Service) ListStages(ctx context.Context, actorID, projectID string) ([]Stage, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, newError(ErrInvalidArgument, "project_id is required", nil)
	}
	if err := s.requireProjectRead(ctx, actorID, projectID); err != nil {
		return nil, err
	}
	if err := s.ensureProjectStages(ctx, projectID); err != nil {
		return nil, err
	}
	return s.loadAllStages(ctx, projectID)
}

// GetStage returns one stage of projectID along with its documents and latest snapshot ID.
func (s *Service) GetStage(ctx context.Context, actorID, projectID, stageName string) (Stage, error) {
	projectID = strings.TrimSpace(projectID)
	stageName = NormalizeStageName(stageName)
	if projectID == "" || stageName == "" {
		return Stage{}, newError(ErrInvalidArgument, "project_id and stage are required", nil)
	}
	if err := s.requireProjectRead(ctx, actorID, projectID); err != nil {
		return Stage{}, err
	}
	if err := s.ensureProjectStages(ctx, projectID); err != nil {
		return Stage{}, err
	}
	return s.loadStage(ctx, projectID, stageName)
}

// ConfigureRequiredDocuments lets a project lead (or admin/super_admin) edit the required
// document checklist for a stage of a project (Master Plan 16.2, Q19).
func (s *Service) ConfigureRequiredDocuments(
	ctx context.Context,
	actorID, projectID, stageName string,
	requiredDocs []string,
) (Stage, error) {
	projectID = strings.TrimSpace(projectID)
	stageName = NormalizeStageName(stageName)
	if projectID == "" || stageName == "" {
		return Stage{}, newError(ErrInvalidArgument, "project_id and stage are required", nil)
	}
	if err := s.requireProjectLead(ctx, actorID, projectID); err != nil {
		return Stage{}, err
	}
	if err := s.ensureProjectStages(ctx, projectID); err != nil {
		return Stage{}, err
	}

	cleaned := make([]string, 0, len(requiredDocs))
	seen := make(map[string]bool, len(requiredDocs))
	for _, raw := range requiredDocs {
		name, err := sanitizeDocumentName(raw)
		if err != nil {
			return Stage{}, err
		}
		if !seen[name] {
			seen[name] = true
			cleaned = append(cleaned, name)
		}
	}

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var stateStr, reqRaw string
		if err := w.QueryRowContext(ctx, `
			SELECT COALESCE(state, 'open'), COALESCE(required_docs, '')
			  FROM stage
			 WHERE project_id = ? AND stage = ?`, projectID, stageName).Scan(&stateStr, &reqRaw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return newError(ErrNotFound, fmt.Sprintf("stage %q not found for project %s", stageName, projectID), err)
			}
			return err
		}
		if StageState(stateStr) == StageStateClosed {
			return newError(ErrAlreadyClosed, fmt.Sprintf("stage %q is closed; reopen before editing required documents", stageName), nil)
		}

		meta := parseStageMeta(reqRaw)
		oldDocs := append([]string(nil), meta.Docs...)
		meta.Docs = cleaned
		encoded, err := marshalStageMeta(meta)
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			UPDATE stage SET required_docs = ? WHERE project_id = ? AND stage = ?`,
			encoded, projectID, stageName); err != nil {
			return fmt.Errorf("archive: update required_docs: %w", err)
		}

		// Ensure each newly required document has a placeholder stage_document row so leads can waive it by ID.
		for _, docName := range cleaned {
			var existingID string
			qerr := w.QueryRowContext(ctx, `
				SELECT id FROM stage_document
				 WHERE project_id = ? AND stage = ? AND name = ?`,
				projectID, stageName, docName).Scan(&existingID)
			if errors.Is(qerr, sql.ErrNoRows) {
				docID := "doc_" + ulid.Make().String()
				if _, ierr := w.ExecContext(ctx, `
					INSERT INTO stage_document (id, project_id, stage, name, blob, sha256, waived_by)
					VALUES (?, ?, ?, ?, NULL, NULL, NULL)`,
					docID, projectID, stageName, docName); ierr != nil {
					return fmt.Errorf("archive: seed required document %s: %w", docName, ierr)
				}
			} else if qerr != nil {
				return qerr
			}
		}

		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actorID,
			Action: AuditRequiredDocsUpdated,
			Target: projectID + ":" + stageName,
			Details: map[string]any{
				"project_id": projectID,
				"stage":      stageName,
				"old":        oldDocs,
				"new":        cleaned,
			},
		})
	})
	if err != nil {
		return Stage{}, err
	}
	return s.loadStage(ctx, projectID, stageName)
}

// UploadDocument attaches an uploaded blob (verified by SHA-256 against blob.Store) to a stage.
func (s *Service) UploadDocument(ctx context.Context, in UploadDocumentInput) (StageDocument, error) {
	projectID := strings.TrimSpace(in.ProjectID)
	stageName := NormalizeStageName(in.Stage)
	digest := strings.ToLower(strings.TrimSpace(in.BlobSHA256))
	if projectID == "" || stageName == "" {
		return StageDocument{}, newError(ErrInvalidArgument, "project_id and stage are required", nil)
	}
	docName, err := sanitizeDocumentName(in.Name)
	if err != nil {
		return StageDocument{}, err
	}
	if !blob.ValidSHA256(digest) {
		return StageDocument{}, newError(ErrInvalidArgument, "blob_sha256 must be a valid 64-character lowercase hex SHA-256 digest", nil)
	}
	if err := s.requireProjectContributor(ctx, in.ActorID, projectID); err != nil {
		return StageDocument{}, err
	}
	if err := s.ensureProjectStages(ctx, projectID); err != nil {
		return StageDocument{}, err
	}

	// Verify blob exists on disk AND its actual content matches digest before attaching.
	f, meta, err := s.blobs.OpenFile(ctx, digest)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return StageDocument{}, newError(ErrNotFound, fmt.Sprintf("blob %s not found; upload via PUT /blob first", digest), err)
		}
		return StageDocument{}, fmt.Errorf("archive: open blob %s: %w", digest, err)
	}
	rawBytes, rerr := io.ReadAll(f)
	_ = f.Close()
	if rerr != nil {
		return StageDocument{}, fmt.Errorf("archive: read blob %s: %w", digest, rerr)
	}
	if actual := sha256Hex(rawBytes); actual != digest {
		return StageDocument{}, newError(ErrHashMismatch, fmt.Sprintf("blob %s corrupted on disk (actual %s)", digest, actual), nil)
	}
	if int64(len(rawBytes)) != meta.Size {
		return StageDocument{}, newError(ErrHashMismatch, fmt.Sprintf("blob %s size mismatch (%d != %d)", digest, len(rawBytes), meta.Size), nil)
	}

	contentType := strings.TrimSpace(in.ContentType)
	if contentType == "" {
		contentType = inferContentType(docName)
	}
	nowMs := s.now().UTC().UnixMilli()

	var docID string
	var isRequired bool
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		var stateStr, reqRaw string
		if err := w.QueryRowContext(ctx, `
			SELECT COALESCE(state, 'open'), COALESCE(required_docs, '')
			  FROM stage
			 WHERE project_id = ? AND stage = ?`, projectID, stageName).Scan(&stateStr, &reqRaw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return newError(ErrNotFound, fmt.Sprintf("stage %q not found for project %s", stageName, projectID), err)
			}
			return err
		}
		if StageState(stateStr) == StageStateClosed {
			return newError(ErrAlreadyClosed, fmt.Sprintf("stage %q is closed; reopen before uploading documents", stageName), nil)
		}

		smeta := parseStageMeta(reqRaw)
		if smeta.DocMeta == nil {
			smeta.DocMeta = make(map[string]stageDocMeta)
		}
		for _, rd := range smeta.Docs {
			if rd == docName {
				isRequired = true
				break
			}
		}

		var existingID string
		var oldBlob sql.NullString
		qerr := w.QueryRowContext(ctx, `
			SELECT id, blob FROM stage_document
			 WHERE project_id = ? AND stage = ? AND name = ?`,
			projectID, stageName, docName).Scan(&existingID, &oldBlob)
		switch {
		case errors.Is(qerr, sql.ErrNoRows):
			docID = "doc_" + ulid.Make().String()
			if _, ierr := w.ExecContext(ctx, `
				INSERT INTO stage_document (id, project_id, stage, name, blob, sha256, waived_by)
				VALUES (?, ?, ?, ?, ?, ?, NULL)`,
				docID, projectID, stageName, docName, digest, digest); ierr != nil {
				return fmt.Errorf("archive: insert stage_document: %w", ierr)
			}
		case qerr != nil:
			return qerr
		default:
			docID = existingID
			if _, uerr := w.ExecContext(ctx, `
				UPDATE stage_document
				   SET blob = ?, sha256 = ?, waived_by = NULL
				 WHERE id = ?`,
				digest, digest, docID); uerr != nil {
				return fmt.Errorf("archive: update stage_document %s: %w", docID, uerr)
			}
			if oldBlob.Valid && oldBlob.String != "" && oldBlob.String != digest {
				_ = s.blobs.ReleaseRef(ctx, w, oldBlob.String)
			}
		}

		if err := s.blobs.AddRef(ctx, w, digest); err != nil {
			return fmt.Errorf("archive: pin blob ref %s: %w", digest, err)
		}

		smeta.DocMeta[docID] = stageDocMeta{
			ContentType: contentType,
			UploadedBy:  in.ActorID,
			UploadedAt:  nowMs,
		}
		encoded, err := marshalStageMeta(smeta)
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			UPDATE stage SET required_docs = ? WHERE project_id = ? AND stage = ?`,
			encoded, projectID, stageName); err != nil {
			return err
		}

		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  in.ActorID,
			Action: AuditDocumentUploaded,
			Target: docID,
			Details: map[string]any{
				"project_id": projectID,
				"stage":      stageName,
				"document":   docName,
				"sha256":     digest,
				"size_bytes": meta.Size,
				"required":   isRequired,
			},
		}); err != nil {
			return err
		}

		return appendProjectJSONEvent(ctx, w, projectID, EventDocumentUploaded, map[string]any{
			"project_id":  projectID,
			"stage":       stageName,
			"document_id": docID,
			"name":        docName,
			"sha256":      digest,
		})
	})
	if err != nil {
		return StageDocument{}, err
	}

	s.recordAuditNonTx(ctx, AuditEvent{
		Actor:  in.ActorID,
		Action: AuditDocumentUploaded,
		Target: docID,
		Details: map[string]any{
			"project_id": projectID,
			"stage":      stageName,
			"document":   docName,
			"sha256":     digest,
			"size_bytes": meta.Size,
		},
	})

	return StageDocument{
		ID:        docID,
		ProjectID: projectID,
		Stage:     stageName,
		Name:      docName,
		Required:  isRequired,
		Blob: &BlobRef{
			SHA256:      digest,
			SizeBytes:   meta.Size,
			ContentType: contentType,
			Name:        docName,
		},
	}, nil
}

// WaiveDocument waives a required stage document (lead / dept_lead / admin / super_admin only).
func (s *Service) WaiveDocument(ctx context.Context, in WaiveDocumentInput) (StageDocument, error) {
	docID := strings.TrimSpace(in.DocumentID)
	reason := strings.TrimSpace(in.Reason)
	if docID == "" {
		return StageDocument{}, newError(ErrInvalidArgument, "document_id is required", nil)
	}
	if reason == "" {
		return StageDocument{}, newError(ErrInvalidArgument, "waive reason is required", nil)
	}

	// Look up document first to determine project scope for RBAC.
	var projectID, stageName, docName string
	err := s.store.Read(ctx, func(rd *store.Reader) error {
		return rd.QueryRowContext(ctx, `
			SELECT project_id, stage, name
			  FROM stage_document
			 WHERE id = ?`, docID).Scan(&projectID, &stageName, &docName)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return StageDocument{}, newError(ErrNotFound, fmt.Sprintf("stage document %s not found", docID), err)
		}
		return StageDocument{}, err
	}

	if err := s.requireProjectLead(ctx, in.ActorID, projectID); err != nil {
		return StageDocument{}, err
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		var stateStr, reqRaw string
		if err := w.QueryRowContext(ctx, `
			SELECT COALESCE(state, 'open'), COALESCE(required_docs, '')
			  FROM stage
			 WHERE project_id = ? AND stage = ?`, projectID, stageName).Scan(&stateStr, &reqRaw); err != nil {
			return err
		}
		if StageState(stateStr) == StageStateClosed {
			return newError(ErrAlreadyClosed, fmt.Sprintf("stage %q is closed; cannot waive document", stageName), nil)
		}

		if _, err := w.ExecContext(ctx, `
			UPDATE stage_document SET waived_by = ? WHERE id = ?`,
			in.ActorID, docID); err != nil {
			return fmt.Errorf("archive: waive stage_document %s: %w", docID, err)
		}

		smeta := parseStageMeta(reqRaw)
		if smeta.DocMeta == nil {
			smeta.DocMeta = make(map[string]stageDocMeta)
		}
		dm := smeta.DocMeta[docID]
		dm.WaiveReason = reason
		smeta.DocMeta[docID] = dm
		encoded, err := marshalStageMeta(smeta)
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			UPDATE stage SET required_docs = ? WHERE project_id = ? AND stage = ?`,
			encoded, projectID, stageName); err != nil {
			return err
		}

		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  in.ActorID,
			Action: AuditDocumentWaived,
			Target: docID,
			Details: map[string]any{
				"project_id": projectID,
				"stage":      stageName,
				"document":   docName,
				"reason":     reason,
			},
		}); err != nil {
			return err
		}

		return appendProjectJSONEvent(ctx, w, projectID, EventDocumentWaived, map[string]any{
			"project_id":  projectID,
			"stage":       stageName,
			"document_id": docID,
			"waived_by":   in.ActorID,
		})
	})
	if err != nil {
		return StageDocument{}, err
	}

	s.recordAuditNonTx(ctx, AuditEvent{
		Actor:  in.ActorID,
		Action: AuditDocumentWaived,
		Target: docID,
		Details: map[string]any{
			"project_id": projectID,
			"stage":      stageName,
			"document":   docName,
			"reason":     reason,
		},
	})

	stg, err := s.loadStage(ctx, projectID, stageName)
	if err != nil {
		return StageDocument{}, err
	}
	for _, d := range stg.Documents {
		if d.ID == docID {
			return d, nil
		}
	}
	return StageDocument{}, newError(ErrNotFound, fmt.Sprintf("stage document %s not found after waive", docID), nil)
}

// CloseStage closes a project stage (lead/admin only):
//  1. Verifies every required document is uploaded (with verified SHA-256) or waived.
//  2. Collects non-private stage decisions, summaries, and links (D2: strictly excludes private threads).
//  3. Builds a deterministic `.tar.gz` snapshot with manifest + SHA256SUMS and stores it as
//     `blob.ClassSnapshot` (never GC'd).
//  4. Commits the stage artifacts and snapshot tarball into `$GH/archive/<project>.git` (append-only,
//     protected by `cleanup.Deleter` `deny_archive_forever`) with an immutable Git tag.
//  5. Records `stage` closed, `stage_snapshot`, `blob.AddRef`, hash-chained audit, stream event,
//     and outbox `git.archive_push` intent atomically in SQLite.
//  6. Pushes `archive/<project>.git` to the configured V6 Git archive remote (via outbox + WP-189
//     `archive/remote`). If remote is unreachable, the local archive stays intact and `archive_push_failed`
//     reaches the on-duty person; if no remote is configured, status is `"No archive remote configured"`.
func (s *Service) CloseStage(ctx context.Context, in CloseStageInput) (CloseStageResult, error) {
	projectID := strings.TrimSpace(in.ProjectID)
	stageName := NormalizeStageName(in.Stage)
	if projectID == "" || stageName == "" {
		return CloseStageResult{}, newError(ErrInvalidArgument, "project_id and stage are required", nil)
	}
	if err := s.requireProjectLead(ctx, in.ActorID, projectID); err != nil {
		return CloseStageResult{}, err
	}
	if err := s.ensureProjectStages(ctx, projectID); err != nil {
		return CloseStageResult{}, err
	}

	// Serialize archive commit + push per project (in-process mutex + C18 `archive:<project>` lock).
	unlockMem := s.lockProject(projectID)
	defer unlockMem()

	lockResource := locks.ArchiveResource(projectID)
	var fencingToken int64
	if s.locks != nil {
		tok, lerr := s.locks.Acquire(ctx, lockResource, locks.Holder{TurnID: "archive:" + projectID + ":" + stageName})
		if lerr != nil {
			return CloseStageResult{}, newError(ErrLockHeld, fmt.Sprintf("stage archive lock busy for project %s: %v", projectID, lerr), lerr)
		}
		fencingToken = tok
		defer func() {
			_ = s.locks.Release(context.Background(), lockResource, fencingToken)
		}()
	}

	stg, err := s.loadStage(ctx, projectID, stageName)
	if err != nil {
		return CloseStageResult{}, err
	}
	if stg.State == StageStateClosed {
		return CloseStageResult{}, newError(ErrAlreadyClosed, fmt.Sprintf("stage %q is already closed", stageName), nil)
	}

	// Verify all required documents are uploaded or waived, and load verified bytes for every uploaded doc.
	var missing []string
	docBytes := make(map[string][]byte)
	for _, d := range stg.Documents {
		hasBlob := d.Blob != nil && d.Blob.SHA256 != ""
		if d.Required && !hasBlob && strings.TrimSpace(d.WaivedBy) == "" {
			missing = append(missing, d.Name)
			continue
		}
		if hasBlob {
			f, _, oerr := s.blobs.OpenFile(ctx, d.Blob.SHA256)
			if oerr != nil {
				return CloseStageResult{}, newError(ErrSnapshotCorrupted,
					fmt.Sprintf("stage document %q blob %s unreadable: %v", d.Name, d.Blob.SHA256, oerr), oerr)
			}
			raw, rerr := io.ReadAll(f)
			_ = f.Close()
			if rerr != nil {
				return CloseStageResult{}, fmt.Errorf("archive: read document %q blob: %w", d.Name, rerr)
			}
			if actual := sha256Hex(raw); actual != d.Blob.SHA256 {
				return CloseStageResult{}, newError(ErrHashMismatch,
					fmt.Sprintf("stage document %q sha256 mismatch on disk: expected %s got %s", d.Name, d.Blob.SHA256, actual), nil)
			}
			docBytes[d.ID] = raw
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return CloseStageResult{}, newError(ErrRequiredDocsMissing,
			fmt.Sprintf("required documents missing for stage %q: %s", stageName, strings.Join(missing, ", ")), nil)
	}

	pctx, err := collectNonPrivateStageContext(ctx, s.store, s.filter, projectID)
	if err != nil {
		return CloseStageResult{}, err
	}
	projectSlug := s.resolveProjectSlugFromName(projectID, pctx.ProjectName)

	snapshotID := "snp_" + ulid.Make().String()
	closedTime := s.now().UTC()
	closedAt := closedTime.UnixMilli()

	artifacts, err := buildStageSnapshotArtifacts(
		snapshotID, projectID, pctx.ProjectName, projectSlug, stageName,
		closedAt, in.ActorID, stg.Documents, docBytes, pctx,
	)
	if err != nil {
		return CloseStageResult{}, err
	}

	// Store snapshot tarball in content-addressed blob store with ClassSnapshot (never GC'd, Q18).
	tarMeta, err := s.blobs.Put(ctx, bytes.NewReader(artifacts.TarBytes), blob.PutOptions{
		Class:          blob.ClassSnapshot,
		ExpectedSHA256: artifacts.TarSHA256,
	})
	if err != nil {
		return CloseStageResult{}, fmt.Errorf("archive: store snapshot tarball blob: %w", err)
	}

	// Initialize bare Git archive repository and write append-only commit + immutable tag.
	repoPath, err := s.ensureBareArchiveRepo(ctx, projectSlug)
	if err != nil {
		return CloseStageResult{}, err
	}
	tagName := fmt.Sprintf("stage/%s/%s", StageSlug(stageName), snapshotID)
	commitMsg := fmt.Sprintf("archive(%s): close stage %s (%s)\n\nSnapshot-ID: %s\nSnapshot-SHA256: %s",
		projectSlug, stageName, snapshotID, snapshotID, artifacts.TarSHA256)
	commitSHA, err := s.commitFilesToBareRepo(ctx, repoPath, artifacts.RepoFiles, commitMsg, tagName, closedTime)
	if err != nil {
		return CloseStageResult{}, err
	}

	// Check whether a V6 archive remote is currently configured.
	var configuredRemote *remote.Remote
	if s.remote != nil {
		configuredRemote, err = s.remote.Get(ctx)
		if err != nil {
			return CloseStageResult{}, fmt.Errorf("archive: read archive_remote config: %w", err)
		}
	}

	var pushSideEffectID string
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		var reqRaw string
		if err := w.QueryRowContext(ctx, `
			SELECT COALESCE(required_docs, '') FROM stage
			 WHERE project_id = ? AND stage = ?`, projectID, stageName).Scan(&reqRaw); err != nil {
			return err
		}
		smeta := parseStageMeta(reqRaw)
		if smeta.Snapshots == nil {
			smeta.Snapshots = make(map[string]stageSnapshotMeta)
		}
		smeta.LatestSnapshotID = snapshotID
		smeta.Snapshots[snapshotID] = stageSnapshotMeta{
			ArchiveCommit: commitSHA,
			Tag:           tagName,
			TarRepoPath:   artifacts.TarRepoPath,
			ClosedBy:      in.ActorID,
		}
		encoded, err := marshalStageMeta(smeta)
		if err != nil {
			return err
		}

		if _, err := w.ExecContext(ctx, `
			UPDATE stage
			   SET state = ?, closed_at = ?, required_docs = ?
			 WHERE project_id = ? AND stage = ?`,
			string(StageStateClosed), closedAt, encoded, projectID, stageName); err != nil {
			return fmt.Errorf("archive: close stage row: %w", err)
		}

		if _, err := w.ExecContext(ctx, `
			INSERT INTO stage_snapshot (id, project_id, stage, tar_blob, sha256, at)
			VALUES (?, ?, ?, ?, ?, ?)`,
			snapshotID, projectID, stageName, tarMeta.SHA256, tarMeta.SHA256, closedAt); err != nil {
			return fmt.Errorf("archive: insert stage_snapshot: %w", err)
		}

		if err := s.blobs.AddRef(ctx, w, tarMeta.SHA256); err != nil {
			return fmt.Errorf("archive: pin snapshot blob ref: %w", err)
		}

		if configuredRemote != nil && s.outbox != nil {
			pushPayload, merr := json.Marshal(GitArchivePushPayload{
				ProjectID:     projectID,
				ProjectSlug:   projectSlug,
				Stage:         stageName,
				SnapshotID:    snapshotID,
				CommitSHA:     commitSHA,
				LocalRepoPath: repoPath,
				Actor:         in.ActorID,
			})
			if merr != nil {
				return fmt.Errorf("archive: marshal git.archive_push payload: %w", merr)
			}
			planReq := outbox.PlanRequest{
				OriginKind:     "stage_archive",
				OriginID:       snapshotID,
				InitiatorID:    in.ActorID,
				Kind:           outbox.KindGitArchivePush,
				Target:         lockResource,
				IdemKey:        "archive:push:" + projectID + ":" + snapshotID,
				Payload:        pushPayload,
				LockResource:   lockResource,
				FencingToken:   fencingToken,
				ManualDispatch: true,
			}
			se, perr := s.outbox.Plan(ctx, w, planReq)
			if perr != nil {
				return fmt.Errorf("archive: plan git.archive_push outbox intent: %w", perr)
			}
			pushSideEffectID = se.ID
		}

		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  in.ActorID,
			Action: AuditStageClosed,
			Target: projectID + ":" + stageName,
			Details: map[string]any{
				"project_id":     projectID,
				"stage":          stageName,
				"snapshot_id":    snapshotID,
				"tar_sha256":     tarMeta.SHA256,
				"tar_size_bytes": tarMeta.Size,
				"archive_commit": commitSHA,
				"tag":            tagName,
				"remote_enabled": configuredRemote != nil,
			},
		}); err != nil {
			return err
		}

		return appendProjectJSONEvent(ctx, w, projectID, EventStageClosed, map[string]any{
			"project_id":     projectID,
			"stage":          stageName,
			"snapshot_id":    snapshotID,
			"archive_commit": commitSHA,
			"closed_at":      closedAt,
		})
	})
	if err != nil {
		return CloseStageResult{}, err
	}

	s.recordAuditNonTx(ctx, AuditEvent{
		Actor:  in.ActorID,
		Action: AuditStageClosed,
		Target: projectID + ":" + stageName,
		Details: map[string]any{
			"project_id":     projectID,
			"stage":          stageName,
			"snapshot_id":    snapshotID,
			"tar_sha256":     tarMeta.SHA256,
			"archive_commit": commitSHA,
		},
	})

	// Push to the configured V6 Git archive remote. A remote failure NEVER rolls back or corrupts
	// the local stage archive; remote.Service raises `archive_push_failed` to the on-duty person.
	var pushErrStr string
	if configuredRemote != nil && s.remote != nil {
		if merr := s.remote.MarkArchiveCommit(ctx, projectID, closedTime); merr != nil {
			s.logger.Warn("archive: mark archive commit failed", "project_id", projectID, "err", merr)
		}
		if pushSideEffectID != "" && s.outbox != nil {
			_, perr := s.outbox.Execute(ctx, pushSideEffectID)
			if errors.Is(perr, outbox.ErrNoExecutor) {
				// Outbox registry didn't bind KindGitArchivePush yet; push directly via remote.Service.
				if _, derr := s.remote.PushProject(ctx, remote.PushProjectInput{
					ProjectID:     projectID,
					ProjectSlug:   projectSlug,
					LocalRepoPath: repoPath,
					Actor:         in.ActorID,
				}); derr != nil {
					pushErrStr = derr.Error()
				}
			} else if perr != nil {
				pushErrStr = perr.Error()
			}
		} else {
			if _, perr := s.remote.PushProject(ctx, remote.PushProjectInput{
				ProjectID:     projectID,
				ProjectSlug:   projectSlug,
				LocalRepoPath: repoPath,
				Actor:         in.ActorID,
			}); perr != nil {
				pushErrStr = perr.Error()
			}
		}
	}

	closedStage, err := s.loadStage(ctx, projectID, stageName)
	if err != nil {
		return CloseStageResult{}, err
	}
	snap := StageSnapshot{
		ID:        snapshotID,
		ProjectID: projectID,
		Stage:     stageName,
		Tar: BlobRef{
			SHA256:      tarMeta.SHA256,
			SizeBytes:   tarMeta.Size,
			ContentType: "application/gzip",
			Name:        filepath.Base(artifacts.TarRepoPath),
		},
		At:            closedAt,
		ArchiveCommit: commitSHA,
	}
	status, err := s.buildProjectArchiveStatus(ctx, projectID)
	if err != nil {
		return CloseStageResult{}, err
	}

	return CloseStageResult{
		Stage:         closedStage,
		Snapshot:      snap,
		ArchiveStatus: status,
		PushSideID:    pushSideEffectID,
		PushError:     pushErrStr,
	}, nil
}

// ReopenStage reopens a closed stage (lead/admin only) without deleting or rewriting any previous
// snapshot or Git archive history (Q18 forever retention).
func (s *Service) ReopenStage(ctx context.Context, in ReopenStageInput) (Stage, error) {
	projectID := strings.TrimSpace(in.ProjectID)
	stageName := NormalizeStageName(in.Stage)
	reason := strings.TrimSpace(in.Reason)
	if projectID == "" || stageName == "" {
		return Stage{}, newError(ErrInvalidArgument, "project_id and stage are required", nil)
	}
	if reason == "" {
		return Stage{}, newError(ErrInvalidArgument, "reopen reason is required", nil)
	}
	if err := s.requireProjectLead(ctx, in.ActorID, projectID); err != nil {
		return Stage{}, err
	}
	if err := s.ensureProjectStages(ctx, projectID); err != nil {
		return Stage{}, err
	}

	nowMs := s.now().UTC().UnixMilli()
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var stateStr, reqRaw string
		if err := w.QueryRowContext(ctx, `
			SELECT COALESCE(state, 'open'), COALESCE(required_docs, '')
			  FROM stage
			 WHERE project_id = ? AND stage = ?`, projectID, stageName).Scan(&stateStr, &reqRaw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return newError(ErrNotFound, fmt.Sprintf("stage %q not found for project %s", stageName, projectID), err)
			}
			return err
		}
		if StageState(stateStr) != StageStateClosed {
			return newError(ErrStageNotClosed, fmt.Sprintf("stage %q is not closed", stageName), nil)
		}

		smeta := parseStageMeta(reqRaw)
		smeta.ReopenHistory = append(smeta.ReopenHistory, stageReopenRecord{
			By:     in.ActorID,
			At:     nowMs,
			Reason: reason,
		})
		encoded, err := marshalStageMeta(smeta)
		if err != nil {
			return err
		}

		if _, err := w.ExecContext(ctx, `
			UPDATE stage
			   SET state = ?, closed_at = NULL, required_docs = ?
			 WHERE project_id = ? AND stage = ?`,
			string(StageStateOpen), encoded, projectID, stageName); err != nil {
			return fmt.Errorf("archive: reopen stage %s: %w", stageName, err)
		}

		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  in.ActorID,
			Action: AuditStageReopened,
			Target: projectID + ":" + stageName,
			Details: map[string]any{
				"project_id": projectID,
				"stage":      stageName,
				"reason":     reason,
			},
		}); err != nil {
			return err
		}

		return appendProjectJSONEvent(ctx, w, projectID, EventStageReopened, map[string]any{
			"project_id": projectID,
			"stage":      stageName,
			"reason":     reason,
		})
	})
	if err != nil {
		return Stage{}, err
	}

	s.recordAuditNonTx(ctx, AuditEvent{
		Actor:  in.ActorID,
		Action: AuditStageReopened,
		Target: projectID + ":" + stageName,
		Details: map[string]any{
			"project_id": projectID,
			"stage":      stageName,
			"reason":     reason,
		},
	})

	return s.loadStage(ctx, projectID, stageName)
}

// GetSnapshot returns a stored StageSnapshot by ID after enforcing project read RBAC.
func (s *Service) GetSnapshot(ctx context.Context, actorID, snapshotID string) (StageSnapshot, error) {
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID == "" {
		return StageSnapshot{}, newError(ErrInvalidArgument, "snapshot_id is required", nil)
	}
	snap, err := s.loadSnapshot(ctx, snapshotID)
	if err != nil {
		return StageSnapshot{}, err
	}
	if err := s.requireProjectRead(ctx, actorID, snap.ProjectID); err != nil {
		return StageSnapshot{}, err
	}
	return snap, nil
}

// GetArchiveStatus reports local and remote replication state for projectID, returning
// `"No archive remote configured"` cleanly when no archive remote is configured.
func (s *Service) GetArchiveStatus(ctx context.Context, actorID, projectID string) (ProjectArchiveStatus, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return ProjectArchiveStatus{}, newError(ErrInvalidArgument, "project_id is required", nil)
	}
	if err := s.requireProjectRead(ctx, actorID, projectID); err != nil {
		return ProjectArchiveStatus{}, err
	}
	return s.buildProjectArchiveStatus(ctx, projectID)
}

// PushProject triggers an immediate fast-forward-only push of projectID's local stage archive
// repository to the configured V6 Git archive remote (clearing lag and resolving alerts on success).
func (s *Service) PushProject(ctx context.Context, projectID, actorID string) (remote.PushResult, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return remote.PushResult{}, newError(ErrInvalidArgument, "project_id is required", nil)
	}
	if s.remote == nil {
		return remote.PushResult{ProjectID: projectID}, nil
	}
	rem, err := s.remote.Get(ctx)
	if err != nil {
		return remote.PushResult{}, err
	}
	if rem == nil {
		return remote.PushResult{ProjectID: projectID}, nil
	}

	unlockMem := s.lockProject(projectID)
	defer unlockMem()

	lockResource := locks.ArchiveResource(projectID)
	if s.locks != nil {
		tok, lerr := s.locks.Acquire(ctx, lockResource, locks.Holder{TurnID: "archive-push:" + projectID})
		if lerr != nil {
			return remote.PushResult{}, newError(ErrLockHeld, fmt.Sprintf("archive push lock busy for %s: %v", projectID, lerr), lerr)
		}
		defer func() {
			_ = s.locks.Release(context.Background(), lockResource, tok)
		}()
	}

	slug := s.resolveProjectSlug(ctx, projectID)
	repoPath := s.LocalArchiveRepoPath(slug)
	if strings.TrimSpace(actorID) == "" {
		actorID = "system"
	}
	return s.remote.PushProject(ctx, remote.PushProjectInput{
		ProjectID:     projectID,
		ProjectSlug:   slug,
		LocalRepoPath: repoPath,
		Actor:         actorID,
	})
}

// PushAll pushes every project's local stage archive repository to the configured archive remote
// (invoked by the nightly 03:40 `archive_remote_push` schedule or manually for catch-up).
func (s *Service) PushAll(ctx context.Context) ([]remote.PushResult, error) {
	if s.remote == nil {
		return nil, nil
	}
	return s.remote.PushAll(ctx)
}

// CheckLag runs the archive lag monitor (raising `archive_lag` when lag > 24 h via alerts.Service).
func (s *Service) CheckLag(ctx context.Context) (remote.LagReport, error) {
	if s.remote == nil {
		return remote.LagReport{Configured: false}, nil
	}
	return s.remote.CheckLag(ctx)
}

func (s *Service) buildProjectArchiveStatus(ctx context.Context, projectID string) (ProjectArchiveStatus, error) {
	slug := s.resolveProjectSlug(ctx, projectID)
	repoPath := ""
	headSHA := ""
	if s.archiveDir != "" {
		repoPath = s.LocalArchiveRepoPath(slug)
		headSHA, _ = s.repoHeadCommit(ctx, repoPath)
	}

	out := ProjectArchiveStatus{
		ProjectID:     projectID,
		ProjectSlug:   slug,
		LocalRepoPath: repoPath,
		HeadCommit:    headSHA,
		RemoteStatus:  remote.StatusUnconfigured,
		State:         ArchiveStateNoRemote,
		I18nKey:       I18nArchiveStateNoRemote,
		StatusMessage: StatusMessageNoRemote,
	}

	if s.remote == nil {
		return out, nil
	}
	rem, err := s.remote.Get(ctx)
	if err != nil {
		return ProjectArchiveStatus{}, err
	}
	if rem == nil {
		return out, nil
	}

	out.RemoteConfigured = true
	out.RemoteStatus = rem.Status
	out.LastPushAt = rem.LastPushAt
	out.LagSeconds = rem.LagSeconds

	var projState *remote.ProjectPushState
	for i := range rem.Projects {
		if rem.Projects[i].ProjectID == projectID {
			ps := rem.Projects[i]
			projState = &ps
			break
		}
	}
	if projState != nil {
		out.LastPushedCommit = projState.LastPushedCommit
		if projState.LastPushAt != nil {
			out.LastPushAt = projState.LastPushAt
		}
	}

	if headSHA != "" && out.LastPushedCommit == headSHA && (projState == nil || projState.OldestUnpushedAt == nil) {
		out.State = ArchiveStatePushed
		out.I18nKey = I18nArchiveStatePushed
		out.StatusMessage = StatusMessagePushed
	} else {
		out.State = ArchiveStateLocalOnly
		out.I18nKey = I18nArchiveStateLocalOnly
		out.StatusMessage = StatusMessageLocalOnly
	}
	return out, nil
}

// --- Stage persistence helpers ---

func (s *Service) ensureProjectStages(ctx context.Context, projectID string) error {
	var exists bool
	var stageCount int
	err := s.store.Read(ctx, func(rd *store.Reader) error {
		var id string
		qerr := rd.QueryRowContext(ctx, `SELECT id FROM project WHERE id = ?`, projectID).Scan(&id)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		exists = true
		return rd.QueryRowContext(ctx, `SELECT COUNT(*) FROM stage WHERE project_id = ?`, projectID).Scan(&stageCount)
	})
	if err != nil {
		return err
	}
	if !exists {
		return newError(ErrNotFound, fmt.Sprintf("project %s not found", projectID), nil)
	}
	if stageCount >= len(CanonicalStages()) {
		return nil
	}

	return s.store.Tx(ctx, func(w *store.Writer) error {
		for _, stageName := range CanonicalStages() {
			var existing string
			qerr := w.QueryRowContext(ctx, `
				SELECT stage FROM stage WHERE project_id = ? AND stage = ?`,
				projectID, stageName).Scan(&existing)
			if qerr == nil {
				continue
			}
			if !errors.Is(qerr, sql.ErrNoRows) {
				return qerr
			}

			reqDocs := DefaultRequiredDocuments(stageName)
			encoded, merr := marshalStageMeta(stageMeta{Docs: reqDocs})
			if merr != nil {
				return merr
			}
			if _, ierr := w.ExecContext(ctx, `
				INSERT INTO stage (project_id, stage, state, required_docs, closed_at)
				VALUES (?, ?, ?, ?, NULL)`,
				projectID, stageName, string(StageStateOpen), encoded); ierr != nil {
				return fmt.Errorf("archive: seed stage %s: %w", stageName, ierr)
			}

			for _, docName := range reqDocs {
				var existingDocID string
				derr := w.QueryRowContext(ctx, `
					SELECT id FROM stage_document
					 WHERE project_id = ? AND stage = ? AND name = ?`,
					projectID, stageName, docName).Scan(&existingDocID)
				if errors.Is(derr, sql.ErrNoRows) {
					docID := "doc_" + ulid.Make().String()
					if _, serr := w.ExecContext(ctx, `
						INSERT INTO stage_document (id, project_id, stage, name, blob, sha256, waived_by)
						VALUES (?, ?, ?, ?, NULL, NULL, NULL)`,
						docID, projectID, stageName, docName); serr != nil {
						return fmt.Errorf("archive: seed stage_document %s/%s: %w", stageName, docName, serr)
					}
				} else if derr != nil {
					return derr
				}
			}
		}
		return nil
	})
}

func (s *Service) loadAllStages(ctx context.Context, projectID string) ([]Stage, error) {
	var stageNames []string
	err := s.store.Read(ctx, func(rd *store.Reader) error {
		rows, qerr := rd.QueryContext(ctx, `SELECT stage FROM stage WHERE project_id = ?`, projectID)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var name string
			if serr := rows.Scan(&name); serr != nil {
				return serr
			}
			stageNames = append(stageNames, name)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(stageNames, func(i, j int) bool {
		oi, oj := StageOrder(stageNames[i]), StageOrder(stageNames[j])
		if oi != oj {
			return oi < oj
		}
		return stageNames[i] < stageNames[j]
	})

	out := make([]Stage, 0, len(stageNames))
	for _, name := range stageNames {
		stg, lerr := s.loadStage(ctx, projectID, name)
		if lerr != nil {
			return nil, lerr
		}
		out = append(out, stg)
	}
	return out, nil
}

func (s *Service) loadStage(ctx context.Context, projectID, stageName string) (Stage, error) {
	var (
		stg    Stage
		smeta  stageMeta
		found  bool
		rawDoc []struct {
			id       string
			name     string
			blobHash sql.NullString
			sha256   sql.NullString
			waivedBy sql.NullString
			size     sql.NullInt64
		}
	)

	err := s.store.Read(ctx, func(rd *store.Reader) error {
		var (
			stateStr string
			reqRaw   string
			closedAt sql.NullInt64
		)
		qerr := rd.QueryRowContext(ctx, `
			SELECT project_id, stage, COALESCE(state, 'open'), COALESCE(required_docs, ''), closed_at
			  FROM stage
			 WHERE project_id = ? AND stage = ?`, projectID, stageName).
			Scan(&stg.ProjectID, &stg.Stage, &stateStr, &reqRaw, &closedAt)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		found = true
		stg.State = StageState(stateStr)
		if closedAt.Valid {
			v := closedAt.Int64
			stg.ClosedAt = &v
		}
		smeta = parseStageMeta(reqRaw)
		stg.RequiredDocs = append([]string(nil), smeta.Docs...)
		stg.SnapshotID = smeta.LatestSnapshotID

		// Fallback to newest stage_snapshot row if LatestSnapshotID wasn't recorded in required_docs.
		if stg.SnapshotID == "" {
			var latestSnap sql.NullString
			_ = rd.QueryRowContext(ctx, `
				SELECT id FROM stage_snapshot
				 WHERE project_id = ? AND stage = ?
				 ORDER BY at DESC, id DESC LIMIT 1`, projectID, stageName).Scan(&latestSnap)
			if latestSnap.Valid {
				stg.SnapshotID = latestSnap.String
			}
		}

		rows, derr := rd.QueryContext(ctx, `
			SELECT d.id, d.name, d.blob, d.sha256, d.waived_by, b.size
			  FROM stage_document d
			  LEFT JOIN blob b ON b.sha256 = d.blob
			 WHERE d.project_id = ? AND d.stage = ?
			 ORDER BY d.name ASC, d.id ASC`, projectID, stageName)
		if derr != nil {
			return derr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var r struct {
				id       string
				name     string
				blobHash sql.NullString
				sha256   sql.NullString
				waivedBy sql.NullString
				size     sql.NullInt64
			}
			if serr := rows.Scan(&r.id, &r.name, &r.blobHash, &r.sha256, &r.waivedBy, &r.size); serr != nil {
				return serr
			}
			rawDoc = append(rawDoc, r)
		}
		return rows.Err()
	})
	if err != nil {
		return Stage{}, err
	}
	if !found {
		return Stage{}, newError(ErrNotFound, fmt.Sprintf("stage %q not found for project %s", stageName, projectID), nil)
	}

	reqSet := make(map[string]bool, len(smeta.Docs))
	for _, name := range smeta.Docs {
		reqSet[name] = true
	}

	docs := make([]StageDocument, 0, len(rawDoc))
	for _, r := range rawDoc {
		dm := smeta.DocMeta[r.id]
		d := StageDocument{
			ID:          r.id,
			ProjectID:   projectID,
			Stage:       stageName,
			Name:        r.name,
			Required:    reqSet[r.name],
			WaivedBy:    r.waivedBy.String,
			WaiveReason: dm.WaiveReason,
		}
		digest := r.blobHash.String
		if digest == "" {
			digest = r.sha256.String
		}
		if digest != "" {
			ct := dm.ContentType
			if ct == "" {
				ct = inferContentType(r.name)
			}
			d.Blob = &BlobRef{
				SHA256:      digest,
				SizeBytes:   r.size.Int64,
				ContentType: ct,
				Name:        r.name,
			}
		}
		docs = append(docs, d)
	}
	stg.Documents = docs
	return stg, nil
}

func (s *Service) loadSnapshot(ctx context.Context, snapshotID string) (StageSnapshot, error) {
	var (
		snap   StageSnapshot
		found  bool
		reqRaw string
		size   sql.NullInt64
	)
	err := s.store.Read(ctx, func(rd *store.Reader) error {
		var tarBlob, sha string
		qerr := rd.QueryRowContext(ctx, `
			SELECT ss.id, ss.project_id, ss.stage, COALESCE(ss.tar_blob, ''), COALESCE(ss.sha256, ''),
			       COALESCE(ss.at, 0), b.size, COALESCE(st.required_docs, '')
			  FROM stage_snapshot ss
			  LEFT JOIN blob b ON b.sha256 = ss.tar_blob
			  LEFT JOIN stage st ON st.project_id = ss.project_id AND st.stage = ss.stage
			 WHERE ss.id = ?`, snapshotID).
			Scan(&snap.ID, &snap.ProjectID, &snap.Stage, &tarBlob, &sha, &snap.At, &size, &reqRaw)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		found = true
		digest := sha
		if digest == "" {
			digest = tarBlob
		}
		snap.Tar = BlobRef{
			SHA256:      digest,
			SizeBytes:   size.Int64,
			ContentType: "application/gzip",
			Name:        fmt.Sprintf("%s-%s.tar.gz", StageSlug(snap.Stage), snap.ID),
		}
		return nil
	})
	if err != nil {
		return StageSnapshot{}, err
	}
	if !found {
		return StageSnapshot{}, newError(ErrNotFound, fmt.Sprintf("stage snapshot %s not found", snapshotID), nil)
	}
	smeta := parseStageMeta(reqRaw)
	if sm, ok := smeta.Snapshots[snap.ID]; ok {
		snap.ArchiveCommit = sm.ArchiveCommit
	}
	return snap, nil
}

// --- RBAC helpers (policy.Engine) ---

func (s *Service) requireProjectRead(ctx context.Context, actorID, projectID string) error {
	if s.policy == nil {
		return nil
	}
	actor, err := s.loadActiveActor(ctx, actorID)
	if err != nil {
		return err
	}
	d1 := s.policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "thread.ask_shared",
		Target: policy.Target{ProjectID: projectID},
	})
	if d1.Allowed {
		return nil
	}
	d2 := s.policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "hub.view",
		Target: policy.Target{},
	})
	if d2.Allowed {
		return nil
	}
	return mapPolicyDecision(d1)
}

func (s *Service) requireProjectContributor(ctx context.Context, actorID, projectID string) error {
	if s.policy == nil {
		return nil
	}
	actor, err := s.loadActiveActor(ctx, actorID)
	if err != nil {
		return err
	}
	for _, check := range []struct {
		action string
		target policy.Target
	}{
		{action: "automation.manage", target: policy.Target{ProjectID: projectID}},
		{action: "project.approve", target: policy.Target{ProjectID: projectID}},
		{action: "hub.operate", target: policy.Target{}},
	} {
		dec := s.policy.Evaluate(ctx, policy.Request{
			Actors: []policy.Actor{actor},
			Action: check.action,
			Target: check.target,
		})
		if dec.Allowed {
			return nil
		}
	}
	return newError(ErrRoleDenied, fmt.Sprintf("actor %s lacks contributor/lead permission on project %s", actorID, projectID), nil)
}

func (s *Service) requireProjectLead(ctx context.Context, actorID, projectID string) error {
	if s.policy == nil {
		return nil
	}
	actor, err := s.loadActiveActor(ctx, actorID)
	if err != nil {
		return err
	}
	d1 := s.policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "project.approve",
		Target: policy.Target{ProjectID: projectID},
	})
	if d1.Allowed {
		return nil
	}
	d2 := s.policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "hub.operate",
		Target: policy.Target{},
	})
	if d2.Allowed {
		return nil
	}
	return newError(ErrRoleDenied, fmt.Sprintf("actor %s requires lead or admin permission on project %s", actorID, projectID), nil)
}

func (s *Service) loadActiveActor(ctx context.Context, actorID string) (policy.Actor, error) {
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		return policy.Actor{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	actor, err := s.policy.LoadActor(ctx, actorID)
	if err != nil {
		if errors.Is(err, policy.ErrNotFound) {
			return policy.Actor{}, newError(ErrRoleDenied, fmt.Sprintf("member %q not found", actorID), err)
		}
		return policy.Actor{}, err
	}
	if actor.EffectiveStatus() == policy.MemberStatusDeactivated {
		return policy.Actor{}, newError(ErrMemberDeactivated, "caller account is deactivated", nil)
	}
	if actor.EffectiveStatus() != policy.MemberStatusActive {
		return policy.Actor{}, newError(ErrRoleDenied, fmt.Sprintf("member status %q is not active", actor.EffectiveStatus()), nil)
	}
	return actor, nil
}

func mapPolicyDecision(dec policy.Decision) error {
	if dec.Reason == policy.ReasonMemberDeactivated {
		return newError(ErrMemberDeactivated, dec.Message, nil)
	}
	return newError(ErrRoleDenied, dec.Message, nil)
}

// --- Audit, events, project slug, and metadata helpers ---

func (s *Service) recordAuditTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	if s.audit == nil {
		return nil
	}
	if txSink, ok := s.audit.(TxAuditSink); ok {
		return txSink.RecordTx(ctx, w, ev)
	}
	return nil
}

func (s *Service) recordAuditNonTx(ctx context.Context, ev AuditEvent) {
	if s.audit == nil {
		return
	}
	if _, isTx := s.audit.(TxAuditSink); isTx {
		return
	}
	if err := s.audit.Record(ctx, ev); err != nil {
		s.logger.Warn("archive: audit record failed", "action", ev.Action, "target", ev.Target, "err", err)
	}
}

func appendProjectJSONEvent(ctx context.Context, w *store.Writer, projectID, eventType string, body map[string]any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("archive: marshal %s event: %w", eventType, err)
	}
	_, err = w.AppendEvent(ctx, "project:"+projectID, eventType, raw)
	return err
}

func (s *Service) resolveProjectSlug(ctx context.Context, projectID string) string {
	var name string
	_ = s.store.Read(ctx, func(rd *store.Reader) error {
		return rd.QueryRowContext(ctx, `SELECT COALESCE(name, '') FROM project WHERE id = ?`, projectID).Scan(&name)
	})
	return s.resolveProjectSlugFromName(projectID, name)
}

func (s *Service) resolveProjectSlugFromName(projectID, projectName string) string {
	if strings.TrimSpace(projectName) != "" {
		return remote.ProjectSlug(projectName)
	}
	return remote.ProjectSlug(projectID)
}

func (s *Service) lockProject(projectID string) func() {
	s.projMuMap.Lock()
	mu, ok := s.projLocks[projectID]
	if !ok {
		mu = &sync.Mutex{}
		s.projLocks[projectID] = mu
	}
	s.projMuMap.Unlock()
	mu.Lock()
	return mu.Unlock
}

func parseStageMeta(raw string) stageMeta {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return stageMeta{}
	}
	if strings.HasPrefix(trimmed, "[") {
		var docs []string
		if err := json.Unmarshal([]byte(trimmed), &docs); err == nil {
			return stageMeta{Docs: docs}
		}
		return stageMeta{}
	}
	var m stageMeta
	if err := json.Unmarshal([]byte(trimmed), &m); err == nil {
		return m
	}
	return stageMeta{}
}

func marshalStageMeta(m stageMeta) (string, error) {
	if m.Docs == nil {
		m.Docs = []string{}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("archive: marshal stage metadata: %w", err)
	}
	return string(raw), nil
}

func inferContentType(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.HasSuffix(lower, ".md"), strings.HasSuffix(lower, ".markdown"):
		return "text/markdown"
	case strings.HasSuffix(lower, ".json"):
		return "application/json"
	case strings.HasSuffix(lower, ".yaml"), strings.HasSuffix(lower, ".yml"):
		return "application/yaml"
	case strings.HasSuffix(lower, ".txt"):
		return "text/plain"
	case strings.HasSuffix(lower, ".pdf"):
		return "application/pdf"
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return "application/gzip"
	default:
		return "application/octet-stream"
	}
}
