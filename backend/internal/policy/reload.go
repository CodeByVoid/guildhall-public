package policy

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Typed policy setting keys exposed by GetPolicyKeys / UpdatePolicyKey (R38, R39, R49, R52, Dev Plan §3.13).
const (
	KeyMergeSameSender            = "turn.queue.merge_same_sender"
	KeyDiagnosticsCrashReports    = "diagnostics.crash_reports.enabled"
	KeyDiagnosticsRetentionDays   = "diagnostics.retention_days"
	KeyPrivacyPromptRetentionDays = "privacy.prompt_retention_days"
	KeyPrivacyActiveTimeEnabled   = "privacy.active_time.enabled"
	KeyReleaseStorePublishRedLine = "release.store_publish_red_line"
)

// Snapshot is an immutable, versioned policy state swapped atomically via atomic.Pointer (C7).
type Snapshot struct {
	File      string
	Version   int64
	LoadedAt  int64
	UpdatedBy string
	Compiled  *CompiledPolicy
}

// UpdatePolicyYAMLInput specifies a full YAML policy update with optimistic concurrency.
type UpdatePolicyYAMLInput struct {
	ActorID         string
	File            string // optional; defaults to DefaultFileName ("default.yaml")
	Content         []byte
	ExpectedVersion int64
}

// UpdatePolicyKeyInput specifies an AdminService.UpdatePolicy typed key update.
type UpdatePolicyKeyInput struct {
	ActorID         string
	Key             string
	ValueJSON       string
	ExpectedVersion int64
}

// CurrentVersion returns metadata about the active compiled policy snapshot.
func (e *Engine) CurrentVersion() PolicyVersionInfo {
	s := e.snap.Load()
	return PolicyVersionInfo{
		File:      s.File,
		Version:   s.Version,
		SHA256:    s.Compiled.SHA256,
		LoadedAt:  s.LoadedAt,
		UpdatedBy: s.UpdatedBy,
	}
}

// Compiled returns the currently active immutable CompiledPolicy snapshot.
func (e *Engine) Compiled() *CompiledPolicy {
	return e.snap.Load().Compiled
}

// UpdatePolicyYAML validates, persists (SQLite policy_version + atomic disk file if PolicyDir is set),
// swaps the active policy snapshot lock-free, and audits policy.updated (or policy.reload_failed on
// invalid YAML, preserving the previous version unchanged).
func (e *Engine) UpdatePolicyYAML(ctx context.Context, in UpdatePolicyYAMLInput) (PolicyVersionInfo, error) {
	file := strings.TrimSpace(in.File)
	if file == "" {
		file = e.fileName
	}
	if err := validatePolicyFileName(file); err != nil {
		return PolicyVersionInfo{}, err
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" {
		actor = "system"
	}

	e.updateMu.Lock()
	defer e.updateMu.Unlock()

	oldSnap := e.snap.Load()

	// Step 1: Parse and strictly validate BEFORE touching SQLite, disk, or active snapshot.
	compiled, err := ParseAndCompile(in.Content)
	if err != nil {
		badSum := sha256.Sum256(in.Content)
		_ = e.audit.Record(ctx, AuditEvent{
			Action: "policy.reload_failed",
			Actor:  actor,
			Target: file,
			Detail: map[string]any{
				"file":            file,
				"current_version": oldSnap.Version,
				"sha256":          hex.EncodeToString(badSum[:]),
				"error":           err.Error(),
			},
		})
		return PolicyVersionInfo{}, err
	}

	diff := ComputeDiff(oldSnap.Compiled.Doc, compiled.Doc)
	return e.commitCompiledLocked(ctx, actor, file, in.ExpectedVersion, compiled, map[string]any{
		"file":             file,
		"old_sha256":       oldSnap.Compiled.SHA256,
		"new_sha256":       compiled.SHA256,
		"changed_sections": diff.ChangedSections,
		"settings_changes": diff.SettingsChanges,
	})
}

