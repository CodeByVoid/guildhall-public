package settings

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type validateOutcome struct {
	canonicalJSON string
	parsedForLog  any
	derivedTimes  map[string]string
	warnings      []string
	parsedWindow  *ExclusiveWindow
	parsedWinProv string
	parsedKS      *KillSwitchConfig
}

type schemaDef struct {
	key           string
	defaultJSON   string
	editRoleLabel string
	allowedRoles  []identity.Role
	readOnly      bool
	derived       bool
	secret        bool
	extraAudit    string
	extraEvent    string
	validate      func(ctx context.Context, reg *Registry, oldJSON, rawJSON string, in SetInput) (validateOutcome, error)
	derivedValue  func(ctx context.Context, reg *Registry) (string, error)
}

// Registry is the single owner of table `hub_setting` (Dev Plan §1, §3.4, §3.13; Master Plan C9).
// It provides typed reads via Get[T], validated versioned writes with atomic audit rows via Set,
// member-scope setting management (`me.crash_reports`), and P14 retention rules.
type Registry struct {
	store            *store.Store
	audit            TxAuditSink
	pub              Publisher
	roles            RoleResolver
	verifier         TokenVerifier
	playAccountCheck PlayAccountChecker
	winPFXCheck      WindowsPFXChecker
	cloudRunnerCheck CloudRunnerChecker
	onWindowChanged  WindowChangeListener
	requireConfirm   bool
	now              func() time.Time
	logger           *slog.Logger

	schemas map[string]schemaDef
	order   []string
}

