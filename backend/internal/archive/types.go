package archive

import (
	"fmt"
	"path"
	"strings"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/archive/remote"
)

// Canonical six project stages in workflow order (Master Plan 16.2; v3 p.14).
const (
	StageRequirements  = "Requirements"
	StageDesign        = "Design"
	StageDevelopment   = "Development"
	StageTesting       = "Testing"
	StageRelease       = "Release"
	StageRetrospective = "Retrospective"
)

// CanonicalStages returns the six canonical stages in workflow order.
func CanonicalStages() []string {
	return []string{
		StageRequirements,
		StageDesign,
		StageDevelopment,
		StageTesting,
		StageRelease,
		StageRetrospective,
	}
}

// DefaultRequiredDocuments returns the default required document names for stage (Q19: editable by leads per project).
func DefaultRequiredDocuments(stage string) []string {
	switch NormalizeStageName(stage) {
	case StageRequirements:
		return []string{"PRD.md"}
	case StageDesign:
		return []string{"Architecture.md"}
	case StageDevelopment:
		return []string{"ImplementationSummary.md"}
	case StageTesting:
		return []string{"TestReport.md"}
	case StageRelease:
		return []string{"ReleaseNotes.md"}
	case StageRetrospective:
		return []string{"Retrospective.md"}
	default:
		return nil
	}
}

// NormalizeStageName canonicalizes case-insensitive stage names onto the six canonical stage names,
// preserving trimmed custom stage names if not one of the six built-in stages.
func NormalizeStageName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	switch strings.ToLower(trimmed) {
	case "requirements", "requirement", "stage_1", "1":
		return StageRequirements
	case "design", "stage_2", "2":
		return StageDesign
	case "development", "dev", "stage_3", "3":
		return StageDevelopment
	case "testing", "test", "qa", "stage_4", "4":
		return StageTesting
	case "release", "stage_5", "5":
		return StageRelease
	case "retrospective", "retro", "stage_6", "6":
		return StageRetrospective
	default:
		return trimmed
	}
}

// StageSlug returns a filesystem- and Git-safe lowercase slug for stage.
func StageSlug(stage string) string {
	return remote.ProjectSlug(NormalizeStageName(stage))
}

// StageOrder returns the canonical ordering index for stage (0..5 for canonical stages, 100 for custom).
func StageOrder(stage string) int {
	switch NormalizeStageName(stage) {
	case StageRequirements:
		return 0
	case StageDesign:
		return 1
	case StageDevelopment:
		return 2
	case StageTesting:
		return 3
	case StageRelease:
		return 4
	case StageRetrospective:
		return 5
	default:
		return 100
	}
}

// StageState represents SQLite `stage.state` ("open" | "closed").
type StageState string

const (
	StageStateOpen   StageState = "open"
	StageStateClosed StageState = "closed"
)

// ArchiveState represents the P26 archive replication state (Master Plan 16.2).
type ArchiveState string

const (
	ArchiveStatePushed    ArchiveState = "pushed"
	ArchiveStateLocalOnly ArchiveState = "local_only"
	ArchiveStateNoRemote  ArchiveState = "no_remote"
)

// Canonical P26 i18n keys and user-visible status strings (Master Plan 16.2, Dev Plan WP-301).
const (
	I18nArchiveStatePushed    = "archive.state.pushed"
	I18nArchiveStateLocalOnly = "archive.state.localOnly"
	I18nArchiveStateNoRemote  = "archive.state.noRemote"

	StatusMessageNoRemote  = "No archive remote configured"
	StatusMessageLocalOnly = "Archived on this hub · not yet on the remote"
	StatusMessagePushed    = "Archived · on the remote"
)

// Canonical audit action names for stage archives and P6 release notes.
const (
	AuditDocumentUploaded      = "archive.document_uploaded"
	AuditDocumentWaived        = "archive.document_waived"
	AuditRequiredDocsUpdated   = "archive.required_docs_updated"
	AuditStageClosed           = "archive.stage_closed"
	AuditStageReopened         = "archive.stage_reopened"
	AuditFeishuDocExported     = "archive.feishu_doc_exported"
	AuditReleaseNotesDrafted   = "archive.release_notes_drafted"
	AuditReleaseNotesSaved     = "archive.release_notes_saved"
	AuditReleaseNotesPublished = "archive.release_notes_published"
)

// Stream event types appended to topic `project:<project_id>`.
const (
	EventDocumentUploaded      = "archive.document_uploaded"
	EventDocumentWaived        = "archive.document_waived"
	EventStageClosed           = "stage.closed"
	EventStageReopened         = "stage.reopened"
	EventFeishuDocExported     = "archive.feishu_doc_exported"
	EventReleaseNotesPublished = "archive.release_notes_published"
)

