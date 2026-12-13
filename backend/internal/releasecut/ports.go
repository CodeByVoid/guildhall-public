package releasecut

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// AppRegistryLoader loads `registry/apps/<app>.yaml` for a given app key.
type AppRegistryLoader interface {
	LoadAppManifest(ctx context.Context, appKey string) (AppManifest, error)
}

// FSAppRegistryLoader reads `registry/apps/<app>.yaml` from a devinfo checkout directory.
type FSAppRegistryLoader struct {
	DevinfoRoot string
}

// LoadAppManifest reads and parses `<DevinfoRoot>/registry/apps/<appKey>.yaml`.
func (l FSAppRegistryLoader) LoadAppManifest(_ context.Context, appKey string) (AppManifest, error) {
	key := strings.TrimSpace(appKey)
	if key == "" || strings.ContainsAny(key, `/\..`) {
		return AppManifest{}, &WireError{Reason: ReasonInvalidArgument, Message: fmt.Sprintf("invalid app key %q", appKey)}
	}
	path := filepath.Join(l.DevinfoRoot, "registry", "apps", key+".yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return AppManifest{}, &WireError{Reason: ReasonAppNotFound, Message: fmt.Sprintf("app manifest %s not found", key), Err: err}
		}
		return AppManifest{}, fmt.Errorf("releasecut: read %s: %w", path, err)
	}
	var m AppManifest
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return AppManifest{}, fmt.Errorf("releasecut: parse %s: %w", path, err)
	}
	if m.Key == "" {
		m.Key = key
	}
	return m, nil
}

// PlatformVersionReader optionally inspects app repository per-platform version files
// (Info.plist, build.gradle, Package.appxmanifest) to confirm no drift against the registry.
type PlatformVersionReader interface {
	ReadPlatformVersions(ctx context.Context, appKey string, platforms []Platform) (map[Platform]string, error)
}

// DeveloperAccountChecker verifies whether a platform developer account is `confirmed` in P19 (R44).
type DeveloperAccountChecker interface {
	CheckConfirmed(ctx context.Context, storePlatform, accountKey string) (status string, confirmed bool, err error)
}

// SQLiteDeveloperAccountChecker reads SQLite table `developer_account` via *store.Store.
type SQLiteDeveloperAccountChecker struct {
	Store *store.Store
}

// CheckConfirmed returns the account status from `developer_account` and whether status == "confirmed".
func (c SQLiteDeveloperAccountChecker) CheckConfirmed(ctx context.Context, storePlatform, accountKey string) (string, bool, error) {
	if c.Store == nil {
		return "unconfigured", false, nil
	}
	var status string
	err := c.Store.Read(ctx, func(r *store.Reader) error {
		var qerr error
		if strings.TrimSpace(accountKey) != "" {
			qerr = r.QueryRowContext(ctx,
				`SELECT status FROM developer_account WHERE platform = ? AND account_key = ? LIMIT 1`,
				storePlatform, accountKey).Scan(&status)
		} else {
			qerr = r.QueryRowContext(ctx,
				`SELECT status FROM developer_account WHERE platform = ? ORDER BY CASE WHEN status = 'confirmed' THEN 0 ELSE 1 END, id LIMIT 1`,
				storePlatform).Scan(&status)
		}
		if errors.Is(qerr, sql.ErrNoRows) {
			status = "unconfigured"
			return nil
		}
		return qerr
	})
	if err != nil {
		return "", false, fmt.Errorf("releasecut: query developer_account (%s/%s): %w", storePlatform, accountKey, err)
	}
	return status, status == "confirmed", nil
}

// BuildCounter allocates monotonically increasing hub build numbers (Master Plan Part 22.9).
type BuildCounter interface {
	Next(ctx context.Context, counterKey string) (int64, error)
}

// SQLiteBuildCounter atomically allocates strictly increasing build numbers from `build_counters`.
type SQLiteBuildCounter struct {
	Store *store.Store
	Now   func() time.Time
}

// Next increments and returns the next monotonic build number for counterKey.
func (c SQLiteBuildCounter) Next(ctx context.Context, counterKey string) (int64, error) {
	if c.Store == nil {
		return 0, errors.New("releasecut: store is required for SQLiteBuildCounter")
	}
	nowFn := c.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	nowMs := nowFn().UTC().UnixMilli()
	var allocated int64
	err := c.Store.Tx(ctx, func(w *store.Writer) error {
		var cur int64
		qerr := w.QueryRowContext(ctx,
			`SELECT next_value FROM build_counters WHERE counter_key = ?`, counterKey).Scan(&cur)
		switch {
		case errors.Is(qerr, sql.ErrNoRows):
			allocated = 1
			_, err := w.ExecContext(ctx,
				`INSERT INTO build_counters (counter_key, next_value, updated_at) VALUES (?, ?, ?)`,
				counterKey, allocated+1, nowMs)
			return err
		case qerr != nil:
			return qerr
		default:
			if cur < 1 {
				cur = 1
			}
			allocated = cur
			_, err := w.ExecContext(ctx,
				`UPDATE build_counters SET next_value = ?, updated_at = ? WHERE counter_key = ?`,
				allocated+1, nowMs, counterKey)
			return err
		}
	})
	if err != nil {
		return 0, fmt.Errorf("releasecut: allocate build number for %q: %w", counterKey, err)
	}
	return allocated, nil
}

// TagRequest describes a release tag to create and push through the outbox (Master Plan Part 23.1).
type TagRequest struct {
	AppKey  string
	Version string
	Tag     string
	Channel Channel
	RepoRef string
	ActorID string
}

// TagPublisher creates and pushes release tag `v<version>`.
type TagPublisher interface {
	PublishTag(ctx context.Context, req TagRequest) error
}

// JobSubmitRequest describes one per-platform `release` job to submit to the build queue.
type JobSubmitRequest struct {
	AppKey           string
	Platform         Platform
	Channel          Channel
	StoreTrack       string
	MarketingVersion string
	BuildNumber      int64
	Tag              string
	DevinfoCommit    string
	ThreadID         string
	ActorID          string
}

// JobSubmitter submits a `release` job for one platform and returns the created `job_<ulid>` ID.
type JobSubmitter interface {
	SubmitReleaseJob(ctx context.Context, req JobSubmitRequest) (jobID string, err error)
}

// PreReleaseGate provides pre-release checklist status (tests, devinfo verify, expiries > 30d, notes).
type PreReleaseGate interface {
	EvaluatePreRelease(ctx context.Context, appKey, version string) (PreReleaseStatus, error)
}

// ChecklistPublisher publishes the release checklist card to the release thread / Feishu mirror.
// Note: method intentionally uses domain name PublishReleaseChecklist (not an alert send call).
type ChecklistPublisher interface {
	PublishReleaseChecklist(ctx context.Context, threadID string, card map[string]any) error
}

// AuditSink records release-cut audit rows without leaking secrets.
type AuditSink interface {
	Record(ctx context.Context, actor, action, target string, details map[string]any) error
}

type auditLogAdapter struct {
	log *audit.Log
}

// NewAuditAdapter wraps *audit.Log onto AuditSink.
func NewAuditAdapter(l *audit.Log) AuditSink {
	if l == nil {
		return nil
	}
	return auditLogAdapter{log: l}
}

func (a auditLogAdapter) Record(ctx context.Context, actor, action, target string, details map[string]any) error {
	_, err := a.log.Record(ctx, actor, action, target, details)
	return err
}
