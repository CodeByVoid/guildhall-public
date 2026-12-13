package flags

import (
	"context"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

// RoleResolver resolves a member's active role names strictly through internal/policy (never SQL role_grant).
type RoleResolver interface {
	MemberRoles(ctx context.Context, memberID string) ([]string, error)
}

type policyRoleResolver struct {
	eng *policy.Engine
}

// NewPolicyRoleResolver adapts *policy.Engine onto RoleResolver.
func NewPolicyRoleResolver(eng *policy.Engine) RoleResolver {
	if eng == nil {
		return nil
	}
	return policyRoleResolver{eng: eng}
}

func (r policyRoleResolver) MemberRoles(ctx context.Context, memberID string) ([]string, error) {
	actor, err := r.eng.LoadActor(ctx, memberID)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(actor.Roles))
	out := make([]string, 0, len(actor.Roles))
	for _, g := range actor.Roles {
		name := string(g.Role)
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out, nil
}

// MemberLister enumerates active member IDs that should receive `flags.changed` diff events on topic `me`.
type MemberLister interface {
	ListActiveMemberIDs(ctx context.Context) ([]string, error)
}

// SQLiteMemberLister queries active member IDs from SQLite table `member`.
type SQLiteMemberLister struct {
	Store *store.Store
}

// ListActiveMemberIDs returns all active member IDs in deterministic order.
func (l SQLiteMemberLister) ListActiveMemberIDs(ctx context.Context) ([]string, error) {
	if l.Store == nil {
		return nil, nil
	}
	var ids []string
	err := l.Store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT id FROM member WHERE status = 'active' ORDER BY id`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	return ids, err
}

// AuditSink records `flag.changed` audit rows.
type AuditSink interface {
	Record(ctx context.Context, actor, action, target string, details map[string]any) error
}

type auditAdapter struct {
	log *audit.Log
}

// NewAuditAdapter adapts *audit.Log onto AuditSink.
func NewAuditAdapter(l *audit.Log) AuditSink {
	if l == nil {
		return nil
	}
	return auditAdapter{log: l}
}

func (a auditAdapter) Record(ctx context.Context, actor, action, target string, details map[string]any) error {
	_, err := a.log.Record(ctx, actor, action, target, details)
	return err
}

// WelcomeDecorator wraps any stream.WelcomeProvider to populate MemberWelcome.FeatureFlags
// on every WebSocket Hello/Welcome handshake (Master Plan Part 23.18, WP-518).
type WelcomeDecorator struct {
	Inner stream.WelcomeProvider
	Flags *Service
}

var _ stream.WelcomeProvider = (*WelcomeDecorator)(nil)

// LoadWelcome loads base welcome metadata and attaches evaluated WelcomeFlags for sess.MemberID.
func (d *WelcomeDecorator) LoadWelcome(ctx context.Context, sess identity.Session) (stream.MemberWelcome, error) {
	var mw stream.MemberWelcome
	if d.Inner != nil {
		var err error
		mw, err = d.Inner.LoadWelcome(ctx, sess)
		if err != nil {
			return stream.MemberWelcome{}, err
		}
	} else {
		mw.Capabilities = stream.DefaultCapabilities()
	}
	if d.Flags != nil && sess.MemberID != "" {
		ff, err := d.Flags.WelcomeFlags(ctx, sess.MemberID)
		if err != nil {
			return stream.MemberWelcome{}, err
		}
		mw.FeatureFlags = ff
	}
	return mw, nil
}
