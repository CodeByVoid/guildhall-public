package outbox

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Default per-call timeouts from Master Plan Part 20 C19 Configuration:
// outbox.call_timeout_s = 30 (uploads 3600).
const (
	DefaultCallTimeout   = 30 * time.Second
	DefaultUploadTimeout = 3600 * time.Second
)

// Kind identifies a typed external side-effect family registered with the outbox.
type Kind string

// Built-in v4, v5, and v6 side-effect kinds (Master Plan 11.3, C19; Dev Plan §3.4, §22 WP-109).
const (
	// Feishu (v4 + v6 notice intents)
	KindFeishuMessagePost     Kind = "feishu.message.post"
	KindFeishuCardUpdate      Kind = "feishu.card.update"
	KindFeishuDocCreate       Kind = "feishu.doc.create"
	KindFeishuDocUpdate       Kind = "feishu.doc.update"
	KindFeishuBaseWrite       Kind = "feishu.base.write"
	KindFeishuTaskUpdate      Kind = "feishu.task.update"
	KindFeishuApprovalRequest Kind = "feishu.approval.request"
	KindFeishuCalendarInvite  Kind = "feishu.calendar.invite"
	KindFeishuMailSend        Kind = "feishu.mail.send"

	// Git and GitHub (v4 + v6 archive/backup)
	KindGitPush        Kind = "git.push"
	KindGitOpenPR      Kind = "git.open_pr"
	KindGitCommentPR   Kind = "git.comment_pr"
	KindGitMergePR     Kind = "git.merge_pr"
	KindGitArchivePush Kind = "git.archive_push"
	KindGitBackupPush  Kind = "git.backup_push"

	// Store uploads, notarization, and devinfo registry PRs (v5; WP-109 step 4 + C19)
	KindStoreUploadTestFlight Kind = "store.upload.testflight"
	KindStoreUploadAppStore   Kind = "store.upload.appstore"
	KindStoreUploadPlay       Kind = "store.upload.play"
	KindNotarizeMacOS         Kind = "notarize.macos"
	KindStoreUploadNotarize   Kind = "store.upload.notarize"
	KindStoreUploadMSStore    Kind = "store.upload.msstore"
	KindDevinfoPROpen         Kind = "devinfo.pr_open"

	// Generic external HTTP side effects (automations/webhooks)
	KindHTTPWebhook Kind = "http.webhook"
)

// Executor performs the external side effect for a specific Kind.
type Executor interface {
	Execute(ctx context.Context, req ExecRequest) (ExecResult, error)
}

// ExecutorFunc adapts a function to Executor.
type ExecutorFunc func(ctx context.Context, req ExecRequest) (ExecResult, error)

// Execute calls f(ctx, req).
func (f ExecutorFunc) Execute(ctx context.Context, req ExecRequest) (ExecResult, error) {
	return f(ctx, req)
}

// Checker performs a read-only remote inspection to report whether an Uncertain or Failed side
// effect already happened on the remote system (Master Plan C19 CheckSideEffect).
// Implementations MUST be strictly read-only and MUST NEVER mutate remote state.
type Checker interface {
	Check(ctx context.Context, req ExecRequest) (CheckResult, error)
}

// CheckerFunc adapts a function to Checker.
type CheckerFunc func(ctx context.Context, req ExecRequest) (CheckResult, error)

// Check calls f(ctx, req).
func (f CheckerFunc) Check(ctx context.Context, req ExecRequest) (CheckResult, error) {
	return f(ctx, req)
}

// KindSpec describes the outbox contract for one side-effect Kind.
type KindSpec struct {
	Kind                  Kind
	Description           string
	SupportsRemoteIdemKey bool          // propagates deterministic IdempotencyKey to Executor
	RetryOn5xxWithIdemKey bool          // C19: allows automatic retry on HTTP 5xx when API supports idem key (e.g. Feishu uuid)
	AllowsNoticeNonBlock  bool          // C19 [V6]: allows notice=1 non-blocking behavior
	RequiresLockCheck     bool          // verifies attached branch/repo/devinfo fencing token before remote call
	IsUpload              bool          // Dev Plan §0.2 item 21: store upload / notarization intent
	DefaultTimeout        time.Duration // <= 0 defaults to DefaultCallTimeout (30s)
	Executor              Executor      // optional until owning module binds its handler
	Checker               Checker       // optional read-only remote verification hook
}