// New creates a hub settings Registry backed by SQLite store st.
func New(st *store.Store, opts Options) (*Registry, error) {
	if st == nil {
		return nil, errors.New("settings: store is required")
	}
	auditSink := opts.Audit
	if auditSink == nil && opts.AuditLog != nil {
		auditSink = NewAuditLogAdapter(opts.AuditLog)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	r := &Registry{
		store:            st,
		audit:            auditSink,
		pub:              opts.Publisher,
		roles:            opts.Roles,
		verifier:         opts.Verifier,
		playAccountCheck: opts.PlayAccountCheck,
		winPFXCheck:      opts.WindowsPFXCheck,
		cloudRunnerCheck: opts.CloudRunnerCheck,
		onWindowChanged:  opts.OnWindowChanged,
		requireConfirm:   opts.RequireConfirm,
		now:              nowFn,
		logger:           logger,
	}
	r.initSchemas()
	return r, nil
}

func (r *Registry) initSchemas() {
	defWinBytes, _ := json.Marshal(DefaultExclusiveWindow())
	defKSBytes, _ := json.Marshal(KillSwitchConfig{})

	defs := []schemaDef{
		{
			key:           KeyExclusiveWindow,
			defaultJSON:   string(defWinBytes),
			editRoleLabel: string(identity.RoleAdmin),
			allowedRoles:  []identity.Role{identity.RoleAdmin},
			extraAudit:    "window.changed",
			extraEvent:    "window.changed",
			validate:      validateExclusiveWindowSetting,
		},
		{
			key:           KeyMergeSameSender,
			defaultJSON:   "false",
			editRoleLabel: string(identity.RoleAdmin),
			allowedRoles:  []identity.Role{identity.RoleAdmin},
			extraAudit:    "policy.updated",
			extraEvent:    "policy.updated",
			validate:      validateBoolSetting(KeyMergeSameSender, false, ""),
		},
		{
			key:           KeyCrashReportsEnabled,
			defaultJSON:   "true",
			editRoleLabel: string(identity.RoleAdmin),
			allowedRoles:  []identity.Role{identity.RoleAdmin},
			validate:      validateBoolSetting(KeyCrashReportsEnabled, true, WarnCrashReportsOffRetained),
		},
		{
			key:           KeyDiagnosticsRetentionDays,
			defaultJSON:   strconv.Itoa(DefaultDiagnosticsRetentionDays),
			editRoleLabel: string(identity.RoleAdmin),
			allowedRoles:  []identity.Role{identity.RoleAdmin},
			validate:      validateIntRangeSetting(KeyDiagnosticsRetentionDays, MinDiagnosticsRetentionDays, MaxDiagnosticsRetentionDays, ""),
		},
		{
			key:           KeyPromptRetentionDays,
			defaultJSON:   strconv.Itoa(DefaultPromptRetentionDays),
			editRoleLabel: string(identity.RoleAdmin),
			allowedRoles:  []identity.Role{identity.RoleAdmin},
			validate:      validateIntRangeSetting(KeyPromptRetentionDays, MinPromptRetentionDays, MaxPromptRetentionDays, WarnPromptRetentionShortened),
		},
		{
			key:           KeyActiveTimeEnabled,
			defaultJSON:   "true",
			editRoleLabel: string(identity.RoleAdmin),
			allowedRoles:  []identity.Role{identity.RoleAdmin},
			validate:      validateBoolSetting(KeyActiveTimeEnabled, true, WarnActiveTimeOffCountsOnly),
		},
		{
			key:           KeyWindowsSigningProvider,
			defaultJSON:   `"` + WindowsProviderNone + `"`,
			editRoleLabel: string(identity.RoleReleaseManager) + "," + string(identity.RoleAdmin),
			allowedRoles:  []identity.Role{identity.RoleReleaseManager, identity.RoleAdmin},
			extraAudit:    "signing.windows_provider_changed",
			extraEvent:    "signing.windows_provider_changed",
			validate:      validateWindowsProviderSetting,
		},
		{
			key:           KeyAndroidPlayInternal,
			defaultJSON:   "false",
			editRoleLabel: string(identity.RoleReleaseManager) + "," + string(identity.RoleAdmin),
			allowedRoles:  []identity.Role{identity.RoleReleaseManager, identity.RoleAdmin},
			validate:      validateAndroidPlayInternalSetting,
		},
		{
			key:           KeyKillSwitch,
			defaultJSON:   string(defKSBytes),
			editRoleLabel: string(identity.RoleAdmin),
			allowedRoles:  []identity.Role{identity.RoleAdmin},
			extraAudit:    "kill_switch.changed",
			validate:      validateKillSwitchSetting,
		},
		{
			key:           KeyJobLogsRetentionDays,
			defaultJSON:   strconv.Itoa(DefaultJobLogsRetentionDays),
			editRoleLabel: string(identity.RoleAdmin),
			allowedRoles:  []identity.Role{identity.RoleAdmin},
			validate:      validateIntRangeSetting(KeyJobLogsRetentionDays, MinJobLogsRetentionDays, MaxJobLogsRetentionDays, ""),
		},
		{
			key:           KeyArchivesRetentionDays,
			defaultJSON:   "null",
			editRoleLabel: "",
			readOnly:      true,
		},
		{
			key:           KeyCloudEnabled,
			defaultJSON:   "false",
			editRoleLabel: "",
			readOnly:      true,
			derived:       true,
			derivedValue:  deriveCloudEnabled,
		},
	}

	r.schemas = make(map[string]schemaDef, len(defs))
	r.order = make([]string, 0, len(defs))
	for _, d := range defs {
		r.schemas[d.key] = d
		r.order = append(r.order, d.key)
	}
	sort.Strings(r.order)
}

// Get returns the typed value for a registered hub setting key from `hub_setting`,
// or the registered schema default when no row exists (AGENTS.md §4, Dev Plan §3.4).
func Get[T any](ctx context.Context, reg *Registry, key string) (T, error) {
	var zero T
	if reg == nil {
		return zero, errors.New("settings: registry is nil")
	}
	entry, err := reg.GetEntry(ctx, key)
	if err != nil {
		return zero, err
	}
	var out T
	if err := json.Unmarshal([]byte(entry.ValueJSON), &out); err != nil {
		return zero, fmt.Errorf("settings: unmarshal key %q into %T: %w", key, out, err)
	}
	return out, nil
}

// GetJSON implements policy.SettingsReader so internal/policy reads hub settings without
// querying table `hub_setting` directly (Dev Plan §1).
func (r *Registry) GetJSON(ctx context.Context, key string) (valueJSON string, version int64, ok bool, err error) {
	if _, exists := r.schemas[key]; !exists {
		return "", 0, false, nil
	}
	entry, err := r.GetEntry(ctx, key)
	if err != nil {
		return "", 0, false, err
	}
	return entry.ValueJSON, entry.Version, true, nil
}

// CrashReportsAdminEnabled implements identity.CrashReportsAdminPolicy (Dev Plan §1, R39).
func (r *Registry) CrashReportsAdminEnabled(ctx context.Context) bool {
	v, err := Get[bool](ctx, r, KeyCrashReportsEnabled)
	if err != nil {
		return true
	}
	return v
}

// ExclusiveWindow returns the current typed `buildq.exclusive_window` value (R37).
func (r *Registry) ExclusiveWindow(ctx context.Context) (ExclusiveWindow, error) {
	return Get[ExclusiveWindow](ctx, r, KeyExclusiveWindow)
}

// GetEntry returns one registered hub setting with versioning and metadata.
func (r *Registry) GetEntry(ctx context.Context, key string) (Entry, error) {
	def, ok := r.schemas[key]
	if !ok {
		return Entry{}, newSettingInvalidError(key, fmt.Sprintf("unknown setting key %q", key), FieldError{
			Field:   "key",
			Reason:  "unknown_key",
			Message: "setting key is not registered",
		})
	}
	if def.derived && def.derivedValue != nil {
		val, err := def.derivedValue(ctx, r)
		if err != nil {
			return Entry{}, fmt.Errorf("settings: derive %q: %w", key, err)
		}
		return Entry{
			Key:         def.key,
			Scope:       ScopeHub,
			ValueJSON:   val,
			DefaultJSON: def.defaultJSON,
			IsSet:       false,
			Version:     0,
			EditRole:    def.editRoleLabel,
			ReadOnly:    def.readOnly,
			Secret:      def.secret,
		}, nil
	}

	entry := Entry{
		Key:         def.key,
		Scope:       ScopeHub,
		ValueJSON:   def.defaultJSON,
		DefaultJSON: def.defaultJSON,
		IsSet:       false,
		Version:     0,
		EditRole:    def.editRoleLabel,
		ReadOnly:    def.readOnly,
		Secret:      def.secret,
	}
	err := r.store.Read(ctx, func(rd *store.Reader) error {
		var valJSON, updatedBy string
		var version, updatedAt int64
		qerr := rd.QueryRowContext(ctx,
			`SELECT value_json, version, updated_by, updated_at FROM hub_setting WHERE key = ?`,
			key,
		).Scan(&valJSON, &version, &updatedBy, &updatedAt)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		entry.ValueJSON = valJSON
		entry.IsSet = true
		entry.Version = version
		entry.UpdatedBy = updatedBy
		entry.UpdatedAt = &updatedAt
		return nil
	})
	if err != nil {
		return Entry{}, fmt.Errorf("settings: read %q: %w", key, err)
	}
	return entry, nil
}

// ListHub returns hub-scope settings for keys (or all registered hub keys when keys is empty).
func (r *Registry) ListHub(ctx context.Context, keys []string) ([]Entry, error) {
	targetKeys := r.order
	if len(keys) > 0 {
		seen := make(map[string]bool, len(keys))
		targetKeys = make([]string, 0, len(keys))
		for _, k := range keys {
			if seen[k] {
				continue
			}
			if _, ok := r.schemas[k]; !ok {
				return nil, newSettingInvalidError(k, fmt.Sprintf("unknown setting key %q", k), FieldError{
					Field:   "key",
					Reason:  "unknown_key",
					Message: "setting key is not registered",
				})
			}
			seen[k] = true
			targetKeys = append(targetKeys, k)
		}
	}

	// Load all stored rows in one consistent read snapshot.
	type storedRow struct {
		valueJSON string
		version   int64
		updatedBy string
		updatedAt int64
	}
	stored := make(map[string]storedRow, len(r.schemas))
	if err := r.store.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `SELECT key, value_json, version, updated_by, updated_at FROM hub_setting`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var k string
			var row storedRow
			if err := rows.Scan(&k, &row.valueJSON, &row.version, &row.updatedBy, &row.updatedAt); err != nil {
				return err
			}
			stored[k] = row
		}
		return rows.Err()
	}); err != nil {
		return nil, fmt.Errorf("settings: list hub settings: %w", err)
	}

	out := make([]Entry, 0, len(targetKeys))
	for _, k := range targetKeys {
		def := r.schemas[k]
		if def.derived && def.derivedValue != nil {
			val, err := def.derivedValue(ctx, r)
			if err != nil {
				return nil, fmt.Errorf("settings: derive %q: %w", k, err)
			}
			out = append(out, Entry{
				Key:         def.key,
				Scope:       ScopeHub,
				ValueJSON:   val,
				DefaultJSON: def.defaultJSON,
				IsSet:       false,
				Version:     0,
				EditRole:    def.editRoleLabel,
				ReadOnly:    def.readOnly,
				Secret:      def.secret,
			})
			continue
		}
		e := Entry{
			Key:         def.key,
			Scope:       ScopeHub,
			ValueJSON:   def.defaultJSON,
			DefaultJSON: def.defaultJSON,
			IsSet:       false,
			Version:     0,
			EditRole:    def.editRoleLabel,
			ReadOnly:    def.readOnly,
			Secret:      def.secret,
		}
		if row, ok := stored[k]; ok {
			e.ValueJSON = row.valueJSON
			e.IsSet = true
			e.Version = row.version
			e.UpdatedBy = row.updatedBy
			ts := row.updatedAt
			e.UpdatedAt = &ts
		}
		out = append(out, e)
	}
	return out, nil
}

