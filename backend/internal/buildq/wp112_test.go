package buildq_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

// ---------- controllable test doubles ----------

type fakeClock struct {
	mu  sync.Mutex
	cur time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{cur: start.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *fakeClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cur = c.cur.Add(d)
	return c.cur
}

type fakeNodeDir struct {
	mu    sync.Mutex
	nodes []buildq.NodeInfo
}

func (d *fakeNodeDir) Set(nodes ...buildq.NodeInfo) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.nodes = append([]buildq.NodeInfo(nil), nodes...)
}

func (d *fakeNodeDir) ListNodes(_ context.Context) ([]buildq.NodeInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]buildq.NodeInfo(nil), d.nodes...), nil
}

type fakeCloudDir struct {
	mu      sync.Mutex
	runners []buildq.CloudRunnerInfo
}

func (d *fakeCloudDir) Set(runners ...buildq.CloudRunnerInfo) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.runners = append([]buildq.CloudRunnerInfo(nil), runners...)
}

func (d *fakeCloudDir) ListCloudRunners(_ context.Context) ([]buildq.CloudRunnerInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]buildq.CloudRunnerInfo(nil), d.runners...), nil
}

type fakeRoles struct {
	mu    sync.Mutex
	roles map[string]map[identity.Role]bool
}

func newFakeRoles() *fakeRoles {
	return &fakeRoles{roles: make(map[string]map[identity.Role]bool)}
}

func (r *fakeRoles) Grant(memberID string, roles ...identity.Role) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.roles[memberID] == nil {
		r.roles[memberID] = make(map[identity.Role]bool)
	}
	for _, role := range roles {
		r.roles[memberID][role] = true
	}
}

func (r *fakeRoles) HasRole(_ context.Context, memberID string, want identity.Role, _ string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.roles[memberID][want], nil
}

type fakeDevAccounts struct {
	confirmed map[string]bool
}

func (d *fakeDevAccounts) IsAccountConfirmed(_ context.Context, platform, _ string) (bool, error) {
	return d.confirmed[platform], nil
}

type testEnv struct {
	q     *buildq.Queue
	st    *store.Store
	blobs *blob.Store
	aud   *audit.Log
	clk   *fakeClock
	nodes *fakeNodeDir
	cloud *fakeCloudDir
	roles *fakeRoles
}

