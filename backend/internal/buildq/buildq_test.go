package buildq_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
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
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

func openTestQueue(t *testing.T, cfg buildq.Config) (*buildq.Queue, *store.Store, *blob.Store, *buildq.HMACTurnTokenManager) {
	t.Helper()
	dir := t.TempDir()
	caps := cfg.Caps
	if caps.BuildJobsOnHub() == 0 {
		caps = limits.For(limits.Lean, limits.DiskNormal)
	}
	sizes, err := store.SizesForProfile(string(caps.Name()))
	if err != nil {
		t.Fatalf("sizes for profile: %v", err)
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
		t.Fatalf("open blob store: %v", err)
	}

	aud, err := audit.Open(st, audit.Options{})
	if err != nil {
		t.Fatalf("open audit log: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	tm, err := buildq.NewHMACTurnTokenManager([]byte("test-turn-token-secret-key-0123456789"), nil)
	if err != nil {
		t.Fatalf("new turn token manager: %v", err)
	}

	if cfg.BootID == "" {
		cfg.BootID = "boot_test_01"
	}
	if cfg.LogDir == "" {
		cfg.LogDir = filepath.Join(dir, "build-logs")
	}

	q, err := buildq.New(context.Background(), cfg, buildq.Deps{
		Store:    st,
		Blobs:    bs,
		TurnAuth: tm,
		Audit:    buildq.AuditLogAdapter{Log: aud},
	})
	if err != nil {
		t.Fatalf("new queue: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })
	return q, st, bs, tm
}

func TestClassifyResourceClass(t *testing.T) {
	cases := []struct {
		name string
		kind buildq.Kind
		cmd  string
		want buildq.ResourceClass
	}{
		{"go build", buildq.KindCompile, "go build ./...", buildq.ClassLight},
		{"go build with path and env", buildq.KindCompile, "CGO_ENABLED=0 /opt/homebrew/bin/go build ./cmd/guildd", buildq.ClassLight},
		{"cargo build", buildq.KindCompile, "cargo build --release", buildq.ClassLight},
		{"tsc compile", buildq.KindCompile, "tsc -p tsconfig.json", buildq.ClassLight},
		{"npm run build", buildq.KindCompile, "npm run build", buildq.ClassLight},
		{"pnpm run build", buildq.KindCompile, "pnpm run build", buildq.ClassLight},
		{"xcodebuild build", buildq.KindCompile, "xcodebuild build -scheme GuildHall", buildq.ClassStandard},
		{"swift build", buildq.KindCompile, "swift build -c release", buildq.ClassStandard},
		{"gradle assembleDebug", buildq.KindCompile, "./gradlew assembleDebug", buildq.ClassStandard},
		{"dotnet build", buildq.KindCompile, "dotnet build GuildHall.sln", buildq.ClassStandard},
		{"unknown compile defaults standard", buildq.KindCompile, "custom-compiler --fast", buildq.ClassStandard},
		{"go test", buildq.KindTest, "go test -race ./...", buildq.ClassLight},
		{"swift test", buildq.KindTest, "swift test", buildq.ClassLight},
		{"pytest", buildq.KindTest, "pytest -q", buildq.ClassLight},
		{"gradle unit test", buildq.KindTest, "./gradlew testDebugUnitTest", buildq.ClassLight},
		{"xcodebuild macOS test", buildq.KindTest, "xcodebuild test -destination 'platform=macOS'", buildq.ClassStandard},
		{"xcodebuild iOS simulator test", buildq.KindTest, "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2,name=iPhone 16'", buildq.ClassHeavy},
		{"android instrumented test", buildq.KindTest, "./gradlew connectedAndroidTest", buildq.ClassHeavy},
		{"ui-test always heavy", buildq.KindUITest, "xcodebuild test", buildq.ClassHeavy},
		{"windows always heavy", buildq.KindWindows, "dotnet build", buildq.ClassHeavy},
		{"maintenance always light", buildq.KindMaintenance, "cleanup level1", buildq.ClassLight},
		{"upload always light", buildq.KindUpload, "fastlane pilot upload", buildq.ClassLight},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := buildq.ClassifyResourceClass(tc.kind, tc.cmd)
			if got != tc.want {
				t.Fatalf("ClassifyResourceClass(%q, %q) = %q, want %q", tc.kind, tc.cmd, got, tc.want)
			}
		})
	}

	// Verify guild.yaml overrides (DP §19.6 step 1).
	ov := &buildq.ClassifyOverrides{
		HeavyCleanBuild: true,
	}
	if got := buildq.Classify(buildq.KindCompile, "xcodebuild", []string{"clean", "build", "-scheme", "App"}, ov); got != buildq.ClassHeavy {
		t.Fatalf("HeavyCleanBuild override = %q, want heavy", got)
	}
	ov2 := &buildq.ClassifyOverrides{
		KindClasses: map[buildq.Kind]buildq.ResourceClass{buildq.KindCompile: buildq.ClassHeavy},
	}
	if got := buildq.Classify(buildq.KindCompile, "go", []string{"build", "./..."}, ov2); got != buildq.ClassHeavy {
		t.Fatalf("KindClasses override = %q, want heavy", got)
	}
}

func TestHubSlotInvariantAllProfiles(t *testing.T) {
	for _, prof := range []limits.Name{limits.Lean, limits.Standard, limits.Plus} {
		t.Run(string(prof), func(t *testing.T) {
			q, st, _, _ := openTestQueue(t, buildq.Config{
				Caps: limits.For(prof, limits.DiskNormal),
			})
			if q.HubSlots() != 1 {
				t.Fatalf("profile %s HubSlots = %d, want 1 (R27)", prof, q.HubSlots())
			}

			ctx := context.Background()
			j1, err := q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, Cmd: "go build ./a"})
			if err != nil {
				t.Fatalf("submit j1: %v", err)
			}
			if j1.Position != 1 || j1.ResourceClass != buildq.ClassLight || j1.Route != buildq.RouteHub {
				t.Fatalf("j1 unexpected: pos=%d class=%s route=%s", j1.Position, j1.ResourceClass, j1.Route)
			}

			j2, err := q.Submit(ctx, buildq.SubmitSpec{Kind: buildq.KindCompile, Cmd: "xcodebuild build -scheme App"})
			if err != nil {
				t.Fatalf("submit j2: %v", err)
			}
			if j2.Position != 2 || j2.ResourceClass != buildq.ClassStandard {
				t.Fatalf("j2 unexpected: pos=%d class=%s", j2.Position, j2.ResourceClass)
			}

			// Claim job 1.
			c1, err := q.ClaimNext(ctx, "runner-1", 2*time.Second)
			if err != nil || c1 == nil {
				t.Fatalf("claim c1: %v (%v)", c1, err)
			}
			if c1.JobID != j1.ID {
				t.Fatalf("claimed %s, want %s", c1.JobID, j1.ID)
			}

			// Verify SQLite invariant: strictly 1 hub job in Preparing/Running.
			var running int
			if err := st.Read(ctx, func(r *store.Reader) error {
				return r.QueryRowContext(ctx,
					`SELECT COUNT(*) FROM build_job WHERE ran_on='hub' AND state IN ('Preparing','Running')`).Scan(&running)
			}); err != nil {
				t.Fatalf("count running: %v", err)
			}
			if running != 1 {
				t.Fatalf("running hub jobs = %d, want 1", running)
			}

			// While j1 is Preparing/Running, j2 must remain at position 2, and a concurrent ClaimNext must block!
			j2Now, err := q.GetJob(ctx, j2.ID)
			if err != nil {
				t.Fatalf("get j2: %v", err)
			}
			if j2Now.Position != 2 {
				t.Fatalf("j2 position while j1 running = %d, want 2", j2Now.Position)
			}

			// Second claim attempt must time out with nil while slot is occupied.
			cBlocked, err := q.ClaimNext(ctx, "runner-2", 80*time.Millisecond)
			if err != nil {
				t.Fatalf("blocked claim err: %v", err)
			}
			if cBlocked != nil {
				t.Fatalf("expected second claim to be blocked while hub slot busy, got %s", cBlocked.JobID)
			}

			// Start second claimer concurrently, then finish j1 -> second claimer immediately gets j2.
			var (
				wg sync.WaitGroup
				c2 *buildq.ClaimedJob
				e2 error
			)
			wg.Add(1)
			go func() {
				defer wg.Done()
				c2, e2 = q.ClaimNext(ctx, "runner-1", 3*time.Second)
			}()

			if _, err := q.Finish(ctx, j1.ID, buildq.FinishReport{State: buildq.StateSucceeded, ExitCode: 0}); err != nil {
				t.Fatalf("finish j1: %v", err)
			}

			wg.Wait()
			if e2 != nil || c2 == nil {
				t.Fatalf("claim c2 after j1 finish: c2=%v err=%v", c2, e2)
			}
			if c2.JobID != j2.ID {
				t.Fatalf("c2 = %s, want %s", c2.JobID, j2.ID)
			}
		})
	}
}

