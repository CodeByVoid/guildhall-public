package feishu

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultApprovalDeadline is the standard 24-hour approval/sign-off expiry (R6, C3).
	DefaultApprovalDeadline = 24 * time.Hour
	// DefaultApprovalPollInterval is the fallback polling interval for pending approvals.
	DefaultApprovalPollInterval = 30 * time.Second

	defaultRedLineApprovalCode = "guildhall_red_line"
	defaultReleaseApprovalCode = "guildhall_release"
)

// ApprovalKind distinguishes red-line approvals (executive holders in Feishu) from release
// approvals (release_manager holders).
type ApprovalKind string

const (
	ApprovalKindRedLine ApprovalKind = "red_line"
	ApprovalKindRelease ApprovalKind = "release"
)

// ApprovalDecision is the terminal outcome of a Feishu approval instance.
type ApprovalDecision string

const (
	ApprovalDecisionApproved  ApprovalDecision = "approved"
	ApprovalDecisionRejected  ApprovalDecision = "rejected"
	ApprovalDecisionCancelled ApprovalDecision = "cancelled"
	ApprovalDecisionExpired   ApprovalDecision = "expired"
)

// ApprovalConfig configures ApprovalManager.
type ApprovalConfig struct {
	Client              *Client
	Approvers           ApproverDirectory
	Members             MemberResolver
	Handler             ApprovalHandler
	Throttler           *CardThrottler
	DeepLinks           DeepLinkConfig
	Audit               AuditSink
	Logger              *slog.Logger
	Now                 func() time.Time
	RedLineApprovalCode string
	ReleaseApprovalCode string
	OnInstanceCreated   func(ctx context.Context, rec ApprovalRecord) error
}

// SubmitApprovalRequest creates and registers a new Feishu approval instance.
type SubmitApprovalRequest struct {
	ApprovalID      string
	Kind            ApprovalKind // ApprovalKindRedLine ("executive") | ApprovalKindRelease ("release_manager")
	Category        string
	OriginID        string // message_id, turn_id, or build_job id
	ThreadID        string
	JobID           string // waiting release/upload build_job ID (when Kind == ApprovalKindRelease)
	RequesterOpenID string
	RequesterName   string
	ApproverOpenIDs []string // optional explicit list; empty queries ApproverDirectory by role
	Title           string
	Summary         string
	FormJSON        string
	Deadline        time.Time
	CardMessageID   string // optional waiting card updated in place upon resolution
	CardLocale      Locale
	UUID            string // idempotency key
}

// ApprovalRecord tracks one submitted Feishu approval instance and its waiting Guild Hall entity.
type ApprovalRecord struct {
	ApprovalID      string
	InstanceCode    string
	ApprovalURL     string
	Kind            ApprovalKind
	Category        string
	OriginID        string
	ThreadID        string
	JobID           string
	ApproverRole    string // "executive" or "release_manager"
	ApproverOpenIDs []string
	RequesterName   string
	Summary         string
	State           string // pending | approved | rejected | cancelled | expired
	Deadline        time.Time
	CardMessageID   string
	CardLocale      Locale
	CreatedAt       time.Time
	ResolvedAt      time.Time
	ApproverOpenID  string
	ApproverMember  string
	Note            string
}

// ApprovalStatusEvent carries an inbound status transition from Feishu's event stream or poll.
type ApprovalStatusEvent struct {
	ApprovalID     string
	InstanceCode   string
	ApprovalCode   string
	Status         string // APPROVED | REJECTED | CANCELED | DELETED | PENDING
	ApproverOpenID string
	Note           string
	ResolvedAt     time.Time
}

// ApprovalResolution is passed once to ApprovalHandler.OnApprovalResolved when an approval reaches
// a terminal decision so waiting turns or Held release jobs can proceed or cancel.
type ApprovalResolution struct {
	ApprovalID       string
	InstanceCode     string
	Kind             ApprovalKind
	Category         string
	OriginID         string
	ThreadID         string
	JobID            string
	ApproverRole     string
	Decision         ApprovalDecision
	ApproverOpenID   string
	ApproverMemberID string
	Note             string
	ResolvedAt       time.Time
}

type trackedApproval struct {
	rec       ApprovalRecord
	resolving bool
}

