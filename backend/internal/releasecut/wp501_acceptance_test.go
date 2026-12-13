package releasecut_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/releasecut"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type recordingTagPublisher struct {
	tags []releasecut.TagRequest
}

func (p *recordingTagPublisher) PublishTag(_ context.Context, req releasecut.TagRequest) error {
	p.tags = append(p.tags, req)
	return nil
}

type recordingJobSubmitter struct {
	reqs []releasecut.JobSubmitRequest
}

func (s *recordingJobSubmitter) SubmitReleaseJob(_ context.Context, req releasecut.JobSubmitRequest) (string, error) {
	s.reqs = append(s.reqs, req)
	return fmt.Sprintf("job_rel_%s_%d", req.Platform, req.BuildNumber), nil
}

type staticPreReleaseGate struct {
	status releasecut.PreReleaseStatus
}

func (g staticPreReleaseGate) EvaluatePreRelease(_ context.Context, _, _ string) (releasecut.PreReleaseStatus, error) {
	return g.status, nil
}

type recordingChecklistPublisher struct {
	threadID string
	card     map[string]any
	calls    int
}

func (p *recordingChecklistPublisher) PublishReleaseChecklist(_ context.Context, threadID string, card map[string]any) error {
	p.threadID = threadID
	p.card = card
	p.calls++
	return nil
}

type staticPlatformVersionReader struct {
	versions map[releasecut.Platform]string
}

func (r staticPlatformVersionReader) ReadPlatformVersions(_ context.Context, _ string, _ []releasecut.Platform) (map[releasecut.Platform]string, error) {
	return r.versions, nil
}

func writeGuildHallAppManifest(t *testing.T, devinfoRoot, yamlContent string) {
	t.Helper()
	p := filepath.Join(devinfoRoot, "registry", "apps", "guild-hall.yaml")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir registry/apps: %v", err)
	}
	if err := os.WriteFile(p, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
}

func openTestStoreAndAudit(t *testing.T, now time.Time) (*store.Store, *audit.Log, *testkit.FakeClock) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	clk := testkit.NewClock(now)
	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(dir, "guild.db"),
		CacheSizeBytes: 8 << 20,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	aud, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(dir, "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })
	return st, aud, clk
}

func seedConfirmedDeveloperAccounts(t *testing.T, st *store.Store, nowMs int64, appleStatus, googleStatus string) {
	t.Helper()
	ctx := context.Background()
	err := st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO member (id, feishu_open_id, name, status, language)
			VALUES ('mem_rm1', 'ou_rm1', 'Release Lead', 'active', 'en')`); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO developer_account (id, platform, account_key, fields_json, status, confirmed_by, confirmed_at, updated_by, updated_at)
			VALUES
			  ('dva_apple', 'apple', 'TEAM123456', '{"team_id":"TEAM123456"}', ?, 'mem_rm1', ?, 'mem_rm1', ?),
			  ('dva_play',  'google_play', 'play-prod', '{"developer_account_id":"1234567890"}', ?, 'mem_rm1', ?, 'mem_rm1', ?)`,
			appleStatus, nowMs, nowMs, googleStatus, nowMs, nowMs); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed developer accounts: %v", err)
	}
}

const validGuildHallManifest = `key: guild-hall
display_name:
  en: Guild Hall
  zh-Hans: 百工坊
owners:
  - mem_rm1
apple:
  team_id: TEAM123456
  bundle_ids:
    ios: com.team.guildhall.ios
    ipados: com.team.guildhall.ipados
    macos: com.team.guildhall.mac
android:
  application_id: com.team.guildhall.android
  play_account: play-prod
  play_track_staging: internal
  play_track_prod: production
windows:
  identity_name: Team.GuildHall
  distribution: sideload
versioning:
  marketing: "1.0.0"
  build_counter: guild-hall
environments:
  - dev
  - staging
  - prod
`

