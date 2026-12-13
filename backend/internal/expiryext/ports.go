package expiryext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// AlertRaiser routes all operational expiry alerts through internal/alerts.Service (WP-182 boundary).
type AlertRaiser interface {
	Raise(ctx context.Context, in alerts.RaiseInput) (alerts.RaiseResult, error)
}

type alertsAdapter struct {
	svc *alerts.Service
}

// NewAlertsAdapter wraps *alerts.Service onto AlertRaiser.
func NewAlertsAdapter(svc *alerts.Service) AlertRaiser {
	if svc == nil {
		return nil
	}
	return alertsAdapter{svc: svc}
}

func (a alertsAdapter) Raise(ctx context.Context, in alerts.RaiseInput) (alerts.RaiseResult, error) {
	return a.svc.Raise(ctx, in)
}

// ExpiriesSource supplies ops-level expiry entries (e.g. from `ops/expiries.yaml` or live probes).
type ExpiriesSource interface {
	LoadOpsExpiries(ctx context.Context) ([]OpsExpiryEntry, error)
}

// YAMLFileSource reads `ops/expiries.yaml` from disk. Missing files return an empty slice.
type YAMLFileSource struct {
	Path string
}

// LoadOpsExpiries parses Path into OpsExpiryEntry rows.
func (s YAMLFileSource) LoadOpsExpiries(_ context.Context) ([]OpsExpiryEntry, error) {
	if strings.TrimSpace(s.Path) == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(s.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("expiryext: read %s: %w", s.Path, err)
	}
	var file OpsExpiriesFile
	if err := yaml.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("expiryext: parse %s: %w", s.Path, err)
	}
	return file.Items, nil
}

// DeveloperMembership holds non-secret expiry metadata read from a confirmed `developer_account` row.
type DeveloperMembership struct {
	ID         string
	Platform   string // "apple" | "google_play"
	AccountKey string
	Status     string
	ExpiresAt  *time.Time
	Owner      string
}

// MembershipReader reads confirmed Apple and Google Play developer memberships.
type MembershipReader interface {
	ListConfirmedMemberships(ctx context.Context) ([]DeveloperMembership, error)
}

// SQLiteMembershipReader reads confirmed `developer_account` rows from SQLite via *store.Store.
type SQLiteMembershipReader struct {
	Store *store.Store
}

// ListConfirmedMemberships returns all confirmed Apple and Google Play developer_account rows
// whose fields_json contains membership_expires or program_renewal.
func (r SQLiteMembershipReader) ListConfirmedMemberships(ctx context.Context) ([]DeveloperMembership, error) {
	if r.Store == nil {
		return nil, nil
	}
	var out []DeveloperMembership
	err := r.Store.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `
			SELECT id, platform, account_key, fields_json, status
			FROM developer_account
			WHERE status = 'confirmed'
			ORDER BY platform, account_key`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				id, plat, acctKey, fieldsJSON, status string
			)
			if err := rows.Scan(&id, &plat, &acctKey, &fieldsJSON, &status); err != nil {
				return err
			}
			var fields map[string]any
			_ = json.Unmarshal([]byte(fieldsJSON), &fields)
			dm := DeveloperMembership{
				ID:         id,
				Platform:   plat,
				AccountKey: acctKey,
				Status:     status,
			}
			if owner, ok := fields["account_holder_name"].(string); ok && owner != "" {
				dm.Owner = owner
			} else if owner, ok := fields["account_owner"].(string); ok && owner != "" {
				dm.Owner = owner
			}
			for _, key := range []string{"membership_expires", "program_renewal", "renewal_date", "key_expires"} {
				if raw, ok := fields[key].(string); ok && strings.TrimSpace(raw) != "" {
					if t, perr := ParseExpiryDate(raw); perr == nil {
						dm.ExpiresAt = &t
						break
					}
				}
			}
			out = append(out, dm)
		}
		return rows.Err()
	})
	return out, err
}

// WindowsProviderState reports the current V6 Windows signing provider and optional cert expiry.
type WindowsProviderState struct {
	Provider  string     // "none" | "self_signed_test" | "local_pfx" | "external"
	ExpiresAt *time.Time // non-nil only for production certs (e.g. local_pfx)
	Path      string
}

// WindowsProviderReader reads the configured Windows signing provider (never querying `hub_setting` directly).
type WindowsProviderReader interface {
	ReadWindowsProvider(ctx context.Context) (WindowsProviderState, error)
}

// SettingsWindowsProviderReader reads `signing.windows.provider` via settings.Get[string] and
// optional signer.WindowsSigner.Expiry.
type SettingsWindowsProviderReader struct {
	Registry *settings.Registry
	Signer   signer.WindowsSigner
}

// ReadWindowsProvider returns the active Windows signing provider and production cert expiry.
func (r SettingsWindowsProviderReader) ReadWindowsProvider(ctx context.Context) (WindowsProviderState, error) {
	prov := signer.WindowsProviderNone
	if r.Registry != nil {
		if v, err := settings.Get[string](ctx, r.Registry, settings.KeyWindowsSigningProvider); err == nil && strings.TrimSpace(v) != "" {
			prov = strings.TrimSpace(v)
		}
	} else if r.Signer != nil && strings.TrimSpace(r.Signer.Kind()) != "" {
		prov = strings.TrimSpace(r.Signer.Kind())
	}
	st := WindowsProviderState{
		Provider: prov,
		Path:     "windows/certs/production.pfx.sops",
	}
	if prov == signer.WindowsProviderNone || prov == signer.WindowsProviderSelfSignedTest {
		return st, nil
	}
	if r.Signer != nil {
		exp, err := r.Signer.Expiry(ctx)
		if err != nil {
			return WindowsProviderState{}, err
		}
		st.ExpiresAt = exp
	}
	return st, nil
}

// ReleaseManagerLister lists active release_manager member IDs via *policy.Engine (never SQL role_grant).
type ReleaseManagerLister interface {
	ListActiveReleaseManagerIDs(ctx context.Context) ([]string, error)
}

type policyReleaseManagerLister struct {
	eng *policy.Engine
}

// NewPolicyReleaseManagerLister wraps *policy.Engine onto ReleaseManagerLister.
func NewPolicyReleaseManagerLister(eng *policy.Engine) ReleaseManagerLister {
	if eng == nil {
		return nil
	}
	return policyReleaseManagerLister{eng: eng}
}

func (l policyReleaseManagerLister) ListActiveReleaseManagerIDs(ctx context.Context) ([]string, error) {
	candidates, err := l.eng.ListEligibleSecondPersonIDs(ctx, policy.TwoPersonSigningMaintenance, "")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, id := range candidates {
		actor, err := l.eng.LoadActor(ctx, id)
		if err != nil || actor.EffectiveStatus() != policy.MemberStatusActive {
			continue
		}
		for _, g := range actor.Roles {
			if g.Role == identity.RoleReleaseManager && g.Scope == identity.ScopeAll {
				out = append(out, id)
				break
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// AuditSink records extended expiry monitor runs.
type AuditSink interface {
	Record(ctx context.Context, actor, action, target string, details map[string]any) error
}

type auditAdapter struct {
	log *audit.Log
}

// NewAuditAdapter wraps *audit.Log onto AuditSink.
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
