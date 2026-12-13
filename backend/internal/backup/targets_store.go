package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/backup/targets"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Target represents one row of SQLite table `backup_target` (migration 0003_v6.sql, R41).
// Secret values are never loaded into Target; only SecretRef and SecretSet metadata appear here.
type Target struct {
	ID                    string              `json:"id"`
	Name                  string              `json:"name"`
	Kind                  targets.Kind        `json:"kind"`
	ConfigJSON            string              `json:"config_json"`
	SecretRef             string              `json:"secret_ref,omitempty"`
	SecretSet             bool                `json:"secret_set"`
	ExtraRecipients       []string            `json:"extra_recipients"`
	Enabled               bool                `json:"enabled"`
	LastTestAt            int64               `json:"last_test_at,omitempty"`
	LastTestResult        *targets.TestResult `json:"last_test_result,omitempty"`
	LastBackupAt          int64               `json:"last_backup_at,omitempty"`
	LastRestoreTestAt     int64               `json:"last_restore_test_at,omitempty"`
	LastRestoreTestResult *targets.TestResult `json:"last_restore_test_result,omitempty"`
	CreatedBy             string              `json:"created_by"`
	CreatedAt             int64               `json:"created_at"`
	Version               int64               `json:"version"`
	UpdatedAt             int64               `json:"updated_at,omitempty"`
}

// ToSpec converts Target into a targets.TargetSpec for invoking a Driver.
func (t Target) ToSpec(hubID string) targets.TargetSpec {
	return targets.TargetSpec{
		ID:         t.ID,
		Name:       t.Name,
		Kind:       t.Kind,
		HubID:      hubID,
		ConfigJSON: t.ConfigJSON,
	}
}

// SaveTargetRequest creates or updates a row in `backup_target`.
// Secret is write-only: when non-empty it is encrypted via secrets.Store under backup/<id>
// and never persisted in SQLite, logs, or audit details.
type SaveTargetRequest struct {
	ID              string
	Name            string
	Kind            targets.Kind
	ExternalDisk    *targets.ExternalDiskConfig
	NAS             *targets.NASConfig
	S3              *targets.S3Config
	Git             *targets.GitConfig
	Secret          secrets.Secret // write-only; empty keeps existing secret on update
	ExtraRecipients []string
	Enabled         bool
	ExpectedVersion int64 // required on update when > 0
	Actor           string
}

// ListTargets returns every configured row in `backup_target` ordered by name ASC (Master Plan C22).
func (m *Manager) ListTargets(ctx context.Context) ([]Target, error) {
	return m.queryTargets(ctx, false)
}

// ListEnabledTargets returns every enabled row in `backup_target` ordered by name ASC (Master Plan C22).
func (m *Manager) ListEnabledTargets(ctx context.Context) ([]Target, error) {
	return m.queryTargets(ctx, true)
}

func (m *Manager) queryTargets(ctx context.Context, enabledOnly bool) ([]Target, error) {
	q := `SELECT id, name, kind, config_json, secret_ref, recipients_json, enabled,
	             last_test_at, last_test_result, last_backup_at,
	             last_restore_test_at, last_restore_test_result,
	             created_by, created_at, version, updated_at
	        FROM backup_target`
	if enabledOnly {
		q += ` WHERE enabled = 1`
	}
	q += ` ORDER BY name ASC, id ASC`

	var out []Target
	err := m.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, q)
		if err != nil {
			return fmt.Errorf("backup: list backup_target: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			t, serr := scanTargetRow(rows)
			if serr != nil {
				return serr
			}
			t.SecretSet = m.secretExists(t.SecretRef)
			out = append(out, t)
		}
		return rows.Err()
	})
	return out, err
}