// TestWP501AcceptanceCutReleaseGuildHall verifies Dev Plan §22.8 WP-501 Acceptance:
// cutting `1.0.0` for `guild-hall` yields five release jobs (ios, ipados, macos, android, windows)
// with one uniform marketing version (`1.0.0`) and strictly increasing build numbers, verifies
// platform developer accounts are `confirmed`, publishes tag `v1.0.0`, and builds the Feishu
// release checklist card.
func TestWP501AcceptanceCutReleaseGuildHall(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	st, aud, clk := openTestStoreAndAudit(t, now)
	seedConfirmedDeveloperAccounts(t, st, clk.UnixMilli(), "confirmed", "confirmed")

	devinfoDir := t.TempDir()
	writeGuildHallAppManifest(t, devinfoDir, validGuildHallManifest)

	tagPub := &recordingTagPublisher{}
	jobSub := &recordingJobSubmitter{}
	cardPub := &recordingChecklistPublisher{}
	gate := staticPreReleaseGate{status: releasecut.PreReleaseStatus{
		TestsGreen:       true,
		DevinfoVerifyOK:  true,
		DevinfoCommit:    "abc123def456",
		ExpiriesGT30Days: true,
		NotesDrafted:     true,
		NotesSummary:     "Initial 1.0.0 release",
	}}
	verReader := staticPlatformVersionReader{versions: map[releasecut.Platform]string{
		releasecut.PlatformIOS:     "1.0.0",
		releasecut.PlatformIPadOS:  "1.0.0",
		releasecut.PlatformMacOS:   "1.0.0",
		releasecut.PlatformAndroid: "1.0.0",
		releasecut.PlatformWindows: "1.0.0",
	}}

	svc, err := releasecut.New(releasecut.Deps{
		Store:          st,
		Registry:       releasecut.FSAppRegistryLoader{DevinfoRoot: devinfoDir},
		VersionReader:  verReader,
		Tags:           tagPub,
		Jobs:           jobSub,
		PreReleaseGate: gate,
		ChecklistPub:   cardPub,
		Audit:          releasecut.NewAuditAdapter(aud),
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("releasecut.New: %v", err)
	}
	if err := svc.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}

	res, err := svc.CutRelease(ctx, releasecut.CutReleaseInput{
		AppKey:                 "guild-hall",
		Version:                "1.0.0",
		Channel:                releasecut.ChannelProd,
		ThreadID:               "thr_release_100",
		ActorID:                "mem_rm1",
		Locale:                 "en",
		EnforcePreReleaseGates: true,
	})
	if err != nil {
		t.Fatalf("CutRelease: %v", err)
	}

	// Acceptance: 5 release jobs with one shared marketing version (1.0.0) and strictly increasing build numbers.
	if len(res.Jobs) != 5 {
		t.Fatalf("got %d release jobs, want 5: %+v", len(res.Jobs), res.Jobs)
	}
	if len(jobSub.reqs) != 5 {
		t.Fatalf("submitter got %d requests, want 5", len(jobSub.reqs))
	}
	wantPlatforms := []releasecut.Platform{
		releasecut.PlatformIOS,
		releasecut.PlatformIPadOS,
		releasecut.PlatformMacOS,
		releasecut.PlatformAndroid,
		releasecut.PlatformWindows,
	}
	var prevBuild int64
	for i, j := range res.Jobs {
		if j.Platform != wantPlatforms[i] {
			t.Fatalf("job[%d] platform = %s, want %s", i, j.Platform, wantPlatforms[i])
		}
		if j.MarketingVersion != "1.0.0" {
			t.Fatalf("job[%d] marketing version = %q, want 1.0.0", i, j.MarketingVersion)
		}
		if j.Kind != "release" {
			t.Fatalf("job[%d] kind = %q, want release", i, j.Kind)
		}
		if j.Tag != "v1.0.0" {
			t.Fatalf("job[%d] tag = %q, want v1.0.0", i, j.Tag)
		}
		if j.BuildNumber <= prevBuild {
			t.Fatalf("job[%d] build number %d is not strictly greater than previous %d", i, j.BuildNumber, prevBuild)
		}
		prevBuild = j.BuildNumber
	}

	// Tag published once.
	if len(tagPub.tags) != 1 || tagPub.tags[0].Tag != "v1.0.0" {
		t.Fatalf("unexpected published tags: %+v", tagPub.tags)
	}

	// Release checklist card built and published, all items checked.
	if cardPub.calls != 1 || cardPub.threadID != "thr_release_100" || !res.Release.CardPublished {
		t.Fatalf("expected checklist card published to thr_release_100, got calls=%d thread=%q", cardPub.calls, cardPub.threadID)
	}
	rawCard, err := json.Marshal(res.ChecklistCard)
	if err != nil {
		t.Fatalf("marshal card: %v", err)
	}
	for _, wantSub := range []string{"guild-hall", "1.0.0", "v1.0.0", "app_store_production", "production"} {
		if !strings.Contains(string(rawCard), wantSub) {
			t.Fatalf("checklist card missing %q: %s", wantSub, string(rawCard))
		}
	}
	for _, item := range res.Release.Checklist {
		if !item.Done {
			t.Fatalf("expected checklist item %q done, got false", item.Key)
		}
	}

	// Verify zh-Hans card rendering uses Chinese headings.
	zhCard := releasecut.BuildReleaseChecklistCard(feishu.LocaleZhHans, res.Release)
	rawZh, _ := json.Marshal(zhCard)
	if !strings.Contains(string(rawZh), "发布检查清单") {
		t.Fatalf("zh-Hans card missing Chinese title: %s", string(rawZh))
	}

	// Verify persisted in SQLite `release` table.
	loaded, ok, err := svc.GetRelease(ctx, res.Release.ID)
	if err != nil || !ok {
		t.Fatalf("GetRelease(%s): ok=%v err=%v", res.Release.ID, ok, err)
	}
	if loaded.Version != "1.0.0" || len(loaded.Jobs) != 5 {
		t.Fatalf("unexpected loaded release: %+v", loaded)
	}

	// Cutting a second release continues strictly increasing build numbers from build_counters.
	res2, err := svc.CutRelease(ctx, releasecut.CutReleaseInput{
		AppKey:  "guild-hall",
		Version: "1.0.0",
		Channel: releasecut.ChannelStaging,
		ActorID: "mem_rm1",
	})
	if err != nil {
		t.Fatalf("second CutRelease (staging): %v", err)
	}
	if res2.Jobs[0].BuildNumber != prevBuild+1 {
		t.Fatalf("expected second cut to start at build %d, got %d", prevBuild+1, res2.Jobs[0].BuildNumber)
	}
	if res2.Jobs[0].StoreTrack != "testflight_internal" || res2.Jobs[3].StoreTrack != "internal" {
		t.Fatalf("unexpected staging tracks: ios=%q android=%q", res2.Jobs[0].StoreTrack, res2.Jobs[3].StoreTrack)
	}
}