// BlobRef mirrors guildhall.v1.BlobRef.
type BlobRef struct {
	SHA256      string `json:"sha256"`
	SizeBytes   int64  `json:"size_bytes"`
	ContentType string `json:"content_type,omitempty"`
	Name        string `json:"name,omitempty"`
}

// StageDocument represents one row of SQLite `stage_document` enriched with stage metadata.
type StageDocument struct {
	ID          string   `json:"id"`
	ProjectID   string   `json:"project_id"`
	Stage       string   `json:"stage"`
	Name        string   `json:"name"`
	Required    bool     `json:"required"`
	Blob        *BlobRef `json:"blob,omitempty"`
	WaivedBy    string   `json:"waived_by,omitempty"`
	WaiveReason string   `json:"waive_reason,omitempty"`
}

// Stage represents one row of SQLite `stage` with its documents and latest snapshot pointer.
type Stage struct {
	ProjectID    string          `json:"project_id"`
	Stage        string          `json:"stage"`
	State        StageState      `json:"state"`
	RequiredDocs []string        `json:"required_docs"`
	Documents    []StageDocument `json:"documents"`
	ClosedAt     *int64          `json:"closed_at,omitempty"`
	SnapshotID   string          `json:"snapshot_id,omitempty"`
}

// StageSnapshot represents one row of SQLite `stage_snapshot` with its Git archive commit SHA.
type StageSnapshot struct {
	ID            string  `json:"id"`
	ProjectID     string  `json:"project_id"`
	Stage         string  `json:"stage"`
	Tar           BlobRef `json:"tar"`
	At            int64   `json:"at"`
	ArchiveCommit string  `json:"archive_commit,omitempty"`
}

// ProjectArchiveStatus reports local and remote replication state for one project's stage archive.
type ProjectArchiveStatus struct {
	ProjectID        string        `json:"project_id"`
	ProjectSlug      string        `json:"project_slug"`
	LocalRepoPath    string        `json:"local_repo_path"`
	HeadCommit       string        `json:"head_commit,omitempty"`
	RemoteConfigured bool          `json:"remote_configured"`
	RemoteStatus     remote.Status `json:"remote_status"`
	State            ArchiveState  `json:"state"`
	I18nKey          string        `json:"i18n_key"`
	StatusMessage    string        `json:"status_message"`
	LastPushAt       *int64        `json:"last_push_at,omitempty"`
	LagSeconds       *int64        `json:"lag_seconds,omitempty"`
	LastPushedCommit string        `json:"last_pushed_commit,omitempty"`
}

// --- Stage Archive Manifest & Snapshot Verification Types ---

// StageManifest is the structured JSON manifest committed into `archive/<project>.git`
// and packed inside every deterministic stage snapshot `.tar.gz`.
// By D2 invariant, no private thread ID, title, message, decision, or PR may ever appear here.
type StageManifest struct {
	SchemaVersion int                `json:"schema_version"`
	SnapshotID    string             `json:"snapshot_id"`
	ProjectID     string             `json:"project_id"`
	ProjectName   string             `json:"project_name"`
	ProjectSlug   string             `json:"project_slug"`
	Stage         string             `json:"stage"`
	ClosedAt      int64              `json:"closed_at"`
	ClosedBy      string             `json:"closed_by"`
	Documents     []ManifestDocument `json:"documents"`
	Decisions     []ManifestDecision `json:"decisions"`
	Summaries     []ManifestSummary  `json:"summaries"`
	Links         []ManifestLink     `json:"links"`
	Files         []ManifestFile     `json:"files"`
}

// ManifestDocument records one stage document (uploaded or waived) inside StageManifest.
type ManifestDocument struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Required    bool   `json:"required"`
	SHA256      string `json:"sha256,omitempty"`
	SizeBytes   int64  `json:"size_bytes,omitempty"`
	ArchivePath string `json:"archive_path,omitempty"`
	WaivedBy    string `json:"waived_by,omitempty"`
	WaiveReason string `json:"waive_reason,omitempty"`
}

// ManifestDecision records one pinned decision from a SHARED thread only (never private threads).
type ManifestDecision struct {
	ID          string `json:"id"`
	ThreadID    string `json:"thread_id"`
	ThreadTitle string `json:"thread_title,omitempty"`
	MessageID   string `json:"message_id,omitempty"`
	What        string `json:"what"`
	Why         string `json:"why,omitempty"`
	Who         string `json:"who,omitempty"`
	At          int64  `json:"at"`
}