// UpdatePolicyKey updates a single typed v6 policy key with strict validation, optimistic
// concurrency (`aborted/version_conflict`), atomic snapshot swap, and `policy.updated` audit.
func (e *Engine) UpdatePolicyKey(ctx context.Context, in UpdatePolicyKeyInput) (PolicyKeyState, error) {
	key := strings.TrimSpace(in.Key)
	if key == "" {
		return PolicyKeyState{}, SettingInvalidError("key", "policy key is required", nil)
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" {
		actor = "system"
	}

	e.updateMu.Lock()
	defer e.updateMu.Unlock()

	oldSnap := e.snap.Load()
	nextDoc := cloneDocument(oldSnap.Compiled.Doc)

	oldVal, newVal, err := applyPolicyKeyUpdate(&nextDoc, key, in.ValueJSON)
	if err != nil {
		_ = e.audit.Record(ctx, AuditEvent{
			Action: "policy.reload_failed",
			Actor:  actor,
			Target: key,
			Detail: map[string]any{
				"key":             key,
				"current_version": oldSnap.Version,
				"error":           err.Error(),
			},
		})
		return PolicyKeyState{}, err
	}

	rawYAML, err := yaml.Marshal(nextDoc)
	if err != nil {
		return PolicyKeyState{}, fmt.Errorf("policy: marshal updated policy: %w", err)
	}
	compiled, err := Compile(nextDoc, rawYAML)
	if err != nil {
		return PolicyKeyState{}, err
	}

	info, err := e.commitCompiledLocked(ctx, actor, e.fileName, in.ExpectedVersion, compiled, map[string]any{
		"file":       e.fileName,
		"key":        key,
		"old_value":  oldVal,
		"new_value":  newVal,
		"old_sha256": oldSnap.Compiled.SHA256,
		"new_sha256": compiled.SHA256,
	})
	if err != nil {
		return PolicyKeyState{}, err
	}

	valBytes, err := json.Marshal(newVal)
	if err != nil {
		return PolicyKeyState{}, fmt.Errorf("policy: encode key %s value: %w", key, err)
	}
	return PolicyKeyState{
		Key:         key,
		ValueJSON:   string(valBytes),
		DefaultJSON: defaultJSONForKey(key),
		Version:     info.Version,
		UpdatedBy:   info.UpdatedBy,
		UpdatedAt:   info.LoadedAt,
	}, nil
}

// ReloadFromDir re-reads the configured policy file from PolicyDir, validates it, records a new
// policy_version if the SHA-256 changed, swaps the snapshot atomically, and audits the result.
// On any parse or validation failure, the previous version remains active and `policy.reload_failed`
// is audited.
func (e *Engine) ReloadFromDir(ctx context.Context, actorID string) (PolicyVersionInfo, error) {
	if e.policyDir == "" {
		return PolicyVersionInfo{}, newError(ErrInvalidArgument, "policy directory is not configured", nil)
	}
	path := filepath.Join(e.policyDir, e.fileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		return PolicyVersionInfo{}, fmt.Errorf("policy: read %s: %w", path, err)
	}
	cur := e.CurrentVersion()
	if sha256Hex(raw) == cur.SHA256 {
		return cur, nil
	}
	return e.UpdatePolicyYAML(ctx, UpdatePolicyYAMLInput{
		ActorID:         actorID,
		File:            e.fileName,
		Content:         raw,
		ExpectedVersion: cur.Version,
	})
}

