package procwatch

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

func TestClassifyHeavyToolsMatrix(t *testing.T) {
	shimsDir := "/Users/guildhall/GuildHall/shims"
	opts := ClassifyOptions{ShimsDir: shimsDir}

	cases := []struct {
		name      string
		proc      ProcessInfo
		opts      ClassifyOptions
		wantTool  string
		wantHeavy bool
	}{
		{
			name:      "xcodebuild full path",
			proc:      ProcessInfo{Args: "/Applications/Xcode.app/Contents/Developer/usr/bin/xcodebuild -scheme App build"},
			opts:      opts,
			wantTool:  "xcodebuild",
			wantHeavy: true,
		},
		{
			name:      "xcodebuild with space in .app path",
			proc:      ProcessInfo{Args: "/Applications/Xcode 27.app/Contents/Developer/usr/bin/xcodebuild -scheme App test"},
			opts:      opts,
			wantTool:  "xcodebuild",
			wantHeavy: true,
		},
		{
			name:      "xcodebuild version passthrough",
			proc:      ProcessInfo{Args: "/Applications/Xcode.app/Contents/Developer/usr/bin/xcodebuild -version"},
			opts:      opts,
			wantHeavy: false,
		},
		{
			name:      "xcodebuild inside shims dir exempt",
			proc:      ProcessInfo{Args: shimsDir + "/xcodebuild -scheme App build"},
			opts:      opts,
			wantHeavy: false,
		},
		{
			name:      "shell script named xcodebuild",
			proc:      ProcessInfo{Args: "/bin/sh /tmp/test-bypass/xcodebuild -scheme Foo"},
			opts:      opts,
			wantTool:  "xcodebuild",
			wantHeavy: true,
		},
		{
			name:      "env wrapper around gradle",
			proc:      ProcessInfo{Args: "/usr/bin/env JAVA_OPTS=-Xmx2g gradle assembleDebug"},
			opts:      opts,
			wantTool:  "gradle",
			wantHeavy: true,
		},
		{
			name:      "java GradleDaemon",
			proc:      ProcessInfo{Args: "/Library/Java/Home/bin/java -Xmx2g org.gradle.launcher.daemon.bootstrap.GradleDaemon 8.10"},
			opts:      opts,
			wantTool:  "gradle",
			wantHeavy: true,
		},
		{
			name:      "java KotlinCompileDaemon",
			proc:      ProcessInfo{Args: "/usr/bin/java -cp kotlin.jar org.jetbrains.kotlin.daemon.KotlinCompileDaemon"},
			opts:      opts,
			wantTool:  "kotlin-daemon",
			wantHeavy: true,
		},
		{
			name:      "java non-build app allowed",
			proc:      ProcessInfo{Args: "/usr/bin/java -jar helper-cli.jar --check"},
			opts:      opts,
			wantHeavy: false,
		},
		{
			name:      "swift build heavy",
			proc:      ProcessInfo{Args: "/usr/bin/swift build -c release"},
			opts:      opts,
			wantTool:  "swift",
			wantHeavy: true,
		},
		{
			name:      "swift package resolve light",
			proc:      ProcessInfo{Args: "/usr/bin/swift package resolve"},
			opts:      opts,
			wantHeavy: false,
		},
		{
			name:      "dotnet build heavy",
			proc:      ProcessInfo{Args: "/usr/local/share/dotnet/dotnet build App.sln"},
			opts:      opts,
			wantTool:  "dotnet",
			wantHeavy: true,
		},
		{
			name:      "dotnet restore light",
			proc:      ProcessInfo{Args: "/usr/local/share/dotnet/dotnet restore"},
			opts:      opts,
			wantHeavy: false,
		},
		{
			name:      "msbuild heavy",
			proc:      ProcessInfo{Args: "/opt/msbuild/msbuild App.csproj"},
			opts:      opts,
			wantTool:  "msbuild",
			wantHeavy: true,
		},
		{
			name:      "cargo build heavy",
			proc:      ProcessInfo{Args: "/Users/guildhall/.cargo/bin/cargo build --release"},
			opts:      opts,
			wantTool:  "cargo",
			wantHeavy: true,
		},
		{
			name:      "cargo fmt light",
			proc:      ProcessInfo{Args: "/Users/guildhall/.cargo/bin/cargo fmt --check"},
			opts:      opts,
			wantHeavy: false,
		},
		{
			name:      "bazel test heavy",
			proc:      ProcessInfo{Args: "/opt/homebrew/bin/bazel test //..."},
			opts:      opts,
			wantTool:  "bazel",
			wantHeavy: true,
		},
		{
			name:      "flutter build heavy",
			proc:      ProcessInfo{Args: "/opt/flutter/bin/flutter build apk"},
			opts:      opts,
			wantTool:  "flutter",
			wantHeavy: true,
		},
		{
			name:      "go test heavy",
			proc:      ProcessInfo{Args: "/usr/local/go/bin/go test ./..."},
			opts:      opts,
			wantTool:  "go",
			wantHeavy: true,
		},
		{
			name:      "go fmt light",
			proc:      ProcessInfo{Args: "/usr/local/go/bin/go fmt ./..."},
			opts:      opts,
			wantHeavy: false,
		},
		{
			name:      "cmake build heavy",
			proc:      ProcessInfo{Args: "/opt/homebrew/bin/cmake --build build"},
			opts:      opts,
			wantTool:  "cmake",
			wantHeavy: true,
		},
		{
			name:      "xcrun simctl boot heavy",
			proc:      ProcessInfo{Args: "/usr/bin/xcrun simctl boot iPhone-17"},
			opts:      opts,
			wantTool:  "simctl",
			wantHeavy: true,
		},
		{
			name:      "qemu emulator heavy",
			proc:      ProcessInfo{Args: "/opt/android/emulator/qemu/darwin-aarch64/qemu-system-aarch64 -avd pixel"},
			opts:      opts,
			wantTool:  "emulator",
			wantHeavy: true,
		},
		{
			name:      "clang <= 4 siblings allowed",
			proc:      ProcessInfo{Args: "/usr/bin/clang -c foo.c"},
			opts:      ClassifyOptions{ClangSiblingCount: 4},
			wantHeavy: false,
		},
		{
			name:      "clang > 4 siblings heavy",
			proc:      ProcessInfo{Args: "/usr/bin/clang -c foo.c"},
			opts:      ClassifyOptions{ClangSiblingCount: 5},
			wantTool:  "clang",
			wantHeavy: true,
		},
		{
			name:      "inline_allow exempts tool",
			proc:      ProcessInfo{Args: "/usr/local/go/bin/go test ./internal/tiny"},
			opts:      ClassifyOptions{InlineAllow: []string{"./internal/tiny"}},
			wantHeavy: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tool, heavy := ClassifyHeavyTool(tc.proc, tc.opts)
			if heavy != tc.wantHeavy || tool != tc.wantTool {
				t.Fatalf("ClassifyHeavyTool(%q) = (%q, %v), want (%q, %v)",
					tc.proc.Args, tool, heavy, tc.wantTool, tc.wantHeavy)
			}
		})
	}
}

