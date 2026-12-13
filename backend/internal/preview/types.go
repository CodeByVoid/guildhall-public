package preview

import (
	"context"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	// ManifestArtifactName is the reserved build_job.artifacts entry name pointing to the preview
	// manifest JSON stored in internal/blob with ClassPreview.
	ManifestArtifactName = "_preview/manifest.json"

	// DefaultEntryPoint is the default document served for `/preview/<thread>/`.
	DefaultEntryPoint = "index.html"

	// DefaultMaxFiles caps the number of static files inside one preview bundle.
	DefaultMaxFiles = 4096

	// DefaultMaxTotalBytes caps the total uncompressed static preview bundle size (256 MiB).
	DefaultMaxTotalBytes int64 = 256 << 20

	// EndReasonExpired marks a `package-preview` build_job whose preview retention window elapsed
	// and whose blob references have been released for cleanup blob GC.
	EndReasonExpired = "preview_expired"

	// EndReasonSuperseded marks an older `package-preview` build_job replaced by a newer preview
	// for the same thread.
	EndReasonSuperseded = "preview_superseded"
)

// Status describes the lifecycle state of a thread's P2 preview environment.
type Status string

const (
	StatusNone     Status = "none"
	StatusBuilding Status = "building"
	StatusReady    Status = "ready"
	StatusExpired  Status = "expired"
	StatusFailed   Status = "failed"
)

// ManifestFile describes one static file stored inside a preview environment.
type ManifestFile struct {
	Path        string `json:"path"`
	SHA256      string `json:"sha256"`
	SizeBytes   int64  `json:"size_bytes"`
	ContentType string `json:"content_type,omitempty"`
}

// Manifest is the immutable JSON index blob (`blob.ClassPreview`) describing all static assets
// served for one thread preview build.
type Manifest struct {
	Version    int                     `json:"version"`
	PreviewID  string                  `json:"preview_id"`
	ThreadID   string                  `json:"thread_id"`
	ProjectID  string                  `json:"project_id,omitempty"`
	JobID      string                  `json:"job_id"`
	Branch     string                  `json:"branch,omitempty"`
	CommitSHA  string                  `json:"commit_sha,omitempty"`
	EntryPoint string                  `json:"entry_point"`
	CreatedAt  int64                   `json:"created_at"` // ms UTC
	Files      map[string]ManifestFile `json:"files"`
	TotalBytes int64                   `json:"total_bytes"`
}

// Info is the public view of one thread's preview environment returned by GetPreview.
type Info struct {
	ThreadID      string `json:"thread_id"`
	ProjectID     string `json:"project_id,omitempty"`
	JobID         string `json:"job_id,omitempty"`
	URL           string `json:"url,omitempty"`
	CommitSHA     string `json:"commit_sha,omitempty"`
	Branch        string `json:"branch,omitempty"`
	Status        Status `json:"status"`
	CreatedAt     int64  `json:"created_at,omitempty"`
	ExpiresAt     *int64 `json:"expires_at,omitempty"` // nil while branch is open
	RetentionDays int    `json:"retention_days"`
	FileCount     int    `json:"file_count"`
	TotalBytes    int64  `json:"total_bytes"`
	EntryPoint    string `json:"entry_point,omitempty"`
}

// SubmitPreviewInput configures submitting a `package-preview` build job at `background` priority.
type SubmitPreviewInput struct {
	IdempotencyKey string
	ActorID        string
	ThreadID       string
	ProjectID      string
	RepositoryID   string
	RepoPath       string
	WorkDir        string
	Branch         string
	CommitSHA      string
	Cmd            string
	CwdRel         string
	Toolchain      string
	TimeoutS       int32
	Title          string
}

// PublishFile supplies one static asset to publish into a thread preview.
type PublishFile struct {
	Path        string    // slash-separated relative path (e.g. "index.html", "assets/app.js")
	ContentType string    // optional; auto-detected from extension/content if empty
	Body        io.Reader // required if Data is nil
	Data        []byte    // convenience alternative to Body
}

// PublishPreviewInput publishes static web preview files into blob.Store (`ClassPreview`) and
// associates the resulting manifest with threadID and jobID.
type PublishPreviewInput struct {
	ThreadID   string
	ProjectID  string
	JobID      string // optional; if empty, creates a succeeded package-preview build_job record
	ActorID    string
	Branch     string
	CommitSHA  string
	EntryPoint string // defaults to "index.html"
	Files      []PublishFile
}

// PublishDirInput publishes all regular files under RootDir into a thread preview.
type PublishDirInput struct {
	ThreadID   string
	ProjectID  string
	JobID      string
	ActorID    string
	Branch     string
	CommitSHA  string
	EntryPoint string
	RootDir    string
}

// ResolvedFile is an authorized, immutable preview asset ready to stream over HTTP.
type ResolvedFile struct {
	ThreadID    string
	JobID       string
	Path        string
	SHA256      string
	SizeBytes   int64
	ContentType string
	CreatedAt   int64
	File        *os.File
}

// BranchState reports whether a thread's Git branch is still open or has been merged/closed.
type BranchState struct {
	Known    bool
	Open     bool
	ClosedAt *time.Time
}

