package mcp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	connect "connectrpc.com/connect/v2"
	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

// Clock abstracts time for deterministic rate limiting and polling tests.
type Clock interface {
	Now() time.Time
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// TokenVerifier validates a raw 32-byte per-turn MCP bearer token and resolves its server-side
// binding. `*turns.TokenStore` satisfies this interface directly.
type TokenVerifier interface {
	VerifyTurnToken(ctx context.Context, rawToken string) (turns.TurnTokenBinding, error)
}

// TokenRevoker is optionally implemented by TokenVerifier (`*turns.TokenStore` satisfies it) so
// kill-switch enforcement can immediately revoke active automation tokens in scope.
type TokenRevoker interface {
	Revoke(turnID, reason string) bool
	ActiveCount() int
}

// PolicyChecker evaluates Guild Hall authorization and red-line policy across actor sets
// (initiator + co-senders). `*policy.Engine` satisfies this interface directly.
type PolicyChecker interface {
	Evaluate(ctx context.Context, req policy.Request) policy.Decision
	ClassifyRedLine(text string, opts ...policy.ClassifyOption) policy.RedLineResult
}

// AuditSink persists redacted hash-chained audit records (`mcp.call`, `mcp.token_refused`,
// `devinfo.pr_opened`, `build.submitted`).
type AuditSink interface {
	Append(ctx context.Context, e audit.Entry) error
}

type auditLogAdapter struct{ log *audit.Log }

// AuditLogAdapter wraps *audit.Log as an mcp.AuditSink.
func AuditLogAdapter(l *audit.Log) AuditSink {
	if l == nil {
		return nil
	}
	return auditLogAdapter{log: l}
}

func (a auditLogAdapter) Append(ctx context.Context, e audit.Entry) error {
	_, err := a.log.Append(ctx, e)
	return err
}

// OutboxPort plans durable side-effect intents and reads their status.
type OutboxPort interface {
	Plan(ctx context.Context, req outbox.PlanRequest) (outbox.SideEffect, error)
	Get(ctx context.Context, id string) (outbox.SideEffect, error)
}

type outboxEngineAdapter struct {
	st  *store.Store
	eng *outbox.Engine
}

// OutboxEngineAdapter wraps *store.Store and *outbox.Engine as an OutboxPort.
func OutboxEngineAdapter(st *store.Store, eng *outbox.Engine) OutboxPort {
	if st == nil || eng == nil {
		return nil
	}
	return &outboxEngineAdapter{st: st, eng: eng}
}

func (a *outboxEngineAdapter) Plan(ctx context.Context, req outbox.PlanRequest) (outbox.SideEffect, error) {
	var se outbox.SideEffect
	err := a.st.Tx(ctx, func(w *store.Writer) error {
		var perr error
		se, perr = a.eng.Plan(ctx, w, req)
		return perr
	})
	return se, err
}

func (a *outboxEngineAdapter) Get(ctx context.Context, id string) (outbox.SideEffect, error) {
	return a.eng.Get(ctx, id)
}

// BlobPort persists oversized tool results (> 256 KiB, Master Plan C6) as content-addressed blobs.
type BlobPort interface {
	PutResult(ctx context.Context, raw []byte) (sha256Hex string, size int64, err error)
}

type blobStoreAdapter struct{ store *blob.Store }

// BlobStoreAdapter wraps *blob.Store as a BlobPort.
func BlobStoreAdapter(bs *blob.Store) BlobPort {
	if bs == nil {
		return nil
	}
	return blobStoreAdapter{store: bs}
}

func (a blobStoreAdapter) PutResult(ctx context.Context, raw []byte) (string, int64, error) {
	meta, err := a.store.Put(ctx, bytes.NewReader(raw), blob.PutOptions{Class: blob.ClassSnapshot})
	if err != nil {
		return "", 0, err
	}
	return meta.SHA256, meta.Size, nil
}

// FeishuTokenBroker hands out short-lived Feishu user access tokens on behalf of the turn initiator
// (Master Plan C6, C8). `*tokens.Broker` satisfies this interface directly.
type FeishuTokenBroker interface {
	GetFeishuUserToken(ctx context.Context, memberID string) (tokens.FeishuHandout, error)
}

// FeishuBaseQueryInput configures a `feishu.base.query` read call.
type FeishuBaseQueryInput struct {
	AppToken string
	TableID  string
	ViewID   string
	Filter   string
	Limit    int
}

// FeishuDriveSearchInput configures a `feishu.drive.search` read call.
type FeishuDriveSearchInput struct {
	Query       string
	FolderToken string
	Limit       int
}

// FeishuCalendarReadInput configures a `feishu.calendar.read` read call.
type FeishuCalendarReadInput struct {
	CalendarID string
	StartTime  string
	EndTime    string
	Limit      int
}

// FeishuTasksReadInput configures a `feishu.tasks.read` read call.
type FeishuTasksReadInput struct {
	TasklistID string
	Completed  *bool
	Limit      int
}

// FeishuChatReadInput configures `feishu.chat.read` / `feishu.messages.read`.
type FeishuChatReadInput struct {
	ChatID    string
	ThreadID  string
	StartTime string
	EndTime   string
	Limit     int
}

// FeishuReader performs read-only Feishu Open Platform operations using the initiator's short-lived
// Feishu token handout. Implementations MUST NEVER log or echo the token.
type FeishuReader interface {
	QueryBase(ctx context.Context, tok tokens.FeishuHandout, in FeishuBaseQueryInput) (any, error)
	ReadDoc(ctx context.Context, tok tokens.FeishuHandout, docID string) (any, error)
	SearchDrive(ctx context.Context, tok tokens.FeishuHandout, in FeishuDriveSearchInput) (any, error)
	ReadCalendar(ctx context.Context, tok tokens.FeishuHandout, in FeishuCalendarReadInput) (any, error)
	ReadTasks(ctx context.Context, tok tokens.FeishuHandout, in FeishuTasksReadInput) (any, error)
	ReadChat(ctx context.Context, tok tokens.FeishuHandout, in FeishuChatReadInput) (any, error)
	ReadMessages(ctx context.Context, tok tokens.FeishuHandout, in FeishuChatReadInput) (any, error)
}

// ProjectScopeChecker validates whether a Feishu chat ID belongs to a Guild Hall project scope
// (Master Plan C6: `feishu.message.post` requires chat in project scope).
type ProjectScopeChecker interface {
	ChatInProjectScope(ctx context.Context, projectID, chatID string) (bool, error)
}

// ThreadMeta carries thread metadata for private-thread isolation and scoping checks.
type ThreadMeta struct {
	ThreadID   string
	ProjectID  string
	Visibility string // "shared" | "private"
	CreatorID  string
	Status     string
	Branch     string
}

// ThreadInfoResolver loads thread metadata for policy checks (private thread creator-only, D2).
type ThreadInfoResolver interface {
	GetThreadMeta(ctx context.Context, threadID string) (ThreadMeta, bool, error)
}

// WorkOrderInput supplies validated input to `guildhall.create_work_order`.
type WorkOrderInput struct {
	TurnID      string
	ThreadID    string
	ProjectID   string
	InitiatorID string
	Title       string
	YAML        string
}

// WorkOrderRecord summarizes a created or queried Work Order.
type WorkOrderRecord struct {
	ID        string `json:"work_order_id"`
	TurnID    string `json:"turn_id,omitempty"`
	KanbanRef string `json:"kanban_ref,omitempty"`
	State     string `json:"state"`
	YAML      string `json:"yaml,omitempty"`
}

// DecisionInput supplies input to `guildhall.pin_decision`.
type DecisionInput struct {
	ThreadID   string
	MessageID  string
	MessageSeq int64
	What       string
	Why        string
	Who        string
}

// DecisionRecord is a pinned decision returned by `guildhall.pin_decision`.
type DecisionRecord struct {
	ID        string `json:"decision_id"`
	ThreadID  string `json:"thread_id"`
	MessageID string `json:"message_id,omitempty"`
	What      string `json:"what"`
	Why       string `json:"why"`
	At        int64  `json:"at"`
}

// ThreadStatusView summarizes a thread for `guildhall.thread.status` (never exposing sender secrets).
type ThreadStatusView struct {
	ThreadID         string            `json:"thread_id"`
	ProjectID        string            `json:"project_id,omitempty"`
	Title            string            `json:"title,omitempty"`
	Visibility       string            `json:"visibility"`
	Status           string            `json:"status"`
	Branch           string            `json:"branch,omitempty"`
	LastSeq          int64             `json:"last_seq"`
	ActiveTurnID     string            `json:"active_turn_id,omitempty"`
	ActiveTurnState  string            `json:"active_turn_state,omitempty"`
	RecentDecisions  []DecisionRecord  `json:"recent_decisions,omitempty"`
	OpenWorkOrders   []WorkOrderRecord `json:"open_work_orders,omitempty"`
	ExclusiveWinHeld bool              `json:"exclusive_window_held,omitempty"`
}

// GuildHallPort handles internal Guild Hall thread/work-order/decision operations.
type GuildHallPort interface {
	CreateWorkOrder(ctx context.Context, in WorkOrderInput) (WorkOrderRecord, error)
	GetWorkOrderStatus(ctx context.Context, workOrderID string) (WorkOrderRecord, error)
	AskQuestion(ctx context.Context, threadID, turnID, text string, options []string) error
	PinDecision(ctx context.Context, in DecisionInput) (DecisionRecord, error)
	GetThreadStatus(ctx context.Context, threadID string) (ThreadStatusView, error)
	MarkTurnWaitingApproval(ctx context.Context, turnID, threadID, approvalID, category string) error
	IsExclusiveWindowActive(ctx context.Context) bool
}

// BuildQueuePort abstracts build queue operations (`*buildq.Queue` via BuildQueueAdapter).
type BuildQueuePort interface {
	Submit(ctx context.Context, spec buildq.SubmitSpec) (*buildq.Job, error)
	GetJob(ctx context.Context, jobID string) (*buildq.Job, error)
	Cancel(ctx context.Context, jobID, actor, reason, idempotencyKey string) (*buildq.Job, error)
	GetJobLog(ctx context.Context, jobID string, offset, length int64) (data []byte, total int64, complete bool, err error)
	SubscribeJob(ctx context.Context, jobID string, fromOffset int64) (<-chan buildq.JobUpdate, func(), error)
}

// BuildSigningPolicyChecker evaluates v5/v6 signing preconditions before a signed job is queued
// (Master Plan C6 `build.submit`, R23, R44, R45).
type BuildSigningPolicyChecker interface {
	// AppKeyForRepo returns the `devinfo.app` key declared in the repository's `guild.yaml`.
	AppKeyForRepo(ctx context.Context, repoID, branch string) (string, error)
	// IsProtectedOrReleaseRef reports whether ref is a protected branch or release tag.
	IsProtectedOrReleaseRef(ctx context.Context, repoID, ref string) (bool, error)
	// DeveloperAccountConfirmed reports whether platform ("apple"|"google_play") is in status `confirmed`.
	DeveloperAccountConfirmed(ctx context.Context, platform string) (bool, error)
	// PlayInternalEnabled reports whether `distribution.android.play_internal` is on (default false, R23).
	PlayInternalEnabled(ctx context.Context) (bool, error)
	// WindowsSigningProvider returns `signing.windows.provider` ("none"|"self_signed_test"|"local_pfx"|"external", R45).
	WindowsSigningProvider(ctx context.Context) (string, error)
}

// GitStatusResult is returned by `git.status`.
type GitStatusResult struct {
	RepositoryID string   `json:"repository_id,omitempty"`
	Branch       string   `json:"branch"`
	HeadSHA      string   `json:"head_sha,omitempty"`
	Clean        bool     `json:"clean"`
	Staged       []string `json:"staged,omitempty"`
	Modified     []string `json:"modified,omitempty"`
	Untracked    []string `json:"untracked,omitempty"`
	Ahead        int      `json:"ahead,omitempty"`
	Behind       int      `json:"behind,omitempty"`
}

// GitDiffInput configures `git.diff`.
type GitDiffInput struct {
	RepositoryID string
	WorkDir      string
	Branch       string
	Base         string
	StatOnly     bool
	Paths        []string
}

// GitBranchInput configures `git.branch`.
type GitBranchInput struct {
	RepositoryID string
	WorkDir      string
	ThreadBranch string
	Action       string // "info" | "list"
}

// GitPushCheckInput supplies context to verify push preconditions before planning `git.push`.
type GitPushCheckInput struct {
	RepositoryID string
	ThreadID     string
	TurnID       string
	Branch       string
}

// GitPushCheckResult returns verified lock/commit metadata attached to the `git.push` outbox intent.
type GitPushCheckResult struct {
	LockResource string
	FencingToken int64
	CommitSHAs   []string
}

// GitPRCheckResult reports PR ownership and merge preconditions for `git.comment_pr` / `git.merge_pr`.
type GitPRCheckResult struct {
	RepositoryID      string
	PRNumber          int
	BelongsToThread   bool
	HumanRequested    bool
	RequiredChecksOK  bool
	ReviewCheckStatus string
	LockResource      string
	FencingToken      int64
}

// GitPort provides read-only worktree inspection and precondition checks for outbox-backed Git/PR tools.
type GitPort interface {
	Status(ctx context.Context, repoID, workDir, branch string) (GitStatusResult, error)
	Diff(ctx context.Context, in GitDiffInput) (string, error)
	Branch(ctx context.Context, in GitBranchInput) (any, error)
	VerifyPush(ctx context.Context, in GitPushCheckInput) (GitPushCheckResult, error)
	FindOpenPRForBranch(ctx context.Context, repoID, branch string) (prNumber int, prURL string, found bool, err error)
	VerifyPR(ctx context.Context, repoID, threadID, turnID string, prNumber int, forMerge bool) (GitPRCheckResult, error)
}

// BacklogItem represents one versioned backlog item (`backlog_item` + `board_card`).
type BacklogItem struct {
	ID             string         `json:"id"`
	ProjectID      string         `json:"project_id"`
	Key            string         `json:"key,omitempty"`
	Version        int64          `json:"version"`
	Fields         map[string]any `json:"fields"`
	ColumnKey      string         `json:"column_key,omitempty"`
	SortKey        string         `json:"sort_key,omitempty"`
	FeishuRecordID string         `json:"feishu_record_id,omitempty"`
	FeishuBaseApp  string         `json:"-"` // internal sync metadata
	SyncState      string         `json:"sync_state,omitempty"`
	UpdatedAt      int64          `json:"updated_at"`
}

// BacklogListFilter filters `backlog.list` / `backlog.read`.
type BacklogListFilter struct {
	ProjectID string
	Status    string
	ColumnKey string
	Limit     int
}

// BacklogCreateInput creates a new backlog item.
type BacklogCreateInput struct {
	ProjectID string
	ActorID   string
	Key       string
	Fields    map[string]any
	ColumnKey string
	SortKey   string
}

// BacklogUpdateInput applies a version-checked patch to a backlog item.
type BacklogUpdateInput struct {
	ProjectID       string
	ItemID          string
	ExpectedVersion int64
	Patch           map[string]any
	ActorID         string
}

// BacklogMoveInput moves a backlog item across board columns with optimistic concurrency.
type BacklogMoveInput struct {
	ProjectID       string
	ItemID          string
	ExpectedVersion int64
	ColumnKey       string
	SortKey         string
	ActorID         string
}

// BacklogPort manages versioned backlog & board state.
type BacklogPort interface {
	List(ctx context.Context, filter BacklogListFilter) ([]BacklogItem, error)
	Get(ctx context.Context, projectID, itemID string) (BacklogItem, error)
	Create(ctx context.Context, in BacklogCreateInput) (BacklogItem, error)
	Update(ctx context.Context, in BacklogUpdateInput) (BacklogItem, error)
	Move(ctx context.Context, in BacklogMoveInput) (BacklogItem, error)
}

// DailyLogEntry is one item returned by `daily_log.read`.
type DailyLogEntry struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	Day       string `json:"day"`
	Kind      string `json:"kind"`
	Ref       string `json:"ref,omitempty"`
	Body      string `json:"body"`
}