// GetTarget loads a single row from `backup_target` by id.
func (m *Manager) GetTarget(ctx context.Context, id string) (Target, error) {
	var t Target
	err := m.store.Read(ctx, func(r *store.Reader) error {
		row := r.QueryRowContext(ctx,
			`SELECT id, name, kind, config_json, secret_ref, recipients_json, enabled,
			        last_test_at, last_test_result, last_backup_at,
			        last_restore_test_at, last_restore_test_result,
			        created_by, created_at, version, updated_at
			   FROM backup_target WHERE id = ?`, id)
		var serr error
		t, serr = scanTargetRow(row)
		return serr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return Target{}, fmt.Errorf("%w: target %q", ErrNotFound, id)
	}
	if err != nil {
		return Target{}, err
	}
	t.SecretSet = m.secretExists(t.SecretRef)
	return t, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanTargetRow(s rowScanner) (Target, error) {
	var t Target
	var kindStr string
	var secretRef sql.NullString
	var recipJSON string
	var enabledInt int
	var lastTestAt, lastBackupAt, lastRestoreAt, updatedAt sql.NullInt64
	var lastTestRes, lastRestoreRes sql.NullString

	err := s.Scan(
		&t.ID, &t.Name, &kindStr, &t.ConfigJSON, &secretRef, &recipJSON, &enabledInt,
		&lastTestAt, &lastTestRes, &lastBackupAt,
		&lastRestoreAt, &lastRestoreRes,
		&t.CreatedBy, &t.CreatedAt, &t.Version, &updatedAt,
	)
	if err != nil {
		return Target{}, err
	}
	t.Kind = targets.Kind(kindStr)
	if secretRef.Valid {
		t.SecretRef = secretRef.String
	}
	t.Enabled = enabledInt != 0
	if lastTestAt.Valid {
		t.LastTestAt = lastTestAt.Int64
	}
	if lastTestRes.Valid && strings.TrimSpace(lastTestRes.String) != "" {
		var tr targets.TestResult
		if json.Unmarshal([]byte(lastTestRes.String), &tr) == nil {
			t.LastTestResult = &tr
		}
	}
	if lastBackupAt.Valid {
		t.LastBackupAt = lastBackupAt.Int64
	}
	if lastRestoreAt.Valid {
		t.LastRestoreTestAt = lastRestoreAt.Int64
	}
	if lastRestoreRes.Valid && strings.TrimSpace(lastRestoreRes.String) != "" {
		var tr targets.TestResult
		if json.Unmarshal([]byte(lastRestoreRes.String), &tr) == nil {
			t.LastRestoreTestResult = &tr
		}
	}
	if updatedAt.Valid {
		t.UpdatedAt = updatedAt.Int64
	}
	if strings.TrimSpace(recipJSON) != "" {
		if uerr := json.Unmarshal([]byte(recipJSON), &t.ExtraRecipients); uerr != nil {
			return Target{}, fmt.Errorf("backup: decode recipients_json for %s: %w", t.ID, uerr)
		}
	}
	if t.ExtraRecipients == nil {
		t.ExtraRecipients = []string{}
	}
	return t, nil
}

// SaveTarget creates or updates an off-site backup target in SQLite, encrypts any supplied
// write-only credential via secrets.Store (never storing secrets in SQLite), and records audit rows.
func (m *Manager) SaveTarget(ctx context.Context, req SaveTargetRequest) (Target, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return Target{}, fmt.Errorf("%w: target name is required", ErrInvalidConfig)
	}
	if !req.Kind.Valid() {
		return Target{}, fmt.Errorf("%w: invalid target kind %q", ErrInvalidConfig, req.Kind)
	}
	spec := targets.TargetSpec{
		ID:           req.ID,
		Name:         name,
		Kind:         req.Kind,
		HubID:        m.hubID,
		ExternalDisk: req.ExternalDisk,
		NAS:          req.NAS,
		S3:           req.S3,
		Git:          req.Git,
	}
	cfgJSON, err := targets.EncodeConfig(spec)
	if err != nil {
		return Target{}, err
	}

	// Validate every extra age recipient up front.
	cleanRecips := make([]string, 0, len(req.ExtraRecipients))
	seen := make(map[string]struct{}, len(req.ExtraRecipients))
	for _, r := range req.ExtraRecipients {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		if err := m.encrypter.ValidateRecipient(r); err != nil {
			return Target{}, err
		}
		if _, dup := seen[r]; dup {
			continue
		}
		seen[r] = struct{}{}
		cleanRecips = append(cleanRecips, r)
	}
	recipBytes, err := json.Marshal(cleanRecips)
	if err != nil {
		return Target{}, fmt.Errorf("backup: marshal recipients: %w", err)
	}

	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = "system"
	}
	nowMs := m.now().UTC().UnixMilli()
	isCreate := strings.TrimSpace(req.ID) == ""
	id := strings.TrimSpace(req.ID)
	if isCreate {
		id = "bkt_" + ulid.Make().String()
	}

	var existing *Target
	if !isCreate {
		cur, gerr := m.GetTarget(ctx, id)
		if gerr != nil {
			return Target{}, gerr
		}
		existing = &cur
		if req.ExpectedVersion > 0 && cur.Version != req.ExpectedVersion {
			return Target{}, fmt.Errorf("%w: expected version %d, current %d", ErrVersionConflict, req.ExpectedVersion, cur.Version)
		}
		// On disk-small, disabling the last enabled off-site target is refused (Master Plan C22).
		if m.retention.OffsiteRequired && cur.Enabled && !req.Enabled {
			enabled, lerr := m.ListEnabledTargets(ctx)
			if lerr != nil {
				return Target{}, lerr
			}
			if len(enabled) <= 1 {
				return Target{}, ErrLastOffsiteTarget
			}
		}
	}

	// Write-only secret storage via internal/secrets (never touches SQLite).
	secretRef := ""
	if existing != nil {
		secretRef = existing.SecretRef
	}
	secretChanged := false
	if !req.Secret.IsEmpty() {
		if m.secrets == nil {
			return Target{}, fmt.Errorf("%w: secrets store is required for target credentials", ErrInvalidConfig)
		}
		secretRef = "backup/" + id
		if err := m.secrets.Put(ctx, secretRef, req.Secret); err != nil {
			return Target{}, fmt.Errorf("backup: store target secret: %w", err)
		}
		secretChanged = true
	}

	enabledInt := 0
	if req.Enabled {
		enabledInt = 1
	}

	var savedVersion int64 = 1
	oldAudit := targetAuditSnapshot(existing)
	recipientsChanged := false
	if existing == nil {
		recipientsChanged = len(cleanRecips) > 0
	} else {
		recipientsChanged = !slices.Equal(existing.ExtraRecipients, cleanRecips)
	}
	err = m.store.Tx(ctx, func(w *store.Writer) error {
		if isCreate {
			_, ierr := w.ExecContext(ctx,
				`INSERT INTO backup_target
				 (id, name, kind, config_json, secret_ref, recipients_json, enabled, created_by, created_at, version, updated_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?)`,
				id, name, string(req.Kind), cfgJSON, nullableString(secretRef), string(recipBytes),
				enabledInt, actor, nowMs, nowMs,
			)
			if ierr != nil {
				return fmt.Errorf("backup: insert backup_target %s: %w", name, ierr)
			}
		} else {
			savedVersion = existing.Version + 1
			resetTest := existing.Kind != req.Kind || existing.ConfigJSON != cfgJSON || secretChanged
			var (
				res  sql.Result
				uerr error
			)
			if resetTest {
				res, uerr = w.ExecContext(ctx,
					`UPDATE backup_target
					    SET name = ?, kind = ?, config_json = ?, secret_ref = ?,
					        recipients_json = ?, enabled = ?,
					        last_test_at = NULL, last_test_result = NULL,
					        version = ?, updated_at = ?
					  WHERE id = ? AND version = ?`,
					name, string(req.Kind), cfgJSON, nullableString(secretRef),
					string(recipBytes), enabledInt, savedVersion, nowMs,
					id, existing.Version,
				)
			} else {
				res, uerr = w.ExecContext(ctx,
					`UPDATE backup_target
					    SET name = ?, kind = ?, config_json = ?, secret_ref = ?,
					        recipients_json = ?, enabled = ?, version = ?, updated_at = ?
					  WHERE id = ? AND version = ?`,
					name, string(req.Kind), cfgJSON, nullableString(secretRef),
					string(recipBytes), enabledInt, savedVersion, nowMs,
					id, existing.Version,
				)
			}
			if uerr != nil {
				return fmt.Errorf("backup: update backup_target %s: %w", id, uerr)
			}
			affected, _ := res.RowsAffected()
			if affected == 0 {
				return ErrVersionConflict
			}
		}

		// Record atomic audit entries when TxAuditSink is available.
		details := map[string]any{
			"target_id":   id,
			"name":        name,
			"kind":        string(req.Kind),
			"enabled":     req.Enabled,
			"secret_ref":  secretRef,
			"secret_set":  secretRef != "",
			"version":     savedVersion,
			"extra_count": len(cleanRecips),
		}
		if secretChanged {
			details["secret_changed"] = true
			details["credential_status"] = "changed"
		}
		if err := m.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor,
			Action: AuditSettingChanged,
			Target: "backup_target:" + id,
			Details: map[string]any{
				"key":            "backup_target",
				"target_id":      id,
				"old":            oldAudit,
				"new":            details,
				"secret_changed": secretChanged,
			},
		}); err != nil {
			return err
		}
		if err := m.recordAuditTx(ctx, w, AuditEvent{
			Actor:   actor,
			Action:  AuditTargetSaved,
			Target:  id,
			Details: details,
		}); err != nil {
			return err
		}
		if recipientsChanged {
			if err := m.recordAuditTx(ctx, w, AuditEvent{
				Actor:  actor,
				Action: AuditRecipientsChanged,
				Target: id,
				Details: map[string]any{
					"target_id":   id,
					"name":        name,
					"extra_count": len(cleanRecips),
				},
			}); err != nil {
				return err
			}
		}
		if existing != nil && existing.Enabled != req.Enabled {
			act := AuditTargetDisabled
			if req.Enabled {
				act = AuditTargetEnabled
			}
			if err := m.recordAuditTx(ctx, w, AuditEvent{
				Actor:  actor,
				Action: act,
				Target: id,
				Details: map[string]any{
					"name":    name,
					"enabled": req.Enabled,
				},
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Target{}, err
	}
	// If AuditSink is not TxAuditSink, record outside transaction.
	if m.audit != nil {
		if _, isTx := m.audit.(TxAuditSink); !isTx {
			details := map[string]any{
				"target_id":   id,
				"name":        name,
				"kind":        string(req.Kind),
				"enabled":     req.Enabled,
				"secret_ref":  secretRef,
				"secret_set":  secretRef != "",
				"version":     savedVersion,
				"extra_count": len(cleanRecips),
			}
			if secretChanged {
				details["secret_changed"] = true
				details["secret_status"] = "[secret changed]"
			}
			m.recordAuditBestEffort(ctx, AuditEvent{
				Actor:   actor,
				Action:  AuditTargetSaved,
				Target:  id,
				Details: details,
			})
		}
	}
	return m.GetTarget(ctx, id)
}

// DeleteTarget removes a target row from `backup_target` and deletes its stored credential.
// Copies already written to the target are left untouched (Master Plan 11.7, C22).
// Refuses deleting the last enabled target on disk-small (ErrLastOffsiteTarget).
func (m *Manager) DeleteTarget(ctx context.Context, id, actor string) error {
	cur, err := m.GetTarget(ctx, id)
	if err != nil {
		return err
	}
	if m.retention.OffsiteRequired && cur.Enabled {
		enabled, lerr := m.ListEnabledTargets(ctx)
		if lerr != nil {
			return lerr
		}
		if len(enabled) <= 1 {
			return ErrLastOffsiteTarget
		}
	}
	if strings.TrimSpace(actor) == "" {
		actor = "system"
	}
	err = m.store.Tx(ctx, func(w *store.Writer) error {
		if _, derr := w.ExecContext(ctx, `DELETE FROM backup_target WHERE id = ?`, id); derr != nil {
			return fmt.Errorf("backup: delete backup_target %s: %w", id, derr)
		}
		if err := m.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor,
			Action: AuditSettingChanged,
			Target: "backup_target:" + id,
			Details: map[string]any{
				"key":       "backup_target",
				"target_id": id,
				"old":       targetAuditSnapshot(&cur),
				"new":       map[string]any{"deleted": true},
			},
		}); err != nil {
			return err
		}
		return m.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor,
			Action: AuditTargetDeleted,
			Target: id,
			Details: map[string]any{
				"name": cur.Name,
				"kind": string(cur.Kind),
			},
		})
	})
	if err != nil {
		return err
	}
	if m.audit != nil {
		if _, isTx := m.audit.(TxAuditSink); !isTx {
			m.recordAuditBestEffort(ctx, AuditEvent{
				Actor:  actor,
				Action: AuditTargetDeleted,
				Target: id,
				Details: map[string]any{
					"name": cur.Name,
					"kind": string(cur.Kind),
				},
			})
		}
	}
	if cur.SecretRef != "" && m.secrets != nil {
		if serr := m.secrets.Delete(ctx, cur.SecretRef); serr != nil {
			m.logger.Warn("backup: failed to remove secret for deleted target", "target_id", id, "err", serr)
		}
	}
	return nil
}