// EffectiveTimeout returns the per-call timeout for this kind.
func (s KindSpec) EffectiveTimeout(fallback time.Duration) time.Duration {
	if s.DefaultTimeout > 0 {
		return s.DefaultTimeout
	}
	if fallback > 0 {
		return fallback
	}
	return DefaultCallTimeout
}

// Registry is a concurrency-safe typed registry of outbox side-effect kinds, executors, and checkers.
type Registry struct {
	mu    sync.RWMutex
	kinds map[Kind]KindSpec
}

// NewRegistry returns an empty Registry. Use DefaultRegistry for all built-in v4/v5/v6 kinds.
func NewRegistry() *Registry {
	return &Registry{
		kinds: make(map[Kind]KindSpec),
	}
}

// DefaultRegistry returns a Registry pre-populated with every built-in v4, v5, and v6 side-effect kind.
func DefaultRegistry() *Registry {
	r := NewRegistry()
	builtins := []KindSpec{
		// Feishu (v4 + v6 notice intents)
		{
			Kind:                  KindFeishuMessagePost,
			Description:           "Post a Feishu message or card (supports uuid idempotency and V6 notice=1 non-blocking)",
			SupportsRemoteIdemKey: true,
			RetryOn5xxWithIdemKey: true,
			AllowsNoticeNonBlock:  true,
			DefaultTimeout:        DefaultCallTimeout,
		},
		{
			Kind:                  KindFeishuCardUpdate,
			Description:           "Update an existing Feishu interactive card in place (supports V6 notice=1 non-blocking)",
			SupportsRemoteIdemKey: true,
			RetryOn5xxWithIdemKey: true,
			AllowsNoticeNonBlock:  true,
			DefaultTimeout:        DefaultCallTimeout,
		},
		{
			Kind:                  KindFeishuDocCreate,
			Description:           "Create a Feishu cloud document",
			SupportsRemoteIdemKey: true,
			DefaultTimeout:        DefaultCallTimeout,
		},
		{
			Kind:                  KindFeishuDocUpdate,
			Description:           "Update a Feishu cloud document",
			SupportsRemoteIdemKey: true,
			DefaultTimeout:        DefaultCallTimeout,
		},
		{
			Kind:                  KindFeishuBaseWrite,
			Description:           "Write records to a Feishu Base table",
			SupportsRemoteIdemKey: true,
			DefaultTimeout:        DefaultCallTimeout,
		},
		{
			Kind:                  KindFeishuTaskUpdate,
			Description:           "Create or update a Feishu task",
			SupportsRemoteIdemKey: true,
			DefaultTimeout:        DefaultCallTimeout,
		},
		{
			Kind:                  KindFeishuApprovalRequest,
			Description:           "Submit a red-line approval instance in Feishu",
			SupportsRemoteIdemKey: true,
			DefaultTimeout:        DefaultCallTimeout,
		},
		{
			Kind:                  KindFeishuCalendarInvite,
			Description:           "Create or send a Feishu calendar invite",
			SupportsRemoteIdemKey: true,
			DefaultTimeout:        DefaultCallTimeout,
		},
		{
			Kind:                  KindFeishuMailSend,
			Description:           "Send an external email message",
			SupportsRemoteIdemKey: true,
			DefaultTimeout:        DefaultCallTimeout,
		},

		// Git and GitHub (v4 + v6 archive/backup)
		{
			Kind:              KindGitPush,
			Description:       "Push commits to a remote Git repository",
			RequiresLockCheck: true,
			DefaultTimeout:    DefaultCallTimeout,
		},
		{
			Kind:                  KindGitOpenPR,
			Description:           "Open a GitHub pull request (deduplicated by head branch)",
			SupportsRemoteIdemKey: true,
			DefaultTimeout:        DefaultCallTimeout,
		},
		{
			Kind:                  KindGitCommentPR,
			Description:           "Post a comment on a GitHub pull request",
			SupportsRemoteIdemKey: true,
			DefaultTimeout:        DefaultCallTimeout,
		},
		{
			Kind:                  KindGitMergePR,
			Description:           "Merge a GitHub pull request",
			SupportsRemoteIdemKey: true,
			RequiresLockCheck:     true,
			DefaultTimeout:        DefaultCallTimeout,
		},
		{
			Kind:              KindGitArchivePush,
			Description:       "Push stage archive commits to the configured Git archive remote (R40)",
			RequiresLockCheck: true,
			DefaultTimeout:    DefaultCallTimeout,
		},
		{
			Kind:           KindGitBackupPush,
			Description:    "Push unpushed thread branches to refs/guildhall/backup/*",
			DefaultTimeout: DefaultCallTimeout,
		},

		// v5 store uploads, notarization, and devinfo registry PRs (WP-109 step 4, C19, §0.2 item 21)
		{
			Kind:                  KindStoreUploadTestFlight,
			Description:           "Upload signed Apple build to TestFlight (natural build-number idempotency; never auto-replayed)",
			SupportsRemoteIdemKey: true,
			IsUpload:              true,
			DefaultTimeout:        DefaultUploadTimeout,
		},
		{
			Kind:                  KindStoreUploadAppStore,
			Description:           "Upload signed Apple build to App Store Connect (natural build-number idempotency; never auto-replayed)",
			SupportsRemoteIdemKey: true,
			IsUpload:              true,
			DefaultTimeout:        DefaultUploadTimeout,
		},
		{
			Kind:                  KindStoreUploadPlay,
			Description:           "Upload signed Android bundle to Google Play (natural versionCode idempotency; never auto-replayed)",
			SupportsRemoteIdemKey: true,
			IsUpload:              true,
			DefaultTimeout:        DefaultUploadTimeout,
		},
		{
			Kind:                  KindNotarizeMacOS,
			Description:           "Submit macOS artifact to Apple Notary Service and staple ticket (never auto-replayed)",
			SupportsRemoteIdemKey: true,
			IsUpload:              true,
			DefaultTimeout:        DefaultUploadTimeout,
		},
		{
			Kind:                  KindStoreUploadNotarize,
			Description:           "Alias for macOS notarization upload intent (C19)",
			SupportsRemoteIdemKey: true,
			IsUpload:              true,
			DefaultTimeout:        DefaultUploadTimeout,
		},
		{
			Kind:                  KindStoreUploadMSStore,
			Description:           "Upload signed Windows MSIX package to Microsoft Store (later phase)",
			SupportsRemoteIdemKey: true,
			IsUpload:              true,
			DefaultTimeout:        DefaultUploadTimeout,
		},
		{
			Kind:                  KindDevinfoPROpen,
			Description:           "Open a registry proposal PR on guild-devinfo using guildhall-devinfo app token (R10)",
			SupportsRemoteIdemKey: true,
			RequiresLockCheck:     true,
			DefaultTimeout:        DefaultCallTimeout,
		},

		// Generic external HTTP webhook
		{
			Kind:                  KindHTTPWebhook,
			Description:           "Perform an external HTTP webhook mutation",
			SupportsRemoteIdemKey: true,
			DefaultTimeout:        DefaultCallTimeout,
		},
	}
	for _, spec := range builtins {
		r.kinds[spec.Kind] = spec
	}
	return r
}