// Set validates, checks role & optimistic version, stores a new version in `hub_setting`,
// atomically writes `setting.changed` (+ any key-specific audit row), and publishes stream events.
func (r *Registry) Set(ctx context.Context, in SetInput) (SetResult, error) {
	def, ok := r.schemas[in.Key]
	if !ok {
		return SetResult{}, newSettingInvalidError(in.Key, fmt.Sprintf("unknown setting key %q", in.Key), FieldError{
			Field:   "key",
			Reason:  "unknown_key",
			Message: "setting key is not registered",
		})
	}
	if def.readOnly {
		return SetResult{}, newSettingInvalidError(in.Key, fmt.Sprintf("setting %q is read-only", in.Key), FieldError{
			Field:   "key",
			Reason:  "read_only",
			Message: "setting is read-only and cannot be modified directly",
		})
	}
	if in.ExpectedVersion < 0 {
		return SetResult{}, newSettingInvalidError(in.Key, "expected_version must be >= 0", FieldError{
			Field:   "expected_version",
			Reason:  "invalid_version",
			Message: "expected_version cannot be negative",
		})
	}
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" {
		return SetResult{}, &Error{Code: ErrUnauthenticated.Code, Reason: ErrUnauthenticated.Reason, Message: "actor_id is required"}
	}

	roles, err := r.resolveActorRoles(ctx, actorID, in.Roles)
	if err != nil {
		return SetResult{}, fmt.Errorf("settings: resolve roles for %s: %w", actorID, err)
	}
	if !hasAnyRole(roles, def.allowedRoles) {
		return SetResult{}, &Error{
			Code:    ErrRoleDenied.Code,
			Reason:  ErrRoleDenied.Reason,
			Message: fmt.Sprintf("editing %s requires role %s", in.Key, def.editRoleLabel),
		}
	}

	// Read current value before validation so validators can compare old vs new (and check super_admin for kill_switch release_all).
	// Optimistic version check is re-verified inside the write transaction under single-writer isolation.
	preEntry, err := r.GetEntry(ctx, in.Key)
	if err != nil {
		return SetResult{}, err
	}

	// Special role gate for P13 kill_switch: releasing scope "all" requires super_admin (R29, R36, admin.proto).
	if in.Key == KeyKillSwitch {
		if err := checkKillSwitchRole(preEntry.ValueJSON, in.ValueJSON, roles); err != nil {
			return SetResult{}, err
		}
	}

	outcome, err := def.validate(ctx, r, preEntry.ValueJSON, in.ValueJSON, in)
	if err != nil {
		return SetResult{}, err
	}

	nowMs := r.now().UTC().UnixMilli()
	var updated Entry
	var oldJSON string

	err = r.store.Tx(ctx, func(w *store.Writer) error {
		cur := Entry{
			Key:         def.key,
			Scope:       ScopeHub,
			ValueJSON:   def.defaultJSON,
			DefaultJSON: def.defaultJSON,
			IsSet:       false,
			Version:     0,
			EditRole:    def.editRoleLabel,
			ReadOnly:    def.readOnly,
			Secret:      def.secret,
		}
		var dbVal, dbBy string
		var dbVer, dbAt int64
		qerr := w.QueryRowContext(ctx,
			`SELECT value_json, version, updated_by, updated_at FROM hub_setting WHERE key = ?`,
			in.Key,
		).Scan(&dbVal, &dbVer, &dbBy, &dbAt)
		switch {
		case errors.Is(qerr, sql.ErrNoRows):
			// Not yet persisted; version is 0.
		case qerr != nil:
			return fmt.Errorf("settings: read %q in tx: %w", in.Key, qerr)
		default:
			cur.ValueJSON = dbVal
			cur.IsSet = true
			cur.Version = dbVer
			cur.UpdatedBy = dbBy
			cur.UpdatedAt = &dbAt
		}

		if in.ExpectedVersion > 0 && cur.Version != in.ExpectedVersion {
			return versionConflictError(cur)
		}

		// Re-check kill_switch release_all inside tx in case state changed concurrently.
		if in.Key == KeyKillSwitch {
			if rerr := checkKillSwitchRole(cur.ValueJSON, outcome.canonicalJSON, roles); rerr != nil {
				return rerr
			}
		}

		oldJSON = cur.ValueJSON
		newVer := cur.Version + 1

		// Stamp audit metadata inside kill_switch value if applicable.
		saveJSON := outcome.canonicalJSON
		if outcome.parsedKS != nil {
			ks := *outcome.parsedKS
			ks.UpdatedBy = actorID
			ks.UpdatedAt = nowMs
			b, merr := json.Marshal(ks)
			if merr != nil {
				return fmt.Errorf("settings: marshal kill_switch: %w", merr)
			}
			saveJSON = string(b)
			outcome.parsedKS = &ks
			outcome.parsedForLog = parseJSONForAudit(saveJSON)
		}

		if _, err := w.ExecContext(ctx, `
			INSERT INTO hub_setting (key, value_json, version, updated_by, updated_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET
				value_json = excluded.value_json,
				version    = excluded.version,
				updated_by = excluded.updated_by,
				updated_at = excluded.updated_at`,
			in.Key, saveJSON, newVer, actorID, nowMs,
		); err != nil {
			return fmt.Errorf("settings: upsert %q: %w", in.Key, err)
		}

		if r.audit != nil {
			oldForAudit := parseJSONForAudit(oldJSON)
			newForAudit := outcome.parsedForLog
			if def.secret {
				oldForAudit = "[secret changed]"
				newForAudit = "[secret changed]"
			}
			details := map[string]any{
				"key":     in.Key,
				"scope":   string(ScopeHub),
				"old":     oldForAudit,
				"new":     newForAudit,
				"version": newVer,
			}
			if err := r.audit.AppendTx(ctx, w, AuditEvent{
				Actor:   actorID,
				Action:  "setting.changed",
				Target:  in.Key,
				Details: details,
			}); err != nil {
				return fmt.Errorf("settings: audit setting.changed for %q: %w", in.Key, err)
			}

			if def.extraAudit != "" {
				extraDetails := map[string]any{
					"key":     in.Key,
					"old":     oldForAudit,
					"new":     newForAudit,
					"version": newVer,
				}
				if len(outcome.derivedTimes) > 0 {
					extraDetails["derived_times"] = outcome.derivedTimes
				}
				if outcome.parsedKS != nil {
					extraDetails["on"] = outcome.parsedKS.On
					extraDetails["scope"] = outcome.parsedKS.Scope
					extraDetails["include_build_intake"] = outcome.parsedKS.IncludeBuildIntake
					if outcome.parsedKS.Reason != "" {
						extraDetails["reason"] = outcome.parsedKS.Reason
					}
				}
				if err := r.audit.AppendTx(ctx, w, AuditEvent{
					Actor:   actorID,
					Action:  def.extraAudit,
					Target:  in.Key,
					Details: extraDetails,
				}); err != nil {
					return fmt.Errorf("settings: audit %s for %q: %w", def.extraAudit, in.Key, err)
				}
			}
		}

		ts := nowMs
		updated = Entry{
			Key:         def.key,
			Scope:       ScopeHub,
			ValueJSON:   saveJSON,
			DefaultJSON: def.defaultJSON,
			IsSet:       true,
			Version:     newVer,
			UpdatedBy:   actorID,
			UpdatedAt:   &ts,
			EditRole:    def.editRoleLabel,
			ReadOnly:    def.readOnly,
			Secret:      def.secret,
		}
		return nil
	})
	if err != nil {
		return SetResult{}, err
	}

	// Publish stream events after commit.
	r.publishHubChange(ctx, def, updated, oldJSON, outcome, actorID)

	if outcome.parsedWindow != nil && r.onWindowChanged != nil {
		r.onWindowChanged(ctx, *outcome.parsedWindow, outcome.derivedTimes)
	}

	return SetResult{
		Entry:        updated,
		DerivedTimes: outcome.derivedTimes,
		Warnings:     outcome.warnings,
	}, nil
}