// RunSummary is one item returned by `runs.read`.
type RunSummary struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	RefID     string `json:"ref_id,omitempty"`
	State     string `json:"state"`
	StartedAt int64  `json:"started_at"`
	EndedAt   *int64 `json:"ended_at,omitempty"`
	Summary   string `json:"summary,omitempty"`
}

// LedgerCountsSummary is returned by `ledger.read_counts`.
// ActiveTimeMinutes is ONLY populated when the caller has explicit `usage.project` permission.
type LedgerCountsSummary struct {
	ProjectID         string `json:"project_id,omitempty"`
	FromMs            int64  `json:"from_ms,omitempty"`
	ToMs              int64  `json:"to_ms,omitempty"`
	TotalPrompts      int64  `json:"total_prompts"`
	TotalTurns        int64  `json:"total_turns"`
	BucketCount       int    `json:"bucket_count"`
	ActiveTimeMinutes *int64 `json:"active_time_minutes,omitempty"`
}

// CatchupUpdateInput updates a thread's catch-up summary (`guildhall.update_catchup`, reporter only).
type CatchupUpdateInput struct {
	ThreadID      string
	ProjectID     string
	Summary       string
	OpenQuestions []string
	NextSteps     []string
	Fields        map[string]any
}

// DraftSubmitInput submits a structured reporter draft (`guildhall.submit_draft`, reporter only).
type DraftSubmitInput struct {
	RunID      string
	ProjectID  string
	ReportKind string
	Scope      string
	Day        string
	Draft      map[string]any
}