type fakeKiller struct {
	mu    sync.Mutex
	calls []int
}

func (k *fakeKiller) KillTree(_ context.Context, root ProcessInfo, subtree []ProcessInfo, _ int, _ time.Duration) ([]int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.calls = append(k.calls, root.PID)
	out := make([]int, 0, len(subtree))
	for _, p := range subtree {
		out = append(out, p.PID)
	}
	return out, nil
}

type fakeSigningAbort struct {
	mu     sync.Mutex
	aborts []string
}

func (a *fakeSigningAbort) AbortSigning(_ context.Context, jobID, reason string, _ []SigningOpener) error {
	a.mu.Lock()
	a.aborts = append(a.aborts, jobID+":"+reason)
	a.mu.Unlock()
	return nil
}

type fakeAlertsSink struct {
	mu     sync.Mutex
	raised []Alert
}

func (a *fakeAlertsSink) Raise(_ context.Context, al Alert) error {
	a.mu.Lock()
	a.raised = append(a.raised, al)
	a.mu.Unlock()
	return nil
}

func TestWatcherExemptionsNestedSubtreeRepeatKillAndSigningWatch(t *testing.T) {
	ctx := context.Background()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC))
	reg := metrics.NewRegistry(metrics.Options{BootID: "boot_test", Profile: "lean"})
	met, err := NewRegistryMetrics(reg)
	if err != nil {
		t.Fatalf("NewRegistryMetrics: %v", err)
	}

	var (
		mu          sync.Mutex
		procs       []ProcessInfo
		notices     []ThreadNotice
		audits      []AuditEvent
		stoppedTurn string
		leadNotif   string
	)
	killer := &fakeKiller{}
	sigAbort := &fakeSigningAbort{}
	alerts := &fakeAlertsSink{}

	execSrc := ExecutorSourceFunc(func() []TrackedExecutor {
		return []TrackedExecutor{
			{ID: "exec_1", Kind: adapters.KindClaudeCode, Backend: "claude_code", ThreadID: "thr_a", TurnID: "trn_a", PID: 1000, PGID: 1000},
			{ID: "exec_acp", Kind: adapters.KindACP, Backend: "acp:gemini", ThreadID: "thr_acp", TurnID: "trn_acp", PID: 2000, PGID: 2000},
		}
	})

	var sigOpeners []SigningOpener
	w := NewWatcher(WatcherOptions{
		Caps:      limits.For(limits.Lean, limits.DiskNormal),
		Executors: execSrc,
		BuilddPIDs: func() []int {
			return []int{3000}
		},
		ShimsDir: "/Users/guildhall/GuildHall/shims",
		Scanner: ProcessScannerFunc(func(context.Context) ([]ProcessInfo, error) {
			mu.Lock()
			defer mu.Unlock()
			return append([]ProcessInfo(nil), procs...), nil
		}),
		Killer: killer,
		SigningScanner: signingScannerFunc(func(context.Context, string) ([]SigningOpener, error) {
			mu.Lock()
			defer mu.Unlock()
			return append([]SigningOpener(nil), sigOpeners...), nil
		}),
		SigningAbort: sigAbort,
		Notifier: ThreadNotifierFunc(func(_ context.Context, n ThreadNotice) error {
			mu.Lock()
			notices = append(notices, n)
			mu.Unlock()
			return nil
		}),
		TurnStopper: TurnStopperFunc(func(_ context.Context, _, turnID, reason, _ string) error {
			mu.Lock()
			stoppedTurn = turnID + ":" + reason
			mu.Unlock()
			return nil
		}),
		LeadNotifier: leadNotifierFunc(func(_ context.Context, threadID, turnID, reason, _ string) error {
			mu.Lock()
			leadNotif = threadID + ":" + turnID + ":" + reason
			mu.Unlock()
			return nil
		}),
		Audit: auditSinkFunc(func(_ context.Context, ev AuditEvent) error {
			mu.Lock()
			audits = append(audits, ev)
			mu.Unlock()
			return nil
		}),
		Alerts:  alerts,
		Metrics: met,
		Now:     clk.Now,
	})

	// Scan 1:
	// - Offending gradle (1010) -> java GradleDaemon (1011) under executor 1000 (MUST count as 1 subtree kill!)
	// - Legitimate xcodebuild (3010) under guild-buildd (3000) -> MUST NOT be killed!
	// - Legitimate xcodebuild (1021) under guild-shim (1020) under executor 1000 -> MUST NOT be killed!
	// - Unrelated xcodebuild (9001) outside any executor -> MUST NOT be killed!
	// - Xcode.app running 15 minutes -> sets lean XcodeOpenWarning!
	// - ACP executor (2000) RSS = 700 MiB -> starts 60 s dwell timer (no over-budget warn yet).
	procs = []ProcessInfo{
		{PID: 1000, PPID: 1, PGID: 1000, Comm: "claude", Args: "claude -p"},
		{PID: 1005, PPID: 1000, PGID: 1000, Comm: "zsh", Args: "/bin/zsh -c ./gradlew assemble"},
		{PID: 1010, PPID: 1005, PGID: 1000, Comm: "gradlew", Args: "/bin/sh ./gradlew assemble"},
		{PID: 1011, PPID: 1010, PGID: 1000, Comm: "java", Args: "/usr/bin/java org.gradle.launcher.daemon.bootstrap.GradleDaemon"},
		{PID: 1020, PPID: 1000, PGID: 1000, Comm: "guild-shim", Args: "/Users/guildhall/GuildHall/bin/guild-shim xcodebuild"},
		{PID: 1021, PPID: 1020, PGID: 1000, Comm: "xcodebuild", Args: "/Applications/Xcode.app/Contents/Developer/usr/bin/xcodebuild -version"},
		{PID: 2000, PPID: 1, PGID: 2000, Comm: "acp-agent", Args: "acp-agent", RSSBytes: 700 << 20},
		{PID: 3000, PPID: 1, PGID: 3000, Comm: "guild-buildd", Args: "/Users/guildhall/GuildHall/bin/guild-buildd"},
		{PID: 3010, PPID: 3000, PGID: 3000, Comm: "xcodebuild", Args: "/Applications/Xcode.app/Contents/Developer/usr/bin/xcodebuild -scheme App build"},
		{PID: 9001, PPID: 1, PGID: 9001, Comm: "xcodebuild", Args: "/Applications/Xcode.app/Contents/Developer/usr/bin/xcodebuild -scheme Other"},
		{PID: 9100, PPID: 1, PGID: 9100, Comm: "Xcode", Args: "/Applications/Xcode.app/Contents/MacOS/Xcode", Elapsed: 15 * time.Minute},
	}

	res1, err := w.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce 1: %v", err)
	}
	if len(res1.Kills) != 1 || res1.Kills[0].PID != 1010 || res1.Kills[0].Tool != "gradle" || res1.Kills[0].KillCount != 1 {
		t.Fatalf("ScanOnce 1 kills = %+v, want 1 gradle kill (PID 1010)", res1.Kills)
	}
	if len(res1.Kills[0].KilledPIDs) != 2 {
		t.Fatalf("expected nested subtree [1010, 1011] killed together, got %v", res1.Kills[0].KilledPIDs)
	}
	if !res1.XcodeOpenWarning || !w.XcodeOpenWarning() {
		t.Fatal("expected XcodeOpenWarning=true on lean when Xcode.app elapsed > 10m")
	}
	if len(notices) != 1 || notices[0].Key != NoticeKeyKilled || !strings.Contains(notices[0].Message, CanonicalQueueNoticeMessage) {
		t.Fatalf("ScanOnce 1 notices = %+v", notices)
	}

	// Scan 2 (+65 s): 2nd bypass (xcodebuild PID 1050) + ACP > 600 MiB for > 60 s triggers over-budget metric (never killed!).
	clk.Advance(65 * time.Second)
	procs = []ProcessInfo{
		{PID: 1000, PPID: 1, PGID: 1000, Comm: "claude", Args: "claude -p"},
		{PID: 1050, PPID: 1000, PGID: 1000, Comm: "xcodebuild", Args: "/Applications/Xcode.app/Contents/Developer/usr/bin/xcodebuild build"},
		{PID: 2000, PPID: 1, PGID: 2000, Comm: "acp-agent", Args: "acp-agent", RSSBytes: 700 << 20},
	}
	res2, err := w.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce 2: %v", err)
	}
	if len(res2.Kills) != 1 || res2.Kills[0].KillCount != 2 || res2.Kills[0].TurnStopped {
		t.Fatalf("ScanOnce 2 kills = %+v, want killCount=2 turnStopped=false", res2.Kills)
	}

	// Scan 3 (+5 s): 3rd bypass (cargo build PID 1060) stops the turn with queue_bypass and notifies lead!
	clk.Advance(5 * time.Second)
	procs = []ProcessInfo{
		{PID: 1000, PPID: 1, PGID: 1000, Comm: "claude", Args: "claude -p"},
		{PID: 1060, PPID: 1000, PGID: 1000, Comm: "cargo", Args: "/Users/guildhall/.cargo/bin/cargo build"},
	}
	res3, err := w.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce 3: %v", err)
	}
	if len(res3.Kills) != 1 || res3.Kills[0].KillCount != 3 || !res3.Kills[0].TurnStopped {
		t.Fatalf("ScanOnce 3 kills = %+v, want killCount=3 turnStopped=true", res3.Kills)
	}
	if stoppedTurn != "trn_a:"+EndReasonQueueBypass {
		t.Fatalf("stoppedTurn = %q, want trn_a:queue_bypass", stoppedTurn)
	}
	if leadNotif != "thr_a:trn_a:"+EndReasonQueueBypass {
		t.Fatalf("leadNotif = %q, want thr_a:trn_a:queue_bypass", leadNotif)
	}

	// Verify Signing volume watch: opener inside signerPGID is safe; foreign opener aborts + alerts + audits.
	w.WatchSigningVolume("job_sign_1", "/Volumes/GuildSign-job_sign_1", 7700)
	sigOpeners = []SigningOpener{{PID: 7701, PGID: 7700, Command: "codesign", Path: "/Volumes/GuildSign-job_sign_1/cert.p12"}}
	exps, err := w.ScanSigningVolumes(ctx)
	if err != nil || len(exps) != 0 {
		t.Fatalf("authorized signer opener triggered exposure: %+v err=%v", exps, err)
	}
	sigOpeners = append(sigOpeners, SigningOpener{PID: 8888, PGID: 8888, Command: "cat", Path: "/Volumes/GuildSign-job_sign_1/cert.p12"})
	exps, err = w.ScanSigningVolumes(ctx)
	if err != nil || len(exps) != 1 || exps[0].JobID != "job_sign_1" {
		t.Fatalf("foreign opener exposure = %+v err=%v, want 1 exposure", exps, err)
	}
	if len(sigAbort.aborts) != 1 || sigAbort.aborts[0] != "job_sign_1:"+SigningReasonExposureSuspected {
		t.Fatalf("signing aborts = %v, want job_sign_1:signing_exposure_suspected", sigAbort.aborts)
	}
	if len(alerts.raised) != 1 || alerts.raised[0].Kind != SigningReasonExposureSuspected {
		t.Fatalf("signing alerts = %+v", alerts.raised)
	}

	// Verify Prometheus metrics exposition includes every Master Plan C14 & §19.4 metric!
	var sb strings.Builder
	if err := reg.WriteText(&sb); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	prom := sb.String()
	for _, want := range []string{
		`guild_procwatch_kills_total{tool="gradle"} 1`,
		`guild_procwatch_kills_total{tool="xcodebuild"} 1`,
		`guild_procwatch_kills_total{tool="cargo"} 1`,
		`guild_procwatch_scan_seconds_count 3`,
		`guild_procwatch_turns_stopped_total 1`,
		`guild_executor_over_budget_total{backend="acp"} 1`,
	} {
		if !strings.Contains(prom, want) {
			t.Fatalf("Prometheus output missing %q:\n%s", want, prom)
		}
	}
	// Verify audit trail captured kill, turn_stopped, over_budget, and signing exposure.
	wantActions := map[string]bool{
		AuditActionKill:            false,
		AuditActionTurnStopped:     false,
		AuditActionExecutorOverCap: false,
		AuditActionSigningExposure: false,
	}
	for _, ev := range audits {
		if _, tracked := wantActions[ev.Action]; tracked {
			wantActions[ev.Action] = true
		}
	}
	for act, seen := range wantActions {
		if !seen {
			t.Fatalf("missing expected audit action %q in %+v", act, audits)
		}
	}
}