func (e *Engine) commitCompiledLocked(
	ctx context.Context,
	actor string,
	file string,
	expectedVersion int64,
	compiled *CompiledPolicy,
	auditDetail map[string]any,
) (PolicyVersionInfo, error) {
	nowMs := e.now().UTC().UnixMilli()
	oldSnap := e.snap.Load()

	// Prepare atomic temp file in policyDir before committing to SQLite so disk errors never split state.
	var tmpPath string
	if e.policyDir != "" {
		if err := os.MkdirAll(e.policyDir, 0o750); err != nil {
			return PolicyVersionInfo{}, fmt.Errorf("policy: create policy dir: %w", err)
		}
		tmpFile, err := os.CreateTemp(e.policyDir, ".policy-*.yaml.tmp")
		if err != nil {
			return PolicyVersionInfo{}, fmt.Errorf("policy: create temp file: %w", err)
		}
		tmpPath = tmpFile.Name()
		if _, err := tmpFile.Write(compiled.RawYAML); err != nil {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
			return PolicyVersionInfo{}, fmt.Errorf("policy: write temp policy file: %w", err)
		}
		if err := tmpFile.Sync(); err != nil {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
			return PolicyVersionInfo{}, fmt.Errorf("policy: sync temp policy file: %w", err)
		}
		if err := tmpFile.Chmod(0o640); err != nil {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
			return PolicyVersionInfo{}, fmt.Errorf("policy: chmod temp policy file: %w", err)
		}
		if err := tmpFile.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return PolicyVersionInfo{}, fmt.Errorf("policy: close temp policy file: %w", err)
		}
	}

	cleanupTmp := func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}

	var newVersion int64
	auditedInTx := false

	if e.store != nil {
		err := e.store.Tx(ctx, func(w *store.Writer) error {
			var curVer int64
			err := w.QueryRowContext(ctx,
				`SELECT version FROM policy_version WHERE file = ?`, file).Scan(&curVer)
			if errors.Is(err, sql.ErrNoRows) {
				curVer = 0
			} else if err != nil {
				return fmt.Errorf("read policy_version for %s: %w", file, err)
			}
			if curVer != expectedVersion {
				return &Error{
					Code:           CodeAborted,
					Reason:         ReasonVersionConflict,
					Message:        fmt.Sprintf("policy %q expected version %d, current version is %d", file, expectedVersion, curVer),
					CurrentVersion: curVer,
				}
			}
			newVersion = curVer + 1
			_, err = w.ExecContext(ctx, `
				INSERT INTO policy_version (file, version, sha256, loaded_at, updated_by)
				VALUES (?, ?, ?, ?, ?)
				ON CONFLICT(file) DO UPDATE SET
					version = excluded.version,
					sha256 = excluded.sha256,
					loaded_at = excluded.loaded_at,
					updated_by = excluded.updated_by`,
				file, newVersion, compiled.SHA256, nowMs, actor)
			if err != nil {
				return fmt.Errorf("upsert policy_version: %w", err)
			}
			detail := copyMap(auditDetail)
			detail["old_version"] = curVer
			detail["new_version"] = newVersion
			if txAudit, ok := e.audit.(TxAuditSink); ok {
				if err := txAudit.RecordTx(ctx, w, AuditEvent{
					Action: "policy.updated",
					Actor:  actor,
					Target: file,
					Detail: detail,
				}); err != nil {
					return fmt.Errorf("audit policy.updated: %w", err)
				}
				auditedInTx = true
			}
			return nil
		})
		if err != nil {
			cleanupTmp()
			return PolicyVersionInfo{}, err
		}
	} else {
		if oldSnap.Version != expectedVersion {
			cleanupTmp()
			return PolicyVersionInfo{}, &Error{
				Code:           CodeAborted,
				Reason:         ReasonVersionConflict,
				Message:        fmt.Sprintf("policy %q expected version %d, current version is %d", file, expectedVersion, oldSnap.Version),
				CurrentVersion: oldSnap.Version,
			}
		}
		newVersion = oldSnap.Version + 1
	}

	if tmpPath != "" {
		destPath := filepath.Join(e.policyDir, file)
		if err := os.Rename(tmpPath, destPath); err != nil {
			cleanupTmp()
			return PolicyVersionInfo{}, fmt.Errorf("policy: rename %s -> %s: %w", tmpPath, destPath, err)
		}
	}

	nextSnap := &Snapshot{
		File:      file,
		Version:   newVersion,
		LoadedAt:  nowMs,
		UpdatedBy: actor,
		Compiled:  compiled,
	}
	e.snap.Store(nextSnap)

	if !auditedInTx {
		detail := copyMap(auditDetail)
		detail["old_version"] = oldSnap.Version
		detail["new_version"] = newVersion
		if err := e.audit.Record(ctx, AuditEvent{
			Action: "policy.updated",
			Actor:  actor,
			Target: file,
			Detail: detail,
		}); err != nil {
			return PolicyVersionInfo{}, fmt.Errorf("policy: audit policy.updated: %w", err)
		}
	}

	info := PolicyVersionInfo{
		File:      file,
		Version:   newVersion,
		SHA256:    compiled.SHA256,
		LoadedAt:  nowMs,
		UpdatedBy: actor,
	}
	_ = e.pub.Publish(ctx, "hub", "policy.updated", info)
	return info, nil
}

// MergeSameSender returns the effective value of `turn.queue.merge_same_sender` (default false, R49).
// If SettingsReader is wired and returns a value, it overrides the YAML default.
func (e *Engine) MergeSameSender(ctx context.Context) bool {
	if raw, _, ok, err := e.settings.GetJSON(ctx, KeyMergeSameSender); err == nil && ok {
		var v bool
		if err := decodeStrictJSON(raw, &v); err == nil {
			return v
		}
	}
	return e.snap.Load().Compiled.Doc.Settings.Turn.Queue.MergeSameSender
}