// ReporterPort serves reporter read inputs (`daily_log.read`, `board.read`, `runs.read`,
// `ledger.read_counts`) and reporter write-back tools (`guildhall.update_catchup`, `guildhall.submit_draft`).
type ReporterPort interface {
	ReadDailyLog(ctx context.Context, projectID, fromDay, toDay string, limit int) ([]DailyLogEntry, error)
	ReadBoard(ctx context.Context, projectID, column string) ([]BacklogItem, error)
	ReadRuns(ctx context.Context, projectID, kind string, limit int) ([]RunSummary, error)
	ReadLedgerCounts(ctx context.Context, projectID string, fromMs, toMs int64, includeActiveTime bool) (LedgerCountsSummary, error)
	UpdateCatchup(ctx context.Context, in CatchupUpdateInput) (map[string]any, error)
	SubmitDraft(ctx context.Context, in DraftSubmitInput) (map[string]any, error)
}

// DevinfoPort provides read-only access to the pinned `guild-devinfo` registry files and project
// app-key bindings (Master Plan C6, Part 22). It NEVER decrypts secrets.
type DevinfoPort interface {
	// ProjectAllowsAppKey reports whether appKey is referenced by a repository of projectID (`guild.yaml devinfo.app`).
	ProjectAllowsAppKey(ctx context.Context, projectID, appKey string) (bool, error)
	// ReadRegistryFile reads a non-secret registry file at the hub's pinned commit.
	// Returns (contentYAML, pinnedCommitSHA, found, error).
	ReadRegistryFile(ctx context.Context, path string) (content []byte, pinnedCommit string, found bool, err error)
}