func openFullTestEnv(t *testing.T, cfg buildq.Config, extraDeps func(*buildq.Deps)) *testEnv {
	t.Helper()
	dir := t.TempDir()
	caps := cfg.Caps
	if caps.BuildJobsOnHub() == 0 {
		caps = limits.For(limits.Lean, limits.DiskNormal)
		cfg.Caps = caps
	}
	sizes, err := store.SizesForProfile(string(caps.Name()))
	if err != nil {
		t.Fatalf("sizes: %v", err)
	}
	st, err := store.Open(context.Background(), store.Options{
		Path: filepath.Join(dir, "guild.db"),
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	bs, err := blob.Open(st, blob.Config{Root: filepath.Join(dir, "blobs")})
	if err != nil {
		t.Fatalf("open blobs: %v", err)
	}
	aud, err := audit.Open(st, audit.Options{})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	clk := newFakeClock(time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC))
	nodes := &fakeNodeDir{}
	cloud := &fakeCloudDir{}
	roles := newFakeRoles()

	if cfg.BootID == "" {
		cfg.BootID = "boot_wp112"
	}
	if cfg.LogDir == "" {
		cfg.LogDir = filepath.Join(dir, "logs")
	}

	deps := buildq.Deps{
		Store: st,
		Blobs: bs,
		Audit: buildq.AuditLogAdapter{Log: aud},
		Nodes: nodes,
		Cloud: cloud,
		Now:   clk.Now,
	}
	if extraDeps != nil {
		extraDeps(&deps)
	}
	q, err := buildq.New(context.Background(), cfg, deps)
	if err != nil {
		t.Fatalf("buildq.New: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })

	return &testEnv{
		q:     q,
		st:    st,
		blobs: bs,
		aud:   aud,
		clk:   clk,
		nodes: nodes,
		cloud: cloud,
		roles: roles,
	}
}

func readTopicEvents(t *testing.T, st *store.Store, topic string) []store.CommittedEvent {
	t.Helper()
	var out []store.CommittedEvent
	err := st.Read(context.Background(), func(r *store.Reader) error {
		rows, err := r.QueryContext(context.Background(),
			`SELECT topic, seq, type, payload, at FROM event WHERE topic = ? ORDER BY seq ASC`, topic)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var ce store.CommittedEvent
			if err := rows.Scan(&ce.Topic, &ce.Seq, &ce.Type, &ce.Payload, &ce.At); err != nil {
				return err
			}
			out = append(out, ce)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("read events %s: %v", topic, err)
	}
	return out
}

func assertReduceBuildqClean(t *testing.T, st *store.Store) reducers.BuildqState {
	t.Helper()
	evts := readTopicEvents(t, st, "buildq")
	state := reducers.NewBuildqState()
	for _, ce := range evts {
		ev := stream.DecodeCommittedEvent("buildq", ce)
		state = reducers.ReduceBuildq(state, &v1.ServerFrame{Frame: &v1.ServerFrame_Event{Event: ev}})
		if state.LastOutcome != reducers.OutcomeApplied {
			t.Fatalf("buildq event %s (seq %d) outcome = %s, want applied", ce.Type, ce.Seq, state.LastOutcome)
		}
	}
	return state
}

func assertReduceJobClean(t *testing.T, st *store.Store, jobID string) reducers.JobState {
	t.Helper()
	topic := "job:" + jobID
	evts := readTopicEvents(t, st, topic)
	state := reducers.NewJobState(topic)
	for _, ce := range evts {
		ev := stream.DecodeCommittedEvent(topic, ce)
		state = reducers.ReduceJob(state, &v1.ServerFrame{Frame: &v1.ServerFrame_Event{Event: ev}})
		if state.LastOutcome != reducers.OutcomeApplied {
			t.Fatalf("job event %s (seq %d) on %s outcome = %s, want applied", ce.Type, ce.Seq, topic, state.LastOutcome)
		}
	}
	return state
}

func assertReduceThreadClean(t *testing.T, st *store.Store, threadID string) reducers.ThreadState {
	t.Helper()
	topic := "thread:" + threadID
	evts := readTopicEvents(t, st, topic)
	state := reducers.NewThreadState(topic)
	for _, ce := range evts {
		ev := stream.DecodeCommittedEvent(topic, ce)
		state = reducers.ReduceThread(state, &v1.ServerFrame{Frame: &v1.ServerFrame_Event{Event: ev}})
		if state.LastOutcome != reducers.OutcomeApplied {
			t.Fatalf("thread event %s (seq %d) on %s outcome = %s, want applied", ce.Type, ce.Seq, topic, state.LastOutcome)
		}
	}
	return state
}

func assertWireReason(t *testing.T, err error, wantCode connect.Code, wantReason string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %s/%s, got nil", wantCode, wantReason)
	}
	var we *buildq.WireError
	if !errors.As(err, &we) {
		t.Fatalf("expected *buildq.WireError, got %T (%v)", err, err)
	}
	if we.Code != wantCode || we.Reason != wantReason {
		t.Fatalf("WireError = %s/%s (%s), want %s/%s", we.Code, we.Reason, we.Message, wantCode, wantReason)
	}
}

func queryAuditActions(t *testing.T, st *store.Store) []string {
	t.Helper()
	var actions []string
	err := st.Read(context.Background(), func(r *store.Reader) error {
		rows, err := r.QueryContext(context.Background(), `SELECT action FROM audit ORDER BY seq ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var a string
			if err := rows.Scan(&a); err != nil {
				return err
			}
			actions = append(actions, a)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	return actions
}

// ---------- 1. All job kinds, classification, heavy types, and node_required ----------

func TestAllJobKindsAndNodeRequiredClassification(t *testing.T) {
	leanCaps := limits.For(limits.Lean, limits.DiskNormal)
	stdCaps := limits.For(limits.Standard, limits.DiskNormal)
	nrMap := map[string]bool{
		"prj_app:" + buildq.HeavyTypeXcodeCleanBuild: true,
		buildq.HeavyTypeAppleUITest:                  true,
	}

	// Android emulator is ALWAYS node_required on 8 GB lean (R56), never on standard/plus (§4.11).
	emuLean := buildq.ClassifyDetail(buildq.KindTest, "./gradlew", []string{"connectedAndroidTest"}, &buildq.SubmitSpec{
		ProjectID: "prj_android",
	}, leanCaps, nil)
	if emuLean.Class != buildq.ClassHeavy || emuLean.HeavyType != buildq.HeavyTypeAndroidEmulator || !emuLean.NodeRequired {
		t.Fatalf("android emulator on lean = %+v, want heavy/android_emulator_test/node_required=true", emuLean)
	}
	emuStd := buildq.ClassifyDetail(buildq.KindTest, "./gradlew", []string{"connectedAndroidTest"}, &buildq.SubmitSpec{
		ProjectID: "prj_android",
	}, stdCaps, nrMap)
	if emuStd.Class != buildq.ClassHeavy || emuStd.NodeRequired {
		t.Fatalf("android emulator on standard = %+v, want heavy/node_required=false", emuStd)
	}

	// Configured node_required heavy type + guild.yaml HeavyTargets / HeavyCleanBuild.
	cleanLean := buildq.ClassifyDetail(buildq.KindCompile, "xcodebuild", []string{"clean", "build", "-scheme", "BigApp"}, &buildq.SubmitSpec{
		ProjectID: "prj_app",
		Overrides: &buildq.ClassifyOverrides{HeavyCleanBuild: true},
	}, leanCaps, nrMap)
	if cleanLean.Class != buildq.ClassHeavy || cleanLean.HeavyType != buildq.HeavyTypeXcodeCleanBuild || !cleanLean.NodeRequired {
		t.Fatalf("heavy clean build on lean = %+v", cleanLean)
	}

	targetOv := buildq.Classify(buildq.KindCompile, "xcodebuild", []string{"build", "-scheme", "GuildHallMobile"}, &buildq.ClassifyOverrides{
		HeavyTargets: []string{"GuildHallMobile"},
	})
	if targetOv != buildq.ClassHeavy {
		t.Fatalf("HeavyTargets override = %s, want heavy", targetOv)
	}

	// Verify all 11 job kinds (plus "devinfo-verify" alias) are accepted on default WP-112 queue (standard profile).
	env := openFullTestEnv(t, buildq.Config{Caps: stdCaps}, nil)
	ctx := context.Background()
	kinds := []struct {
		kind      buildq.Kind
		cmd       string
		wantKind  buildq.Kind
		wantState buildq.State
		wantClass buildq.ResourceClass
	}{
		{buildq.KindCompile, "go build ./...", buildq.KindCompile, buildq.StateQueued, buildq.ClassLight},
		{buildq.KindTest, "go test ./...", buildq.KindTest, buildq.StateQueued, buildq.ClassLight},
		{buildq.KindUITest, "xcodebuild test -scheme UI", buildq.KindUITest, buildq.StateQueued, buildq.ClassHeavy},
		{buildq.KindPackage, "xcodebuild archive -scheme App", buildq.KindPackage, buildq.StateQueued, buildq.ClassStandard},
		{buildq.KindPackagePreview, "pnpm run preview", buildq.KindPackagePreview, buildq.StateQueued, buildq.ClassLight},
		{buildq.KindWindows, "msbuild App.sln", buildq.KindWindows, buildq.StateQueued, buildq.ClassHeavy},
		{buildq.KindMaintenance, "cleanup level1", buildq.KindMaintenance, buildq.StateQueued, buildq.ClassLight},
		{buildq.KindRelease, "xcodebuild -exportArchive", buildq.KindRelease, buildq.StateHeld, buildq.ClassStandard},
		{buildq.KindUpload, "xcrun altool --upload-app", buildq.KindUpload, buildq.StateHeld, buildq.ClassLight},
		{buildq.KindSigningMaintenance, "fastlane match nuke", buildq.KindSigningMaintenance, buildq.StateHeld, buildq.ClassLight},
		{buildq.KindDevinfoVerify, "devinfo verify", buildq.KindDevinfoVerify, buildq.StateQueued, buildq.ClassLight},
		{buildq.Kind("devinfo-verify"), "devinfo verify --deep", buildq.KindDevinfoVerify, buildq.StateQueued, buildq.ClassLight},
	}
	for _, tc := range kinds {
		j, err := env.q.Submit(ctx, buildq.SubmitSpec{
			Kind:        tc.kind,
			ProjectID:   "prj_all",
			InitiatorID: "mem_1",
			Cmd:         tc.cmd,
		})
		if err != nil {
			t.Fatalf("submit kind %q: %v", tc.kind, err)
		}
		if j.Kind != tc.wantKind || j.State != tc.wantState || j.ResourceClass != tc.wantClass {
			t.Fatalf("kind %q => (%s, %s, %s), want (%s, %s, %s)",
				tc.kind, j.Kind, j.State, j.ResourceClass, tc.wantKind, tc.wantState, tc.wantClass)
		}
	}
	assertReduceBuildqClean(t, env.st)
}

// ---------- 2. Coalescing superseded queued same-thread/same-branch compile/test jobs ----------

func TestCoalescingSupersededQueuedJobs(t *testing.T) {
	env := openFullTestEnv(t, buildq.Config{Caps: limits.For(limits.Standard, limits.DiskNormal)}, nil)
	ctx := context.Background()

	// Submit job 1 on thread T1 (branch main), subscribe waiter to verify replaced notification.
	j1, err := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:        buildq.KindCompile,
		ProjectID:   "prj_1",
		ThreadID:    "thr_1",
		InitiatorID: "mem_1",
		Branch:      "feat/a",
		Cmd:         "go build ./...",
	})
	if err != nil {
		t.Fatalf("submit j1: %v", err)
	}
	updates, unsub, err := env.q.SubscribeJob(ctx, j1.ID, 0)
	if err != nil {
		t.Fatalf("subscribe j1: %v", err)
	}
	defer unsub()

	env.clk.Advance(5 * time.Second)
	// Submit job 2 on thread T2 after j1.
	j2, err := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:        buildq.KindCompile,
		ProjectID:   "prj_1",
		ThreadID:    "thr_2",
		InitiatorID: "mem_2",
		Branch:      "feat/b",
		Cmd:         "go build ./...",
	})
	if err != nil {
		t.Fatalf("submit j2: %v", err)
	}

	env.clk.Advance(5 * time.Second)
	// Submit job 3 on thread T1 (same branch, extra whitespace) -> must coalesce j1 and KEEP j1's enqueued_at!
	j3, err := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:        buildq.KindCompile,
		ProjectID:   "prj_1",
		ThreadID:    "thr_1",
		InitiatorID: "mem_1",
		Branch:      "feat/a",
		Cmd:         "go   build   ./...",
	})
	if err != nil {
		t.Fatalf("submit j3: %v", err)
	}

	// Verify waiter on j1 received "replaced" with ReplacedBy == j3.ID.
	select {
	case u := <-updates:
		if u.Type != "replaced" || u.ReplacedBy != j3.ID {
			t.Fatalf("expected replaced update -> %s, got %+v", j3.ID, u)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for replaced notification on j1")
	}

	j1After, err := env.q.GetJob(ctx, j1.ID)
	if err != nil {
		t.Fatalf("get j1: %v", err)
	}
	if j1After.State != buildq.StateReplaced || j1After.ReplacedBy != j3.ID {
		t.Fatalf("j1 after coalesce = (%s, replaced_by=%s), want (Replaced, %s)", j1After.State, j1After.ReplacedBy, j3.ID)
	}
	if j3.EnqueuedAt != j1.EnqueuedAt {
		t.Fatalf("j3.EnqueuedAt = %d, want j1.EnqueuedAt = %d", j3.EnqueuedAt, j1.EnqueuedAt)
	}

	// Different branch on same thread T1 must NOT coalesce j3.
	env.clk.Advance(2 * time.Second)
	j4, err := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:        buildq.KindCompile,
		ProjectID:   "prj_1",
		ThreadID:    "thr_1",
		InitiatorID: "mem_1",
		Branch:      "feat/other",
		Cmd:         "go build ./...",
	})
	if err != nil {
		t.Fatalf("submit j4: %v", err)
	}

	// Claim order must be j3 (inherited j1's place!), then j2, then j4 — j1 NEVER runs!
	c1, _ := env.q.TryClaimHub(ctx, "hub")
	if c1 == nil || c1.JobID != j3.ID {
		t.Fatalf("first claim = %+v, want %s", c1, j3.ID)
	}
	_, _ = env.q.Finish(ctx, c1.JobID, buildq.FinishReport{State: buildq.StateSucceeded})

	c2, _ := env.q.TryClaimHub(ctx, "hub")
	if c2 == nil || c2.JobID != j2.ID {
		t.Fatalf("second claim = %+v, want %s", c2, j2.ID)
	}
	_, _ = env.q.Finish(ctx, c2.JobID, buildq.FinishReport{State: buildq.StateSucceeded})

	c3, _ := env.q.TryClaimHub(ctx, "hub")
	if c3 == nil || c3.JobID != j4.ID {
		t.Fatalf("third claim = %+v, want %s", c3, j4.ID)
	}
	_, _ = env.q.Finish(ctx, c3.JobID, buildq.FinishReport{State: buildq.StateSucceeded})

	if c4, _ := env.q.TryClaimHub(ctx, "hub"); c4 != nil {
		t.Fatalf("unexpected 4th claim (replaced job ran!): %+v", c4)
	}

	assertReduceBuildqClean(t, env.st)
	assertReduceThreadClean(t, env.st, "thr_1")
}

// ---------- 3. V6 median ETA (last 20 samples, nil < 3, min 30s rem, window clamping, restart) ----------

func TestV6MedianETAEstimator(t *testing.T) {
	caps := limits.For(limits.Lean, limits.DiskNormal)
	env := openFullTestEnv(t, buildq.Config{Caps: caps}, nil)
	ctx := context.Background()

	runCompletedJob := func(proj, cmd string, kind buildq.Kind, dur time.Duration, state buildq.State) {
		j, err := env.q.Submit(ctx, buildq.SubmitSpec{
			Kind:      kind,
			ProjectID: proj,
			ThreadID:  "thr_eta",
			Cmd:       cmd,
		})
		if err != nil {
			t.Fatalf("submit sample: %v", err)
		}
		c, err := env.q.TryClaimHub(ctx, "hub")
		if err != nil || c == nil || c.JobID != j.ID {
			t.Fatalf("claim sample %s: got %+v err %v", j.ID, c, err)
		}
		env.clk.Advance(dur)
		if _, err := env.q.Finish(ctx, j.ID, buildq.FinishReport{State: state}); err != nil {
			t.Fatalf("finish sample: %v", err)
		}
	}

	// Only 2 completed jobs (+ 1 cancelled which MUST NOT count) -> fewer than 3 samples => eta_at MUST be nil (R48)!
	runCompletedJob("prj_eta", "go build ./1", buildq.KindCompile, 60*time.Second, buildq.StateSucceeded)
	runCompletedJob("prj_eta", "go build ./2", buildq.KindCompile, 120*time.Second, buildq.StateFailed)
	runCompletedJob("prj_eta", "go build ./3", buildq.KindCompile, 90*time.Second, buildq.StateCancelled)

	probeNil, err := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindCompile,
		ProjectID: "prj_eta",
		ThreadID:  "thr_eta",
		Cmd:       "go build ./probe",
	})
	if err != nil {
		t.Fatalf("submit probeNil: %v", err)
	}
	if probeNil.EtaAt != nil {
		t.Fatalf("expected nil eta_at with < 3 samples, got %d", *probeNil.EtaAt)
	}
	// Finish probeNil in 300s -> now 3 samples [60s, 120s, 300s], median = 120s!
	cProbe, _ := env.q.TryClaimHub(ctx, "hub")
	if cProbe == nil {
		t.Fatalf("claim probeNil returned nil")
	}
	env.clk.Advance(300 * time.Second)
	_, _ = env.q.Finish(ctx, probeNil.ID, buildq.FinishReport{State: buildq.StateSucceeded})

	// Start a running job, advance 30s -> remaining = 120s - 30s = 90s.
	jRun, _ := env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, ProjectID: "prj_eta", Cmd: "go build ./run"})
	if _, err := env.q.TryClaimHub(ctx, "hub"); err != nil {
		t.Fatalf("claim jRun: %v", err)
	}
	env.clk.Advance(30 * time.Second)
	nowMs := env.clk.Now().UnixMilli()

	jq1, err := env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, ProjectID: "prj_eta", ThreadID: "thr_eta", Cmd: "go build ./q1"})
	if err != nil {
		t.Fatalf("submit jq1: %v", err)
	}
	jq2, err := env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, ProjectID: "prj_eta", ThreadID: "thr_eta", Cmd: "go build ./q2"})
	if err != nil {
		t.Fatalf("submit jq2: %v", err)
	}

	wantQ1 := nowMs + int64((90*time.Second)/time.Millisecond)
	wantQ2 := wantQ1 + int64((120*time.Second)/time.Millisecond)
	if jq1.EtaAt == nil || *jq1.EtaAt != wantQ1 {
		t.Fatalf("jq1.EtaAt = %v, want %d", jq1.EtaAt, wantQ1)
	}
	if jq2.EtaAt == nil || *jq2.EtaAt != wantQ2 {
		t.Fatalf("jq2.EtaAt = %v, want %d", jq2.EtaAt, wantQ2)
	}

	// Verify reducer received exact eta_at on build.job.queued!
	jq1Red := assertReduceJobClean(t, env.st, jq1.ID)
	if jq1Red.Job == nil || jq1Red.Job.EtaAt == nil || *jq1Red.Job.EtaAt != wantQ1 {
		t.Fatalf("reduced jq1 EtaAt = %+v, want %d", jq1Red.Job, wantQ1)
	}

	// Advance another 85s (total elapsed 115s on 120s median -> 5s raw remaining -> clamped to 30s min per §4.3!).
	env.clk.Advance(85 * time.Second)
	nowClamped := env.clk.Now().UnixMilli()
	jobs, _, _ := env.q.ListQueue(ctx, buildq.ListOptions{})
	var gotQ1 *buildq.Job
	for _, j := range jobs {
		if j.ID == jq1.ID {
			gotQ1 = j
		}
	}
	wantClamped := nowClamped + int64((30*time.Second)/time.Millisecond)
	if gotQ1 == nil || gotQ1.EtaAt == nil || *gotQ1.EtaAt != wantClamped {
		t.Fatalf("clamped jq1.EtaAt = %+v, want %d (min 30s remaining)", gotQ1, wantClamped)
	}

	// Clean up active jobs, then verify 20-sample sliding window (evicting early outliers).
	_, _ = env.q.Finish(ctx, jRun.ID, buildq.FinishReport{State: buildq.StateCancelled})
	_, _ = env.q.Cancel(ctx, jq1.ID, "mem_1", "done", "")
	_, _ = env.q.Cancel(ctx, jq2.ID, "mem_1", "done", "")

	// Seed 20 fast 60s jobs on prj_slide after 5 slow 600s jobs -> median must be 60s!
	for i := 0; i < 5; i++ {
		runCompletedJob("prj_slide", fmt.Sprintf("go build ./slow%d", i), buildq.KindCompile, 600*time.Second, buildq.StateSucceeded)
	}
	for i := 0; i < 20; i++ {
		runCompletedJob("prj_slide", fmt.Sprintf("go build ./fast%d", i), buildq.KindCompile, 60*time.Second, buildq.StateSucceeded)
	}
	jSlowRun, _ := env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, ProjectID: "prj_slide", Cmd: "go build ./r"})
	_, _ = env.q.TryClaimHub(ctx, "hub")
	nowSlide := env.clk.Now().UnixMilli()
	jSlideWait, _ := env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, ProjectID: "prj_slide", Cmd: "go build ./w"})
	wantSlide := nowSlide + int64((60*time.Second)/time.Millisecond)
	if jSlideWait.EtaAt == nil || *jSlideWait.EtaAt != wantSlide {
		t.Fatalf("20-sample window ETA = %v, want %d (60s median)", jSlideWait.EtaAt, wantSlide)
	}

	// Job behind a job without ETA (< 3 samples on prj_unknown) gets nil ETA (§4.3).
	_, _ = env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, ProjectID: "prj_unknown", Cmd: "go build ./u"})
	jBehindUnknown, _ := env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, ProjectID: "prj_slide", Cmd: "go build ./behind"})
	if jBehindUnknown.EtaAt != nil {
		t.Fatalf("expected nil eta_at behind unknown-duration job, got %d", *jBehindUnknown.EtaAt)
	}

	// Window-routed job ETA must never be earlier than configured window NextStartAt (custom 23:00, not 01:00!).
	// First seed 3 heavy samples on prj_win by briefly opening the window.
	_, _ = env.q.Finish(ctx, jSlowRun.ID, buildq.FinishReport{State: buildq.StateCancelled})
	_, _ = env.q.Cancel(ctx, jSlideWait.ID, "mem_1", "", "")
	_, _ = env.q.Cancel(ctx, jBehindUnknown.ID, "mem_1", "", "")
	// Cancel prj_unknown queued job too.
	remJobs, _, _ := env.q.ListQueue(ctx, buildq.ListOptions{})
	for _, rj := range remJobs {
		_, _ = env.q.Cancel(ctx, rj.ID, "mem_1", "", "")
	}

	_ = env.q.SetWindowState(ctx, buildq.WindowState{Enabled: true, Active: true, Start: "23:00", End: "03:00"})
	for i := 0; i < 3; i++ {
		runCompletedJob("prj_win", fmt.Sprintf("xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme S%d", i), buildq.KindTest, 180*time.Second, buildq.StateSucceeded)
	}
	nextWinStart := env.clk.Now().Add(4 * time.Hour).UnixMilli()
	nextWinEnd := env.clk.Now().Add(8 * time.Hour).UnixMilli()
	_ = env.q.SetWindowState(ctx, buildq.WindowState{
		Enabled:     true,
		Active:      false,
		Start:       "23:00",
		End:         "03:00",
		NextStartAt: &nextWinStart,
		NextEndAt:   &nextWinEnd,
	})
	jWin, err := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindTest,
		ProjectID: "prj_win",
		Cmd:       "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme App",
	})
	if err != nil {
		t.Fatalf("submit jWin: %v", err)
	}
	if jWin.Route != buildq.RouteWindow || jWin.WaitReason != buildq.WaitReasonHeavyWindow {
		t.Fatalf("jWin route/wait = (%s, %s), want (window, heavy_window)", jWin.Route, jWin.WaitReason)
	}
	if jWin.EtaAt == nil || *jWin.EtaAt < nextWinStart {
		t.Fatalf("window job EtaAt = %v, must be >= nextWinStart %d", jWin.EtaAt, nextWinStart)
	}

	// Restart queue on same SQLite store -> ETA history must hydrate and remain exact!
	q2, err := buildq.New(ctx, buildq.Config{Caps: caps}, buildq.Deps{Store: env.st, Now: env.clk.Now})
	if err != nil {
		t.Fatalf("reopen queue: %v", err)
	}
	defer func() { _ = q2.Close() }()
	jReloaded, _ := q2.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, ProjectID: "prj_slide", Cmd: "go build ./reloaded"})
	if jReloaded.EtaAt == nil {
		t.Fatalf("expected hydrated ETA after queue restart, got nil")
	}

	assertReduceBuildqClean(t, env.st)
}

// ---------- 4. Lean routing: node -> cloud -> window, node_required, Windows early fail ----------

func TestLeanRoutingWindowNodeCloudAndEarlyFailures(t *testing.T) {
	caps := limits.For(limits.Lean, limits.DiskNormal)
	env := openFullTestEnv(t, buildq.Config{
		Caps: caps,
		NodeRequired: map[string]bool{
			buildq.HeavyTypeAppleUITest: true,
		},
	}, nil)
	ctx := context.Background()

	// 1. Regular heavy job (ios_sim_test) with NO node and NO cloud -> route "window", wait_reason "heavy_window".
	jHeavy, err := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindTest,
		ProjectID: "prj_ios",
		ThreadID:  "thr_ios",
		Cmd:       "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme App",
	})
	if err != nil {
		t.Fatalf("submit heavy ios_sim_test: %v", err)
	}
	if jHeavy.Route != buildq.RouteWindow || jHeavy.WaitReason != buildq.WaitReasonHeavyWindow || !jHeavy.Detached {
		t.Fatalf("jHeavy = route:%s wait:%s detached:%v", jHeavy.Route, jHeavy.WaitReason, jHeavy.Detached)
	}
	// Hub cannot claim heavy job while window is closed!
	if c, _ := env.q.TryClaimHub(ctx, "hub"); c != nil {
		t.Fatalf("lean hub claimed heavy job while window closed: %+v", c)
	}
	// Light job behind heavy job still claims & runs on hub (no head-of-line blocking!).
	jLight, _ := env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, ProjectID: "prj_ios", Cmd: "go build ./..."})
	cLight, _ := env.q.TryClaimHub(ctx, "hub")
	if cLight == nil || cLight.JobID != jLight.ID {
		t.Fatalf("expected hub to claim light job around window-waiting heavy job, got %+v", cLight)
	}
	_, _ = env.q.Finish(ctx, jLight.ID, buildq.FinishReport{State: buildq.StateSucceeded})

	// 2. node_required heavy jobs on lean (both Android emulator by R56 AND configured apple_ui_test)
	// with neither node nor cloud -> fail early with failed_precondition/no_heavy_builder!
	_, err = env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindTest,
		ProjectID: "prj_and",
		ThreadID:  "thr_and",
		Cmd:       "./gradlew connectedAndroidTest",
	})
	assertWireReason(t, err, connect.CodeFailedPrecondition, buildq.EndReasonNoHeavyBuilder)

	_, err = env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindUITest,
		ProjectID: "prj_ios",
		ThreadID:  "thr_ios",
		Cmd:       "xcodebuild test -scheme UITests",
	})
	assertWireReason(t, err, connect.CodeFailedPrecondition, buildq.EndReasonNoHeavyBuilder)

	// 3. Windows job on lean with neither Windows node nor cloud -> failed_precondition/no_windows_builder!
	_, err = env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindWindows,
		ProjectID: "prj_win",
		ThreadID:  "thr_win",
		Cmd:       "msbuild GuildHall.sln",
	})
	assertWireReason(t, err, connect.CodeFailedPrecondition, buildq.EndReasonNoWindowsBuilder)

	// Verify early failures persisted Failed rows + audited build.failed_early.
	recent, _, err := env.q.ListQueue(ctx, buildq.ListOptions{IncludeRecent: true})
	if err != nil {
		t.Fatalf("list recent: %v", err)
	}
	failedReasons := make(map[string]int)
	for _, rj := range recent {
		if rj.State == buildq.StateFailed && rj.EndReason != "" {
			failedReasons[rj.EndReason]++
		}
	}
	if failedReasons[buildq.EndReasonNoHeavyBuilder] != 2 || failedReasons[buildq.EndReasonNoWindowsBuilder] != 1 {
		t.Fatalf("early failed reasons = %+v, want 2 no_heavy_builder and 1 no_windows_builder", failedReasons)
	}

	// 4. Open exclusive window (manual) -> jHeavy runs on hub, while node_required STILL cannot run on hub!
	mw := &buildq.ManualWindowInfo{By: "mem_lead", ByName: "Lin", At: env.clk.Now().UnixMilli()}
	if err := env.q.SetWindowState(ctx, buildq.WindowState{
		Enabled: true,
		Active:  true,
		Start:   "23:00",
		End:     "03:00",
		Manual:  mw,
	}); err != nil {
		t.Fatalf("open window: %v", err)
	}
	cHeavy, err := env.q.TryClaimHub(ctx, "hub")
	if err != nil || cHeavy == nil || cHeavy.JobID != jHeavy.ID {
		t.Fatalf("expected hub to claim jHeavy in active window, got (%+v, %v)", cHeavy, err)
	}
	jHeavyNow, _ := env.q.GetJob(ctx, jHeavy.ID)
	if jHeavyNow.Route != buildq.RouteWindow || jHeavyNow.RanOn != buildq.RouteHub || jHeavyNow.ManualWindow == nil || jHeavyNow.ManualWindow.By != "mem_lead" {
		t.Fatalf("claimed window job unexpected: %+v", jHeavyNow)
	}
	_, _ = env.q.Finish(ctx, jHeavy.ID, buildq.FinishReport{State: buildq.StateSucceeded})
	_ = env.q.SetWindowState(ctx, buildq.WindowState{Enabled: true, Active: false, Start: "23:00", End: "03:00"})

	// 5. Enable cloud runner (macos-15 + windows-latest) -> heavy, node_required, and Windows route to cloud:<id>!
	env.cloud.Set(
		buildq.CloudRunnerInfo{
			ID:       "clr_mac",
			Name:     "GitHub macOS",
			Provider: "github_actions",
			Labels:   []string{"macos-15"},
			Enabled:  true,
		},
		buildq.CloudRunnerInfo{
			ID:       "clr_win",
			Name:     "GitHub Windows",
			Provider: "github_actions",
			Labels:   []string{"windows-latest"},
			Enabled:  true,
		},
	)
	jCloudUI, err := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindUITest,
		ProjectID: "prj_ios",
		Cmd:       "xcodebuild test -scheme UITests",
	})
	if err != nil {
		t.Fatalf("submit node_required with cloud runner: %v", err)
	}
	if jCloudUI.Route != "cloud:clr_mac" || jCloudUI.RouteLabel != "cloud: GitHub macOS" {
		t.Fatalf("jCloudUI route = (%s, %s), want (cloud:clr_mac, cloud: GitHub macOS)", jCloudUI.Route, jCloudUI.RouteLabel)
	}
	cCloud, _ := env.q.TryClaimForCloud(ctx, "clr_mac")
	if cCloud == nil || cCloud.JobID != jCloudUI.ID {
		t.Fatalf("expected clr_mac to claim jCloudUI, got %+v", cCloud)
	}
	_, _ = env.q.Finish(ctx, jCloudUI.ID, buildq.FinishReport{State: buildq.StateSucceeded})

	jCloudWin, err := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindWindows,
		ProjectID: "prj_win",
		Cmd:       "msbuild GuildHall.sln",
	})
	if err != nil {
		t.Fatalf("submit windows with cloud runner: %v", err)
	}
	if jCloudWin.Route != "cloud:clr_win" {
		t.Fatalf("jCloudWin route = %s, want cloud:clr_win", jCloudWin.Route)
	}
	cCloudWin, _ := env.q.TryClaimForCloud(ctx, "clr_win")
	if cCloudWin == nil || cCloudWin.JobID != jCloudWin.ID {
		t.Fatalf("expected clr_win to claim jCloudWin, got %+v", cCloudWin)
	}
	_, _ = env.q.Finish(ctx, jCloudWin.ID, buildq.FinishReport{State: buildq.StateSucceeded})

	// 6. Spend cap reached on cloud runner -> skips runner and falls back!
	capMicro := int64(1000)
	env.cloud.Set(buildq.CloudRunnerInfo{
		ID:              "clr_mac",
		Name:            "GitHub macOS",
		Provider:        "github_actions",
		Labels:          []string{"macos-15"},
		Enabled:         true,
		SpendCapMicro:   &capMicro,
		SpendMonthMicro: 1000, // cap reached
	})
	jCapFall, err := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindTest,
		ProjectID: "prj_ios",
		Cmd:       "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme App",
	})
	if err != nil {
		t.Fatalf("submit after cap reached: %v", err)
	}
	if jCapFall.Route != buildq.RouteWindow {
		t.Fatalf("expected fallback to window after cloud spend cap reached, got %s", jCapFall.Route)
	}
	if cSkip, _ := env.q.TryClaimForCloud(ctx, "clr_mac"); cSkip != nil {
		t.Fatalf("cloud runner at spend cap must not claim jobs")
	}

	// 7. Bring a capable macOS node online -> Reconcile re-routes jCapFall from window -> node:<id>!
	env.nodes.Set(buildq.NodeInfo{
		ID:           "nod_mac",
		Name:         "Lin's Mac",
		OS:           "macos",
		State:        buildq.NodeStateOnline,
		Enabled:      true,
		Capabilities: []string{"xcode:27.2", "sim:iOS-27"},
	})
	if err := env.q.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	jRerouted, _ := env.q.GetJob(ctx, jCapFall.ID)
	if jRerouted.Route != "node:nod_mac" || jRerouted.RouteLabel != "node: Lin's Mac" {
		t.Fatalf("reconciled route = (%s, %s), want (node:nod_mac, node: Lin's Mac)", jRerouted.Route, jRerouted.RouteLabel)
	}
	// Online node takes priority over enabled cloud runner!
	env.cloud.Set(buildq.CloudRunnerInfo{
		ID:       "clr_mac",
		Name:     "GitHub macOS",
		Provider: "github_actions",
		Labels:   []string{"macos-15"},
		Enabled:  true,
	})
	if cCloudBlocked, _ := env.q.TryClaimForCloud(ctx, "clr_mac"); cCloudBlocked != nil {
		t.Fatalf("cloud runner must not claim when capable online node exists")
	}
	cNode, _ := env.q.TryClaimForNode(ctx, "nod_mac")
	if cNode == nil || cNode.JobID != jCapFall.ID {
		t.Fatalf("expected nod_mac to claim jCapFall, got %+v", cNode)
	}
	_, _ = env.q.Finish(ctx, jCapFall.ID, buildq.FinishReport{State: buildq.StateSucceeded})

	// 8. Registered OFFLINE node for node_required (no cloud) -> waits with node_offline, does NOT fail early!
	env.cloud.Set()
	env.nodes.Set(buildq.NodeInfo{
		ID:           "nod_and",
		Name:         "Linux Android Box",
		OS:           "linux",
		State:        buildq.NodeStateOffline,
		Enabled:      true,
		Capabilities: []string{"android-emulator:api-36", "jdk:21"},
	})
	jOfflineWait, err := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindTest,
		ProjectID: "prj_and",
		Cmd:       "./gradlew connectedAndroidTest",
	})
	if err != nil {
		t.Fatalf("expected offline registered node to queue with node_offline, got err: %v", err)
	}
	if jOfflineWait.WaitReason != buildq.WaitReasonNodeOffline || jOfflineWait.Route != "node:nod_and" {
		t.Fatalf("jOfflineWait = (%s, %s), want (node:nod_and, node_offline)", jOfflineWait.Route, jOfflineWait.WaitReason)
	}
	// Even if exclusive window opens, hub MUST NEVER claim a node_required job!
	_ = env.q.SetWindowState(ctx, buildq.WindowState{Enabled: true, Active: true})
	if cBad, _ := env.q.TryClaimHub(ctx, "hub"); cBad != nil {
		t.Fatalf("lean hub MUST NEVER claim node_required job even in active window, got %+v", cBad)
	}

	assertReduceBuildqClean(t, env.st)
}

// ---------- 5. Standard & Plus routing: pins and R7 overflow (global + per-node + overflow_after) ----------

func TestStandardAndPlusPinsAndOverflow(t *testing.T) {
	for _, prof := range []limits.Name{limits.Standard, limits.Plus} {
		t.Run(string(prof), func(t *testing.T) {
			caps := limits.For(prof, limits.DiskNormal)
			env := openFullTestEnv(t, buildq.Config{
				Caps:            caps,
				OverflowToNodes: false, // global switch initially OFF
				OverflowAfter:   300 * time.Second,
			}, nil)
			ctx := context.Background()

			env.nodes.Set(
				buildq.NodeInfo{
					ID:           "nod_plain",
					Name:         "Plain Mac",
					OS:           "macos",
					State:        buildq.NodeStateOnline,
					Enabled:      true,
					Capabilities: []string{"xcode:27.2", "sim:iOS-27"},
					Overflow:     false,
				},
				buildq.NodeInfo{
					ID:           "nod_over",
					Name:         "Overflow Mac",
					OS:           "macos",
					State:        buildq.NodeStateOnline,
					Enabled:      true,
					Capabilities: []string{"xcode:27.2", "sim:iOS-27"},
					Overflow:     true,
				},
			)

			// Project-pinned job goes ONLY to pinned node (hub skips it!).
			jPinned, err := env.q.Submit(ctx, buildq.SubmitSpec{
				Kind:      buildq.KindUITest,
				ProjectID: "prj_1",
				Cmd:       "xcodebuild test -scheme UI",
				Overrides: &buildq.ClassifyOverrides{
					PinToNode: map[buildq.Kind]string{buildq.KindUITest: "nod_plain"},
				},
			})
			if err != nil {
				t.Fatalf("submit pinned: %v", err)
			}
			if jPinned.Route != "node:nod_plain" {
				t.Fatalf("pinned route = %s, want node:nod_plain", jPinned.Route)
			}
			if cHub, _ := env.q.TryClaimHub(ctx, "hub"); cHub != nil {
				t.Fatalf("hub must skip node-pinned job, got %+v", cHub)
			}
			cPin, _ := env.q.TryClaimForNode(ctx, "nod_plain")
			if cPin == nil || cPin.JobID != jPinned.ID {
				t.Fatalf("expected nod_plain to claim pinned job, got %+v", cPin)
			}
			_, _ = env.q.Finish(ctx, jPinned.ID, buildq.FinishReport{State: buildq.StateSucceeded})

			// Occupy hub slot, enqueue a regular compile job -> verify overflow gate!
			jHub1, _ := env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, ProjectID: "prj_1", Cmd: "go build ./1"})
			if _, err := env.q.TryClaimHub(ctx, "hub"); err != nil {
				t.Fatalf("claim jHub1: %v", err)
			}
			jWait, _ := env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, ProjectID: "prj_1", Cmd: "go build ./2"})

			// Wait 400s (> 300s), but global OverflowToNodes is FALSE -> neither node may steal!
			env.clk.Advance(400 * time.Second)
			if c, _ := env.q.TryClaimForNode(ctx, "nod_over"); c != nil {
				t.Fatalf("overflow claimed while global OverflowToNodes=false: %+v", c)
			}

			// Turn global OverflowToNodes ON; reset wait by submitting a fresh job (0s waited).
			_ = env.q.SetOverflowConfig(ctx, true, 300*time.Second, false)
			// nod_plain has per-node Overflow=false -> MUST NOT take jWait even after 400s!
			if c, _ := env.q.TryClaimForNode(ctx, "nod_plain"); c != nil {
				t.Fatalf("node with Overflow=false must not take overflow job: %+v", c)
			}
			// nod_over has Overflow=true AND jWait waited 400s >= 300s -> claims jWait!
			cOver, _ := env.q.TryClaimForNode(ctx, "nod_over")
			if cOver == nil || cOver.JobID != jWait.ID {
				t.Fatalf("expected nod_over to take overflow job after 300s, got %+v", cOver)
			}
			_, _ = env.q.Finish(ctx, jWait.ID, buildq.FinishReport{State: buildq.StateSucceeded})

			// Fresh job with wait < 300s must NOT overflow yet!
			jFresh, _ := env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, ProjectID: "prj_1", Cmd: "go build ./fresh"})
			env.clk.Advance(100 * time.Second)
			if c, _ := env.q.TryClaimForNode(ctx, "nod_over"); c != nil {
				t.Fatalf("overflow triggered prematurely at 100s < 300s: %+v", c)
			}
			// Advance past 300s -> now overflows!
			env.clk.Advance(210 * time.Second)
			cFresh, _ := env.q.TryClaimForNode(ctx, "nod_over")
			if cFresh == nil || cFresh.JobID != jFresh.ID {
				t.Fatalf("expected fresh job to overflow after 310s, got %+v", cFresh)
			}
			_, _ = env.q.Finish(ctx, jFresh.ID, buildq.FinishReport{State: buildq.StateSucceeded})
			_, _ = env.q.Finish(ctx, jHub1.ID, buildq.FinishReport{State: buildq.StateSucceeded})

			assertReduceBuildqClean(t, env.st)
		})
	}
}

// ---------- 6. Signing security, Held sign-off, two-person signing_maintenance, upload hub-only ----------

func TestSigningSecurityHeldSignOffAndUploadHubOnly(t *testing.T) {
	caps := limits.For(limits.Standard, limits.DiskNormal)
	roles := newFakeRoles()
	roles.Grant("mem_dev", identity.RoleDeveloper)
	roles.Grant("mem_rm1", identity.RoleReleaseManager)
	roles.Grant("mem_rm2", identity.RoleReleaseManager)
	devs := &fakeDevAccounts{confirmed: map[string]bool{"apple": true, "google_play": false}}

	env := openFullTestEnv(t, buildq.Config{
		Caps:            caps,
		OverflowToNodes: true,
		OverflowAfter:   1 * time.Second,
	}, func(d *buildq.Deps) {
		d.Roles = roles
		d.DevAccounts = devs
	})
	ctx := context.Background()

	env.nodes.Set(
		buildq.NodeInfo{
			ID:             "nod_untrusted",
			Name:           "Untrusted Mac",
			OS:             "macos",
			State:          buildq.NodeStateOnline,
			Enabled:        true,
			Capabilities:   []string{"xcode:27.2", "sim:iOS-27"},
			TrustedSigning: false,
			Overflow:       true,
		},
		buildq.NodeInfo{
			ID:             "nod_trusted",
			Name:           "Trusted Mac",
			OS:             "macos",
			State:          buildq.NodeStateOnline,
			Enabled:        true,
			Capabilities:   []string{"xcode:27.2", "sim:iOS-27"},
			TrustedSigning: true,
			Overflow:       true,
		},
	)
	env.cloud.Set(buildq.CloudRunnerInfo{
		ID:       "clr_mac",
		Name:     "GitHub macOS",
		Provider: "github_actions",
		Labels:   []string{"macos-15"},
		Enabled:  true,
	})

	// 1. Unconfirmed developer account -> fails early with developer_account_unconfirmed (R44).
	_, err := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:         buildq.KindRelease,
		ProjectID:    "prj_and",
		Platform:     "google_play",
		AppKey:       "guild-android",
		NeedsSigning: true,
		Cmd:          "./gradlew bundleRelease",
	})
	assertWireReason(t, err, connect.CodeFailedPrecondition, buildq.EndReasonDeveloperAccountUnconfirmed)

	// 2. Release enters Held; non-release_manager refused; release_manager unlocks to Queued!
	jRel, err := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindRelease,
		ProjectID: "prj_ios",
		ThreadID:  "thr_rel",
		Platform:  "apple",
		AppKey:    "guild-ios",
		Channel:   "testflight",
		Cmd:       "xcodebuild -exportArchive",
	})
	if err != nil {
		t.Fatalf("submit release: %v", err)
	}
	if jRel.State != buildq.StateHeld || jRel.WaitReason != buildq.WaitReasonSignoffRequired {
		t.Fatalf("release initial state = (%s, %s), want (Held, signoff_required)", jRel.State, jRel.WaitReason)
	}
	// Cannot be claimed while Held!
	if c, _ := env.q.TryClaimHub(ctx, "hub"); c != nil {
		t.Fatalf("hub claimed Held release job")
	}
	if c, _ := env.q.TryClaimForNode(ctx, "nod_trusted"); c != nil {
		t.Fatalf("node claimed Held release job")
	}
	// Non-release-manager sign-off refused!
	_, err = env.q.SignOffRelease(ctx, jRel.ID, "mem_dev", "developer", "")
	assertWireReason(t, err, connect.CodePermissionDenied, "release_manager_required")

	// Release manager signs off -> transitions to Queued!
	jRelSigned, err := env.q.SignOffRelease(ctx, jRel.ID, "mem_rm1", "release_manager", "")
	if err != nil || jRelSigned.State != buildq.StateQueued {
		t.Fatalf("SignOffRelease = (%+v, %v), want Queued", jRelSigned, err)
	}

	// Untrusted node & cloud runner MUST NEVER claim signing job!
	env.clk.Advance(10 * time.Second)
	if c, _ := env.q.TryClaimForNode(ctx, "nod_untrusted"); c != nil {
		t.Fatalf("untrusted node claimed signing job!")
	}
	if c, _ := env.q.TryClaimForCloud(ctx, "clr_mac"); c != nil {
		t.Fatalf("cloud runner claimed signing job!")
	}
	// Hub claims & finishes with SigningSummary!
	cRel, _ := env.q.TryClaimHub(ctx, "hub")
	if cRel == nil || cRel.JobID != jRel.ID {
		t.Fatalf("expected hub to claim signed-off release, got %+v", cRel)
	}
	finRel, err := env.q.Finish(ctx, jRel.ID, buildq.FinishReport{
		State: buildq.StateSucceeded,
		SignedWith: &buildq.SigningInfo{
			AppKey:        "guild-ios",
			Method:        "app-store",
			DevinfoCommit: "abc123456789",
			Label:         "signed",
		},
	})
	if err != nil {
		t.Fatalf("finish release: %v", err)
	}
	if !strings.Contains(finRel.SigningSummary, "guild-ios") || !strings.Contains(finRel.SigningSummary, "abc1234") {
		t.Fatalf("unexpected signing_summary: %q", finRel.SigningSummary)
	}
	if got := finRel.ToProto().GetSignedWith(); got == nil || got.GetMethod() != "app-store" {
		t.Fatalf("ToProto SignedWith = %+v", got)
	}

	// 3. Trusted node CAN run a pinned signed package, untrusted node CANNOT!
	jSignedPkg, err := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:         buildq.KindPackage,
		ProjectID:    "prj_ios",
		Platform:     "apple",
		AppKey:       "guild-ios",
		NeedsSigning: true,
		PinnedNode:   "nod_trusted",
		Cmd:          "xcodebuild archive -scheme App",
	})
	if err != nil {
		t.Fatalf("submit signed package: %v", err)
	}
	if c, _ := env.q.TryClaimForNode(ctx, "nod_untrusted"); c != nil {
		t.Fatalf("untrusted node claimed signed package")
	}
	cTrusted, _ := env.q.TryClaimForNode(ctx, "nod_trusted")
	if cTrusted == nil || cTrusted.JobID != jSignedPkg.ID {
		t.Fatalf("expected trusted node to claim pinned signed package, got %+v", cTrusted)
	}
	_, _ = env.q.Finish(ctx, jSignedPkg.ID, buildq.FinishReport{State: buildq.StateSucceeded})

	// 4. Upload job: enters Held, NEVER leaves hub even with trusted node, pin, overflow, or cloud (§0.2 item 19)!
	jUp, err := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:       buildq.KindUpload,
		ProjectID:  "prj_ios",
		Platform:   "apple",
		AppKey:     "guild-ios",
		PinnedNode: "nod_trusted", // must be ignored for hub-only upload!
		Cmd:        "xcrun altool --upload-app",
	})
	if err != nil {
		t.Fatalf("submit upload: %v", err)
	}
	if jUp.State != buildq.StateHeld || jUp.Route != buildq.RouteHub {
		t.Fatalf("upload initial = (%s, %s), want (Held, hub)", jUp.State, jUp.Route)
	}
	_, err = env.q.SignOffRelease(ctx, jUp.ID, "mem_rm1", "release_manager", "")
	if err != nil {
		t.Fatalf("sign off upload: %v", err)
	}
	env.clk.Advance(10 * time.Second)
	if c, _ := env.q.TryClaimForNode(ctx, "nod_trusted"); c != nil {
		t.Fatalf("trusted node MUST NEVER claim upload job (§0.2 item 19)!")
	}
	if c, _ := env.q.TryClaimForCloud(ctx, "clr_mac"); c != nil {
		t.Fatalf("cloud runner MUST NEVER claim upload job (§0.2 item 19)!")
	}
	cUp, _ := env.q.TryClaimHub(ctx, "hub")
	if cUp == nil || cUp.JobID != jUp.ID {
		t.Fatalf("expected hub to claim upload job, got %+v", cUp)
	}
	_, _ = env.q.Finish(ctx, jUp.ID, buildq.FinishReport{State: buildq.StateSucceeded})

	// 5. signing_maintenance requires TWO distinct approvers; self-confirm rejected (R30)!
	jSM, err := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindSigningMaintenance,
		ProjectID: "prj_ios",
		Platform:  "apple",
		Cmd:       "fastlane match appstore",
	})
	if err != nil {
		t.Fatalf("submit signing_maintenance: %v", err)
	}
	jSM1, err := env.q.SignOffRelease(ctx, jSM.ID, "mem_rm1", "release_manager", "")
	if err != nil || jSM1.State != buildq.StateHeld {
		t.Fatalf("after 1st approval, signing_maintenance must stay Held, got (%+v, %v)", jSM1, err)
	}
	_, err = env.q.SignOffRelease(ctx, jSM.ID, "mem_rm1", "release_manager", "")
	assertWireReason(t, err, connect.CodePermissionDenied, "self_confirm")

	jSM2, err := env.q.SignOffRelease(ctx, jSM.ID, "mem_rm2", "release_manager", "")
	if err != nil || jSM2.State != buildq.StateQueued {
		t.Fatalf("after 2nd distinct approval, signing_maintenance must be Queued, got (%+v, %v)", jSM2, err)
	}

	// 6. 24 h approval TTL expiry reverts Queued release back to Held!
	env.clk.Advance(25 * time.Hour)
	if c, _ := env.q.TryClaimHub(ctx, "hub"); c != nil {
		t.Fatalf("expired approval job must not be claimed, got %+v", c)
	}
	jSMExp, _ := env.q.GetJob(ctx, jSM.ID)
	if jSMExp.State != buildq.StateHeld {
		t.Fatalf("expected expired approval job to revert to Held, got %s", jSMExp.State)
	}

	assertReduceBuildqClean(t, env.st)
	assertReduceJobClean(t, env.st, jRel.ID)
}

// ---------- 7. Guards (pause, kill switch, disk >= 85%, memory guard, UPS battery), reorder & node loss ----------

type testDiskSampler func(ctx context.Context, path string) (disk.Sample, error)

func (f testDiskSampler) Sample(ctx context.Context, path string) (disk.Sample, error) {
	return f(ctx, path)
}

type testMemSampler func(ctx context.Context) (mempressure.Sample, error)

func (f testMemSampler) Sample(ctx context.Context) (mempressure.Sample, error) {
	return f(ctx)
}

func TestGuardsReorderAndNodeLoss(t *testing.T) {
	caps := limits.For(limits.Standard, limits.DiskNormal)
	guardClk := newFakeClock(time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC))

	// Wire real *disk.Monitor and *mempressure.Guard directly to prove port compatibility!
	diskUsed := 50.0
	diskMon, err := disk.New(disk.Options{
		Path: t.TempDir(),
		Now:  guardClk.Now,
		Sampler: testDiskSampler(func(_ context.Context, path string) (disk.Sample, error) {
			total := uint64(500) << 30
			used := uint64(float64(total) * diskUsed / 100.0)
			return disk.Sample{At: guardClk.Now(), Path: path, TotalBytes: total, UsedBytes: used, FreeBytes: total - used}, nil
		}),
	})
	if err != nil {
		t.Fatalf("disk.New: %v", err)
	}
	_, _ = diskMon.CheckNow(context.Background())

	memCrit := false
	memGuard, err := mempressure.New(mempressure.Options{
		Caps: caps,
		Sampler: testMemSampler(func(context.Context) (mempressure.Sample, error) {
			if memCrit {
				return mempressure.Sample{At: guardClk.Now(), Pressure: mempressure.PressureCritical, SwapUsedBytes: 8 << 30}, nil
			}
			return mempressure.Sample{At: guardClk.Now(), Pressure: mempressure.PressureNormal}, nil
		}),
	})
	if err != nil {
		t.Fatalf("mempressure.New: %v", err)
	}
	_, _ = memGuard.Step(context.Background())

	env := openFullTestEnv(t, buildq.Config{Caps: caps}, func(d *buildq.Deps) {
		d.DiskGuard = diskMon
		d.MemoryGuard = memGuard
	})
	ctx := context.Background()

	// Submit normal, maintenance, and P0 jobs.
	jNorm, _ := env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, Cmd: "go build ./norm", Priority: buildq.PriorityNormal})
	jMaint, _ := env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindMaintenance, Cmd: "cleanup level1"})
	jP0, _ := env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, Cmd: "go build ./p0", Priority: buildq.PriorityP0})

	// Pause blocks everything + writes audit `queue.paused` / `queue.resumed` (R56).
	if _, err := env.q.Pause(ctx, "mem_admin", "deploying", ""); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if c, _ := env.q.TryClaimHub(ctx, "hub"); c != nil {
		t.Fatalf("paused queue claimed %+v", c)
	}
	if _, err := env.q.Resume(ctx, "mem_admin", ""); err != nil {
		t.Fatalf("resume: %v", err)
	}
	actions := queryAuditActions(t, env.st)
	hasPaused, hasResumed := false, false
	for _, a := range actions {
		if a == "queue.paused" {
			hasPaused = true
		}
		if a == "queue.resumed" {
			hasResumed = true
		}
	}
	if !hasPaused || !hasResumed {
		t.Fatalf("expected queue.paused and queue.resumed audit entries, got %v", actions)
	}

	// Kill switch blocks even P0 and maintenance!
	_ = env.q.SetKillSwitch(ctx, true)
	if c, _ := env.q.TryClaimHub(ctx, "hub"); c != nil {
		t.Fatalf("kill switch allowed claim %+v", c)
	}
	_ = env.q.SetKillSwitch(ctx, false)

	// Memory guard critical blocks hub!
	memCrit = true
	_, _ = memGuard.Step(ctx)
	_ = env.q.Reconcile(ctx)
	if c, _ := env.q.TryClaimHub(ctx, "hub"); c != nil {
		t.Fatalf("memory guard critical allowed claim %+v", c)
	}
	jNormMem, _ := env.q.GetJob(ctx, jNorm.ID)
	if jNormMem.WaitReason != buildq.WaitReasonMemoryGuard {
		t.Fatalf("wait_reason under memory guard = %q, want memory_guard", jNormMem.WaitReason)
	}
	memCrit = false
	guardClk.Advance(3 * time.Minute)
	_, _ = memGuard.Step(ctx)
	guardClk.Advance(1 * time.Minute)
	_, _ = memGuard.Step(ctx)

	// Disk >= 85%: P0 and maintenance STILL allowed; normal blocked with `disk_guard` (§4.3)!
	diskUsed = 87.0
	_, _ = diskMon.CheckNow(ctx)
	_ = env.q.Reconcile(ctx)
	jNormDisk, _ := env.q.GetJob(ctx, jNorm.ID)
	if jNormDisk.WaitReason != buildq.WaitReasonDiskGuard {
		t.Fatalf("wait_reason under disk 87%% = %q, want disk_guard", jNormDisk.WaitReason)
	}
	// Claim P0 first, then maintenance, then normal must remain blocked!
	cP0, _ := env.q.TryClaimHub(ctx, "hub")
	if cP0 == nil || cP0.JobID != jP0.ID {
		t.Fatalf("disk >= 85%% must allow P0, got %+v", cP0)
	}
	_, _ = env.q.Finish(ctx, jP0.ID, buildq.FinishReport{State: buildq.StateSucceeded})

	cMaint, _ := env.q.TryClaimHub(ctx, "hub")
	if cMaint == nil || cMaint.JobID != jMaint.ID {
		t.Fatalf("disk >= 85%% must allow maintenance, got %+v", cMaint)
	}
	_, _ = env.q.Finish(ctx, jMaint.ID, buildq.FinishReport{State: buildq.StateSucceeded})

	if cNormBlocked, _ := env.q.TryClaimHub(ctx, "hub"); cNormBlocked != nil {
		t.Fatalf("disk >= 85%% must block normal job, got %+v", cNormBlocked)
	}
	// Clear disk guard -> normal job runs!
	diskUsed = 50.0
	_, _ = diskMon.CheckNow(ctx)
	_ = env.q.Reconcile(ctx)
	cNorm, _ := env.q.TryClaimHub(ctx, "hub")
	if cNorm == nil || cNorm.JobID != jNorm.ID {
		t.Fatalf("expected normal job after disk cleared, got %+v", cNorm)
	}
	_, _ = env.q.Finish(ctx, jNorm.ID, buildq.FinishReport{State: buildq.StateSucceeded})

	// Power guard (UPS battery) blocks hub with wait_reason="power".
	jPow, _ := env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, Cmd: "go build ./pow"})
	_ = env.q.SetPowerGuard(ctx, true)
	if c, _ := env.q.TryClaimHub(ctx, "hub"); c != nil {
		t.Fatalf("power guard allowed claim %+v", c)
	}
	jPowCur, _ := env.q.GetJob(ctx, jPow.ID)
	if jPowCur.WaitReason != buildq.WaitReasonPower {
		t.Fatalf("power guard wait_reason = %q, want power", jPowCur.WaitReason)
	}
	_ = env.q.SetPowerGuard(ctx, false)
	_, _ = env.q.Cancel(ctx, jPow.ID, "mem_1", "", "")

	// ReorderJob within same priority works, while moving normal ahead of P0 is refused!
	jA, _ := env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, InitiatorID: "mem_1", Cmd: "go build ./a"})
	jB, _ := env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, InitiatorID: "mem_2", Cmd: "go build ./b"})
	jHot, _ := env.q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, InitiatorID: "mem_3", Priority: buildq.PriorityP0, Cmd: "go build ./hot"})
	if _, err := env.q.ReorderJob(ctx, jB.ID, jHot.ID, "mem_admin", ""); err == nil {
		t.Fatalf("expected ReorderJob ahead of P0 to fail")
	}
	if _, err := env.q.ReorderJob(ctx, jB.ID, jA.ID, "mem_admin", ""); err != nil {
		t.Fatalf("ReorderJob same priority: %v", err)
	}
	jobs, _, _ := env.q.ListQueue(ctx, buildq.ListOptions{})
	if len(jobs) != 3 || jobs[0].ID != jHot.ID || jobs[1].ID != jB.ID || jobs[2].ID != jA.ID {
		t.Fatalf("unexpected order after ReorderJob: [%s, %s, %s]", jobs[0].ID, jobs[1].ID, jobs[2].ID)
	}

	// Node loss (R8): compile auto-requeues once; signed package NEVER auto-requeues.
	env.nodes.Set(buildq.NodeInfo{
		ID:             "nod_loss",
		Name:           "Flaky Mac",
		OS:             "macos",
		State:          buildq.NodeStateOnline,
		Enabled:        true,
		Capabilities:   []string{"xcode:27.2"},
		TrustedSigning: true,
	})
	jNodeComp, _ := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:       buildq.KindCompile,
		PinnedNode: "nod_loss",
		Cmd:        "xcodebuild build -scheme A",
	})
	if c, _ := env.q.TryClaimForNode(ctx, "nod_loss"); c == nil || c.JobID != jNodeComp.ID {
		t.Fatalf("claim jNodeComp: %+v", c)
	}
	inter, req, err := env.q.HandleNodeLost(ctx, "nod_loss")
	if err != nil || inter == nil || inter.State != buildq.StateInterrupted || req == nil || req.RetryOf != jNodeComp.ID {
		t.Fatalf("HandleNodeLost compile = (inter=%+v, req=%+v, err=%v)", inter, req, err)
	}
	// Second loss on retried job must NOT auto-requeue again (max 1 automatic retry).
	if c, _ := env.q.TryClaimForNode(ctx, "nod_loss"); c == nil || c.JobID != req.ID {
		t.Fatalf("claim retried job: %+v", c)
	}
	_, req2, _ := env.q.HandleNodeLost(ctx, "nod_loss")
	if req2 != nil {
		t.Fatalf("expected no second auto-requeue, got %+v", req2)
	}
	// Signed package on lost node must NEVER auto-requeue.
	jNodeSign, _ := env.q.Submit(ctx, buildq.SubmitSpec{
		Kind:         buildq.KindPackage,
		NeedsSigning: true,
		PinnedNode:   "nod_loss",
		Cmd:          "xcodebuild archive -scheme A",
	})
	if c, _ := env.q.TryClaimForNode(ctx, "nod_loss"); c == nil || c.JobID != jNodeSign.ID {
		t.Fatalf("claim signed package: %+v", c)
	}
	_, reqSign, _ := env.q.HandleNodeLost(ctx, "nod_loss")
	if reqSign != nil {
		t.Fatalf("signing job MUST NEVER auto-requeue on node loss, got %+v", reqSign)
	}

	assertReduceBuildqClean(t, env.st)
}

// ---------- 8. WP-112 Acceptance: Property / Randomized Stress Test across ALL 3 Profiles (§4.8) ----------

func TestWP112AcceptancePropertyStressAllProfiles(t *testing.T) {
	profiles := []limits.Name{limits.Lean, limits.Standard, limits.Plus}
	for profIdx, prof := range profiles {
		t.Run(string(prof), func(t *testing.T) {
			rng := rand.New(rand.NewSource(int64(112000 + profIdx*97)))
			caps := limits.For(prof, limits.DiskNormal)
			roles := newFakeRoles()
			roles.Grant("mem_rm", identity.RoleReleaseManager)
			roles.Grant("mem_rm2", identity.RoleReleaseManager)

			env := openFullTestEnv(t, buildq.Config{
				Caps:            caps,
				OverflowToNodes: prof != limits.Lean,
				OverflowAfter:   120 * time.Second,
				NodeRequired: map[string]bool{
					buildq.HeavyTypeAppleUITest: true,
				},
			}, func(d *buildq.Deps) {
				d.Roles = roles
			})
			ctx := context.Background()

			// Maintain dynamic cluster of 3 build nodes + 2 cloud runners.
			nodeList := []buildq.NodeInfo{
				{
					ID:             "nod_mac_untrusted",
					Name:           "Mac Untrusted",
					OS:             "macos",
					State:          buildq.NodeStateOnline,
					Enabled:        true,
					Capabilities:   []string{"xcode:27.2", "sim:iOS-27", "sim:tvOS-27"},
					TrustedSigning: false,
					Overflow:       true,
				},
				{
					ID:             "nod_mac_trusted",
					Name:           "Mac Trusted",
					OS:             "macos",
					State:          buildq.NodeStateOnline,
					Enabled:        true,
					Capabilities:   []string{"xcode:27.2", "sim:iOS-27"},
					TrustedSigning: true,
					Overflow:       false,
				},
				{
					ID:             "nod_win",
					Name:           "Win Builder",
					OS:             "windows",
					State:          buildq.NodeStateOnline,
					Enabled:        true,
					Capabilities:   []string{"windows:msbuild"},
					TrustedSigning: false,
					Overflow:       false,
				},
				{
					ID:             "nod_linux",
					Name:           "Android Builder",
					OS:             "linux",
					State:          buildq.NodeStateOnline,
					Enabled:        true,
					Capabilities:   []string{"android-emulator:api-36", "jdk:21"},
					TrustedSigning: false,
					Overflow:       false,
				},
			}
			cloudList := []buildq.CloudRunnerInfo{
				{
					ID:       "clr_mac",
					Name:     "GHA macOS",
					Provider: "github_actions",
					Labels:   []string{"macos-15"},
					Enabled:  false,
				},
				{
					ID:       "clr_win",
					Name:     "GHA Win",
					Provider: "github_actions",
					Labels:   []string{"windows-latest"},
					Enabled:  false,
				},
			}
			env.nodes.Set(nodeList...)
			env.cloud.Set(cloudList...)

			windowActive := false
			paused := false
			type runningEntry struct {
				jobID   string
				target  string // "hub" | "node:<id>" | "cloud:<id>"
				endAtMs int64
			}
			running := make(map[string]runningEntry)
			submitted := make(map[string]*buildq.Job)
			heldIDs := make([]string, 0)
			claimedIDs := make(map[string]bool)

			assertSQLInvariants := func(step int) {
				t.Helper()
				// Invariant 1 (R27): NEVER >1 job Preparing/Running on hub!
				var hubRunning int
				err := env.st.Read(ctx, func(r *store.Reader) error {
					return r.QueryRowContext(ctx, `
						SELECT COUNT(*) FROM build_job
						WHERE ran_on = 'hub' AND state IN ('Preparing', 'Running')`).Scan(&hubRunning)
				})
				if err != nil {
					t.Fatalf("step %d check hub count: %v", step, err)
				}
				if hubRunning > 1 {
					t.Fatalf("step %d INVARIANT BREACH: %d jobs concurrently running on hub (max 1)", step, hubRunning)
				}

				// Invariant 2 (R27): NEVER >1 job Preparing/Running on any single node!
				for _, n := range nodeList {
					var nodeRunning int
					err := env.st.Read(ctx, func(r *store.Reader) error {
						return r.QueryRowContext(ctx, `
							SELECT COUNT(*) FROM build_job
							WHERE node_id = ? AND state IN ('Preparing', 'Running')`, n.ID).Scan(&nodeRunning)
					})
					if err != nil {
						t.Fatalf("step %d check node %s count: %v", step, n.ID, err)
					}
					if nodeRunning > 1 {
						t.Fatalf("step %d INVARIANT BREACH: %d jobs concurrently running on node %s (max 1)", step, nodeRunning, n.ID)
					}
				}
			}

			// Run 90 randomized simulation steps across 10 initiators.
			initiators := make([]string, 10)
			for i := range initiators {
				initiators[i] = fmt.Sprintf("mem_%02d", i)
			}

			for step := 0; step < 90; step++ {
				env.clk.Advance(time.Duration(10+rng.Intn(50)) * time.Second)
				nowMs := env.clk.Now().UnixMilli()

				// Finish any simulated running jobs whose end time has passed.
				for id, re := range running {
					if nowMs >= re.endAtMs {
						state := buildq.StateSucceeded
						if rng.Intn(6) == 0 {
							state = buildq.StateFailed
						}
						if _, err := env.q.Finish(ctx, id, buildq.FinishReport{State: state}); err != nil {
							t.Fatalf("step %d finish %s: %v", step, id, err)
						}
						delete(running, id)
					}
				}

				// Randomly toggle node online/offline, cloud enabled, window active, or pause.
				switch rng.Intn(10) {
				case 0:
					idx := rng.Intn(len(nodeList))
					if nodeList[idx].State == buildq.NodeStateOnline {
						nodeList[idx].State = buildq.NodeStateOffline
					} else {
						nodeList[idx].State = buildq.NodeStateOnline
					}
					env.nodes.Set(nodeList...)
					_ = env.q.Reconcile(ctx)
				case 1:
					idx := rng.Intn(len(cloudList))
					cloudList[idx].Enabled = !cloudList[idx].Enabled
					env.cloud.Set(cloudList...)
					_ = env.q.Reconcile(ctx)
				case 2:
					if prof == limits.Lean {
						windowActive = !windowActive
						nextS := env.clk.Now().Add(2 * time.Hour).UnixMilli()
						_ = env.q.SetWindowState(ctx, buildq.WindowState{
							Enabled:     true,
							Active:      windowActive,
							Start:       "23:00",
							End:         "03:00",
							NextStartAt: &nextS,
						})
					}
				case 3:
					if !paused && rng.Intn(3) == 0 {
						paused = true
						_, _ = env.q.Pause(ctx, "mem_admin", "stress pause", "")
					} else if paused {
						paused = false
						_, _ = env.q.Resume(ctx, "mem_admin", "")
					}
				}

				// Submit 1–2 randomized jobs from skewed + uniform initiators.
				subCount := 1 + rng.Intn(2)
				for s := 0; s < subCount; s++ {
					// Skew 40% of traffic to mem_00 to stress fairness rank!
					initID := initiators[rng.Intn(len(initiators))]
					if rng.Intn(10) < 4 {
						initID = initiators[0]
					}
					projID := fmt.Sprintf("prj_%d", rng.Intn(3))
					thrID := fmt.Sprintf("thr_%d", rng.Intn(5))
					prio := buildq.PriorityNormal
					switch rng.Intn(12) {
					case 0:
						prio = buildq.PriorityP0
					case 1:
						prio = buildq.PriorityBackground
					}

					var spec buildq.SubmitSpec
					switch rng.Intn(10) {
					case 0, 1:
						// Compile (some identical keys on same thread to exercise coalescing!)
						cmd := fmt.Sprintf("go build ./pkg%d", rng.Intn(3))
						spec = buildq.SubmitSpec{Kind: buildq.KindCompile, ProjectID: projID, ThreadID: thrID, InitiatorID: initID, Priority: prio, Cmd: cmd}
					case 2:
						spec = buildq.SubmitSpec{Kind: buildq.KindTest, ProjectID: projID, ThreadID: thrID, InitiatorID: initID, Priority: prio, Cmd: "go test ./..."}
					case 3:
						// Heavy iOS simulator test (fits window on lean)
						spec = buildq.SubmitSpec{Kind: buildq.KindTest, ProjectID: projID, ThreadID: thrID, InitiatorID: initID, Priority: prio, Cmd: "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme App"}
					case 4:
						// node_required Android emulator on lean
						spec = buildq.SubmitSpec{Kind: buildq.KindTest, ProjectID: projID, ThreadID: thrID, InitiatorID: initID, Priority: prio, Cmd: "./gradlew connectedAndroidTest"}
					case 5:
						// node_required UI test on lean
						spec = buildq.SubmitSpec{Kind: buildq.KindUITest, ProjectID: projID, ThreadID: thrID, InitiatorID: initID, Priority: prio, Cmd: "xcodebuild test -scheme UITests"}
					case 6:
						// Windows build
						spec = buildq.SubmitSpec{Kind: buildq.KindWindows, ProjectID: projID, ThreadID: thrID, InitiatorID: initID, Priority: prio, Cmd: "msbuild App.sln"}
					case 7:
						// Signed package
						spec = buildq.SubmitSpec{Kind: buildq.KindPackage, ProjectID: projID, ThreadID: thrID, InitiatorID: initID, Priority: prio, NeedsSigning: true, Cmd: "xcodebuild archive -scheme App"}
					case 8:
						// Release (enters Held)
						spec = buildq.SubmitSpec{Kind: buildq.KindRelease, ProjectID: projID, ThreadID: thrID, InitiatorID: initID, Priority: prio, Platform: "apple", AppKey: "app", Cmd: "xcodebuild -exportArchive"}
					case 9:
						// Upload (enters Held, strictly hub-only)
						spec = buildq.SubmitSpec{Kind: buildq.KindUpload, ProjectID: projID, ThreadID: thrID, InitiatorID: initID, Priority: prio, Platform: "apple", AppKey: "app", Cmd: "xcrun altool --upload-app"}
					}

					j, err := env.q.Submit(ctx, spec)
					if err != nil {
						// Early failures are allowed only for expected canonical reasons.
						var we *buildq.WireError
						if !errors.As(err, &we) || (we.Reason != buildq.EndReasonNoHeavyBuilder && we.Reason != buildq.EndReasonNoWindowsBuilder && we.Reason != "queue_full") {
							t.Fatalf("step %d unexpected submit error: %v", step, err)
						}
						continue
					}
					submitted[j.ID] = j
					if j.State == buildq.StateHeld {
						heldIDs = append(heldIDs, j.ID)
					}
				}

				// Periodically sign off some Held jobs.
				if len(heldIDs) > 0 && rng.Intn(3) == 0 {
					hid := heldIDs[0]
					heldIDs = heldIDs[1:]
					if _, err := env.q.SignOffRelease(ctx, hid, "mem_rm", "release_manager", ""); err != nil {
						t.Fatalf("step %d signoff %s: %v", step, hid, err)
					}
				}

				// Check P0 dominance on hub before claiming!
				if !paused {
					beforeJobs, _, _ := env.q.ListQueue(ctx, buildq.ListOptions{})
					hubOccupied := false
					hasEligibleHubP0 := false
					for _, bj := range beforeJobs {
						if (bj.State == buildq.StatePreparing || bj.State == buildq.StateRunning) && bj.RanOn == buildq.RouteHub {
							hubOccupied = true
						}
					}
					if !hubOccupied {
						for _, bj := range beforeJobs {
							if bj.State != buildq.StateQueued || bj.Priority != buildq.PriorityP0 {
								continue
							}
							if bj.PinnedNode != "" {
								continue
							}
							if prof == limits.Lean && bj.ResourceClass == buildq.ClassHeavy {
								if bj.NodeRequired || bj.Kind == buildq.KindWindows || !windowActive {
									continue
								}
							}
							hasEligibleHubP0 = true
							break
						}
					}

					// Attempt claims across hub, every node, and every cloud runner!
					if ch, err := env.q.TryClaimHub(ctx, "hub"); err != nil {
						t.Fatalf("step %d claim hub: %v", step, err)
					} else if ch != nil {
						if claimedIDs[ch.JobID] {
							t.Fatalf("step %d job %s claimed twice!", step, ch.JobID)
						}
						claimedIDs[ch.JobID] = true
						cur, _ := env.q.GetJob(ctx, ch.JobID)
						// Invariant: P0 always runs next on hub!
						if hasEligibleHubP0 && cur.Priority != buildq.PriorityP0 {
							t.Fatalf("step %d P0 VIOLATION: hub claimed priority %s while eligible P0 was queued", step, cur.Priority)
						}
						// Invariant: lean hub NEVER runs heavy outside window, NEVER runs node_required, NEVER runs Windows!
						if prof == limits.Lean && cur.ResourceClass == buildq.ClassHeavy {
							if !windowActive {
								t.Fatalf("step %d LEAN VIOLATION: heavy job %s claimed on hub with window closed", step, cur.ID)
							}
							if cur.NodeRequired {
								t.Fatalf("step %d NODE_REQUIRED VIOLATION: node_required job %s claimed on lean hub", step, cur.ID)
							}
							if cur.Kind == buildq.KindWindows {
								t.Fatalf("step %d WINDOWS VIOLATION: windows job %s claimed on lean hub", step, cur.ID)
							}
						}
						_ = env.q.ReportState(ctx, ch.JobID, buildq.StateRunning, "running")
						running[ch.JobID] = runningEntry{jobID: ch.JobID, target: "hub", endAtMs: nowMs + int64((40+rng.Intn(80))*1000)}
					}

					for _, n := range nodeList {
						cn, err := env.q.TryClaimForNode(ctx, n.ID)
						if err != nil {
							t.Fatalf("step %d claim node %s: %v", step, n.ID, err)
						}
						if cn != nil {
							if claimedIDs[cn.JobID] {
								t.Fatalf("step %d job %s claimed twice (node %s)!", step, cn.JobID, n.ID)
							}
							claimedIDs[cn.JobID] = true
							cur, _ := env.q.GetJob(ctx, cn.JobID)
							// Invariant: upload NEVER runs on any node!
							if cur.Kind == buildq.KindUpload {
								t.Fatalf("step %d UPLOAD VIOLATION: upload job %s ran on node %s", step, cur.ID, n.ID)
							}
							// Invariant: signing NEVER runs on untrusted node!
							if cur.NeedsSigning && !n.TrustedSigning {
								t.Fatalf("step %d SIGNING VIOLATION: signing job %s ran on untrusted node %s", step, cur.ID, n.ID)
							}
							_ = env.q.ReportState(ctx, cn.JobID, buildq.StateRunning, "running")
							running[cn.JobID] = runningEntry{jobID: cn.JobID, target: "node:" + n.ID, endAtMs: nowMs + int64((30+rng.Intn(60))*1000)}
						}
					}

					for _, cr := range cloudList {
						cc, err := env.q.TryClaimForCloud(ctx, cr.ID)
						if err != nil {
							t.Fatalf("step %d claim cloud %s: %v", step, cr.ID, err)
						}
						if cc != nil {
							if claimedIDs[cc.JobID] {
								t.Fatalf("step %d job %s claimed twice (cloud %s)!", step, cc.JobID, cr.ID)
							}
							claimedIDs[cc.JobID] = true
							cur, _ := env.q.GetJob(ctx, cc.JobID)
							// Invariant: signing & upload NEVER run on cloud!
							if cur.NeedsSigning || cur.Kind == buildq.KindUpload {
								t.Fatalf("step %d CLOUD SIGNING VIOLATION: signing/upload job %s ran on cloud %s", step, cur.ID, cr.ID)
							}
							_ = env.q.ReportState(ctx, cc.JobID, buildq.StateRunning, "running")
							running[cc.JobID] = runningEntry{jobID: cc.JobID, target: "cloud:" + cr.ID, endAtMs: nowMs + int64((30+rng.Intn(60))*1000)}
						}
					}
				} else {
					// While paused, NO slot may claim!
					if c, _ := env.q.TryClaimHub(ctx, "hub"); c != nil {
						t.Fatalf("step %d claimed hub while paused", step)
					}
					for _, n := range nodeList {
						if c, _ := env.q.TryClaimForNode(ctx, n.ID); c != nil {
							t.Fatalf("step %d claimed node %s while paused", step, n.ID)
						}
					}
				}

				assertSQLInvariants(step)
			}

			// Verify fairness bound under heavily skewed queue:
			// Unpause, flood 12 normal jobs from mem_flood, then 1 normal job from mem_fair ->
			// mem_fair must appear behind AT MOST 2 of mem_flood's queued normal jobs!
			if paused {
				_, _ = env.q.Resume(ctx, "mem_admin", "")
			}
			for i := 0; i < 12; i++ {
				_, err := env.q.Submit(ctx, buildq.SubmitSpec{
					Kind:        buildq.KindCompile,
					ProjectID:   "prj_fair",
					InitiatorID: "mem_flood",
					Priority:    buildq.PriorityNormal,
					Cmd:         fmt.Sprintf("go build ./flood%d", i),
				})
				if err != nil {
					t.Fatalf("flood submit %d: %v", i, err)
				}
			}
			jFair, err := env.q.Submit(ctx, buildq.SubmitSpec{
				Kind:        buildq.KindCompile,
				ProjectID:   "prj_fair",
				InitiatorID: "mem_fair",
				Priority:    buildq.PriorityNormal,
				Cmd:         "go build ./fair",
			})
			if err != nil {
				t.Fatalf("fair submit: %v", err)
			}
			listed, _, _ := env.q.ListQueue(ctx, buildq.ListOptions{})
			floodAhead := 0
			foundFair := false
			for _, lj := range listed {
				if lj.ID == jFair.ID {
					foundFair = true
					break
				}
				if lj.State == buildq.StateQueued && lj.Priority == buildq.PriorityNormal && lj.InitiatorID == "mem_flood" {
					floodAhead++
				}
			}
			if !foundFair {
				t.Fatalf("jFair missing from ListQueue")
			}
			if floodAhead > 2 {
				t.Fatalf("FAIRNESS VIOLATION: mem_fair waited behind %d queued normal jobs from mem_flood (max 2)", floodAhead)
			}

			// Verify NO Replaced job was ever claimed!
			for id := range claimedIDs {
				j, err := env.q.GetJob(ctx, id)
				if err != nil {
					t.Fatalf("get claimed job %s: %v", id, err)
				}
				if j.State == buildq.StateReplaced {
					t.Fatalf("COALESCE VIOLATION: replaced job %s was claimed", id)
				}
			}

			// Verify EVERY emitted buildq event reduces cleanly in reducers.ReduceBuildq!
			assertReduceBuildqClean(t, env.st)
		})
	}
}

// TestConcurrentMultiSlotRaceInvariants exercises concurrent submitters, hub claimers, node
// claimers, cloud claimers, and guard/window toggles simultaneously under -race, verifying that
// SQLite hub (1) and per-node (1) slot invariants hold strictly throughout.
func TestConcurrentMultiSlotRaceInvariants(t *testing.T) {
	caps := limits.For(limits.Lean, limits.DiskNormal)
	env := openFullTestEnv(t, buildq.Config{Caps: caps}, nil)
	ctx := context.Background()

	env.nodes.Set(
		buildq.NodeInfo{
			ID:           "nod_race_1",
			Name:         "Race Mac 1",
			OS:           "macos",
			State:        buildq.NodeStateOnline,
			Enabled:      true,
			Capabilities: []string{"xcode:27.2", "sim:iOS-27"},
		},
		buildq.NodeInfo{
			ID:           "nod_race_2",
			Name:         "Race Win 1",
			OS:           "windows",
			State:        buildq.NodeStateOnline,
			Enabled:      true,
			Capabilities: []string{"windows:msbuild"},
		},
	)

	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		hubActive  int
		nodeActive = make(map[string]int)
		completed  int
		errCh      = make(chan error, 32)
		submitDone = make(chan struct{})
	)
	recordErr := func(err error) {
		select {
		case errCh <- err:
		default:
		}
	}

	// 4 concurrent submitters submitting 40 mixed jobs across light, heavy iOS, and Windows.
	for s := 0; s < 4; s++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				var spec buildq.SubmitSpec
				switch (worker + i) % 3 {
				case 0:
					spec = buildq.SubmitSpec{
						Kind:        buildq.KindCompile,
						ProjectID:   "prj_race",
						InitiatorID: fmt.Sprintf("mem_%d", worker),
						Cmd:         fmt.Sprintf("go build ./w%d_%d", worker, i),
					}
				case 1:
					spec = buildq.SubmitSpec{
						Kind:        buildq.KindTest,
						ProjectID:   "prj_race",
						InitiatorID: fmt.Sprintf("mem_%d", worker),
						Cmd:         "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme App",
					}
				case 2:
					spec = buildq.SubmitSpec{
						Kind:        buildq.KindWindows,
						ProjectID:   "prj_race",
						InitiatorID: fmt.Sprintf("mem_%d", worker),
						Cmd:         "msbuild App.sln",
					}
				}
				if _, err := env.q.Submit(ctx, spec); err != nil {
					recordErr(fmt.Errorf("submit w%d/%d: %w", worker, i, err))
					return
				}
			}
		}(s)
	}
	go func() {
		wg.Wait()
		close(submitDone)
	}()

	// 2 competing hub claimers (must NEVER run >1 hub job concurrently!) + 2 competing node claimers per node.
	var claimWG sync.WaitGroup
	runHubWorker := func(id string) {
		defer claimWG.Done()
		for {
			c, err := env.q.TryClaimHub(ctx, id)
			if err != nil {
				recordErr(err)
				return
			}
			if c != nil {
				mu.Lock()
				hubActive++
				if hubActive > 1 {
					mu.Unlock()
					recordErr(fmt.Errorf("concurrent hub execution: hubActive=%d", hubActive))
					return
				}
				mu.Unlock()
				time.Sleep(2 * time.Millisecond)
				mu.Lock()
				hubActive--
				completed++
				mu.Unlock()
				if _, err := env.q.Finish(ctx, c.JobID, buildq.FinishReport{State: buildq.StateSucceeded}); err != nil {
					recordErr(err)
					return
				}
				continue
			}
			select {
			case <-submitDone:
				mu.Lock()
				done := completed >= 40
				mu.Unlock()
				if done {
					return
				}
				time.Sleep(2 * time.Millisecond)
			default:
				time.Sleep(1 * time.Millisecond)
			}
		}
	}
	runNodeWorker := func(nodeID string) {
		defer claimWG.Done()
		for {
			c, err := env.q.TryClaimForNode(ctx, nodeID)
			if err != nil {
				recordErr(err)
				return
			}
			if c != nil {
				mu.Lock()
				nodeActive[nodeID]++
				if nodeActive[nodeID] > 1 {
					mu.Unlock()
					recordErr(fmt.Errorf("concurrent node %s execution: %d", nodeID, nodeActive[nodeID]))
					return
				}
				mu.Unlock()
				time.Sleep(2 * time.Millisecond)
				mu.Lock()
				nodeActive[nodeID]--
				completed++
				mu.Unlock()
				if _, err := env.q.Finish(ctx, c.JobID, buildq.FinishReport{State: buildq.StateSucceeded}); err != nil {
					recordErr(err)
					return
				}
				continue
			}
			select {
			case <-submitDone:
				mu.Lock()
				done := completed >= 40
				mu.Unlock()
				if done {
					return
				}
				time.Sleep(2 * time.Millisecond)
			default:
				time.Sleep(1 * time.Millisecond)
			}
		}
	}

	claimWG.Add(6)
	go runHubWorker("hub-1")
	go runHubWorker("hub-2")
	go runNodeWorker("nod_race_1")
	go runNodeWorker("nod_race_1")
	go runNodeWorker("nod_race_2")
	go runNodeWorker("nod_race_2")

	claimWG.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent race invariant failed: %v", err)
	}
	if completed != 40 {
		t.Fatalf("completed = %d, want 40", completed)
	}
	assertReduceBuildqClean(t, env.st)
}