// DiagnosticsConfig returns the effective `diagnostics.*` values (defaults enabled=true, retention=90d, R39).
func (e *Engine) DiagnosticsConfig(ctx context.Context) DiagnosticsPolicy {
	s := e.snap.Load().Compiled.Doc.Settings.Diagnostics
	out := DiagnosticsPolicy(s)
	if raw, _, ok, err := e.settings.GetJSON(ctx, KeyDiagnosticsCrashReports); err == nil && ok {
		var v bool
		if err := decodeStrictJSON(raw, &v); err == nil {
			out.CrashReportsEnabled = v
		}
	}
	if raw, _, ok, err := e.settings.GetJSON(ctx, KeyDiagnosticsRetentionDays); err == nil && ok {
		var v int
		if err := decodeStrictJSON(raw, &v); err == nil &&
			v >= MinDiagnosticsRetentionDays && v <= MaxDiagnosticsRetentionDays {
			out.RetentionDays = v
		}
	}
	return out
}

// PrivacyConfig returns the effective `privacy.*` values (defaults prompt_retention_days=180, active_time=true, R38).
func (e *Engine) PrivacyConfig(ctx context.Context) PrivacyPolicy {
	s := e.snap.Load().Compiled.Doc.Settings.Privacy
	out := PrivacyPolicy(s)
	if raw, _, ok, err := e.settings.GetJSON(ctx, KeyPrivacyPromptRetentionDays); err == nil && ok {
		var v int
		if err := decodeStrictJSON(raw, &v); err == nil &&
			v >= MinPromptRetentionDays && v <= MaxPromptRetentionDays {
			out.PromptRetentionDays = v
		}
	}
	if raw, _, ok, err := e.settings.GetJSON(ctx, KeyPrivacyActiveTimeEnabled); err == nil && ok {
		var v bool
		if err := decodeStrictJSON(raw, &v); err == nil {
			out.ActiveTimeEnabled = v
		}
	}
	return out
}

// TwoPersonActions returns a sorted copy of all configured R30 two-person action rules.
func (e *Engine) TwoPersonActions() []TwoPersonRule {
	cp := e.snap.Load().Compiled
	out := make([]TwoPersonRule, 0, len(cp.TwoPersonRules))
	for _, r := range cp.TwoPersonRules {
		r.InitiatorRoles = append([]Role(nil), r.InitiatorRoles...)
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Action < out[j].Action })
	return out
}

// TwoPersonRuleFor returns the two-person rule for action (normalizing RPC/permission aliases).
func (e *Engine) TwoPersonRuleFor(action string) (TwoPersonRule, bool) {
	cp := e.snap.Load().Compiled
	canon, ok := NormalizeTwoPersonAction(action, Target{})
	if !ok {
		canon = strings.TrimSpace(action)
	}
	r, ok := cp.TwoPersonRules[canon]
	if !ok {
		return TwoPersonRule{}, false
	}
	r.InitiatorRoles = append([]Role(nil), r.InitiatorRoles...)
	return r, true
}

// GetPolicyKeys returns all typed v6 policy keys and their effective values (AdminService.GetPolicies).
func (e *Engine) GetPolicyKeys(ctx context.Context) []PolicyKeyState {
	snap := e.snap.Load()
	diag := e.DiagnosticsConfig(ctx)
	priv := e.PrivacyConfig(ctx)
	merge := e.MergeSameSender(ctx)
	storeRL := snap.Compiled.Doc.Release.StorePublishRedLine

	makeEntry := func(key string, val any) PolicyKeyState {
		b, _ := json.Marshal(val)
		ver := snap.Version
		if _, sv, ok, err := e.settings.GetJSON(ctx, key); err == nil && ok && sv > 0 {
			ver = sv
		}
		return PolicyKeyState{
			Key:         key,
			ValueJSON:   string(b),
			DefaultJSON: defaultJSONForKey(key),
			Version:     ver,
			UpdatedBy:   snap.UpdatedBy,
			UpdatedAt:   snap.LoadedAt,
		}
	}

	return []PolicyKeyState{
		makeEntry(KeyMergeSameSender, merge),
		makeEntry(KeyDiagnosticsCrashReports, diag.CrashReportsEnabled),
		makeEntry(KeyDiagnosticsRetentionDays, diag.RetentionDays),
		makeEntry(KeyPrivacyPromptRetentionDays, priv.PromptRetentionDays),
		makeEntry(KeyPrivacyActiveTimeEnabled, priv.ActiveTimeEnabled),
		makeEntry(KeyReleaseStorePublishRedLine, storeRL),
	}
}