// Deps bundles all injectable collaborators for the MCP Server.
type Deps struct {
	Tokens       TokenVerifier
	Policy       PolicyChecker
	Audit        AuditSink
	Outbox       OutboxPort
	Blobs        BlobPort
	Metrics      Metrics
	Clock        Clock
	OutputFilter *feishu.OutputFilter
	FeishuTokens FeishuTokenBroker
	FeishuReader FeishuReader
	ProjectScope ProjectScopeChecker
	ThreadInfo   ThreadInfoResolver
	GuildHall    GuildHallPort
	BuildQueue   BuildQueuePort
	BuildSigning BuildSigningPolicyChecker
	Git          GitPort
	Backlog      BacklogPort
	Reporter     ReporterPort
	Devinfo      DevinfoPort
}

// =========================================================================
// SQLite default store implementations (backed by existing migrations 0001..0003)
// =========================================================================

// SQLiteFallbackStore implements ThreadInfoResolver, GuildHallPort, BacklogPort, and ReporterPort
// directly over Guild Hall's real SQLite schema (`0001_init.sql`).
type SQLiteFallbackStore struct {
	st  *store.Store
	now func() time.Time
}

// NewSQLiteFallbackStore creates a SQLite-backed store for GuildHall, Backlog, Reporter, and ThreadInfo ports.
func NewSQLiteFallbackStore(st *store.Store, now func() time.Time) *SQLiteFallbackStore {
	if now == nil {
		now = time.Now
	}
	return &SQLiteFallbackStore{st: st, now: now}
}

var (
	_ ThreadInfoResolver = (*SQLiteFallbackStore)(nil)
	_ GuildHallPort      = (*SQLiteFallbackStore)(nil)
	_ BacklogPort        = (*SQLiteFallbackStore)(nil)
	_ ReporterPort       = (*SQLiteFallbackStore)(nil)
)

// GetThreadMeta implements ThreadInfoResolver.
func (s *SQLiteFallbackStore) GetThreadMeta(ctx context.Context, threadID string) (ThreadMeta, bool, error) {
	if s == nil || s.st == nil || strings.TrimSpace(threadID) == "" {
		return ThreadMeta{}, false, nil
	}
	var m ThreadMeta
	var proj, branch sql.NullString
	var found bool
	err := s.st.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx,
			`SELECT id, project_id, visibility, creator_id, status, branch FROM thread WHERE id = ?`,
			threadID,
		).Scan(&m.ThreadID, &proj, &m.Visibility, &m.CreatorID, &m.Status, &branch)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		m.ProjectID = proj.String
		m.Branch = branch.String
		found = true
		return nil
	})
	return m, found, err
}