// ApprovalManager submits Feishu Approval instances for red-line (`executive`) and release
// (`release_manager`) requests, watches status updates via both push events and polling, and
// notifies the injected ApprovalHandler exactly once upon resolution (WP-110 step 5 & Acc. 3).
type ApprovalManager struct {
	client            *Client
	approvers         ApproverDirectory
	members           MemberResolver
	handler           ApprovalHandler
	throttler         *CardThrottler
	links             DeepLinkConfig
	audit             AuditSink
	logger            *slog.Logger
	now               func() time.Time
	redLineCode       string
	releaseCode       string
	onInstanceCreated func(ctx context.Context, rec ApprovalRecord) error

	mu         sync.Mutex
	byID       map[string]*trackedApproval
	byInstance map[string]*trackedApproval
}

// NewApprovalManager constructs an ApprovalManager.
func NewApprovalManager(cfg ApprovalConfig) *ApprovalManager {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	aud := cfg.Audit
	if aud == nil {
		aud = nopAuditSink{}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	redCode := strings.TrimSpace(cfg.RedLineApprovalCode)
	if redCode == "" {
		redCode = defaultRedLineApprovalCode
	}
	relCode := strings.TrimSpace(cfg.ReleaseApprovalCode)
	if relCode == "" {
		relCode = defaultReleaseApprovalCode
	}
	return &ApprovalManager{
		client:            cfg.Client,
		approvers:         cfg.Approvers,
		members:           cfg.Members,
		handler:           cfg.Handler,
		throttler:         cfg.Throttler,
		links:             cfg.DeepLinks,
		audit:             aud,
		logger:            logger,
		now:               nowFn,
		redLineCode:       redCode,
		releaseCode:       relCode,
		onInstanceCreated: cfg.OnInstanceCreated,
		byID:              make(map[string]*trackedApproval),
		byInstance:        make(map[string]*trackedApproval),
	}
}

// RequiredRoleForKind returns the Guild Hall role authorized to approve kind in Feishu:
//   - ApprovalKindRedLine -> "executive" (Chairman / CTO, §0.2 item 13, R29)
//   - ApprovalKindRelease -> "release_manager" (R6, WP-110 step 5)
func RequiredRoleForKind(kind ApprovalKind) string {
	if kind == ApprovalKindRelease {
		return "release_manager"
	}
	return "executive"
}

// SubmitApproval creates a Feishu Approval instance routed to the appropriate role holders
// (`executive` for red-line, `release_manager` for release) and registers it for status watching.
func (m *ApprovalManager) SubmitApproval(ctx context.Context, req SubmitApprovalRequest) (ApprovalRecord, error) {
	if m.client == nil {
		return ApprovalRecord{}, errInvalidArg("feishu client is required for approvals")
	}
	kind := req.Kind
	if kind == "" {
		if strings.EqualFold(strings.TrimSpace(req.Category), "release") ||
			strings.EqualFold(strings.TrimSpace(req.Category), "upload") {
			kind = ApprovalKindRelease
		} else {
			kind = ApprovalKindRedLine
		}
	}
	role := RequiredRoleForKind(kind)

	approverIDs := append([]string(nil), req.ApproverOpenIDs...)
	if len(approverIDs) == 0 && m.approvers != nil {
		var err error
		approverIDs, err = m.approvers.ListApproverOpenIDs(ctx, role)
		if err != nil {
			return ApprovalRecord{}, fmt.Errorf("feishu: list %s approvers: %w", role, err)
		}
	}
	if len(approverIDs) == 0 {
		return ApprovalRecord{}, fmt.Errorf("%w: role %s", ErrNoApprovers, role)
	}

	approvalCode := m.redLineCode
	if kind == ApprovalKindRelease {
		approvalCode = m.releaseCode
	}
	now := m.now().UTC()
	deadline := req.Deadline
	if deadline.IsZero() {
		deadline = now.Add(DefaultApprovalDeadline)
	}
	approvalID := strings.TrimSpace(req.ApprovalID)
	if approvalID == "" {
		approvalID = fmt.Sprintf("apr_%d", now.UnixNano())
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = fmt.Sprintf("Guild Hall %s approval (%s)", kind, req.Category)
	}
	resp, err := m.client.CreateApprovalInstance(ctx, CreateApprovalInstanceRequest{
		ApprovalCode:    approvalCode,
		RequesterOpenID: req.RequesterOpenID,
		ApproverOpenIDs: approverIDs,
		Category:        req.Category,
		Title:           title,
		Summary:         req.Summary,
		FormJSON:        req.FormJSON,
		UUID:            req.UUID,
	})
	if err != nil {
		return ApprovalRecord{}, err
	}

	rec := ApprovalRecord{
		ApprovalID:      approvalID,
		InstanceCode:    resp.InstanceCode,
		ApprovalURL:     resp.ApprovalURL,
		Kind:            kind,
		Category:        req.Category,
		OriginID:        req.OriginID,
		ThreadID:        req.ThreadID,
		JobID:           req.JobID,
		ApproverRole:    role,
		ApproverOpenIDs: approverIDs,
		RequesterName:   req.RequesterName,
		Summary:         m.client.Filter().FilterText(req.Summary),
		State:           "pending",
		Deadline:        deadline,
		CardMessageID:   req.CardMessageID,
		CardLocale:      NormalizeLocale(string(req.CardLocale)),
		CreatedAt:       now,
	}

	m.TrackApproval(rec)

	if m.onInstanceCreated != nil {
		if herr := m.onInstanceCreated(ctx, rec); herr != nil {
			m.logger.Warn("feishu approval instance persistence hook failed",
				"approval_id", rec.ApprovalID, "instance_code", rec.InstanceCode, "error", herr)
		}
	}

	_ = m.audit.Record(ctx, AuditEvent{
		Actor:  firstNonEmpty(req.RequesterOpenID, "system"),
		Action: "approval.submitted",
		Target: rec.ApprovalID,
		Details: map[string]any{
			"kind":          string(rec.Kind),
			"category":      rec.Category,
			"approver_role": rec.ApproverRole,
			"instance_code": rec.InstanceCode,
			"job_id":        rec.JobID,
			"thread_id":     rec.ThreadID,
		},
	})
	return rec, nil
}

// TrackApproval registers an existing approval record (e.g. hydrated from SQLite `approval_ref`
// after hub restart) so status events and polling resolve it cleanly.
func (m *ApprovalManager) TrackApproval(rec ApprovalRecord) {
	if rec.State == "" {
		rec.State = "pending"
	}
	if rec.ApproverRole == "" {
		rec.ApproverRole = RequiredRoleForKind(rec.Kind)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	tr := &trackedApproval{rec: rec}
	if rec.ApprovalID != "" {
		m.byID[rec.ApprovalID] = tr
	}
	if rec.InstanceCode != "" {
		m.byInstance[rec.InstanceCode] = tr
	}
}

// Get returns the current snapshot of a tracked approval by approval_id or feishu instance_code.
func (m *ApprovalManager) Get(idOrInstance string) (ApprovalRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if tr, ok := m.byID[idOrInstance]; ok {
		return tr.rec, true
	}
	if tr, ok := m.byInstance[idOrInstance]; ok {
		return tr.rec, true
	}
	return ApprovalRecord{}, false
}

// PendingCount returns how many tracked approvals are still in pending state.
func (m *ApprovalManager) PendingCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, tr := range m.byID {
		if tr.rec.State == "pending" {
			n++
		}
	}
	return n
}

// HandleApprovalEvent processes an inbound Feishu `approval_instance` status change event.
func (m *ApprovalManager) HandleApprovalEvent(ctx context.Context, ev ApprovalStatusEvent) error {
	decision, terminal := mapFeishuApprovalStatus(ev.Status)
	if !terminal {
		return nil
	}
	return m.resolve(ctx, ev.ApprovalID, ev.InstanceCode, decision, ev.ApproverOpenID, ev.Note, ev.ResolvedAt)
}

// PollPending checks every pending approval instance against Feishu's Approval v4 GET endpoint
// and resolves any that have reached a terminal status or passed their 24-hour deadline.
func (m *ApprovalManager) PollPending(ctx context.Context) error {
	m.mu.Lock()
	pending := make([]ApprovalRecord, 0, len(m.byID))
	for _, tr := range m.byID {
		if tr.rec.State == "pending" && !tr.resolving {
			pending = append(pending, tr.rec)
		}
	}
	m.mu.Unlock()

	var firstErr error
	now := m.now().UTC()
	for _, rec := range pending {
		if rec.InstanceCode != "" && m.client != nil {
			remote, err := m.client.GetApprovalInstance(ctx, rec.InstanceCode)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if decision, terminal := mapFeishuApprovalStatus(remote.Status); terminal {
				if rerr := m.resolve(ctx, rec.ApprovalID, rec.InstanceCode, decision, remote.ApproverOpenID, remote.Note, remote.UpdatedAt); rerr != nil && firstErr == nil {
					firstErr = rerr
				}
				continue
			}
		}
		if !rec.Deadline.IsZero() && now.After(rec.Deadline) {
			if rerr := m.resolve(ctx, rec.ApprovalID, rec.InstanceCode, ApprovalDecisionExpired, "", "approval deadline expired", now); rerr != nil && firstErr == nil {
				firstErr = rerr
			}
		}
	}
	return firstErr
}

// RunWatcher periodically invokes PollPending until ctx is canceled.
func (m *ApprovalManager) RunWatcher(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		interval = DefaultApprovalPollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := m.PollPending(ctx); err != nil && ctx.Err() == nil {
				m.logger.Warn("feishu approval watcher poll failed", "error", err)
			}
		}
	}
}