func TestOrderingAndFairness(t *testing.T) {
	q, _, _, _ := openTestQueue(t, buildq.Config{})
	ctx := context.Background()

	// Initiator A submits 3 normal jobs; initiator B submits 1 normal job; initiator C submits 1 P0 job.
	// Expected order: C(P0) -> A1(rank 0) -> A2(rank 0) -> B1(rank 0) -> A3(rank 1).
	a1, _ := q.Submit(ctx, buildq.SubmitSpec{Cmd: "go build ./a1", InitiatorID: "mem_a", Priority: buildq.PriorityNormal})
	a2, _ := q.Submit(ctx, buildq.SubmitSpec{Cmd: "go build ./a2", InitiatorID: "mem_a", Priority: buildq.PriorityNormal})
	a3, _ := q.Submit(ctx, buildq.SubmitSpec{Cmd: "go build ./a3", InitiatorID: "mem_a", Priority: buildq.PriorityNormal})
	b1, _ := q.Submit(ctx, buildq.SubmitSpec{Cmd: "go build ./b1", InitiatorID: "mem_b", Priority: buildq.PriorityNormal})
	c0, _ := q.Submit(ctx, buildq.SubmitSpec{Cmd: "go build ./c0", InitiatorID: "mem_c", Priority: buildq.PriorityP0})

	jobs, status, err := q.ListQueue(ctx, buildq.ListOptions{})
	if err != nil {
		t.Fatalf("list queue: %v", err)
	}
	if status.Length != 5 {
		t.Fatalf("status.Length = %d, want 5", status.Length)
	}
	wantOrder := []string{c0.ID, a1.ID, a2.ID, b1.ID, a3.ID}
	if len(jobs) != len(wantOrder) {
		t.Fatalf("got %d jobs, want %d", len(jobs), len(wantOrder))
	}
	for i, wantID := range wantOrder {
		if jobs[i].ID != wantID {
			t.Fatalf("order[%d] = %s, want %s (full: %v)", i, jobs[i].ID, wantID, wantOrder)
		}
		if jobs[i].Position != int32(i+1) {
			t.Fatalf("order[%d] pos = %d, want %d", i, jobs[i].Position, i+1)
		}
	}
}