func TestWP501RejectsVersionDriftAndUnconfirmedDeveloperAccount(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	st, _, clk := openTestStoreAndAudit(t, now)
	seedConfirmedDeveloperAccounts(t, st, clk.UnixMilli(), "configured", "confirmed")

	devinfoDir := t.TempDir()
	writeGuildHallAppManifest(t, devinfoDir, validGuildHallManifest)

	// 1. Version drift on Android fails with version_mismatch BEFORE submitting any jobs.
	jobSub := &recordingJobSubmitter{}
	svcDrift, err := releasecut.New(releasecut.Deps{
		Store:    st,
		Registry: releasecut.FSAppRegistryLoader{DevinfoRoot: devinfoDir},
		VersionReader: staticPlatformVersionReader{versions: map[releasecut.Platform]string{
			releasecut.PlatformIOS:     "1.0.0",
			releasecut.PlatformIPadOS:  "1.0.0",
			releasecut.PlatformMacOS:   "1.0.0",
			releasecut.PlatformAndroid: "1.0.1", // drift!
			releasecut.PlatformWindows: "1.0.0",
		}},
		Jobs: jobSub,
		Now:  clk.Now,
	})
	if err != nil {
		t.Fatalf("releasecut.New: %v", err)
	}
	_, err = svcDrift.CutRelease(ctx, releasecut.CutReleaseInput{
		AppKey:  "guild-hall",
		Version: "1.0.0",
		Channel: releasecut.ChannelProd,
	})
	if releasecut.ReasonOf(err) != releasecut.ReasonVersionMismatch {
		t.Fatalf("expected version_mismatch, got %v", err)
	}
	if len(jobSub.reqs) != 0 {
		t.Fatalf("expected 0 submitted jobs on version mismatch, got %d", len(jobSub.reqs))
	}

	// 2. Uniform version passes, but Apple account is only "configured" (not "confirmed") -> developer_account_unconfirmed.
	svcUnconf, err := releasecut.New(releasecut.Deps{
		Store:    st,
		Registry: releasecut.FSAppRegistryLoader{DevinfoRoot: devinfoDir},
		Jobs:     jobSub,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("releasecut.New: %v", err)
	}
	_, err = svcUnconf.CutRelease(ctx, releasecut.CutReleaseInput{
		AppKey:  "guild-hall",
		Version: "1.0.0",
		Channel: releasecut.ChannelProd,
	})
	if releasecut.ReasonOf(err) != releasecut.ReasonDeveloperAccountUnconfirm {
		t.Fatalf("expected developer_account_unconfirmed, got %v", err)
	}
	if len(jobSub.reqs) != 0 {
		t.Fatalf("expected 0 submitted jobs when developer account unconfirmed, got %d", len(jobSub.reqs))
	}

	// 3. Channel track mapping check for dev, staging, prod, and invalid channel.
	for _, ch := range []releasecut.Channel{releasecut.ChannelDev, releasecut.ChannelStaging, releasecut.ChannelProd} {
		tr, terr := releasecut.TrackMapping(ch)
		if terr != nil || len(tr.Tracks) != 5 {
			t.Fatalf("TrackMapping(%s): err=%v tracks=%v", ch, terr, tr.Tracks)
		}
	}
	if _, terr := releasecut.TrackMapping("beta"); releasecut.ReasonOf(terr) != releasecut.ReasonInvalidChannel {
		t.Fatalf("expected invalid_channel, got %v", terr)
	}
}