// CreateWorkOrder implements GuildHallPort.
func (s *SQLiteFallbackStore) CreateWorkOrder(ctx context.Context, in WorkOrderInput) (WorkOrderRecord, error) {
	id := "wo_" + ulid.Make().String()
	rec := WorkOrderRecord{
		ID:     id,
		TurnID: in.TurnID,
		State:  "Queued",
		YAML:   in.YAML,
	}
	err := s.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT INTO work_order (id, turn_id, kanban_ref, yaml, state) VALUES (?, ?, ?, ?, ?)`,
			rec.ID, nullEmpty(rec.TurnID), nil, rec.YAML, rec.State,
		)
		return err
	})
	if err != nil {
		return WorkOrderRecord{}, fmt.Errorf("mcp: insert work_order: %w", err)
	}
	return rec, nil
}

// GetWorkOrderStatus implements GuildHallPort.
func (s *SQLiteFallbackStore) GetWorkOrderStatus(ctx context.Context, workOrderID string) (WorkOrderRecord, error) {
	var rec WorkOrderRecord
	var turnID, kanbanRef, yamlBody, state sql.NullString
	err := s.st.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx,
			`SELECT id, turn_id, kanban_ref, yaml, state FROM work_order WHERE id = ?`,
			workOrderID,
		).Scan(&rec.ID, &turnID, &kanbanRef, &yamlBody, &state)
		if errors.Is(err, sql.ErrNoRows) {
			return errNotFound(fmt.Sprintf("work order %q not found", workOrderID))
		}
		return err
	})
	if err != nil {
		return WorkOrderRecord{}, err
	}
	rec.TurnID = turnID.String
	rec.KanbanRef = kanbanRef.String
	rec.YAML = yamlBody.String
	rec.State = state.String
	return rec, nil
}

// AskQuestion implements GuildHallPort by marking the thread status "Needs input".
func (s *SQLiteFallbackStore) AskQuestion(ctx context.Context, threadID, _, _ string, _ []string) error {
	nowMs := s.now().UTC().UnixMilli()
	return s.st.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx,
			`UPDATE thread SET status = 'Needs input', updated_at = ? WHERE id = ?`,
			nowMs, threadID,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return errNotFound(fmt.Sprintf("thread %q not found", threadID))
		}
		return nil
	})
}

// PinDecision implements GuildHallPort.
func (s *SQLiteFallbackStore) PinDecision(ctx context.Context, in DecisionInput) (DecisionRecord, error) {
	nowMs := s.now().UTC().UnixMilli()
	rec := DecisionRecord{
		ID:        "dec_" + ulid.Make().String(),
		ThreadID:  in.ThreadID,
		MessageID: in.MessageID,
		What:      in.What,
		Why:       in.Why,
		At:        nowMs,
	}
	err := s.st.Tx(ctx, func(w *store.Writer) error {
		if rec.MessageID == "" && in.MessageSeq > 0 {
			var mid string
			err := w.QueryRowContext(ctx,
				`SELECT id FROM message WHERE thread_id = ? AND seq = ?`,
				in.ThreadID, in.MessageSeq,
			).Scan(&mid)
			if err == nil {
				rec.MessageID = mid
			}
		}
		_, err := w.ExecContext(ctx,
			`INSERT INTO decision (id, thread_id, message_id, what, why, who, at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			rec.ID, rec.ThreadID, nullEmpty(rec.MessageID), rec.What, rec.Why, nullEmpty(in.Who), rec.At,
		)
		return err
	})
	if err != nil {
		return DecisionRecord{}, fmt.Errorf("mcp: insert decision: %w", err)
	}
	return rec, nil
}

// GetThreadStatus implements GuildHallPort.
func (s *SQLiteFallbackStore) GetThreadStatus(ctx context.Context, threadID string) (ThreadStatusView, error) {
	var view ThreadStatusView
	err := s.st.Read(ctx, func(r *store.Reader) error {
		var proj, title, branch sql.NullString
		err := r.QueryRowContext(ctx,
			`SELECT id, project_id, title, visibility, status, branch, last_seq FROM thread WHERE id = ?`,
			threadID,
		).Scan(&view.ThreadID, &proj, &title, &view.Visibility, &view.Status, &branch, &view.LastSeq)
		if errors.Is(err, sql.ErrNoRows) {
			return errNotFound(fmt.Sprintf("thread %q not found", threadID))
		}
		if err != nil {
			return err
		}
		view.ProjectID = proj.String
		view.Title = title.String
		view.Branch = branch.String

		var turnID, turnState sql.NullString
		if err := r.QueryRowContext(ctx,
			`SELECT id, state FROM turn WHERE thread_id = ? ORDER BY started_at DESC LIMIT 1`,
			threadID,
		).Scan(&turnID, &turnState); err == nil {
			view.ActiveTurnID = turnID.String
			view.ActiveTurnState = turnState.String
		}

		rows, err := r.QueryContext(ctx,
			`SELECT id, thread_id, message_id, what, why, at FROM decision WHERE thread_id = ? ORDER BY at DESC LIMIT 10`,
			threadID,
		)
		if err == nil {
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var d DecisionRecord
				var mid sql.NullString
				if serr := rows.Scan(&d.ID, &d.ThreadID, &mid, &d.What, &d.Why, &d.At); serr == nil {
					d.MessageID = mid.String
					view.RecentDecisions = append(view.RecentDecisions, d)
				}
			}
		}
		return nil
	})
	return view, err
}

// MarkTurnWaitingApproval implements GuildHallPort.
func (s *SQLiteFallbackStore) MarkTurnWaitingApproval(ctx context.Context, turnID, threadID, approvalID, category string) error {
	nowMs := s.now().UTC().UnixMilli()
	return s.st.Tx(ctx, func(w *store.Writer) error {
		if approvalID != "" {
			_, _ = w.ExecContext(ctx,
				`INSERT OR IGNORE INTO approval_ref (id, category, origin_id, state, deadline) VALUES (?, ?, ?, 'Pending', ?)`,
				approvalID, category, turnID, nowMs+int64(24*time.Hour/time.Millisecond),
			)
		}
		if turnID != "" {
			_, _ = w.ExecContext(ctx, `UPDATE turn SET state = 'Waiting' WHERE id = ?`, turnID)
		}
		if threadID != "" {
			_, _ = w.ExecContext(ctx, `UPDATE thread SET status = 'Waiting approval', updated_at = ? WHERE id = ?`, nowMs, threadID)
		}
		return nil
	})
}