func TestSQLitePersistenceLogsAndStreamReducers(t *testing.T) {
	q, st, _, _ := openTestQueue(t, buildq.Config{})
	ctx := context.Background()

	job, err := q.Submit(ctx, buildq.SubmitSpec{
		Kind:        buildq.KindCompile,
		ProjectID:   "prj_01",
		ThreadID:    "thr_01",
		InitiatorID: "mem_01",
		Cmd:         "go build ./...",
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}

	claimed, err := q.ClaimNext(ctx, "hub-buildd", time.Second)
	if err != nil || claimed == nil {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	if err := q.ReportState(ctx, job.ID, buildq.StateRunning, "compiling"); err != nil {
		t.Fatalf("report running: %v", err)
	}

	// Append logs with duplicate seq check.
	if err := q.AppendLog(ctx, buildq.LogChunk{JobID: job.ID, Seq: 1, Stream: "stdout", Data: []byte("line 1\n")}); err != nil {
		t.Fatalf("append log 1: %v", err)
	}
	// Duplicate seq 1 must be ignored!
	if err := q.AppendLog(ctx, buildq.LogChunk{JobID: job.ID, Seq: 1, Stream: "stdout", Data: []byte("DUP\n")}); err != nil {
		t.Fatalf("append dup log 1: %v", err)
	}
	if err := q.AppendLog(ctx, buildq.LogChunk{JobID: job.ID, Seq: 2, Stream: "stderr", Data: []byte("line 2\n")}); err != nil {
		t.Fatalf("append log 2: %v", err)
	}

	fin, err := q.Finish(ctx, job.ID, buildq.FinishReport{
		State:      buildq.StateSucceeded,
		ExitCode:   0,
		Summary:    "compiled cleanly",
		DurationMs: 250,
	})
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	if fin.LogBlob == "" {
		t.Fatalf("expected log_blob to be persisted in blob store")
	}

	// Verify GetJobLog reads exact deduplicated bytes from persisted blob.
	logBytes, total, complete, err := q.GetJobLog(ctx, job.ID, 0, 1024)
	if err != nil {
		t.Fatalf("GetJobLog: %v", err)
	}
	if !complete || total != int64(len("line 1\nline 2\n")) || string(logBytes) != "line 1\nline 2\n" {
		t.Fatalf("GetJobLog = (%q, total=%d, complete=%v)", string(logBytes), total, complete)
	}

	// Replay SQLite event rows through stream.DecodeCommittedEvent and reference reducers!
	bqState := reducers.NewBuildqState()
	jobTopic := "job:" + job.ID
	jobState := reducers.NewJobState(jobTopic)

	readTopicEvents := func(topic string) []store.CommittedEvent {
		var out []store.CommittedEvent
		err := st.Read(ctx, func(r *store.Reader) error {
			rows, err := r.QueryContext(ctx,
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

	bqEvents := readTopicEvents("buildq")
	if len(bqEvents) == 0 {
		t.Fatalf("expected buildq stream events")
	}
	for _, ce := range bqEvents {
		ev := stream.DecodeCommittedEvent("buildq", ce)
		bqState = reducers.ReduceBuildq(bqState, &v1.ServerFrame{Frame: &v1.ServerFrame_Event{Event: ev}})
		if bqState.LastOutcome != reducers.OutcomeApplied {
			t.Fatalf("buildq event %s (seq %d) outcome = %s, want applied", ce.Type, ce.Seq, bqState.LastOutcome)
		}
	}

	jobEvents := readTopicEvents(jobTopic)
	if len(jobEvents) < 4 {
		t.Fatalf("expected >=4 job events (queued, progress, started, log, ended), got %d", len(jobEvents))
	}
	for _, ce := range jobEvents {
		ev := stream.DecodeCommittedEvent(jobTopic, ce)
		jobState = reducers.ReduceJob(jobState, &v1.ServerFrame{Frame: &v1.ServerFrame_Event{Event: ev}})
		if jobState.LastOutcome != reducers.OutcomeApplied {
			t.Fatalf("job event %s (seq %d) outcome = %s, want applied", ce.Type, ce.Seq, jobState.LastOutcome)
		}
	}
	if jobState.Job == nil || jobState.Job.State != v1.JobState_JOB_STATE_SUCCEEDED.String() {
		t.Fatalf("reduced job state = %+v, want JOB_STATE_SUCCEEDED", jobState.Job)
	}
}

func TestCancelQueuedAndRunning(t *testing.T) {
	q, _, _, _ := openTestQueue(t, buildq.Config{})
	ctx := context.Background()

	j1, _ := q.Submit(ctx, buildq.SubmitSpec{Cmd: "go build ./1"})
	j2, _ := q.Submit(ctx, buildq.SubmitSpec{Cmd: "go build ./2"})
	j3, _ := q.Submit(ctx, buildq.SubmitSpec{Cmd: "go build ./3"})

	// Claim j1 so it is Preparing/Running.
	if _, err := q.ClaimNext(ctx, "runner", time.Second); err != nil {
		t.Fatalf("claim j1: %v", err)
	}

	// Cancel queued j2 -> immediately Cancelled, j3 moves from position 3 to 2!
	cancelled, err := q.Cancel(ctx, j2.ID, "mem_1", "no longer needed", "")
	if err != nil {
		t.Fatalf("cancel j2: %v", err)
	}
	if cancelled.State != buildq.StateCancelled {
		t.Fatalf("j2 state = %s, want Cancelled", cancelled.State)
	}
	j3After, _ := q.GetJob(ctx, j3.ID)
	if j3After.Position != 2 {
		t.Fatalf("j3 position after cancelling j2 = %d, want 2", j3After.Position)
	}

	// Cancel running j1 -> WatchCancel and Heartbeat signal cancel_requested=true.
	watchDone := make(chan bool, 1)
	go func() {
		watchDone <- q.WatchCancel(ctx, j1.ID)
	}()

	if _, err := q.Cancel(ctx, j1.ID, "mem_1", "stop now", ""); err != nil {
		t.Fatalf("cancel j1: %v", err)
	}
	select {
	case got := <-watchDone:
		if !got {
			t.Fatalf("WatchCancel returned false, want true")
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for WatchCancel")
	}

	hbCancel, err := q.Heartbeat(ctx, j1.ID, nil, "running")
	if err != nil || !hbCancel {
		t.Fatalf("Heartbeat cancel = (%v, %v), want (true, nil)", hbCancel, err)
	}
}

func TestConnectBuildServiceHandler(t *testing.T) {
	// Explicit AllowedKinds restriction still rejects disallowed kinds.
	qRestricted, _, _, _ := openTestQueue(t, buildq.Config{
		AllowedKinds: []buildq.Kind{buildq.KindCompile},
	})
	hRestricted := buildq.NewConnectHandler(qRestricted)
	ctx := context.Background()

	_, err := hRestricted.SubmitJob(ctx, &v1.SubmitJobRequest{
		Kind: v1.JobKind_JOB_KIND_UI_TEST,
		Cmd:  "xcodebuild test",
	})
	if err == nil {
		t.Fatalf("expected ui-test to be rejected when AllowedKinds is compile-only")
	}
	if !strings.Contains(err.Error(), "invalid_argument") {
		t.Fatalf("expected invalid_argument error, got %v", err)
	}

	// Default WP-112 queue enables all job kinds.
	q, _, _, _ := openTestQueue(t, buildq.Config{})
	h := buildq.NewConnectHandler(q)

	// Submit compile job via Connect handler.
	subRes, err := h.SubmitJob(ctx, &v1.SubmitJobRequest{
		Kind:      v1.JobKind_JOB_KIND_COMPILE,
		ProjectId: "prj_1",
		Cmd:       "go build ./...",
	})
	if err != nil {
		t.Fatalf("SubmitJob: %v", err)
	}
	jobID := subRes.GetJob().GetId()
	if subRes.GetJob().GetResourceClass() != v1.ResourceClass_RESOURCE_CLASS_LIGHT {
		t.Fatalf("resource_class = %v, want LIGHT", subRes.GetJob().GetResourceClass())
	}

	// Pause queue -> ClaimNext does not claim while paused.
	pauseRes, err := h.PauseQueue(ctx, &v1.PauseQueueRequest{Reason: "maintenance"})
	if err != nil || !pauseRes.GetStatus().GetPaused() {
		t.Fatalf("PauseQueue = (%+v, %v)", pauseRes, err)
	}
	c, err := q.ClaimNext(ctx, "runner", 50*time.Millisecond)
	if err != nil || c != nil {
		t.Fatalf("expected nil claim while paused, got (%v, %v)", c, err)
	}

	// SetPriority to P0.
	prioRes, err := h.SetPriority(ctx, &v1.SetPriorityRequest{
		JobId:    jobID,
		Priority: v1.JobPriority_JOB_PRIORITY_P0,
	})
	if err != nil || prioRes.GetJob().GetPriority() != v1.JobPriority_JOB_PRIORITY_P0 {
		t.Fatalf("SetPriority = (%+v, %v)", prioRes, err)
	}

	// Resume queue.
	resRes, err := h.ResumeQueue(ctx, &v1.ResumeQueueRequest{})
	if err != nil || resRes.GetStatus().GetPaused() {
		t.Fatalf("ResumeQueue = (%+v, %v)", resRes, err)
	}

	// ListQueue and GetJob.
	listRes, err := h.ListQueue(ctx, &v1.ListQueueRequest{ProjectId: "prj_1"})
	if err != nil || len(listRes.GetJobs()) != 1 {
		t.Fatalf("ListQueue = (%d jobs, %v)", len(listRes.GetJobs()), err)
	}
	getRes, err := h.GetJob(ctx, &v1.GetJobRequest{JobId: jobID})
	if err != nil || getRes.GetJob().GetId() != jobID {
		t.Fatalf("GetJob = (%+v, %v)", getRes, err)
	}

	// Cancel and Retry.
	if _, err := h.CancelJob(ctx, &v1.CancelJobRequest{JobId: jobID, Reason: "test"}); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	retryRes, err := h.RetryJob(ctx, &v1.RetryJobRequest{JobId: jobID})
	if err != nil || retryRes.GetJob().GetRetryOf() != jobID {
		t.Fatalf("RetryJob = (%+v, %v)", retryRes, err)
	}
	_ = connect.CodeInvalidArgument
}

func TestSocketServerMode0600AndTurnTokenAuth(t *testing.T) {
	q, _, _, tm := openTestQueue(t, buildq.Config{})

	// Keep socket path short for macOS sun_path limit.
	sockDir, err := os.MkdirTemp("/tmp", "ghbq-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "buildd.sock")

	ss, err := buildq.ListenUnix(sockPath, q)
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close(context.Background()) })

	// Verify mode 0600 on Unix domain socket!
	info, err := os.Stat(sockPath)
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket mode = %04o, want 0600", perm)
	}

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
		},
	}

	// 1. Missing turn token -> 401.
	resp, err := client.Post("http://unix/internal/shim/v1/SubmitJob", "application/json",
		strings.NewReader(`{"tool":"go","args":["build","./..."]}`))
	if err != nil {
		t.Fatalf("submit no-auth: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no-auth status = %d, want 401", resp.StatusCode)
	}

	// 2. Invalid turn token -> 401.
	reqBad, _ := http.NewRequest(http.MethodPost, "http://unix/internal/shim/v1/SubmitJob",
		strings.NewReader(`{"tool":"go","args":["build","./..."]}`))
	reqBad.Header.Set("Authorization", "Bearer ght1.invalid.sig")
	resp, err = client.Do(reqBad)
	if err != nil {
		t.Fatalf("submit bad-auth: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad-auth status = %d, want 401", resp.StatusCode)
	}

	// 3. Valid turn token -> 200 and live NDJSON streaming works.
	tok, err := tm.Issue(buildq.TurnClaims{
		TurnID:      "trn_01",
		ThreadID:    "thr_01",
		ProjectID:   "prj_01",
		InitiatorID: "mem_01",
	})
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	body, _ := json.Marshal(buildq.ShimSubmitRequest{
		Kind: buildq.KindCompile,
		Tool: "go",
		Args: []string{"build", "./..."},
	})
	reqOK, _ := http.NewRequest(http.MethodPost, "http://unix/internal/shim/v1/SubmitJob", bytes.NewReader(body))
	reqOK.Header.Set("Authorization", "Bearer "+tok)
	resp, err = client.Do(reqOK)
	if err != nil {
		t.Fatalf("submit ok: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("submit ok status = %d, want 200", resp.StatusCode)
	}
	var subResp buildq.ShimSubmitResponse
	if err := json.NewDecoder(resp.Body).Decode(&subResp); err != nil {
		t.Fatalf("decode submit resp: %v", err)
	}
	if subResp.JobID == "" || subResp.Position != 1 || subResp.ResourceClass != buildq.ClassLight {
		t.Fatalf("unexpected submit resp: %+v", subResp)
	}

	// Start NDJSON stream in background while we simulate a runner executing the job.
	streamReq, _ := http.NewRequest(http.MethodGet, "http://unix/internal/shim/v1/StreamJob?job_id="+subResp.JobID, nil)
	streamReq.Header.Set("Authorization", "Bearer "+tok)
	streamResp, err := client.Do(streamReq)
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	defer func() { _ = streamResp.Body.Close() }()

	go func() {
		ctx := context.Background()
		claimed, _ := q.ClaimNext(ctx, "runner", time.Second)
		if claimed != nil {
			_ = q.ReportState(ctx, claimed.JobID, buildq.StateRunning, "building")
			_ = q.AppendLog(ctx, buildq.LogChunk{JobID: claimed.JobID, Seq: 1, Stream: "stdout", Data: []byte("hello from build\n")})
			_, _ = q.Finish(ctx, claimed.JobID, buildq.FinishReport{State: buildq.StateSucceeded, ExitCode: 0})
		}
	}()

	var gotLog strings.Builder
	var gotEnded bool
	sc := bufio.NewScanner(streamResp.Body)
	for sc.Scan() {
		var u buildq.JobUpdate
		if err := json.Unmarshal(sc.Bytes(), &u); err != nil {
			t.Fatalf("decode stream line: %v", err)
		}
		if u.Type == "log" {
			gotLog.Write(u.Data)
		}
		if u.Type == "ended" {
			gotEnded = true
			if u.ExitCode == nil || *u.ExitCode != 0 {
				t.Fatalf("ended exit_code = %v, want 0", u.ExitCode)
			}
		}
	}
	if !gotEnded || gotLog.String() != "hello from build\n" {
		t.Fatalf("stream result: ended=%v log=%q", gotEnded, gotLog.String())
	}
}

func TestReloadActiveJobsOnRestart(t *testing.T) {
	dir := t.TempDir()
	caps := limits.For(limits.Lean, limits.DiskNormal)
	sizes, _ := store.SizesForProfile(string(caps.Name()))
	st, err := store.Open(context.Background(), store.Options{
		Path: filepath.Join(dir, "guild.db"),
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	q1, err := buildq.New(context.Background(), buildq.Config{Caps: caps}, buildq.Deps{Store: st})
	if err != nil {
		t.Fatalf("new q1: %v", err)
	}
	j1, err := q1.Submit(context.Background(), buildq.SubmitSpec{Kind: buildq.KindCompile, Cmd: "go build ./a"})
	if err != nil {
		t.Fatalf("submit j1: %v", err)
	}
	j2, err := q1.Submit(context.Background(), buildq.SubmitSpec{Kind: buildq.KindCompile, Cmd: "xcodebuild build -scheme App"})
	if err != nil {
		t.Fatalf("submit j2: %v", err)
	}
	_ = q1.Close()

	// Reopen a fresh Queue on the same SQLite store (simulating guildd restart).
	q2, err := buildq.New(context.Background(), buildq.Config{Caps: caps}, buildq.Deps{Store: st})
	if err != nil {
		t.Fatalf("new q2: %v", err)
	}
	t.Cleanup(func() { _ = q2.Close() })

	jobs, status, err := q2.ListQueue(context.Background(), buildq.ListOptions{})
	if err != nil || len(jobs) != 2 || status.Length != 2 {
		t.Fatalf("reloaded ListQueue = (%d jobs, status=%+v, err=%v)", len(jobs), status, err)
	}
	if jobs[0].ID != j1.ID || jobs[0].Position != 1 || jobs[0].ResourceClass != buildq.ClassLight {
		t.Fatalf("reloaded job[0] = %+v", jobs[0])
	}
	if jobs[1].ID != j2.ID || jobs[1].Position != 2 || jobs[1].ResourceClass != buildq.ClassStandard {
		t.Fatalf("reloaded job[1] = %+v", jobs[1])
	}
}
