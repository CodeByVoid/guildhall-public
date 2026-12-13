package releasecut

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Deps bundles the external ports for Service.
type Deps struct {
	Store          *store.Store
	Registry       AppRegistryLoader
	VersionReader  PlatformVersionReader
	Accounts       DeveloperAccountChecker
	Counter        BuildCounter
	Tags           TagPublisher
	Jobs           JobSubmitter
	PreReleaseGate PreReleaseGate
	ChecklistPub   ChecklistPublisher
	Audit          AuditSink
	Now            func() time.Time
}

// Service implements WP-501 release cutting, channel track mapping, uniform marketing version
// validation, V6 developer-account confirmation verification, build number issuance, job
// submission, and Feishu release checklist card creation.
type Service struct {
	deps Deps
	now  func() time.Time
}

// New creates a releasecut Service.
func New(deps Deps) (*Service, error) {
	if deps.Registry == nil {
		return nil, errors.New("releasecut: Registry loader is required")
	}
	if deps.Jobs == nil {
		return nil, errors.New("releasecut: JobSubmitter is required")
	}
	if deps.Accounts == nil && deps.Store != nil {
		deps.Accounts = SQLiteDeveloperAccountChecker{Store: deps.Store}
	}
	if deps.Counter == nil && deps.Store != nil {
		deps.Counter = SQLiteBuildCounter{Store: deps.Store, Now: deps.Now}
	}
	if deps.Counter == nil {
		return nil, errors.New("releasecut: BuildCounter or Store is required")
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Service{deps: deps, now: nowFn}, nil
}

// EnsureSchema creates the idempotent optional `release` table (Master Plan Part 23.1) when Store is configured.
func (s *Service) EnsureSchema(ctx context.Context) error {
	if s.deps.Store == nil {
		return nil
	}
	return s.deps.Store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			CREATE TABLE IF NOT EXISTS release (
				id TEXT PRIMARY KEY,
				app_key TEXT NOT NULL,
				version TEXT NOT NULL,
				channel TEXT NOT NULL,
				thread_id TEXT NOT NULL DEFAULT '',
				state TEXT NOT NULL,
				checklist_json TEXT NOT NULL,
				started_by TEXT NOT NULL,
				started_at INTEGER NOT NULL
			)`)
		if err != nil {
			return fmt.Errorf("releasecut: create release table: %w", err)
		}
		_, err = w.ExecContext(ctx, `
			CREATE INDEX IF NOT EXISTS release_app_version ON release(app_key, version, started_at)`)
		return err
	})
}

// CutRelease validates uniform marketing version across all platforms of app in
// `registry/apps/<app>.yaml`, checks developer accounts are `confirmed`, tags `v<version>`,
// allocates strictly increasing build numbers from `build_counters`, submits one `release` job
// per platform, builds (and optionally publishes) the Feishu release checklist card, and persists
// the release record.
func (s *Service) CutRelease(ctx context.Context, in CutReleaseInput) (*CutReleaseResult, error) {
	appKey := strings.TrimSpace(in.AppKey)
	version := strings.TrimSpace(in.Version)
	if appKey == "" {
		return nil, &WireError{Reason: ReasonInvalidArgument, Message: "app_key is required"}
	}
	if err := ValidateSemVer(version); err != nil {
		return nil, err
	}
	ch := in.Channel
	if ch == "" {
		ch = ChannelProd
	}
	tracks, err := TrackMapping(ch)
	if err != nil {
		return nil, err
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" {
		actor = "guildctl"
	}

	// 1. Load registry/apps/<app>.yaml and inspect declared platforms.
	manifest, err := s.deps.Registry.LoadAppManifest(ctx, appKey)
	if err != nil {
		return nil, err
	}
	platforms := manifest.PlatformsDeclared()
	if len(platforms) == 0 {
		return nil, &WireError{
			Reason:  ReasonNoPlatforms,
			Message: fmt.Sprintf("app %q declares no release platforms", appKey),
		}
	}

	// 2. Enforce single shared marketing version across the registry and every platform.
	if err := s.verifyUniformVersion(ctx, manifest, version, platforms); err != nil {
		return nil, err
	}

	// 3. Verify platform developer accounts are `confirmed` in P19 (V6, R44).
	accounts, err := s.verifyDeveloperAccounts(ctx, manifest, platforms, ch, in.RequireWindowsConfirmed)
	if err != nil {
		return nil, err
	}

	// 4. Evaluate pre-release checklist items.
	preStatus := PreReleaseStatus{
		TestsGreen:       true,
		DevinfoVerifyOK:  true,
		ExpiriesGT30Days: true,
		NotesDrafted:     true,
	}
	if s.deps.PreReleaseGate != nil {
		preStatus, err = s.deps.PreReleaseGate.EvaluatePreRelease(ctx, appKey, version)
		if err != nil {
			return nil, fmt.Errorf("releasecut: evaluate pre-release gate: %w", err)
		}
	}
	if in.EnforcePreReleaseGates {
		if !preStatus.TestsGreen || !preStatus.DevinfoVerifyOK || !preStatus.ExpiriesGT30Days || !preStatus.NotesDrafted {
			return nil, &WireError{
				Reason:  ReasonPreReleaseCheckFailed,
				Message: fmt.Sprintf("pre-release gates incomplete (tests=%v, devinfo_verify=%v, expiries_gt_30d=%v, notes=%v)", preStatus.TestsGreen, preStatus.DevinfoVerifyOK, preStatus.ExpiriesGT30Days, preStatus.NotesDrafted),
			}
		}
	}

	// 5. Tag v<version> through TagPublisher (outbox).
	tag := "v" + version
	if s.deps.Tags != nil {
		if err := s.deps.Tags.PublishTag(ctx, TagRequest{
			AppKey:  appKey,
			Version: version,
			Tag:     tag,
			Channel: ch,
			RepoRef: in.RepoRef,
			ActorID: actor,
		}); err != nil {
			return nil, fmt.Errorf("releasecut: publish tag %s: %w", tag, err)
		}
	}

	// 6. Allocate increasing build numbers and submit one `release` job per platform.
	counterKey := strings.TrimSpace(manifest.Versioning.BuildCounter)
	if counterKey == "" {
		counterKey = appKey
	}
	jobs := make([]ReleaseJobSpec, 0, len(platforms))
	for _, plat := range platforms {
		buildNum, err := s.deps.Counter.Next(ctx, counterKey)
		if err != nil {
			return nil, fmt.Errorf("releasecut: next build number for %s/%s: %w", appKey, plat, err)
		}
		track := resolvePlatformTrack(manifest, plat, ch, tracks.Tracks[plat])
		jobID, err := s.deps.Jobs.SubmitReleaseJob(ctx, JobSubmitRequest{
			AppKey:           appKey,
			Platform:         plat,
			Channel:          ch,
			StoreTrack:       track,
			MarketingVersion: version,
			BuildNumber:      buildNum,
			Tag:              tag,
			DevinfoCommit:    preStatus.DevinfoCommit,
			ThreadID:         in.ThreadID,
			ActorID:          actor,
		})
		if err != nil {
			return nil, fmt.Errorf("releasecut: submit release job for %s/%s: %w", appKey, plat, err)
		}
		jobs = append(jobs, ReleaseJobSpec{
			JobID:            jobID,
			AppKey:           appKey,
			Platform:         plat,
			Channel:          ch,
			StoreTrack:       track,
			MarketingVersion: version,
			BuildNumber:      buildNum,
			Tag:              tag,
			Kind:             "release",
			DevinfoCommit:    preStatus.DevinfoCommit,
		})
	}

	// 7. Build release record and Feishu release checklist card.
	nowMs := s.now().UTC().UnixMilli()
	checklist := buildChecklistItems(version, preStatus, accounts, jobs)
	rec := ReleaseRecord{
		ID:        "rel_" + ulid.Make().String(),
		AppKey:    appKey,
		Version:   version,
		Channel:   ch,
		Tag:       tag,
		ThreadID:  in.ThreadID,
		State:     "jobs_submitted",
		Checklist: checklist,
		Jobs:      jobs,
		Accounts:  accounts,
		StartedBy: actor,
		StartedAt: nowMs,
	}

	card := BuildReleaseChecklistCard(feishu.NormalizeLocale(in.Locale), rec)
	if s.deps.ChecklistPub != nil {
		if err := s.deps.ChecklistPub.PublishReleaseChecklist(ctx, in.ThreadID, card); err != nil {
			return nil, fmt.Errorf("releasecut: publish release checklist card: %w", err)
		}
		rec.CardPublished = true
	}

	// 8. Persist release row if store is wired.
	if s.deps.Store != nil {
		if err := s.persistRelease(ctx, rec); err != nil {
			return nil, err
		}
	}

	// 9. Audit release cut.
	if s.deps.Audit != nil {
		jobIDs := make([]string, 0, len(jobs))
		for _, j := range jobs {
			jobIDs = append(jobIDs, j.JobID)
		}
		_ = s.deps.Audit.Record(ctx, actor, AuditActionReleaseCut, rec.ID, map[string]any{
			"app_key":   appKey,
			"version":   version,
			"channel":   string(ch),
			"tag":       tag,
			"job_count": len(jobs),
			"job_ids":   jobIDs,
		})
	}

	return &CutReleaseResult{
		Release:       rec,
		Tag:           tag,
		Jobs:          jobs,
		ChecklistCard: card,
	}, nil
}

// GetRelease loads a persisted ReleaseRecord by ID from SQLite.
func (s *Service) GetRelease(ctx context.Context, id string) (ReleaseRecord, bool, error) {
	if s.deps.Store == nil {
		return ReleaseRecord{}, false, errors.New("releasecut: store not configured")
	}
	var (
		rec           ReleaseRecord
		channelStr    string
		checklistJSON string
		found         bool
	)
	err := s.deps.Store.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx, `
			SELECT id, app_key, version, channel, thread_id, state, checklist_json, started_by, started_at
			FROM release WHERE id = ?`, id).
			Scan(&rec.ID, &rec.AppKey, &rec.Version, &channelStr, &rec.ThreadID, &rec.State, &checklistJSON, &rec.StartedBy, &rec.StartedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil || !found {
		return ReleaseRecord{}, found, err
	}
	rec.Channel = Channel(channelStr)
	rec.Tag = "v" + rec.Version
	var stored struct {
		Checklist []ChecklistItem       `json:"checklist"`
		Jobs      []ReleaseJobSpec      `json:"jobs"`
		Accounts  []AccountConfirmation `json:"accounts"`
	}
	if err := json.Unmarshal([]byte(checklistJSON), &stored); err != nil {
		return ReleaseRecord{}, false, fmt.Errorf("releasecut: decode checklist_json for %s: %w", id, err)
	}
	rec.Checklist = stored.Checklist
	rec.Jobs = stored.Jobs
	rec.Accounts = stored.Accounts
	return rec, true, nil
}

func (s *Service) verifyUniformVersion(ctx context.Context, m AppManifest, want string, platforms []Platform) error {
	if strings.TrimSpace(m.Versioning.Marketing) != want {
		return &WireError{
			Reason:  ReasonVersionMismatch,
			Message: fmt.Sprintf("registry/apps/%s.yaml versioning.marketing is %q, want %q", m.Key, m.Versioning.Marketing, want),
		}
	}
	if m.Apple != nil && strings.TrimSpace(m.Apple.MarketingVersion) != "" && m.Apple.MarketingVersion != want {
		return &WireError{
			Reason:  ReasonVersionMismatch,
			Message: fmt.Sprintf("apple.marketing_version is %q, want %q", m.Apple.MarketingVersion, want),
		}
	}
	if m.Android != nil && strings.TrimSpace(m.Android.MarketingVersion) != "" && m.Android.MarketingVersion != want {
		return &WireError{
			Reason:  ReasonVersionMismatch,
			Message: fmt.Sprintf("android.marketing_version is %q, want %q", m.Android.MarketingVersion, want),
		}
	}
	if m.Windows != nil && strings.TrimSpace(m.Windows.MarketingVersion) != "" && m.Windows.MarketingVersion != want {
		return &WireError{
			Reason:  ReasonVersionMismatch,
			Message: fmt.Sprintf("windows.marketing_version is %q, want %q", m.Windows.MarketingVersion, want),
		}
	}
	for _, plat := range platforms {
		if pv, ok := m.Platforms[string(plat)]; ok && strings.TrimSpace(pv) != "" && pv != want {
			return &WireError{
				Reason:  ReasonVersionMismatch,
				Message: fmt.Sprintf("platform %s has marketing version %q in registry, want %q", plat, pv, want),
			}
		}
		if pv, ok := m.Versioning.PerPlatform[string(plat)]; ok && strings.TrimSpace(pv) != "" && pv != want {
			return &WireError{
				Reason:  ReasonVersionMismatch,
				Message: fmt.Sprintf("platform %s has versioning.per_platform %q, want %q", plat, pv, want),
			}
		}
	}
	if s.deps.VersionReader != nil {
		got, err := s.deps.VersionReader.ReadPlatformVersions(ctx, m.Key, platforms)
		if err != nil {
			return fmt.Errorf("releasecut: read platform versions: %w", err)
		}
		for _, plat := range platforms {
			if pv, ok := got[plat]; ok && strings.TrimSpace(pv) != want {
				return &WireError{
					Reason:  ReasonVersionMismatch,
					Message: fmt.Sprintf("platform %s source manifest version is %q, want %q", plat, pv, want),
				}
			}
		}
	}
	return nil
}

func (s *Service) verifyDeveloperAccounts(
	ctx context.Context,
	m AppManifest,
	platforms []Platform,
	ch Channel,
	requireWindowsConfirmed bool,
) ([]AccountConfirmation, error) {
	if s.deps.Accounts == nil {
		return nil, &WireError{
			Reason:  ReasonDeveloperAccountUnconfirm,
			Message: "developer account checker is not configured",
		}
	}
	results := make([]AccountConfirmation, 0, len(platforms))
	for _, plat := range platforms {
		storePlat := plat.StoreAccountPlatform()
		acctKey := accountKeyForPlatform(m, plat)
		status, confirmed, err := s.deps.Accounts.CheckConfirmed(ctx, storePlat, acctKey)
		if err != nil {
			return nil, fmt.Errorf("releasecut: check developer account for %s: %w", plat, err)
		}
		// V6 R44/R45: Apple and Google Play accounts must be confirmed for staging/prod releases;
		// Windows signing provider may be `none`/`self_signed_test` unless Store confirmation is required.
		mustConfirm := true
		if plat == PlatformWindows && !requireWindowsConfirmed {
			if m.Windows == nil || m.Windows.Distribution != "store" {
				mustConfirm = false
			}
		}
		if ch == ChannelDev {
			mustConfirm = false
		}
		if mustConfirm && !confirmed {
			return nil, &WireError{
				Reason: ReasonDeveloperAccountUnconfirm,
				Message: fmt.Sprintf("platform %s (%s account %q) status is %q; must be confirmed in P19 › Developer info and signing",
					plat, storePlat, acctKey, status),
			}
		}
		results = append(results, AccountConfirmation{
			Platform:   plat,
			StoreKind:  storePlat,
			AccountKey: acctKey,
			Status:     status,
			Confirmed:  confirmed,
		})
	}
	return results, nil
}

func accountKeyForPlatform(m AppManifest, plat Platform) string {
	switch plat {
	case PlatformIOS, PlatformIPadOS, PlatformMacOS:
		if m.Apple != nil {
			if m.Apple.AccountKey != "" {
				return m.Apple.AccountKey
			}
			return m.Apple.TeamID
		}
	case PlatformAndroid:
		if m.Android != nil {
			return m.Android.PlayAccount
		}
	case PlatformWindows:
		if m.Windows != nil {
			return m.Windows.AccountKey
		}
	}
	return ""
}

func resolvePlatformTrack(m AppManifest, plat Platform, ch Channel, fallback string) string {
	if plat == PlatformAndroid && m.Android != nil {
		if ch == ChannelStaging && strings.TrimSpace(m.Android.PlayTrackStaging) != "" {
			return m.Android.PlayTrackStaging
		}
		if ch == ChannelProd && strings.TrimSpace(m.Android.PlayTrackProd) != "" {
			return m.Android.PlayTrackProd
		}
	}
	return fallback
}

func buildChecklistItems(version string, pre PreReleaseStatus, accounts []AccountConfirmation, jobs []ReleaseJobSpec) []ChecklistItem {
	allConfirmed := true
	for _, a := range accounts {
		if a.StoreKind != "windows" && !a.Confirmed {
			allConfirmed = false
		}
	}
	return []ChecklistItem{
		{
			Key:     "version_uniform",
			LabelEN: "Uniform marketing version across all platforms",
			LabelZH: "各平台统一对外版本号",
			Done:    true,
			Detail:  version,
		},
		{
			Key:     "tests_green",
			LabelEN: "Automated tests green",
			LabelZH: "自动化测试全部通过",
			Done:    pre.TestsGreen,
		},
		{
			Key:     "devinfo_verify",
			LabelEN: "devinfo verify green on pinned commit",
			LabelZH: "devinfo verify 在固定提交上通过",
			Done:    pre.DevinfoVerifyOK,
			Detail:  pre.DevinfoCommit,
		},
		{
			Key:     "expiries_gt_30d",
			LabelEN: "Signing credentials valid for > 30 days",
			LabelZH: "签名凭据有效期大于 30 天",
			Done:    pre.ExpiriesGT30Days,
		},
		{
			Key:     "notes_drafted",
			LabelEN: "Release notes drafted",
			LabelZH: "发布说明已起草",
			Done:    pre.NotesDrafted,
			Detail:  pre.NotesSummary,
		},
		{
			Key:     "developer_accounts_confirmed",
			LabelEN: "Platform developer accounts confirmed in P19",
			LabelZH: "各平台开发者账号已在 P19 确认",
			Done:    allConfirmed,
		},
		{
			Key:     "release_jobs_submitted",
			LabelEN: "Per-platform release jobs submitted",
			LabelZH: "各平台发布任务已提交",
			Done:    len(jobs) > 0,
			Detail:  fmt.Sprintf("%d jobs", len(jobs)),
		},
	}
}

func (s *Service) persistRelease(ctx context.Context, rec ReleaseRecord) error {
	payload, err := json.Marshal(struct {
		Checklist []ChecklistItem       `json:"checklist"`
		Jobs      []ReleaseJobSpec      `json:"jobs"`
		Accounts  []AccountConfirmation `json:"accounts"`
	}{
		Checklist: rec.Checklist,
		Jobs:      rec.Jobs,
		Accounts:  rec.Accounts,
	})
	if err != nil {
		return fmt.Errorf("releasecut: encode checklist_json: %w", err)
	}
	return s.deps.Store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO release (id, app_key, version, channel, thread_id, state, checklist_json, started_by, started_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			rec.ID, rec.AppKey, rec.Version, string(rec.Channel), rec.ThreadID, rec.State,
			string(payload), rec.StartedBy, rec.StartedAt)
		if err != nil {
			return fmt.Errorf("releasecut: insert release %s: %w", rec.ID, err)
		}
		return nil
	})
}