func (m *Manager) updateTargetTestResult(ctx context.Context, id string, res targets.TestResult) error {
	raw, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return m.store.Tx(ctx, func(w *store.Writer) error {
		_, uerr := w.ExecContext(ctx,
			`UPDATE backup_target SET last_test_at = ?, last_test_result = ?, updated_at = ? WHERE id = ?`,
			res.CheckedAt, string(raw), m.now().UTC().UnixMilli(), id)
		return uerr
	})
}

func (m *Manager) updateTargetBackupAt(ctx context.Context, id string, atMs int64) error {
	return m.store.Tx(ctx, func(w *store.Writer) error {
		_, uerr := w.ExecContext(ctx,
			`UPDATE backup_target SET last_backup_at = ?, updated_at = ? WHERE id = ?`,
			atMs, m.now().UTC().UnixMilli(), id)
		return uerr
	})
}

func (m *Manager) updateTargetRestoreTestResult(ctx context.Context, id string, res targets.TestResult) error {
	raw, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return m.store.Tx(ctx, func(w *store.Writer) error {
		_, uerr := w.ExecContext(ctx,
			`UPDATE backup_target SET last_restore_test_at = ?, last_restore_test_result = ?, updated_at = ? WHERE id = ?`,
			res.CheckedAt, string(raw), m.now().UTC().UnixMilli(), id)
		return uerr
	})
}