// IsExclusiveWindowActive implements GuildHallPort (fallback returns false; wire turns.Scheduler in guildd).
func (s *SQLiteFallbackStore) IsExclusiveWindowActive(context.Context) bool { return false }

// List implements BacklogPort.
func (s *SQLiteFallbackStore) List(ctx context.Context, filter BacklogListFilter) ([]BacklogItem, error) {
	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var out []BacklogItem
	err := s.st.Read(ctx, func(r *store.Reader) error {
		q := `SELECT b.id, b.project_id, b.key, b.version, b.fields, b.feishu_record_id, b.sync_state, b.updated_at,
		             bc.column_key, bc.sort_key
		      FROM backlog_item b
		      LEFT JOIN board_card bc ON bc.backlog_item_id = b.id
		      WHERE 1=1`
		var args []any
		if filter.ProjectID != "" {
			q += ` AND b.project_id = ?`
			args = append(args, filter.ProjectID)
		}
		if filter.ColumnKey != "" {
			q += ` AND bc.column_key = ?`
			args = append(args, filter.ColumnKey)
		}
		q += ` ORDER BY b.updated_at DESC LIMIT ?`
		args = append(args, limit)
		rows, err := r.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			item, err := scanBacklogItem(rows)
			if err != nil {
				return err
			}
			if filter.Status != "" {
				if st, _ := item.Fields["status"].(string); !strings.EqualFold(st, filter.Status) {
					continue
				}
			}
			out = append(out, item)
		}
		return rows.Err()
	})
	return out, err
}

// Get implements BacklogPort.
func (s *SQLiteFallbackStore) Get(ctx context.Context, projectID, itemID string) (BacklogItem, error) {
	var item BacklogItem
	err := s.st.Read(ctx, func(r *store.Reader) error {
		q := `SELECT b.id, b.project_id, b.key, b.version, b.fields, b.feishu_record_id, b.sync_state, b.updated_at,
		             bc.column_key, bc.sort_key
		      FROM backlog_item b
		      LEFT JOIN board_card bc ON bc.backlog_item_id = b.id
		      WHERE b.id = ?`
		args := []any{itemID}
		if projectID != "" {
			q += ` AND b.project_id = ?`
			args = append(args, projectID)
		}
		row := r.QueryRowContext(ctx, q, args...)
		var err error
		item, err = scanBacklogItem(row)
		if errors.Is(err, sql.ErrNoRows) {
			return errNotFound(fmt.Sprintf("backlog item %q not found", itemID))
		}
		return err
	})
	return item, err
}