func (r *Registry) publishHubChange(ctx context.Context, def schemaDef, updated Entry, oldJSON string, outcome validateOutcome, actorID string) {
	if r.pub == nil {
		return
	}
	pubOld := oldJSON
	pubNew := updated.ValueJSON
	if def.secret {
		pubOld = `"[secret changed]"`
		pubNew = `"[secret changed]"`
	}
	if err := r.pub.Publish(ctx, "hub", "setting.changed", &v1.SettingChanged{
		Key:     updated.Key,
		Scope:   v1.SettingScope_SETTING_SCOPE_HUB,
		OldJson: pubOld,
		NewJson: pubNew,
		Version: updated.Version,
		By:      actorID,
	}); err != nil {
		r.logger.Warn("settings: publish setting.changed failed", "key", updated.Key, "err", err)
	}

	switch def.extraEvent {
	case "window.changed":
		if outcome.parsedWindow != nil {
			if err := r.pub.Publish(ctx, "hub", "window.changed", &v1.WindowChanged{
				Setting:      outcome.parsedWindow.ToProto(),
				Version:      updated.Version,
				By:           actorID,
				DerivedTimes: outcome.derivedTimes,
			}); err != nil {
				r.logger.Warn("settings: publish window.changed failed", "err", err)
			}
		}
	case "policy.updated":
		if err := r.pub.Publish(ctx, "hub", "policy.updated", map[string]any{
			"key":     updated.Key,
			"old":     parseJSONForAudit(pubOld),
			"new":     parseJSONForAudit(pubNew),
			"version": updated.Version,
			"by":      actorID,
		}); err != nil {
			r.logger.Warn("settings: publish policy.updated failed", "key", updated.Key, "err", err)
		}
	case "signing.windows_provider_changed":
		if outcome.parsedWinProv != "" {
			if err := r.pub.Publish(ctx, "hub", "signing.windows_provider_changed", &v1.WindowsProviderPayload{
				Provider: windowsProviderToProto(outcome.parsedWinProv, updated.Version),
				By:       actorID,
			}); err != nil {
				r.logger.Warn("settings: publish signing.windows_provider_changed failed", "err", err)
			}
		}
	}
}