// ImportLegacyOffsiteTarget performs the one-time v5 -> v6 import of the removed config key
// `backup.offsite.target` (WP-013 step 6, ADR 0023, Master Plan C9):
// it converts a recognized legacy target string into a DISABLED `backup_target` row (idempotent),
// audits `setting.changed`, and raises an info alert so an admin can verify credentials and enable it.
func (m *Manager) ImportLegacyOffsiteTarget(ctx context.Context, rawTarget, actor string) (bool, *Target, error) {
	raw := strings.TrimSpace(rawTarget)
	if raw == "" {
		return false, nil, nil
	}
	if strings.TrimSpace(actor) == "" {
		actor = "system"
	}
	m.logger.Warn("config key backup.offsite.target removed in v6; importing as disabled backup_target",
		"key", "backup.offsite.target")

	const legacyName = "legacy-offsite-import"
	existing, err := m.ListTargets(ctx)
	if err != nil {
		return false, nil, err
	}
	for i := range existing {
		if existing[i].Name == legacyName {
			return false, &existing[i], nil
		}
	}

	req, err := parseLegacyTargetString(legacyName, raw, actor)
	if err != nil {
		return false, nil, err
	}
	// Imported legacy targets always start disabled until tested in P18 (Master Plan C9, ADR 0023).
	req.Enabled = false

	saved, err := m.SaveTarget(ctx, req)
	if err != nil {
		return false, nil, err
	}

	m.recordAuditBestEffort(ctx, AuditEvent{
		Actor:  actor,
		Action: AuditSettingChanged,
		Target: "backup.offsite.target",
		Details: map[string]any{
			"key":       "backup.offsite.target",
			"old":       "[legacy config present]",
			"new":       "backup_target:" + saved.ID + " (disabled)",
			"target_id": saved.ID,
			"kind":      string(saved.Kind),
		},
	})
	m.raiseAlertBestEffort(ctx, Alert{
		Kind:       AlertKindLegacyConfig,
		Severity:   SeverityInfo,
		Source:     "backup",
		SubjectRef: saved.ID,
		DedupeKey:  "backup_legacy_config_imported:" + saved.ID,
		Detail: map[string]any{
			"target_id": saved.ID,
			"name":      saved.Name,
			"kind":      string(saved.Kind),
			"message":   "Legacy backup.offsite.target imported as disabled backup_target; test and enable in P18.",
		},
	})
	return true, &saved, nil
}