// Register registers or replaces a KindSpec in the registry.
func (r *Registry) Register(spec KindSpec) error {
	if spec.Kind == "" {
		return fmt.Errorf("%w: kind must not be empty", ErrInvalidRequest)
	}
	if spec.DefaultTimeout <= 0 {
		spec.DefaultTimeout = DefaultCallTimeout
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.kinds[spec.Kind] = spec
	return nil
}

// RegisterExecutor attaches an Executor to an already-registered Kind.
func (r *Registry) RegisterExecutor(kind Kind, exec Executor) error {
	if exec == nil {
		return fmt.Errorf("%w: executor must not be nil", ErrInvalidRequest)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	spec, ok := r.kinds[kind]
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnknownKind, kind)
	}
	spec.Executor = exec
	r.kinds[kind] = spec
	return nil
}

// RegisterChecker attaches a read-only Checker to an already-registered Kind.
func (r *Registry) RegisterChecker(kind Kind, checker Checker) error {
	if checker == nil {
		return fmt.Errorf("%w: checker must not be nil", ErrInvalidRequest)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	spec, ok := r.kinds[kind]
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnknownKind, kind)
	}
	spec.Checker = checker
	r.kinds[kind] = spec
	return nil
}

// Lookup returns the KindSpec for kind.
func (r *Registry) Lookup(kind Kind) (KindSpec, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	spec, ok := r.kinds[kind]
	return spec, ok
}

// Kinds returns all registered kinds in sorted order.
func (r *Registry) Kinds() []Kind {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Kind, 0, len(r.kinds))
	for k := range r.kinds {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