func (m *ApprovalManager) resolve(
	ctx context.Context,
	approvalID, instanceCode string,
	decision ApprovalDecision,
	approverOpenID, note string,
	resolvedAt time.Time,
) error {
	m.mu.Lock()
	var tr *trackedApproval
	if instanceCode != "" {
		tr = m.byInstance[instanceCode]
	}
	if tr == nil && approvalID != "" {
		tr = m.byID[approvalID]
	}
	if tr == nil {
		m.mu.Unlock()
		return nil // approval belongs to another app or already forgotten
	}
	if tr.rec.State != "pending" || tr.resolving {
		m.mu.Unlock()
		return nil // already resolved or resolution in flight (idempotent)
	}
	tr.resolving = true
	snap := tr.rec
	m.mu.Unlock()

	if resolvedAt.IsZero() {
		resolvedAt = m.now().UTC()
	}

	approverMemberID := ""
	if approverOpenID != "" && m.members != nil {
		if mem, found, err := m.members.ResolveByFeishuID(ctx, approverOpenID, ""); err == nil && found {
			approverMemberID = mem.MemberID
		}
	}

	res := ApprovalResolution{
		ApprovalID:       snap.ApprovalID,
		InstanceCode:     snap.InstanceCode,
		Kind:             snap.Kind,
		Category:         snap.Category,
		OriginID:         snap.OriginID,
		ThreadID:         snap.ThreadID,
		JobID:            snap.JobID,
		ApproverRole:     snap.ApproverRole,
		Decision:         decision,
		ApproverOpenID:   approverOpenID,
		ApproverMemberID: approverMemberID,
		Note:             note,
		ResolvedAt:       resolvedAt,
	}

	if m.handler != nil {
		if err := m.handler.OnApprovalResolved(ctx, res); err != nil {
			m.mu.Lock()
			tr.resolving = false
			m.mu.Unlock()
			return fmt.Errorf("feishu: OnApprovalResolved(%s): %w", snap.ApprovalID, err)
		}
	}

	m.mu.Lock()
	tr.rec.State = string(decision)
	tr.rec.ResolvedAt = resolvedAt
	tr.rec.ApproverOpenID = approverOpenID
	tr.rec.ApproverMember = approverMemberID
	tr.rec.Note = note
	tr.resolving = false
	updated := tr.rec
	m.mu.Unlock()

	_ = m.audit.Record(ctx, AuditEvent{
		Actor:  fallbackActor(approverMemberID, approverOpenID),
		Action: "approval.resolved",
		Target: updated.ApprovalID,
		Details: map[string]any{
			"client":        "feishu",
			"kind":          string(updated.Kind),
			"category":      updated.Category,
			"decision":      string(decision),
			"instance_code": updated.InstanceCode,
			"job_id":        updated.JobID,
			"thread_id":     updated.ThreadID,
		},
	})

	// Update any linked Feishu approval-waiting card in place (terminal=true so never dropped).
	if m.throttler != nil && updated.CardMessageID != "" {
		card := RenderApprovalWaitingCard(updated.CardLocale, m.links, ApprovalWaitingCardData{
			ApprovalID:        updated.ApprovalID,
			ThreadID:          updated.ThreadID,
			Category:          updated.Category,
			ApproverRole:      updated.ApproverRole,
			RequesterName:     updated.RequesterName,
			Summary:           updated.Summary,
			State:             string(decision),
			Deadline:          updated.Deadline,
			FeishuApprovalURL: updated.ApprovalURL,
		})
		if err := m.throttler.Schedule(ctx, updated.CardMessageID, card, true); err != nil {
			m.logger.Warn("feishu approval card update failed",
				"approval_id", updated.ApprovalID, "message_id", updated.CardMessageID, "error", err)
		}
	}
	return nil
}

func mapFeishuApprovalStatus(status string) (ApprovalDecision, bool) {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "APPROVED":
		return ApprovalDecisionApproved, true
	case "REJECTED":
		return ApprovalDecisionRejected, true
	case "CANCELED", "CANCELLED", "DELETED":
		return ApprovalDecisionCancelled, true
	case "EXPIRED":
		return ApprovalDecisionExpired, true
	default:
		return "", false
	}
}