// ManifestSummary records one non-private daily log or shared thread summary entry.
type ManifestSummary struct {
	ID   string `json:"id"`
	Day  string `json:"day,omitempty"`
	Kind string `json:"kind"`
	Ref  string `json:"ref,omitempty"`
	Body string `json:"body"`
}

// ManifestLink records one non-private repository / PR / stage link.
type ManifestLink struct {
	Kind         string `json:"kind"` // "pr" | "repository"
	RepositoryID string `json:"repository_id,omitempty"`
	RemoteURL    string `json:"remote_url,omitempty"`
	PRNumber     int    `json:"pr_number,omitempty"`
	ThreadID     string `json:"thread_id,omitempty"`
	State        string `json:"state,omitempty"`
	ReviewCheck  string `json:"review_check,omitempty"`
}

// ManifestFile records the exact SHA-256 digest and size of one archived file inside a snapshot.
type ManifestFile struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
}

// VerifySnapshotResult summarizes a successful StageSnapshot integrity verification.
type VerifySnapshotResult struct {
	SnapshotID    string        `json:"snapshot_id"`
	TarSHA256     string        `json:"tar_sha256"`
	TarSizeBytes  int64         `json:"tar_size_bytes"`
	VerifiedFiles int           `json:"verified_files"`
	GitVerified   bool          `json:"git_verified"`
	Manifest      StageManifest `json:"manifest"`
}

// --- Service Mutation Inputs & Results ---

// UploadDocumentInput configures Service.UploadDocument.
type UploadDocumentInput struct {
	ActorID        string
	IdempotencyKey string
	ProjectID      string
	Stage          string
	Name           string
	BlobSHA256     string
	ContentType    string
}

// WaiveDocumentInput configures Service.WaiveDocument.
type WaiveDocumentInput struct {
	ActorID        string
	IdempotencyKey string
	DocumentID     string
	Reason         string
}

// CloseStageInput configures Service.CloseStage.
type CloseStageInput struct {
	ActorID        string
	IdempotencyKey string
	ProjectID      string
	Stage          string
}

// CloseStageResult returns the closed Stage, its verified StageSnapshot, and remote replication state.
type CloseStageResult struct {
	Stage         Stage                `json:"stage"`
	Snapshot      StageSnapshot        `json:"snapshot"`
	ArchiveStatus ProjectArchiveStatus `json:"archive_status"`
	PushSideID    string               `json:"push_side_effect_id,omitempty"`
	PushError     string               `json:"push_error,omitempty"`
}

// ReopenStageInput configures Service.ReopenStage.
type ReopenStageInput struct {
	ActorID        string
	IdempotencyKey string
	ProjectID      string
	Stage          string
	Reason         string
}

// ExportToFeishuDocInput configures Service.ExportToFeishuDoc.
type ExportToFeishuDocInput struct {
	ActorID        string
	IdempotencyKey string
	ProjectID      string
	Stage          string
	FolderToken    string
}

// ExportToFeishuDocResult returns the outbox side effect ID queued for Feishu Doc export.
type ExportToFeishuDocResult struct {
	SideEffectID string `json:"side_effect_id"`
}

// FeishuDocExportPayload is the secret-scrubbed, private-thread-free JSON payload queued into
// `internal/outbox` with kind `feishu.doc.create` (Master Plan 16.2, Dev Plan §3.4).
type FeishuDocExportPayload struct {
	ExportKind    string             `json:"export_kind"` // "stage_archive"
	ProjectID     string             `json:"project_id"`
	ProjectName   string             `json:"project_name"`
	Stage         string             `json:"stage"`
	StageState    string             `json:"stage_state"`
	SnapshotID    string             `json:"snapshot_id,omitempty"`
	SnapshotSHA   string             `json:"snapshot_sha256,omitempty"`
	ArchiveCommit string             `json:"archive_commit,omitempty"`
	FolderToken   string             `json:"folder_token,omitempty"`
	Title         string             `json:"title"`
	Markdown      string             `json:"markdown"`
	Documents     []ManifestDocument `json:"documents"`
	Decisions     []ManifestDecision `json:"decisions"`
	Links         []ManifestLink     `json:"links"`
	ExportedAt    int64              `json:"exported_at"`
}

