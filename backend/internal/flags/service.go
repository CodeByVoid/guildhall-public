package flags

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Deps bundles dependencies for Service.
type Deps struct {
	Store   *store.Store
	Roles   RoleResolver
	Members MemberLister
	Audit   AuditSink
	Now     func() time.Time
}

// Service manages WP-518 feature flags in SQLite (`flags` table), evaluates WelcomeFlags snapshots,
// and emits `flags.changed` events onto affected members' `me:<member_id>` topics.
type Service struct {
	store   *store.Store
	roles   RoleResolver
	members MemberLister
	audit   AuditSink
	now     func() time.Time
}

// New creates a feature flags Service.
func New(deps Deps) (*Service, error) {
	if deps.Store == nil {
		return nil, errors.New("flags: store is required")
	}
	if deps.Members == nil {
		deps.Members = SQLiteMemberLister{Store: deps.Store}
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Service{
		store:   deps.Store,
		roles:   deps.Roles,
		members: deps.Members,
		audit:   deps.Audit,
		now:     nowFn,
	}, nil
}

// EnsureSchema creates the idempotent SQLite `flags` table (WP-518).
func (s *Service) EnsureSchema(ctx context.Context) error {
	return s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			CREATE TABLE IF NOT EXISTS flags (
				key TEXT PRIMARY KEY,
				description TEXT NOT NULL DEFAULT '',
				default_value INTEGER NOT NULL DEFAULT 0,
				rules_json TEXT NOT NULL DEFAULT '{}',
				version INTEGER NOT NULL DEFAULT 1,
				updated_by TEXT NOT NULL DEFAULT '',
				updated_at INTEGER NOT NULL
			)`)
		if err != nil {
			return fmt.Errorf("flags: create flags table: %w", err)
		}
		return nil
	})
}

// ListFlags returns all configured feature flags ordered by key.
func (s *Service) ListFlags(ctx context.Context) ([]Flag, error) {
	var out []Flag
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var lerr error
		out, lerr = queryAllFlags(ctx, r)
		return lerr
	})
	return out, err
}

// WelcomeFlags computes the complete evaluated map[flagKey]bool snapshot for memberID
// (delivered in stream `Welcome.feature_flags` and `MeService.GetFeatureFlags`).
func (s *Service) WelcomeFlags(ctx context.Context, memberID string) (map[string]bool, error) {
	all, err := s.ListFlags(ctx)
	if err != nil {
		return nil, err
	}
	roles := s.resolveRolesBestEffort(ctx, memberID)
	out := make(map[string]bool, len(all))
	for _, f := range all {
		out[f.Key] = f.Evaluate(memberID, roles)
	}
	return out, nil
}

// GetFeatureFlagsProto returns the wire *v1.GetFeatureFlagsResponse for memberID.
func (s *Service) GetFeatureFlagsProto(ctx context.Context, memberID string) (*v1.GetFeatureFlagsResponse, error) {
	m, err := s.WelcomeFlags(ctx, memberID)
	if err != nil {
		return nil, err
	}
	return &v1.GetFeatureFlagsResponse{Flags: m}, nil
}

// SetFlag creates or updates a feature flag in SQLite, audits `flag.changed`, and emits a
// `flags.changed` diff event onto `me:<member_id>` for every active member whose evaluated
// flag set changed.
func (s *Service) SetFlag(ctx context.Context, in SetFlagInput) (UpdateFlagResult, error) {
	key := strings.TrimSpace(in.Key)
	if err := ValidateKey(key); err != nil {
		return UpdateFlagResult{}, err
	}
	if err := in.Rules.Validate(); err != nil {
		return UpdateFlagResult{}, err
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" {
		actor = "admin"
	}

	rulesRaw, err := json.Marshal(in.Rules)
	if err != nil {
		return UpdateFlagResult{}, fmt.Errorf("flags: encode rules: %w", err)
	}

	// Pre-resolve active members and roles outside the writer transaction so policy/read queries
	// never contend with the single SQLite writer goroutine.
	memberIDs, err := s.members.ListActiveMemberIDs(ctx)
	if err != nil {
		return UpdateFlagResult{}, fmt.Errorf("flags: list active members: %w", err)
	}
	rolesByMember := make(map[string][]string, len(memberIDs))
	for _, mid := range memberIDs {
		rolesByMember[mid] = s.resolveRolesBestEffort(ctx, mid)
	}

	nowMs := s.now().UTC().UnixMilli()
	defInt := 0
	if in.DefaultValue {
		defInt = 1
	}

	var (
		oldFlag *Flag
		saved   Flag
		diffs   []MemberDiff
	)

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		beforeFlags, err := queryAllFlags(ctx, w)
		if err != nil {
			return err
		}
		var nextVersion int64 = 1
		for i := range beforeFlags {
			if beforeFlags[i].Key == key {
				cp := beforeFlags[i]
				oldFlag = &cp
				nextVersion = cp.Version + 1
				break
			}
		}

		if _, err := w.ExecContext(ctx, `
			INSERT INTO flags (key, description, default_value, rules_json, version, updated_by, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET
				description = excluded.description,
				default_value = excluded.default_value,
				rules_json = excluded.rules_json,
				version = excluded.version,
				updated_by = excluded.updated_by,
				updated_at = excluded.updated_at`,
			key, in.Description, defInt, string(rulesRaw), nextVersion, actor, nowMs); err != nil {
			return fmt.Errorf("flags: upsert %q: %w", key, err)
		}

		saved = Flag{
			Key:          key,
			Description:  in.Description,
			DefaultValue: in.DefaultValue,
			Rules:        in.Rules,
			Version:      nextVersion,
			UpdatedBy:    actor,
			UpdatedAtMs:  nowMs,
		}

		afterFlags, err := queryAllFlags(ctx, w)
		if err != nil {
			return err
		}

		diffs, err = emitMeDiffEventsTx(ctx, w, memberIDs, rolesByMember, beforeFlags, afterFlags)
		return err
	})
	if err != nil {
		return UpdateFlagResult{}, err
	}

	if s.audit != nil {
		details := map[string]any{
			"key":              saved.Key,
			"new_version":      saved.Version,
			"new_default":      saved.DefaultValue,
			"notified_members": len(diffs),
		}
		if oldFlag != nil {
			details["old_version"] = oldFlag.Version
			details["old_default"] = oldFlag.DefaultValue
		}
		_ = s.audit.Record(ctx, actor, AuditActionFlagChanged, saved.Key, details)
	}

	return UpdateFlagResult{
		Flag:            saved,
		NotifiedMembers: diffs,
	}, nil
}

// DeleteFlag removes a flag by key and emits `flags.changed` events to affected members.
func (s *Service) DeleteFlag(ctx context.Context, key, actorID string) (UpdateFlagResult, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return UpdateFlagResult{}, errors.New("flags: key is required")
	}
	actor := strings.TrimSpace(actorID)
	if actor == "" {
		actor = "admin"
	}

	memberIDs, err := s.members.ListActiveMemberIDs(ctx)
	if err != nil {
		return UpdateFlagResult{}, fmt.Errorf("flags: list active members: %w", err)
	}
	rolesByMember := make(map[string][]string, len(memberIDs))
	for _, mid := range memberIDs {
		rolesByMember[mid] = s.resolveRolesBestEffort(ctx, mid)
	}

	var (
		removed Flag
		diffs   []MemberDiff
	)
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		beforeFlags, err := queryAllFlags(ctx, w)
		if err != nil {
			return err
		}
		for _, f := range beforeFlags {
			if f.Key == key {
				removed = f
				break
			}
		}
		if _, err := w.ExecContext(ctx, `DELETE FROM flags WHERE key = ?`, key); err != nil {
			return fmt.Errorf("flags: delete %q: %w", key, err)
		}
		afterFlags, err := queryAllFlags(ctx, w)
		if err != nil {
			return err
		}
		diffs, err = emitMeDiffEventsTx(ctx, w, memberIDs, rolesByMember, beforeFlags, afterFlags)
		return err
	})
	if err != nil {
		return UpdateFlagResult{}, err
	}

	if s.audit != nil {
		_ = s.audit.Record(ctx, actor, AuditActionFlagChanged, key, map[string]any{
			"key":              key,
			"deleted":          true,
			"notified_members": len(diffs),
		})
	}
	return UpdateFlagResult{
		Flag:            removed,
		NotifiedMembers: diffs,
	}, nil
}

func (s *Service) resolveRolesBestEffort(ctx context.Context, memberID string) []string {
	if s.roles == nil || memberID == "" {
		return nil
	}
	roles, err := s.roles.MemberRoles(ctx, memberID)
	if err != nil {
		return nil
	}
	return roles
}

func emitMeDiffEventsTx(
	ctx context.Context,
	w *store.Writer,
	memberIDs []string,
	rolesByMember map[string][]string,
	beforeFlags, afterFlags []Flag,
) ([]MemberDiff, error) {
	var diffs []MemberDiff
	for _, mid := range memberIDs {
		roles := rolesByMember[mid]
		beforeMap := evalAll(beforeFlags, mid, roles)
		afterMap := evalAll(afterFlags, mid, roles)
		changed := diffBoolMaps(beforeMap, afterMap)
		if len(changed) == 0 {
			continue
		}
		payload, err := protojson.Marshal(&v1.FlagsChanged{Flags: afterMap})
		if err != nil {
			return nil, fmt.Errorf("flags: marshal FlagsChanged for %s: %w", mid, err)
		}
		topic := "me:" + mid
		seq, err := w.AppendEvent(ctx, topic, EventFlagsChanged, payload)
		if err != nil {
			return nil, fmt.Errorf("flags: append %s to %s: %w", EventFlagsChanged, topic, err)
		}
		diffs = append(diffs, MemberDiff{
			MemberID:    mid,
			Topic:       topic,
			EventSeq:    seq,
			ChangedKeys: changed,
			FullFlags:   afterMap,
		})
	}
	return diffs, nil
}

func evalAll(list []Flag, memberID string, roles []string) map[string]bool {
	m := make(map[string]bool, len(list))
	for _, f := range list {
		m[f.Key] = f.Evaluate(memberID, roles)
	}
	return m
}

func diffBoolMaps(before, after map[string]bool) map[string]bool {
	changed := make(map[string]bool)
	for k, av := range after {
		bv, ok := before[k]
		if !ok || bv != av {
			changed[k] = av
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			changed[k] = false
		}
	}
	return changed
}

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func queryAllFlags(ctx context.Context, q sqlQuerier) ([]Flag, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT key, description, default_value, rules_json, version, updated_by, updated_at
		FROM flags ORDER BY key`)
	if err != nil {
		return nil, fmt.Errorf("flags: query flags: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Flag
	for rows.Next() {
		var (
			f        Flag
			defInt   int
			rulesRaw string
		)
		if err := rows.Scan(&f.Key, &f.Description, &defInt, &rulesRaw, &f.Version, &f.UpdatedBy, &f.UpdatedAtMs); err != nil {
			return nil, fmt.Errorf("flags: scan flag row: %w", err)
		}
		f.DefaultValue = defInt != 0
		if strings.TrimSpace(rulesRaw) != "" {
			if err := json.Unmarshal([]byte(rulesRaw), &f.Rules); err != nil {
				return nil, fmt.Errorf("flags: decode rules_json for %q: %w", f.Key, err)
			}
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