func parseLegacyTargetString(name, raw, actor string) (SaveTargetRequest, error) {
	lower := strings.ToLower(raw)
	switch {
	case strings.HasPrefix(lower, "s3://"):
		// s3://bucket/optional/prefix
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return SaveTargetRequest{}, fmt.Errorf("%w: invalid legacy s3 target", ErrInvalidConfig)
		}
		return SaveTargetRequest{
			Name:  name,
			Kind:  targets.KindS3,
			Actor: actor,
			S3: &targets.S3Config{
				Endpoint:    "https://s3.amazonaws.com",
				Bucket:      u.Host,
				Prefix:      strings.Trim(u.Path, "/"),
				Region:      "us-east-1",
				AccessKeyID: "configure-in-p18",
			},
		}, nil
	case strings.HasPrefix(lower, "smb://") || strings.HasPrefix(lower, "cifs://"):
		return SaveTargetRequest{
			Name:  name,
			Kind:  targets.KindNAS,
			Actor: actor,
			NAS:   &targets.NASConfig{Protocol: "smb", Path: raw},
		}, nil
	case strings.HasPrefix(lower, "nfs://") || (strings.Contains(raw, ":/") && !strings.HasPrefix(raw, "/")):
		return SaveTargetRequest{
			Name:  name,
			Kind:  targets.KindNAS,
			Actor: actor,
			NAS:   &targets.NASConfig{Protocol: "nfs", Path: raw},
		}, nil
	case strings.HasPrefix(lower, "git@") || strings.HasPrefix(lower, "ssh://") || strings.HasSuffix(lower, ".git"):
		return SaveTargetRequest{
			Name:  name,
			Kind:  targets.KindGit,
			Actor: actor,
			Git:   &targets.GitConfig{URL: raw},
		}, nil
	case filepath.IsAbs(raw):
		return SaveTargetRequest{
			Name:         name,
			Kind:         targets.KindExternalDisk,
			Actor:        actor,
			ExternalDisk: &targets.ExternalDiskConfig{MountPath: raw},
		}, nil
	default:
		return SaveTargetRequest{}, fmt.Errorf("%w: unrecognized legacy backup.offsite.target format", ErrInvalidConfig)
	}
}