// GetMember returns one member-scope setting (`me.crash_reports`, Dev Plan §3.13).
func (r *Registry) GetMember(ctx context.Context, memberID, key string) (Entry, error) {
	if strings.TrimSpace(memberID) == "" {
		return Entry{}, &Error{Code: ErrUnauthenticated.Code, Reason: ErrUnauthenticated.Reason, Message: "member_id is required"}
	}
	if key != KeyMeCrashReports {
		return Entry{}, newSettingInvalidError(key, fmt.Sprintf("unknown member setting key %q", key), FieldError{
			Field:   "key",
			Reason:  "unknown_key",
			Message: "unknown member setting key",
		})
	}
	var crashInt int
	var version int64
	err := r.store.Read(ctx, func(rd *store.Reader) error {
		qerr := rd.QueryRowContext(ctx, `SELECT crash_reports, version FROM member WHERE id = ?`, memberID).Scan(&crashInt, &version)
		if errors.Is(qerr, sql.ErrNoRows) {
			return &Error{Code: ErrNotFound.Code, Message: fmt.Sprintf("member %s not found", memberID)}
		}
		return qerr
	})
	if err != nil {
		return Entry{}, err
	}
	valJSON := "false"
	if crashInt != 0 {
		valJSON = "true"
	}
	return Entry{
		Key:         KeyMeCrashReports,
		Scope:       ScopeMember,
		ValueJSON:   valJSON,
		DefaultJSON: "true",
		IsSet:       true,
		Version:     version,
		UpdatedBy:   memberID,
		EditRole:    string(identity.RoleMember),
	}, nil
}