// SweepResult summarizes one retention sweep pass over stored preview environments.
type SweepResult struct {
	Evaluated       int      `json:"evaluated"`
	KeptOpen        int      `json:"kept_open"`
	KeptWithinGrace int      `json:"kept_within_grace"`
	Expired         int      `json:"expired"`
	ReleasedBlobs   int      `json:"released_blobs"`
	ExpiredJobIDs   []string `json:"expired_job_ids,omitempty"`
}

// BuildSubmitter submits `package-preview` jobs to the global build queue (`*buildq.Queue` satisfies it).
type BuildSubmitter interface {
	Submit(ctx context.Context, spec buildq.SubmitSpec) (*buildq.Job, error)
}

// TokenVerifier authenticates a Bearer access token into an identity.Session (`*identity.Service` satisfies it).
type TokenVerifier interface {
	VerifyAccessToken(ctx context.Context, rawToken string) (identity.Session, error)
}

// PrivacyChecker checks whether a member must acknowledge the latest privacy notice first.
type PrivacyChecker interface {
	NeedsPrivacyAck(ctx context.Context, memberID string) (bool, error)
}

// ThreadAccessChecker authorizes access to a shared thread (private threads are ALWAYS enforced
// strictly creator-only inside internal/preview before calling this hook).
type ThreadAccessChecker interface {
	CanAccessSharedThread(ctx context.Context, memberID, projectID, threadID string) (bool, error)
}

// ThreadAccessFunc adapts a function to ThreadAccessChecker.
type ThreadAccessFunc func(ctx context.Context, memberID, projectID, threadID string) (bool, error)

// CanAccessSharedThread invokes f.
func (f ThreadAccessFunc) CanAccessSharedThread(ctx context.Context, memberID, projectID, threadID string) (bool, error) {
	return f(ctx, memberID, projectID, threadID)
}

// BranchStateProvider answers whether a thread's branch is still open or closed/merged.
// When nil (or returning Known=false), Service derives state from SQLite `thread.status` & `pr_record`.
type BranchStateProvider interface {
	BranchState(ctx context.Context, threadID, branch string) (BranchState, error)
}

// BranchStateFunc adapts a function to BranchStateProvider.
type BranchStateFunc func(ctx context.Context, threadID, branch string) (BranchState, error)

// BranchState invokes f.
func (f BranchStateFunc) BranchState(ctx context.Context, threadID, branch string) (BranchState, error) {
	return f(ctx, threadID, branch)
}

// AuditEvent is a non-secret audit entry emitted by preview.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records standalone audit entries.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// TxAuditSink appends hash-chained audit rows inside an existing store.Writer transaction.
type TxAuditSink interface {
	AuditSink
	RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

type auditLogAdapter struct {
	log *audit.Log
}

// NewAuditSink adapts *audit.Log onto TxAuditSink.
func NewAuditSink(log *audit.Log) TxAuditSink {
	if log == nil {
		return nil
	}
	return auditLogAdapter{log: log}
}

func (a auditLogAdapter) Record(ctx context.Context, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

func (a auditLogAdapter) RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

// Config configures preview.Service.
// Retention days come strictly from Caps (`limits.Caps.NonReleaseArtifactDays()`: 7 on disk-normal,
// 3 on disk-small); RetentionDaysOverride may only lower the retention window, never raise it.
type Config struct {
	// Caps is the immutable hub profile & disk-class limits struct. Zero defaults to lean/disk-normal.
	Caps limits.Caps

	// RetentionDaysOverride optionally lowers preview retention below Caps.NonReleaseArtifactDays().
	// Values above the disk-class cap are clamped down to Caps.NonReleaseArtifactDays().
	RetentionDaysOverride int

	// BaseURL optionally prefixes returned preview URLs (e.g. "https://hub.example.ts.net").
	// When empty, URLs are hub-relative "/preview/<thread>/".
	BaseURL string

	// MaxFiles caps the file count per preview bundle (default 4096).
	MaxFiles int

	// MaxTotalBytes caps the total size per preview bundle (default 256 MiB).
	MaxTotalBytes int64
}

func (c Config) normalized() (Config, int) {
	if c.Caps.Name() == "" {
		c.Caps = limits.For(limits.Lean, limits.DiskNormal)
	}
	// Master Plan 12.5 & WP-128: branch open + 7 days on disk-normal, 3 days on disk-small.
	capDays := c.Caps.NonReleaseArtifactDays()
	if capDays <= 0 {
		if c.Caps.DiskClass() == limits.DiskSmall {
			capDays = 3
		} else {
			capDays = 7
		}
	}
	retDays := capDays
	if c.RetentionDaysOverride > 0 && c.RetentionDaysOverride < capDays {
		retDays = c.RetentionDaysOverride
	}
	if c.MaxFiles <= 0 {
		c.MaxFiles = DefaultMaxFiles
	}
	if c.MaxTotalBytes <= 0 {
		c.MaxTotalBytes = DefaultMaxTotalBytes
	}
	return c, retDays
}

// Deps bundles injectable collaborators for preview.Service.
type Deps struct {
	Store       *store.Store // required
	Blobs       *blob.Store  // required
	BuildQueue  BuildSubmitter
	Branches    BranchStateProvider
	AccessCheck ThreadAccessChecker
	Audit       AuditSink
	Now         func() time.Time
	Logger      *slog.Logger
}