func (m *Manager) loadTargetCredentials(ctx context.Context, t Target) (targets.Credentials, error) {
	if t.SecretRef == "" {
		return targets.Credentials{}, nil
	}
	if m.secrets == nil {
		return targets.Credentials{}, fmt.Errorf("%w: secrets store not configured", ErrInvalidConfig)
	}
	sec, err := m.secrets.Get(ctx, t.SecretRef)
	if err != nil {
		return targets.Credentials{}, fmt.Errorf("backup: load secret for target %s: %w", t.ID, err)
	}
	return targets.Credentials{Value: sec}, nil
}

func (m *Manager) secretExists(ref string) bool {
	if ref == "" || m.secrets == nil {
		return false
	}
	ok, err := m.secrets.Exists(ref)
	return err == nil && ok
}

func nullableString(s string) sql.NullString {
	if strings.TrimSpace(s) == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

// --- Durable off-site copy ledger ($GH/backups/state/copies.json) ---

type copyLedger struct {
	Copies []CopyRecord `json:"copies"`
}

func (m *Manager) copyLedgerPath() string {
	return filepath.Join(m.backupsDir, "state", "copies.json")
}

func (m *Manager) loadCopyLedger() copyLedger {
	m.ledgerMu.Lock()
	defer m.ledgerMu.Unlock()
	raw, err := os.ReadFile(m.copyLedgerPath())
	if err != nil {
		return copyLedger{}
	}
	var cl copyLedger
	if json.Unmarshal(raw, &cl) != nil {
		return copyLedger{}
	}
	return cl
}

func (m *Manager) recordCopy(rec CopyRecord) error {
	m.ledgerMu.Lock()
	defer m.ledgerMu.Unlock()
	var cl copyLedger
	if raw, err := os.ReadFile(m.copyLedgerPath()); err == nil {
		_ = json.Unmarshal(raw, &cl)
	}
	replaced := false
	for i := range cl.Copies {
		if cl.Copies[i].SetID == rec.SetID && cl.Copies[i].TargetID == rec.TargetID {
			cl.Copies[i] = rec
			replaced = true
			break
		}
	}
	if !replaced {
		cl.Copies = append(cl.Copies, rec)
	}
	return writeJSONFileAtomic(m.copyLedgerPath(), cl)
}

// CopyRecords returns the durable history of off-site copy attempts and verifications.
func (m *Manager) CopyRecords() []CopyRecord {
	cl := m.loadCopyLedger()
	return cl.Copies
}

func (m *Manager) hasVerifiedOffsiteCopy(setID string) bool {
	cl := m.loadCopyLedger()
	for _, c := range cl.Copies {
		if c.SetID == setID && c.State == "verified" {
			return true
		}
	}
	return false
}