// ListMember returns member-scope settings for memberID (filtered by keys when non-empty).
func (r *Registry) ListMember(ctx context.Context, memberID string, keys []string) ([]Entry, error) {
	if len(keys) == 0 {
		keys = []string{KeyMeCrashReports}
	}
	out := make([]Entry, 0, len(keys))
	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		if seen[k] {
			continue
		}
		seen[k] = true
		e, err := r.GetMember(ctx, memberID, k)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// SetMember updates a member-scope setting (`me.crash_reports` in table `member`) with optimistic
// version checking, atomic `setting.changed` audit, and `me:<member_id>` event broadcast.
func (r *Registry) SetMember(ctx context.Context, in SetMemberInput) (SetResult, error) {
	memberID := strings.TrimSpace(in.MemberID)
	if memberID == "" {
		return SetResult{}, &Error{Code: ErrUnauthenticated.Code, Reason: ErrUnauthenticated.Reason, Message: "member_id is required"}
	}
	if in.Key != KeyMeCrashReports {
		return SetResult{}, newSettingInvalidError(in.Key, fmt.Sprintf("unknown member setting key %q", in.Key), FieldError{
			Field:   "key",
			Reason:  "unknown_key",
			Message: "unknown member setting key",
		})
	}
	if in.ExpectedVersion < 0 {
		return SetResult{}, newSettingInvalidError(in.Key, "expected_version must be >= 0", FieldError{
			Field:   "expected_version",
			Reason:  "invalid_version",
			Message: "expected_version cannot be negative",
		})
	}
	newVal, err := decodeStrictBool(in.ValueJSON)
	if err != nil {
		return SetResult{}, newSettingInvalidError(in.Key, "me.crash_reports must be a JSON boolean", FieldError{
			Field:   "value",
			Reason:  "invalid_type",
			Message: "expected JSON boolean true or false",
		})
	}
	newInt := 0
	newJSON := "false"
	if newVal {
		newInt = 1
		newJSON = "true"
	}

	nowMs := r.now().UTC().UnixMilli()
	var oldJSON string
	var updated Entry

	err = r.store.Tx(ctx, func(w *store.Writer) error {
		var curCrash int
		var curVer int64
		qerr := w.QueryRowContext(ctx, `SELECT crash_reports, version FROM member WHERE id = ?`, memberID).Scan(&curCrash, &curVer)
		if errors.Is(qerr, sql.ErrNoRows) {
			return &Error{Code: ErrNotFound.Code, Message: fmt.Sprintf("member %s not found", memberID)}
		}
		if qerr != nil {
			return qerr
		}
		oldBool := curCrash != 0
		oldJSON = "false"
		if oldBool {
			oldJSON = "true"
		}
		curEntry := Entry{
			Key:         KeyMeCrashReports,
			Scope:       ScopeMember,
			ValueJSON:   oldJSON,
			DefaultJSON: "true",
			IsSet:       true,
			Version:     curVer,
			UpdatedBy:   memberID,
			EditRole:    string(identity.RoleMember),
		}
		if in.ExpectedVersion > 0 && curVer != in.ExpectedVersion {
			return versionConflictError(curEntry)
		}

		newVer := curVer + 1
		if _, err := w.ExecContext(ctx,
			`UPDATE member SET crash_reports = ?, version = ? WHERE id = ?`,
			newInt, newVer, memberID,
		); err != nil {
			return fmt.Errorf("settings: update member crash_reports: %w", err)
		}

		if r.audit != nil {
			if err := r.audit.AppendTx(ctx, w, AuditEvent{
				Actor:  memberID,
				Action: "setting.changed",
				Target: KeyMeCrashReports,
				Details: map[string]any{
					"key":       KeyMeCrashReports,
					"scope":     string(ScopeMember),
					"member_id": memberID,
					"old":       oldBool,
					"new":       newVal,
					"version":   newVer,
				},
			}); err != nil {
				return fmt.Errorf("settings: audit member setting.changed: %w", err)
			}
		}

		ts := nowMs
		updated = Entry{
			Key:         KeyMeCrashReports,
			Scope:       ScopeMember,
			ValueJSON:   newJSON,
			DefaultJSON: "true",
			IsSet:       true,
			Version:     newVer,
			UpdatedBy:   memberID,
			UpdatedAt:   &ts,
			EditRole:    string(identity.RoleMember),
		}
		return nil
	})
	if err != nil {
		return SetResult{}, err
	}

	if r.pub != nil {
		if err := r.pub.Publish(ctx, "me:"+memberID, "setting.changed", &v1.SettingChanged{
			Key:     KeyMeCrashReports,
			Scope:   v1.SettingScope_SETTING_SCOPE_MEMBER,
			OldJson: oldJSON,
			NewJson: newJSON,
			Version: updated.Version,
			By:      memberID,
		}); err != nil {
			r.logger.Warn("settings: publish member setting.changed failed", "member_id", memberID, "err", err)
		}
	}

	return SetResult{Entry: updated}, nil
}

// RetentionRules returns the P14 retention summary from live hub settings
// (Dev Plan §2.3 SettingsService.GetRetention, Master Plan 2.1 P14, 16.3, R40).
func (r *Registry) RetentionRules(ctx context.Context) ([]RetentionRule, error) {
	promptDays, err := Get[int](ctx, r, KeyPromptRetentionDays)
	if err != nil {
		return nil, err
	}
	diagDays, err := Get[int](ctx, r, KeyDiagnosticsRetentionDays)
	if err != nil {
		return nil, err
	}
	jobLogDays, err := Get[int](ctx, r, KeyJobLogsRetentionDays)
	if err != nil {
		return nil, err
	}
	return []RetentionRule{
		{
			Key:      "prompt_text",
			Days:     proto.Int32(int32(promptDays)), //nolint:gosec // validated 30..730
			LabelKey: "privacy.card.prompts",
		},
		{
			Key:      "diagnostics",
			Days:     proto.Int32(int32(diagDays)), //nolint:gosec // validated 7..365
			LabelKey: "admin.diag.retention",
		},
		{
			Key:      "job_logs",
			Days:     proto.Int32(int32(jobLogDays)), //nolint:gosec // validated 7..365
			LabelKey: "retention.jobLogs",
		},
		{
			Key:      "archives",
			Days:     nil, // Q18 / R40: stage archives are kept forever
			LabelKey: "admin.storage.retention.archive",
		},
	}, nil
}

// GetRetention returns the proto GetRetentionResponse for SettingsService.GetRetention (P14).
func (r *Registry) GetRetention(ctx context.Context) (*v1.GetRetentionResponse, error) {
	rules, err := r.RetentionRules(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*v1.RetentionRule, 0, len(rules))
	for _, rule := range rules {
		out = append(out, rule.ToProto())
	}
	return &v1.GetRetentionResponse{Rules: out}, nil
}

// ---------- validators ----------

func validateExclusiveWindowSetting(_ context.Context, _ *Registry, _, rawJSON string, _ SetInput) (validateOutcome, error) {
	var cfg ExclusiveWindow
	if err := decodeStrictJSON(rawJSON, &cfg); err != nil {
		return validateOutcome{}, newWindowInvalidError("exclusive window must be a JSON object", FieldError{
			Field:   "value",
			Reason:  "invalid_json",
			Message: "expected JSON object with enabled, start, end, days, tz",
		})
	}
	norm, derived, warnings, err := ValidateExclusiveWindow(cfg)
	if err != nil {
		return validateOutcome{}, err
	}
	b, err := json.Marshal(norm)
	if err != nil {
		return validateOutcome{}, fmt.Errorf("settings: marshal window: %w", err)
	}
	return validateOutcome{
		canonicalJSON: string(b),
		parsedForLog:  parseJSONForAudit(string(b)),
		derivedTimes:  derived,
		warnings:      warnings,
		parsedWindow:  &norm,
	}, nil
}

func validateBoolSetting(key string, confirmOff bool, offWarning string) func(context.Context, *Registry, string, string, SetInput) (validateOutcome, error) {
	return func(_ context.Context, reg *Registry, oldJSON, rawJSON string, in SetInput) (validateOutcome, error) {
		val, err := decodeStrictBool(rawJSON)
		if err != nil {
			return validateOutcome{}, newSettingInvalidError(key, fmt.Sprintf("%s must be a JSON boolean", key), FieldError{
				Field:   "value",
				Reason:  "invalid_type",
				Message: "expected JSON boolean true or false",
			})
		}
		var warnings []string
		oldVal, _ := decodeStrictBool(oldJSON)
		if confirmOff && oldVal && !val {
			if reg.requireConfirm && !in.Confirm {
				return validateOutcome{}, newSettingInvalidError(key, fmt.Sprintf("turning %s off requires confirmation", key), FieldError{
					Field:   "confirm",
					Reason:  "confirmation_required",
					Message: "explicit confirmation is required to disable this setting",
				})
			}
			if offWarning != "" {
				warnings = append(warnings, offWarning)
			}
		}
		canon := "false"
		if val {
			canon = "true"
		}
		return validateOutcome{
			canonicalJSON: canon,
			parsedForLog:  val,
			warnings:      warnings,
		}, nil
	}
}

func validateIntRangeSetting(key string, minVal, maxVal int, shortenWarning string) func(context.Context, *Registry, string, string, SetInput) (validateOutcome, error) {
	return func(_ context.Context, _ *Registry, oldJSON, rawJSON string, _ SetInput) (validateOutcome, error) {
		val, err := decodeStrictInt(rawJSON)
		if err != nil {
			return validateOutcome{}, newSettingInvalidError(key, fmt.Sprintf("%s must be a JSON integer", key), FieldError{
				Field:   "value",
				Reason:  "invalid_type",
				Message: "expected JSON integer",
			})
		}
		if val < minVal || val > maxVal {
			return validateOutcome{}, newSettingInvalidError(
				key,
				fmt.Sprintf("%s must be between %d and %d", key, minVal, maxVal),
				FieldError{
					Field:   "value",
					Reason:  "out_of_range",
					Message: fmt.Sprintf("value must be in range %d..%d", minVal, maxVal),
				},
			)
		}
		var warnings []string
		if shortenWarning != "" {
			if oldVal, oerr := decodeStrictInt(oldJSON); oerr == nil && val < oldVal {
				warnings = append(warnings, shortenWarning)
			}
		}
		return validateOutcome{
			canonicalJSON: strconv.Itoa(val),
			parsedForLog:  val,
			warnings:      warnings,
		}, nil
	}
}

func validateWindowsProviderSetting(ctx context.Context, reg *Registry, _, rawJSON string, _ SetInput) (validateOutcome, error) {
	val, err := decodeStrictString(rawJSON)
	if err != nil {
		return validateOutcome{}, newSettingInvalidError(KeyWindowsSigningProvider, "signing.windows.provider must be a JSON string", FieldError{
			Field:   "value",
			Reason:  "invalid_type",
			Message: "expected JSON string enum",
		})
	}
	switch val {
	case WindowsProviderNone, WindowsProviderSelfSignedTest:
		// Always valid.
	case WindowsProviderLocalPFX:
		if reg.winPFXCheck != nil {
			if herr := reg.winPFXCheck(ctx); herr != nil {
				var se *Error
				if errors.As(herr, &se) {
					return validateOutcome{}, se
				}
				return validateOutcome{}, newSettingInvalidError(KeyWindowsSigningProvider, herr.Error(), FieldError{
					Field:   "value",
					Reason:  "pfx_test_required",
					Message: herr.Error(),
				})
			}
		}
	case WindowsProviderExternal:
		return validateOutcome{}, &Error{
			Code:    ErrProviderNotImplemented.Code,
			Reason:  ErrProviderNotImplemented.Reason,
			Message: ErrProviderNotImplemented.Message,
		}
	default:
		return validateOutcome{}, newSettingInvalidError(
			KeyWindowsSigningProvider,
			fmt.Sprintf("unsupported Windows signing provider %q", val),
			FieldError{
				Field:   "value",
				Reason:  "invalid_enum",
				Message: "allowed values are none, self_signed_test, local_pfx",
			},
		)
	}
	b, _ := json.Marshal(val)
	return validateOutcome{
		canonicalJSON: string(b),
		parsedForLog:  val,
		parsedWinProv: val,
	}, nil
}

func validateAndroidPlayInternalSetting(ctx context.Context, reg *Registry, _, rawJSON string, _ SetInput) (validateOutcome, error) {
	val, err := decodeStrictBool(rawJSON)
	if err != nil {
		return validateOutcome{}, newSettingInvalidError(KeyAndroidPlayInternal, "distribution.android.play_internal must be a JSON boolean", FieldError{
			Field:   "value",
			Reason:  "invalid_type",
			Message: "expected JSON boolean true or false",
		})
	}
	if val {
		confirmed, cerr := reg.isPlayAccountConfirmed(ctx)
		if cerr != nil {
			return validateOutcome{}, fmt.Errorf("settings: check Google Play developer account: %w", cerr)
		}
		if !confirmed {
			return validateOutcome{}, &Error{
				Code:    ErrDeveloperAccountUnconfirmed.Code,
				Reason:  ErrDeveloperAccountUnconfirmed.Reason,
				Message: ErrDeveloperAccountUnconfirmed.Message,
				FieldErrors: []FieldError{{
					Field:   "value",
					Reason:  ReasonDeveloperAccountUnconfirmed,
					Message: "Google Play developer account must be confirmed first",
				}},
				Params: map[string]string{"platform": "google_play"},
				Link:   "guildhall://admin/p19/signing",
			}
		}
	}
	canon := "false"
	if val {
		canon = "true"
	}
	return validateOutcome{
		canonicalJSON: canon,
		parsedForLog:  val,
	}, nil
}

func validateKillSwitchSetting(_ context.Context, _ *Registry, _, rawJSON string, _ SetInput) (validateOutcome, error) {
	var cfg KillSwitchConfig
	if err := decodeStrictJSON(rawJSON, &cfg); err != nil {
		return validateOutcome{}, newSettingInvalidError(KeyKillSwitch, "kill_switch must be a JSON object", FieldError{
			Field:   "value",
			Reason:  "invalid_json",
			Message: "expected JSON object with on, scope, include_build_intake",
		})
	}
	cfg.Scope = strings.TrimSpace(cfg.Scope)
	cfg.Reason = strings.TrimSpace(cfg.Reason)
	if cfg.On {
		if cfg.Scope == "" {
			cfg.Scope = "all"
		}
		if !validKillSwitchScope(cfg.Scope) {
			return validateOutcome{}, newSettingInvalidError(KeyKillSwitch, fmt.Sprintf("invalid kill_switch scope %q", cfg.Scope), FieldError{
				Field:   "scope",
				Reason:  "invalid_scope",
				Message: "scope must be all, project:<id>, or member:<id>",
			})
		}
	} else {
		cfg.Scope = ""
		cfg.IncludeBuildIntake = false
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return validateOutcome{}, fmt.Errorf("settings: marshal kill_switch: %w", err)
	}
	return validateOutcome{
		canonicalJSON: string(b),
		parsedForLog:  parseJSONForAudit(string(b)),
		parsedKS:      &cfg,
	}, nil
}

func validKillSwitchScope(scope string) bool {
	if scope == "all" {
		return true
	}
	if id, ok := strings.CutPrefix(scope, "project:"); ok {
		return strings.TrimSpace(id) != ""
	}
	if id, ok := strings.CutPrefix(scope, "member:"); ok {
		return strings.TrimSpace(id) != ""
	}
	return false
}

func checkKillSwitchRole(oldJSON, newJSON string, roles []identity.Role) error {
	var oldKS KillSwitchConfig
	_ = json.Unmarshal([]byte(oldJSON), &oldKS)
	var newKS KillSwitchConfig
	if err := json.Unmarshal([]byte(newJSON), &newKS); err != nil {
		return nil // let validator produce the canonical invalid_argument error
	}
	if oldKS.On && oldKS.Scope == "all" && !newKS.On {
		if !hasAnyRole(roles, []identity.Role{identity.RoleSuperAdmin}) {
			return &Error{
				Code:    ErrSuperAdminOnly.Code,
				Reason:  ErrSuperAdminOnly.Reason,
				Message: "releasing kill switch for scope all requires super_admin",
			}
		}
	}
	return nil
}

func deriveCloudEnabled(ctx context.Context, reg *Registry) (string, error) {
	if reg.cloudRunnerCheck != nil {
		enabled, err := reg.cloudRunnerCheck(ctx)
		if err != nil {
			return "", err
		}
		if enabled {
			return "true", nil
		}
		return "false", nil
	}
	var count int
	err := reg.store.Read(ctx, func(rd *store.Reader) error {
		return rd.QueryRowContext(ctx, `SELECT COUNT(1) FROM cloud_runner WHERE enabled = 1`).Scan(&count)
	})
	if err != nil {
		return "", err
	}
	if count > 0 {
		return "true", nil
	}
	return "false", nil
}

func (r *Registry) isPlayAccountConfirmed(ctx context.Context) (bool, error) {
	if r.playAccountCheck != nil {
		return r.playAccountCheck(ctx)
	}
	var count int
	err := r.store.Read(ctx, func(rd *store.Reader) error {
		return rd.QueryRowContext(ctx,
			`SELECT COUNT(1) FROM developer_account WHERE platform = 'google_play' AND status = 'confirmed'`,
		).Scan(&count)
	})
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// ---------- role & JSON helpers ----------

func (r *Registry) resolveActorRoles(ctx context.Context, actorID string, provided []identity.Role) ([]identity.Role, error) {
	if len(provided) > 0 {
		return provided, nil
	}
	if r.roles == nil {
		return nil, nil
	}
	grants, err := r.roles.RolesOf(ctx, actorID)
	if err != nil {
		return nil, err
	}
	out := make([]identity.Role, 0, len(grants))
	for _, g := range grants {
		if g.Scope == "" || g.Scope == identity.ScopeAll {
			out = append(out, g.Role)
		}
	}
	return out, nil
}

func hasAnyRole(held, required []identity.Role) bool {
	for _, h := range held {
		for _, want := range required {
			if roleSatisfies(h, want) {
				return true
			}
		}
	}
	return false
}

// roleSatisfies matches V6-1 inclusion rules (Master Plan Part 8.3, R29).
func roleSatisfies(held, want identity.Role) bool {
	if held == want {
		return true
	}
	switch held {
	case identity.RoleSuperAdmin:
		return want == identity.RoleAdmin
	case identity.RoleDeptLead:
		return want == identity.RoleLead || want == identity.RoleDeveloper || want == identity.RoleBuilder || want == identity.RoleMember
	case identity.RoleLead:
		return want == identity.RoleDeveloper || want == identity.RoleBuilder || want == identity.RoleMember
	case identity.RoleDeveloper:
		return want == identity.RoleBuilder || want == identity.RoleMember
	case identity.RoleBuilder:
		return want == identity.RoleMember
	default:
		return false
	}
}

func decodeStrictJSON(raw string, dst any) error {
	dec := json.NewDecoder(bytes.NewReader([]byte(strings.TrimSpace(raw))))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON data")
	}
	return nil
}

func decodeStrictBool(raw string) (bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "true" {
		return true, nil
	}
	if trimmed == "false" {
		return false, nil
	}
	return false, fmt.Errorf("not a JSON boolean: %q", raw)
}

func decodeStrictInt(raw string) (int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, ".eE") {
		return 0, fmt.Errorf("not a JSON integer: %q", raw)
	}
	v, err := strconv.Atoi(trimmed)
	if err != nil {
		return 0, err
	}
	return v, nil
}