// Create implements BacklogPort.
func (s *SQLiteFallbackStore) Create(ctx context.Context, in BacklogCreateInput) (BacklogItem, error) {
	nowMs := s.now().UTC().UnixMilli()
	id := "bkl_" + ulid.Make().String()
	fields := in.Fields
	if fields == nil {
		fields = map[string]any{}
	}
	rawFields, err := json.Marshal(fields)
	if err != nil {
		return BacklogItem{}, errInvalidArg("invalid backlog fields JSON")
	}
	col := strings.TrimSpace(in.ColumnKey)
	if col == "" {
		col = "todo"
	}
	item := BacklogItem{
		ID:        id,
		ProjectID: in.ProjectID,
		Key:       in.Key,
		Version:   1,
		Fields:    fields,
		ColumnKey: col,
		SortKey:   in.SortKey,
		SyncState: "pending",
		UpdatedAt: nowMs,
	}
	err = s.st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO backlog_item (id, project_id, key, version, fields, sync_state, updated_by, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			item.ID, item.ProjectID, nullEmpty(item.Key), item.Version, string(rawFields),
			item.SyncState, nullEmpty(in.ActorID), item.UpdatedAt,
		); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO board_card (backlog_item_id, column_key, sort_key, version) VALUES (?, ?, ?, ?)`,
			item.ID, item.ColumnKey, nullEmpty(item.SortKey), item.Version,
		); err != nil {
			return err
		}
		var baseApp sql.NullString
		if qerr := w.QueryRowContext(ctx, `SELECT feishu_base_app FROM project WHERE id = ?`, in.ProjectID).Scan(&baseApp); qerr == nil {
			item.FeishuBaseApp = baseApp.String
		}
		return nil
	})
	return item, err
}

// Update implements BacklogPort with optimistic concurrency (`expected_version`).
func (s *SQLiteFallbackStore) Update(ctx context.Context, in BacklogUpdateInput) (BacklogItem, error) {
	nowMs := s.now().UTC().UnixMilli()
	var updated BacklogItem
	err := s.st.Tx(ctx, func(w *store.Writer) error {
		var proj, key, fieldsJSON, recID, syncState, colKey, sortKey sql.NullString
		var ver, updatedAt int64
		q := `SELECT b.project_id, b.key, b.version, b.fields, b.feishu_record_id, b.sync_state, b.updated_at,
		             bc.column_key, bc.sort_key
		      FROM backlog_item b
		      LEFT JOIN board_card bc ON bc.backlog_item_id = b.id
		      WHERE b.id = ?`
		args := []any{in.ItemID}
		if in.ProjectID != "" {
			q += ` AND b.project_id = ?`
			args = append(args, in.ProjectID)
		}
		err := w.QueryRowContext(ctx, q, args...).Scan(
			&proj, &key, &ver, &fieldsJSON, &recID, &syncState, &updatedAt, &colKey, &sortKey,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return errNotFound(fmt.Sprintf("backlog item %q not found", in.ItemID))
		}
		if err != nil {
			return err
		}
		if ver != in.ExpectedVersion {
			return NewError(connect.CodeAborted, ReasonVersionConflict,
				fmt.Sprintf("version conflict: expected %d, current is %d", in.ExpectedVersion, ver)).
				WithDetails(map[string]any{"current_version": ver})
		}
		merged := map[string]any{}
		if fieldsJSON.String != "" {
			_ = json.Unmarshal([]byte(fieldsJSON.String), &merged)
		}
		for k, v := range in.Patch {
			if v == nil {
				delete(merged, k)
			} else {
				merged[k] = v
			}
		}
		raw, err := json.Marshal(merged)
		if err != nil {
			return errInvalidArg("invalid backlog patch")
		}
		newVer := ver + 1
		if _, err := w.ExecContext(ctx,
			`UPDATE backlog_item SET version = ?, fields = ?, sync_state = 'pending', updated_by = ?, updated_at = ? WHERE id = ?`,
			newVer, string(raw), nullEmpty(in.ActorID), nowMs, in.ItemID,
		); err != nil {
			return err
		}
		updated = BacklogItem{
			ID:             in.ItemID,
			ProjectID:      proj.String,
			Key:            key.String,
			Version:        newVer,
			Fields:         merged,
			ColumnKey:      colKey.String,
			SortKey:        sortKey.String,
			FeishuRecordID: recID.String,
			SyncState:      "pending",
			UpdatedAt:      nowMs,
		}
		var baseApp sql.NullString
		if qerr := w.QueryRowContext(ctx, `SELECT feishu_base_app FROM project WHERE id = ?`, proj.String).Scan(&baseApp); qerr == nil {
			updated.FeishuBaseApp = baseApp.String
		}
		return nil
	})
	return updated, err
}

// Move implements BacklogPort with optimistic concurrency (`expected_version`).
func (s *SQLiteFallbackStore) Move(ctx context.Context, in BacklogMoveInput) (BacklogItem, error) {
	nowMs := s.now().UTC().UnixMilli()
	var updated BacklogItem
	err := s.st.Tx(ctx, func(w *store.Writer) error {
		var proj, key, fieldsJSON, recID sql.NullString
		var ver int64
		q := `SELECT project_id, key, version, fields, feishu_record_id FROM backlog_item WHERE id = ?`
		args := []any{in.ItemID}
		if in.ProjectID != "" {
			q += ` AND project_id = ?`
			args = append(args, in.ProjectID)
		}
		err := w.QueryRowContext(ctx, q, args...).Scan(&proj, &key, &ver, &fieldsJSON, &recID)
		if errors.Is(err, sql.ErrNoRows) {
			return errNotFound(fmt.Sprintf("backlog item %q not found", in.ItemID))
		}
		if err != nil {
			return err
		}
		if ver != in.ExpectedVersion {
			return NewError(connect.CodeAborted, ReasonVersionConflict,
				fmt.Sprintf("version conflict: expected %d, current is %d", in.ExpectedVersion, ver)).
				WithDetails(map[string]any{"current_version": ver})
		}
		newVer := ver + 1
		if _, err := w.ExecContext(ctx,
			`UPDATE backlog_item SET version = ?, sync_state = 'pending', updated_by = ?, updated_at = ? WHERE id = ?`,
			newVer, nullEmpty(in.ActorID), nowMs, in.ItemID,
		); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO board_card (backlog_item_id, column_key, sort_key, version) VALUES (?, ?, ?, ?)
			 ON CONFLICT(backlog_item_id) DO UPDATE SET column_key = excluded.column_key, sort_key = excluded.sort_key, version = excluded.version`,
			in.ItemID, in.ColumnKey, nullEmpty(in.SortKey), newVer,
		); err != nil {
			return err
		}
		fields := map[string]any{}
		if fieldsJSON.String != "" {
			_ = json.Unmarshal([]byte(fieldsJSON.String), &fields)
		}
		updated = BacklogItem{
			ID:             in.ItemID,
			ProjectID:      proj.String,
			Key:            key.String,
			Version:        newVer,
			Fields:         fields,
			ColumnKey:      in.ColumnKey,
			SortKey:        in.SortKey,
			FeishuRecordID: recID.String,
			SyncState:      "pending",
			UpdatedAt:      nowMs,
		}
		var baseApp sql.NullString
		if qerr := w.QueryRowContext(ctx, `SELECT feishu_base_app FROM project WHERE id = ?`, proj.String).Scan(&baseApp); qerr == nil {
			updated.FeishuBaseApp = baseApp.String
		}
		return nil
	})
	return updated, err
}

