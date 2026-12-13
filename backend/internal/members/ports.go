package members

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// AuditEvent is one audit row recorded by members. Secret values never appear in Detail.
type AuditEvent struct {
	Action string
	Actor  string
	Target string
	Detail map[string]any
}

// AuditSink appends an audit record. Use NewAuditLogSink to adapt *audit.Log.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// NewAuditLogSink adapts *audit.Log onto AuditSink.
func NewAuditLogSink(log *audit.Log) AuditSink {
	if log == nil {
		return nopAuditSink{}
	}
	return auditLogSink{log: log}
}

type auditLogSink struct {
	log *audit.Log
}

func (a auditLogSink) Record(ctx context.Context, ev AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   ev.Actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

// FeishuContact is a tenant directory contact returned when searching Feishu users for provisioning.
type FeishuContact struct {
	OpenID         string
	UnionID        string
	Name           string
	EnName         string
	Email          string
	DepartmentID   string
	DepartmentName string
	Locale         string
}

// ContactsSearcher queries Feishu directory contacts by name or email (WP-181 step 2).
type ContactsSearcher interface {
	SearchContacts(ctx context.Context, actorMemberID, query string) ([]FeishuContact, error)
}

// NewFeishuClientContacts adapts *feishu.Client onto ContactsSearcher. It prefers the actor's
// user access token (SearchContactsAsUser) when available and falls back to tenant SearchContacts,
// additionally resolving exact email queries via BatchGetUsersByEmail.
func NewFeishuClientContacts(client *feishu.Client) ContactsSearcher {
	if client == nil {
		return nil
	}
	return feishuClientContacts{client: client}
}

type feishuClientContacts struct {
	client *feishu.Client
}

func (a feishuClientContacts) SearchContacts(ctx context.Context, actorMemberID, query string) ([]FeishuContact, error) {
	q := strings.TrimSpace(query)
	var (
		users []feishu.ContactUser
		err   error
	)
	if actorMemberID != "" {
		users, err = a.client.SearchContactsAsUser(ctx, actorMemberID, q)
	}
	if actorMemberID == "" || err != nil {
		users, err = a.client.SearchContacts(ctx, q)
	}
	if err != nil {
		return nil, newError(ErrFeishuUnreachable, fmt.Sprintf("feishu contact search failed: %v", err), err)
	}

	seen := make(map[string]struct{}, len(users))
	out := make([]FeishuContact, 0, len(users))
	appendUser := func(u feishu.ContactUser) {
		if u.OpenID == "" {
			return
		}
		if _, ok := seen[u.OpenID]; ok {
			return
		}
		seen[u.OpenID] = struct{}{}
		deptID := ""
		if len(u.DepartmentIDs) > 0 {
			deptID = u.DepartmentIDs[0]
		}
		name := strings.TrimSpace(u.Name)
		if name == "" {
			name = strings.TrimSpace(u.EnName)
		}
		out = append(out, FeishuContact{
			OpenID:         u.OpenID,
			UnionID:        u.UnionID,
			Name:           name,
			EnName:         strings.TrimSpace(u.EnName),
			Email:          strings.TrimSpace(u.Email),
			DepartmentID:   deptID,
			DepartmentName: strings.TrimSpace(u.DepartmentName),
		})
	}
	for _, u := range users {
		appendUser(u)
	}
	if strings.Contains(q, "@") {
		if byEmail, berr := a.client.BatchGetUsersByEmail(ctx, []string{q}); berr == nil {
			for _, u := range byEmail {
				appendUser(u)
			}
		}
	}
	return out, nil
}

// NewIdentityHTTPContacts adapts *identity.HTTPFeishuClient onto ContactsSearcher.
func NewIdentityHTTPContacts(client *identity.HTTPFeishuClient) ContactsSearcher {
	if client == nil {
		return nil
	}
	return identityHTTPContacts{client: client}
}

type identityHTTPContacts struct {
	client *identity.HTTPFeishuClient
}

func (a identityHTTPContacts) SearchContacts(ctx context.Context, _ string, query string) ([]FeishuContact, error) {
	q := strings.TrimSpace(query)
	users, err := a.client.SearchUsers(ctx, q)
	if err != nil {
		return nil, newError(ErrFeishuUnreachable, fmt.Sprintf("feishu contact search failed: %v", err), err)
	}
	seen := make(map[string]struct{}, len(users))
	out := make([]FeishuContact, 0, len(users))
	appendUser := func(u identity.FeishuContactSearchResult) {
		if u.OpenID == "" {
			return
		}
		if _, ok := seen[u.OpenID]; ok {
			return
		}
		seen[u.OpenID] = struct{}{}
		out = append(out, FeishuContact{
			OpenID:         u.OpenID,
			UnionID:        u.UnionID,
			Name:           u.Name,
			EnName:         u.EnName,
			Email:          u.Email,
			DepartmentID:   u.DepartmentID,
			DepartmentName: u.DepartmentName,
		})
	}
	for _, u := range users {
		appendUser(u)
	}
	if strings.Contains(q, "@") {
		if byEmail, berr := a.client.BatchGetUsersByEmail(ctx, []string{q}); berr == nil {
			for _, u := range byEmail {
				appendUser(u)
			}
		}
	}
	return out, nil
}

// CardSender delivers Feishu DM interactive cards (invite cards and ownership transfer cards).
type CardSender interface {
	SendCard(ctx context.Context, openID, locale string, card map[string]any, uuid string) (messageID string, err error)
	UpdateCard(ctx context.Context, messageID string, card map[string]any) error
}

// NewFeishuClientCardSender adapts *feishu.Client onto CardSender.
func NewFeishuClientCardSender(client *feishu.Client) CardSender {
	if client == nil {
		return nil
	}
	return feishuClientCardSender{client: client}
}

type feishuClientCardSender struct {
	client *feishu.Client
}

func (s feishuClientCardSender) SendCard(ctx context.Context, openID, _ string, card map[string]any, uuid string) (string, error) {
	fc, err := toFeishuCard(card)
	if err != nil {
		return "", err
	}
	resp, err := s.client.SendCard(ctx, "open_id", openID, fc, uuid)
	if err != nil {
		return "", err
	}
	return resp.MessageID, nil
}

func (s feishuClientCardSender) UpdateCard(ctx context.Context, messageID string, card map[string]any) error {
	fc, err := toFeishuCard(card)
	if err != nil {
		return err
	}
	return s.client.UpdateCard(ctx, messageID, fc)
}

// NewIdentityHTTPCardSender adapts *identity.HTTPFeishuClient onto CardSender.
func NewIdentityHTTPCardSender(client *identity.HTTPFeishuClient) CardSender {
	if client == nil {
		return nil
	}
	return identityHTTPCardSender{client: client}
}

type identityHTTPCardSender struct {
	client *identity.HTTPFeishuClient
}

func (s identityHTTPCardSender) SendCard(ctx context.Context, openID, _ string, card map[string]any, uuid string) (string, error) {
	return s.client.SendInteractiveCard(ctx, "open_id", openID, card, uuid)
}

func (s identityHTTPCardSender) UpdateCard(ctx context.Context, messageID string, card map[string]any) error {
	return s.client.UpdateInteractiveCard(ctx, messageID, card)
}

// OutboxPlanner optionally records durable non-blocking (notice=1) Feishu card intents inside the
// caller's SQLite writer transaction (Master Plan C19, C25).
type OutboxPlanner interface {
	PlanNoticeCard(
		ctx context.Context,
		w *store.Writer,
		originKind, originID, initiatorID, openID, locale string,
		card map[string]any,
		idemKey string,
	) error
}

// NewFeishuOutboxPlanner adapts *outbox.Engine onto OutboxPlanner via feishu.PlanNoticeCardIntent.
func NewFeishuOutboxPlanner(eng *outbox.Engine) OutboxPlanner {
	if eng == nil {
		return nil
	}
	return feishuOutboxPlanner{eng: eng}
}

type feishuOutboxPlanner struct {
	eng *outbox.Engine
}

func (p feishuOutboxPlanner) PlanNoticeCard(
	ctx context.Context,
	w *store.Writer,
	originKind, originID, initiatorID, openID, locale string,
	card map[string]any,
	idemKey string,
) error {
	fc, err := toFeishuCard(card)
	if err != nil {
		return err
	}
	_, err = feishu.PlanNoticeCardIntent(
		ctx,
		p.eng,
		w,
		originKind,
		originID,
		initiatorID,
		openID,
		"",
		feishu.NormalizeLocale(locale),
		fc,
		idemKey,
	)
	return err
}

func toFeishuCard(card map[string]any) (feishu.Card, error) {
	raw, err := json.Marshal(card)
	if err != nil {
		return feishu.Card{}, fmt.Errorf("members: marshal card: %w", err)
	}
	var fc feishu.Card
	if err := json.Unmarshal(raw, &fc); err != nil {
		return feishu.Card{}, fmt.Errorf("members: decode feishu.Card: %w", err)
	}
	return fc, nil
}

// StreamDisconnector closes every live WebSocket of memberID immediately with close code 4003.
// *stream.Hub implements this interface directly.
type StreamDisconnector interface {
	Disconnect(ctx context.Context, memberID string) error
}

// MessageStopper withdraws all queued messages of memberID while keeping them in history.
// *relay.Service implements this interface directly.
type MessageStopper interface {
	WithdrawAllQueued(ctx context.Context, memberID, reason string) (int, error)
}

// TurnStopper stops running turns initiated by memberID at a safe point.
// *turns.Scheduler implements this interface directly.
type TurnStopper interface {
	StopAllFor(ctx context.Context, memberID, reason string) (int, error)
}

// JobCanceller cancels queued build jobs initiated by memberID (keeping them in history).
type JobCanceller interface {
	CancelJobsOf(ctx context.Context, memberID, reason string) (int, error)
}

// HandoverStartInput carries the deactivation context handed to WP-183's handover engine.
type HandoverStartInput struct {
	MemberID        string
	Reason          string // "deactivation" | "role_removed" | "manual"
	StartedBy       string
	RevokedGrants   []identity.RoleGrant
	RevokedProjects []string
}

// HandoverStarter creates a handover record (and in WP-183, its checklist items) inside the
// deactivation writer transaction so the handover exists atomically with account lock.
// When unset, members.Service inserts the `handover` row directly and emits `handover.started`.
type HandoverStarter interface {
	StartHandoverTx(ctx context.Context, w *store.Writer, in HandoverStartInput) (handoverID string, err error)
}

type nopAuditSink struct{}

func (nopAuditSink) Record(context.Context, AuditEvent) error { return nil }

type nopStreamDisconnector struct{}

func (nopStreamDisconnector) Disconnect(context.Context, string) error { return nil }

type nopMessageStopper struct{}

func (nopMessageStopper) WithdrawAllQueued(context.Context, string, string) (int, error) {
	return 0, nil
}

type nopTurnStopper struct{}

func (nopTurnStopper) StopAllFor(context.Context, string, string) (int, error) { return 0, nil }

type nopJobCanceller struct{}

func (nopJobCanceller) CancelJobsOf(context.Context, string, string) (int, error) { return 0, nil }