func decodeStrictString(raw string) (string, error) {
	var s string
	dec := json.NewDecoder(bytes.NewReader([]byte(strings.TrimSpace(raw))))
	if err := dec.Decode(&s); err != nil {
		return "", err
	}
	// Ensure raw actually started with a JSON string quote (reject `null`).
	if !strings.HasPrefix(strings.TrimSpace(raw), `"`) {
		return "", errors.New("not a JSON string")
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return "", errors.New("trailing JSON data")
	}
	return s, nil
}

func parseJSONForAudit(raw string) any {
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return raw
	}
	return v
}

func windowsProviderToProto(kind string, version int64) *v1.WindowsSigningProvider {
	p := &v1.WindowsSigningProvider{Version: version}
	switch kind {
	case WindowsProviderNone:
		p.Provider = v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_NONE
		p.LabelKey = "signing.windows.label.unsigned"
	case WindowsProviderSelfSignedTest:
		p.Provider = v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_SELF_SIGNED_TEST
		p.LabelKey = "signing.windows.label.testSigned"
	case WindowsProviderLocalPFX:
		p.Provider = v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_LOCAL_PFX
		p.LabelKey = "signing.windows.label.signed"
	case WindowsProviderExternal:
		p.Provider = v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_EXTERNAL
		p.LabelKey = "signing.windows.label.external"
	}
	return p
}