func TestPSAndLsofParsers(t *testing.T) {
	rawPS := `
  100     1   100   4096 00:05 S /usr/bin/claude -p
  101   100   100   2048 02:15 R /Applications/Xcode 27.app/Contents/Developer/usr/bin/xcodebuild -scheme Demo build
  102   100   100      0 00:01 Z+ /tmp/xcodebuild (defunct)
  103     1   103  16384 1-02:03:04 S /Applications/Xcode.app/Contents/MacOS/Xcode
`
	parsed := parsePSOutput(rawPS, 501)
	if len(parsed) != 3 {
		t.Fatalf("parsePSOutput len = %d (expected zombie skipped), got %+v", len(parsed), parsed)
	}
	if parsed[0].PID != 100 || parsed[0].RSSBytes != 4096*1024 || parsed[0].Elapsed != 5*time.Second {
		t.Fatalf("row 0 = %+v", parsed[0])
	}
	if parsed[1].PID != 101 || parsed[1].Elapsed != 2*time.Minute+15*time.Second {
		t.Fatalf("row 1 = %+v", parsed[1])
	}
	tool, heavy := ClassifyHeavyTool(parsed[1], ClassifyOptions{})
	if !heavy || tool != "xcodebuild" {
		t.Fatalf("parsed Xcode 27 row classify = (%q, %v), want xcodebuild/true", tool, heavy)
	}
	wantDayElapsed := 24*time.Hour + 2*time.Hour + 3*time.Minute + 4*time.Second
	if parsed[2].Elapsed != wantDayElapsed || !IsXcodeApp(parsed[2]) {
		t.Fatalf("row 2 = %+v (want elapsed %v, IsXcodeApp=true)", parsed[2], wantDayElapsed)
	}

	rawLsof := "p4321\ncodesign\nc\nn/Volumes/GuildSign-j1/key.p12\np9999\nccat\nn/Volumes/GuildSign-j1/secret\n"
	ops := parseLsofOutput(rawLsof, func(pid int) int { return pid })
	if len(ops) != 2 || ops[0].PID != 4321 || ops[1].PID != 9999 || ops[1].Command != "cat" {
		t.Fatalf("parseLsofOutput = %+v", ops)
	}
}

type signingScannerFunc func(ctx context.Context, mountPath string) ([]SigningOpener, error)

func (f signingScannerFunc) Openers(ctx context.Context, mountPath string) ([]SigningOpener, error) {
	return f(ctx, mountPath)
}

type leadNotifierFunc func(ctx context.Context, threadID, turnID, reason, message string) error

func (f leadNotifierFunc) NotifyLead(ctx context.Context, threadID, turnID, reason, message string) error {
	return f(ctx, threadID, turnID, reason, message)
}

type auditSinkFunc func(ctx context.Context, ev AuditEvent) error

func (f auditSinkFunc) Record(ctx context.Context, ev AuditEvent) error {
	return f(ctx, ev)
}