// GitArchivePushPayload is the JSON payload stored in `side_effect` for `outbox.KindGitArchivePush`.
type GitArchivePushPayload struct {
	ProjectID     string `json:"project_id"`
	ProjectSlug   string `json:"project_slug"`
	Stage         string `json:"stage,omitempty"`
	SnapshotID    string `json:"snapshot_id,omitempty"`
	CommitSHA     string `json:"commit_sha,omitempty"`
	LocalRepoPath string `json:"local_repo_path,omitempty"`
	Actor         string `json:"actor,omitempty"`
}

// --- P6 Release Notes Types (Master Plan 2.1 P6, 16.1, Dev Plan WP-301) ---

// ReleaseNotesState is the human-review lifecycle state of a P6 release notes record.
type ReleaseNotesState string

const (
	ReleaseNotesDraftState     ReleaseNotesState = "draft"
	ReleaseNotesEditedState    ReleaseNotesState = "edited"
	ReleaseNotesPublishedState ReleaseNotesState = "published"
)

// ReleaseNotesReportKind is the SQLite `report.kind` value for P6 release notes.
const ReleaseNotesReportKind = "release_notes"

// ReleaseNotesInput is the strictly sender-identity-free, private-thread-free deterministic JSON
// payload supplied to the Hermes `reporter` profile for P6 release notes generation.
type ReleaseNotesInput struct {
	ReportKind   string                    `json:"report_kind"`
	ProjectID    string                    `json:"project_id"`
	ProjectName  string                    `json:"project_name"`
	Stage        string                    `json:"stage"`
	VersionLabel string                    `json:"version_label,omitempty"`
	MergedPRs    []ReleaseNotesPRInput     `json:"merged_prs"`
	Commits      []ReleaseNotesCommitInput `json:"commits"`
	Decisions    []ReleaseNotesDecInput    `json:"decisions"`
	DailyLog     []ReleaseNotesLogInput    `json:"daily_log"`
}

// ReleaseNotesPRInput describes a merged PR without any member/author/initiator identity.
type ReleaseNotesPRInput struct {
	RepositoryID string `json:"repository_id"`
	Number       int    `json:"number"`
	ThreadID     string `json:"thread_id,omitempty"`
	ThreadTitle  string `json:"thread_title,omitempty"`
	State        string `json:"state"`
}

// ReleaseNotesCommitInput describes a commit without initiator or co-sender identity.
type ReleaseNotesCommitInput struct {
	SHA          string `json:"sha"`
	RepositoryID string `json:"repository_id"`
	ThreadID     string `json:"thread_id,omitempty"`
	PushedAt     int64  `json:"pushed_at"`
}

// ReleaseNotesDecInput describes a shared-thread decision without `who` member identity.
type ReleaseNotesDecInput struct {
	ID   string `json:"id"`
	What string `json:"what"`
	Why  string `json:"why,omitempty"`
	At   int64  `json:"at"`
}

// ReleaseNotesLogInput describes a non-private daily log entry without member identity.
type ReleaseNotesLogInput struct {
	Day  string `json:"day"`
	Kind string `json:"kind"`
	Body string `json:"body"`
}

// ReleaseNotesStructured is the strict JSON schema validated from the Hermes `reporter` output.
type ReleaseNotesStructured struct {
	Title           string   `json:"title"`
	Version         string   `json:"version,omitempty"`
	Summary         string   `json:"summary"`
	Highlights      []string `json:"highlights"`
	Changes         []string `json:"changes"`
	Fixes           []string `json:"fixes,omitempty"`
	BreakingChanges []string `json:"breaking_changes,omitempty"`
	PRRefs          []string `json:"pr_refs,omitempty"`
}

// ReleaseNotesDraft represents one persisted P6 release notes draft / human-edited / published item.
type ReleaseNotesDraft struct {
	ID            string                  `json:"id"`
	ProjectID     string                  `json:"project_id"`
	Stage         string                  `json:"stage"`
	DocumentName  string                  `json:"document_name"`
	Version       int64                   `json:"version"`
	State         ReleaseNotesState       `json:"state"`
	Title         string                  `json:"title"`
	DraftMarkdown string                  `json:"draft_markdown"`
	Markdown      string                  `json:"markdown"`
	Structured    *ReleaseNotesStructured `json:"structured,omitempty"`
	RunID         string                  `json:"run_id,omitempty"`
	CreatedBy     string                  `json:"created_by"`
	CreatedAt     int64                   `json:"created_at"`
	EditedBy      string                  `json:"edited_by,omitempty"`
	EditedAt      *int64                  `json:"edited_at,omitempty"`
	PublishedBy   string                  `json:"published_by,omitempty"`
	PublishedAt   *int64                  `json:"published_at,omitempty"`
	DocumentID    string                  `json:"document_id,omitempty"`
	BlobSHA256    string                  `json:"blob_sha256,omitempty"`
}