// ReadDailyLog implements ReporterPort.
func (s *SQLiteFallbackStore) ReadDailyLog(ctx context.Context, projectID, fromDay, toDay string, limit int) ([]DailyLogEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	var out []DailyLogEntry
	err := s.st.Read(ctx, func(r *store.Reader) error {
		q := `SELECT id, project_id, day, kind, ref, body FROM daily_log_entry WHERE 1=1`
		var args []any
		if projectID != "" {
			q += ` AND project_id = ?`
			args = append(args, projectID)
		}
		if fromDay != "" {
			q += ` AND day >= ?`
			args = append(args, fromDay)
		}
		if toDay != "" {
			q += ` AND day <= ?`
			args = append(args, toDay)
		}
		q += ` ORDER BY day DESC, id DESC LIMIT ?`
		args = append(args, limit)
		rows, err := r.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var e DailyLogEntry
			var proj, day, kind, ref, body sql.NullString
			if err := rows.Scan(&e.ID, &proj, &day, &kind, &ref, &body); err != nil {
				return err
			}
			e.ProjectID = proj.String
			e.Day = day.String
			e.Kind = kind.String
			e.Ref = ref.String
			e.Body = body.String
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

// ReadBoard implements ReporterPort.
func (s *SQLiteFallbackStore) ReadBoard(ctx context.Context, projectID, column string) ([]BacklogItem, error) {
	return s.List(ctx, BacklogListFilter{ProjectID: projectID, ColumnKey: column, Limit: 200})
}

// ReadRuns implements ReporterPort.
func (s *SQLiteFallbackStore) ReadRuns(ctx context.Context, projectID, kind string, limit int) ([]RunSummary, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var out []RunSummary
	err := s.st.Read(ctx, func(r *store.Reader) error {
		q := `SELECT id, kind, ref_id, state, started_at, ended_at, summary FROM run WHERE 1=1`
		var args []any
		if kind != "" {
			q += ` AND kind = ?`
			args = append(args, kind)
		}
		if projectID != "" {
			q += ` AND (ref_id = ? OR ref_id LIKE ?)`
			args = append(args, projectID, projectID+":%")
		}
		q += ` ORDER BY started_at DESC LIMIT ?`
		args = append(args, limit)
		rows, err := r.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var rs RunSummary
			var rKind, refID, state, summary sql.NullString
			var startedAt, endedAt sql.NullInt64
			if err := rows.Scan(&rs.ID, &rKind, &refID, &state, &startedAt, &endedAt, &summary); err != nil {
				return err
			}
			rs.Kind = rKind.String
			rs.RefID = refID.String
			rs.State = state.String
			rs.StartedAt = startedAt.Int64
			if endedAt.Valid {
				v := endedAt.Int64
				rs.EndedAt = &v
			}
			rs.Summary = summary.String
			out = append(out, rs)
		}
		return rows.Err()
	})
	return out, err
}

// ReadLedgerCounts implements ReporterPort (Master Plan C6: counts only, never per-person active time
// unless the caller explicitly holds usage.project).
func (s *SQLiteFallbackStore) ReadLedgerCounts(ctx context.Context, projectID string, fromMs, toMs int64, includeActiveTime bool) (LedgerCountsSummary, error) {
	out := LedgerCountsSummary{
		ProjectID: projectID,
		FromMs:    fromMs,
		ToMs:      toMs,
	}
	err := s.st.Read(ctx, func(r *store.Reader) error {
		q := `SELECT COALESCE(SUM(lb.prompts), 0), COALESCE(SUM(lb.turns), 0), COUNT(*), COALESCE(SUM(lb.active), 0)
		      FROM ledger_bucket lb`
		var args []any
		if projectID != "" {
			q += ` INNER JOIN project_member pm ON pm.member_id = lb.member_id AND pm.project_id = ?`
			args = append(args, projectID)
		}
		q += ` WHERE 1=1`
		if fromMs > 0 {
			q += ` AND lb.bucket_start >= ?`
			args = append(args, fromMs)
		}
		if toMs > 0 {
			q += ` AND lb.bucket_start <= ?`
			args = append(args, toMs)
		}
		var activeSum int64
		if err := r.QueryRowContext(ctx, q, args...).Scan(
			&out.TotalPrompts, &out.TotalTurns, &out.BucketCount, &activeSum,
		); err != nil {
			return err
		}
		if includeActiveTime {
			out.ActiveTimeMinutes = &activeSum
		}
		return nil
	})
	return out, err
}

// UpdateCatchup implements ReporterPort.
func (s *SQLiteFallbackStore) UpdateCatchup(ctx context.Context, in CatchupUpdateInput) (map[string]any, error) {
	nowMs := s.now().UTC().UnixMilli()
	cardID := "cat_" + ulid.Make().String()
	err := s.st.Tx(ctx, func(w *store.Writer) error {
		if in.ThreadID != "" {
			res, err := w.ExecContext(ctx,
				`UPDATE thread SET catch_up_card_id = ?, updated_at = ? WHERE id = ? AND visibility = 'shared'`,
				cardID, nowMs, in.ThreadID,
			)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			if n == 0 {
				return errNotFound(fmt.Sprintf("shared thread %q not found", in.ThreadID))
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"catch_up_card_id": cardID,
		"thread_id":        in.ThreadID,
		"updated_at":       nowMs,
	}, nil
}

// SubmitDraft implements ReporterPort.
func (s *SQLiteFallbackStore) SubmitDraft(ctx context.Context, in DraftSubmitInput) (map[string]any, error) {
	id := "rpt_" + ulid.Make().String()
	raw, err := json.Marshal(in.Draft)
	if err != nil {
		return nil, errInvalidArg("invalid report draft JSON")
	}
	day := in.Day
	if day == "" {
		day = s.now().UTC().Format("2006-01-02")
	}
	scope := in.Scope
	if scope == "" {
		scope = in.ProjectID
	}
	err = s.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT INTO report (id, kind, scope, day, state, body, run_id) VALUES (?, ?, ?, ?, 'Draft', ?, ?)`,
			id, in.ReportKind, nullEmpty(scope), day, string(raw), nullEmpty(in.RunID),
		)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("mcp: insert report draft: %w", err)
	}
	return map[string]any{
		"report_id": id,
		"kind":      in.ReportKind,
		"day":       day,
		"state":     "Draft",
	}, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanBacklogItem(sc rowScanner) (BacklogItem, error) {
	var item BacklogItem
	var proj, key, fieldsJSON, recID, syncState, colKey, sortKey sql.NullString
	var updatedAt sql.NullInt64
	if err := sc.Scan(
		&item.ID, &proj, &key, &item.Version, &fieldsJSON, &recID, &syncState, &updatedAt,
		&colKey, &sortKey,
	); err != nil {
		return BacklogItem{}, err
	}
	item.ProjectID = proj.String
	item.Key = key.String
	item.FeishuRecordID = recID.String
	item.SyncState = syncState.String
	item.UpdatedAt = updatedAt.Int64
	item.ColumnKey = colKey.String
	item.SortKey = sortKey.String
	item.Fields = map[string]any{}
	if fieldsJSON.String != "" {
		_ = json.Unmarshal([]byte(fieldsJSON.String), &item.Fields)
	}
	return item, nil
}

func nullEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}