func applyPolicyKeyUpdate(doc *Document, key, valueJSON string) (oldVal, newVal any, err error) {
	switch key {
	case KeyMergeSameSender:
		var v bool
		if err := decodeStrictJSON(valueJSON, &v); err != nil {
			return nil, nil, SettingInvalidError(key, "must be a JSON boolean", err)
		}
		oldVal = doc.Settings.Turn.Queue.MergeSameSender
		doc.Settings.Turn.Queue.MergeSameSender = v
		return oldVal, v, nil

	case KeyDiagnosticsCrashReports:
		var v bool
		if err := decodeStrictJSON(valueJSON, &v); err != nil {
			return nil, nil, SettingInvalidError(key, "must be a JSON boolean", err)
		}
		oldVal = doc.Settings.Diagnostics.CrashReportsEnabled
		doc.Settings.Diagnostics.CrashReportsEnabled = v
		return oldVal, v, nil

	case KeyDiagnosticsRetentionDays:
		var v int
		if err := decodeStrictJSON(valueJSON, &v); err != nil {
			return nil, nil, SettingInvalidError(key, "must be a JSON integer", err)
		}
		if v < MinDiagnosticsRetentionDays || v > MaxDiagnosticsRetentionDays {
			return nil, nil, SettingInvalidError(key, fmt.Sprintf("must be between %d and %d", MinDiagnosticsRetentionDays, MaxDiagnosticsRetentionDays), nil)
		}
		oldVal = doc.Settings.Diagnostics.RetentionDays
		doc.Settings.Diagnostics.RetentionDays = v
		return oldVal, v, nil

	case KeyPrivacyPromptRetentionDays:
		var v int
		if err := decodeStrictJSON(valueJSON, &v); err != nil {
			return nil, nil, SettingInvalidError(key, "must be a JSON integer", err)
		}
		if v < MinPromptRetentionDays || v > MaxPromptRetentionDays {
			return nil, nil, SettingInvalidError(key, fmt.Sprintf("must be between %d and %d", MinPromptRetentionDays, MaxPromptRetentionDays), nil)
		}
		oldVal = doc.Settings.Privacy.PromptRetentionDays
		doc.Settings.Privacy.PromptRetentionDays = v
		return oldVal, v, nil

	case KeyPrivacyActiveTimeEnabled:
		var v bool
		if err := decodeStrictJSON(valueJSON, &v); err != nil {
			return nil, nil, SettingInvalidError(key, "must be a JSON boolean", err)
		}
		oldVal = doc.Settings.Privacy.ActiveTimeEnabled
		doc.Settings.Privacy.ActiveTimeEnabled = v
		return oldVal, v, nil

	case KeyReleaseStorePublishRedLine:
		var v bool
		if err := decodeStrictJSON(valueJSON, &v); err != nil {
			return nil, nil, SettingInvalidError(key, "must be a JSON boolean", err)
		}
		oldVal = doc.Release.StorePublishRedLine
		doc.Release.StorePublishRedLine = v
		return oldVal, v, nil

	default:
		return nil, nil, SettingInvalidError(key, fmt.Sprintf("unknown policy key %q", key), nil)
	}
}

func defaultJSONForKey(key string) string {
	switch key {
	case KeyMergeSameSender:
		return "false"
	case KeyDiagnosticsCrashReports:
		return "true"
	case KeyDiagnosticsRetentionDays:
		return "90"
	case KeyPrivacyPromptRetentionDays:
		return "180"
	case KeyPrivacyActiveTimeEnabled:
		return "true"
	case KeyReleaseStorePublishRedLine:
		return "false"
	default:
		return "null"
	}
}

func decodeStrictJSON(raw string, dst any) error {
	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err == nil {
		return errors.New("unexpected trailing JSON token")
	}
	return nil
}

func validatePolicyFileName(name string) error {
	if name == "" || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return SettingInvalidError("file", fmt.Sprintf("invalid policy file name %q", name), nil)
	}
	if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
		return SettingInvalidError("file", fmt.Sprintf("policy file %q must end with .yaml or .yml", name), nil)
	}
	return nil
}

func cloneDocument(doc Document) Document {
	b, _ := yaml.Marshal(doc)
	var out Document
	_ = yaml.Unmarshal(b, &out)
	return out
}

func copyMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src)+2)
	for k, v := range src {
		out[k] = v
	}
	return out
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