// DraftReleaseNotesInput configures Service.DraftReleaseNotes.
type DraftReleaseNotesInput struct {
	ActorID      string
	ProjectID    string
	Stage        string // defaults to StageRelease
	DocumentName string // defaults to "ReleaseNotes.md"
	VersionLabel string
}

// SaveReleaseNotesInput configures Service.SaveReleaseNotes (explicit human edit).
type SaveReleaseNotesInput struct {
	ActorID         string
	DraftID         string
	Title           string
	Markdown        string
	ExpectedVersion int64
}

// PublishReleaseNotesInput configures Service.PublishReleaseNotes (explicit person confirmation/approval).
type PublishReleaseNotesInput struct {
	ActorID           string
	DraftID           string
	Title             string // optional final title update by person
	Markdown          string // optional final markdown edit by person
	ConfirmedByPerson bool   // must be true if publishing a draft that wasn't already SaveReleaseNotes'd
	ExpectedVersion   int64  // optional optimistic concurrency check when > 0
}

// PublishReleaseNotesResult returns the published release notes record and attached StageDocument.
type PublishReleaseNotesResult struct {
	ReleaseNotes ReleaseNotesDraft `json:"release_notes"`
	Document     StageDocument     `json:"document"`
}

// --- Protobuf Conversions ---

// StageStateToProto converts domain StageState to guildhall.v1.StageState.
func StageStateToProto(s StageState) v1.StageState {
	switch s {
	case StageStateOpen:
		return v1.StageState_STAGE_STATE_OPEN
	case StageStateClosed:
		return v1.StageState_STAGE_STATE_CLOSED
	default:
		return v1.StageState_STAGE_STATE_UNSPECIFIED
	}
}

// BlobRefToProto converts *BlobRef to *guildhallv1.BlobRef.
func BlobRefToProto(b *BlobRef) *v1.BlobRef {
	if b == nil || b.SHA256 == "" {
		return nil
	}
	return &v1.BlobRef{
		Sha256:      b.SHA256,
		SizeBytes:   b.SizeBytes,
		ContentType: b.ContentType,
		Name:        b.Name,
	}
}

// StageDocumentToProto converts StageDocument to *guildhallv1.StageDocument.
func StageDocumentToProto(d StageDocument) *v1.StageDocument {
	return &v1.StageDocument{
		Id:          d.ID,
		Name:        d.Name,
		Required:    d.Required,
		Blob:        BlobRefToProto(d.Blob),
		WaivedBy:    d.WaivedBy,
		WaiveReason: d.WaiveReason,
	}
}

// StageToProto converts Stage to *guildhallv1.Stage.
func StageToProto(s Stage) *v1.Stage {
	docs := make([]*v1.StageDocument, 0, len(s.Documents))
	for _, d := range s.Documents {
		docs = append(docs, StageDocumentToProto(d))
	}
	out := &v1.Stage{
		ProjectId:  s.ProjectID,
		Stage:      s.Stage,
		State:      StageStateToProto(s.State),
		Documents:  docs,
		SnapshotId: s.SnapshotID,
	}
	if s.ClosedAt != nil {
		out.ClosedAt = proto.Int64(*s.ClosedAt)
	}
	return out
}

// StageSnapshotToProto converts StageSnapshot to *guildhallv1.StageSnapshot.
func StageSnapshotToProto(s StageSnapshot) *v1.StageSnapshot {
	return &v1.StageSnapshot{
		Id:            s.ID,
		ProjectId:     s.ProjectID,
		Stage:         s.Stage,
		Tar:           BlobRefToProto(&s.Tar),
		At:            s.At,
		ArchiveCommit: s.ArchiveCommit,
	}
}

// sanitizeDocumentName validates a stage document name to prevent path traversal and empty names.
func sanitizeDocumentName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", newError(ErrInvalidArgument, "document name is required", nil)
	}
	if strings.ContainsRune(name, '\x00') || strings.Contains(name, "\\") {
		return "", newError(ErrInvalidArgument, fmt.Sprintf("invalid document name %q", raw), nil)
	}
	cleaned := path.Clean("/" + name)
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "" || cleaned == "." || strings.HasPrefix(cleaned, "..") || strings.Contains(cleaned, "/") {
		return "", newError(ErrInvalidArgument, fmt.Sprintf("document name %q must be a plain filename without path separators", raw), nil)
	}
	return cleaned, nil
}
