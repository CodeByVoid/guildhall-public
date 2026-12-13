package buildrun

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
)

// TeardownToolRunner executes external teardown commands (`xcrun simctl`, `adb`, `gradle --stop`).
// Tests can inject a fake implementation to verify simulator, emulator, and daemon teardown
// deterministically without booting real devices.
type TeardownToolRunner interface {
	Run(ctx context.Context, env []string, name string, args ...string) ([]byte, error)
}

type osTeardownRunner struct{}

func (osTeardownRunner) Run(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(env) > 0 {
		cmd.Env = env
	}
	return cmd.CombinedOutput()
}

// JobTeardownScope identifies all resources owned by a single build job for targeted teardown
// (Master Plan 12.3 step 8, C13, Dev Plan §4.5 step 9, §19.9).
type JobTeardownScope struct {
	JobID         string
	Tool          string
	Kind          buildq.Kind
	Args          []string
	RealBinary    string
	JobDir        string
	GradleHome    string
	Env           []string
	JobPID        int
	JobPGID       int
	PreSimulators map[string]bool
	PreEmulators  map[string]bool
	SurvivorGrace time.Duration
	ToolRunner    TeardownToolRunner
	Logger        *slog.Logger
}

// TeardownReport summarizes actions performed during job teardown (observability & testing).
type TeardownReport struct {
	GradleStopped      bool
	ShutdownSimulators []string
	KilledEmulators    []string
	KilledPIDs         []int
}

// SnapshotJobDevices captures currently booted iOS simulators and running Android emulators before
// a job starts so teardown only shuts down devices started during this job.
func SnapshotJobDevices(ctx context.Context, tool string, kind buildq.Kind, args []string, env []string, runner TeardownToolRunner) (sims map[string]bool, emus map[string]bool) {
	if runner == nil {
		runner = osTeardownRunner{}
	}
	if needsSimulatorWatch(tool, kind, args) {
		snapCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		sims = listBootedSimulators(snapCtx, env, runner)
	}
	if needsEmulatorWatch(tool, kind, args) {
		snapCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		emus = listRunningEmulators(snapCtx, env, runner)
	}
	return sims, emus
}

// TeardownJob executes full targeted teardown for one job:
//  1. Stops Gradle daemons bound to the job's GRADLE_USER_HOME (`gradle --stop`).
//  2. Shuts down any iOS/tvOS simulators booted during the job (`xcrun simctl shutdown <udid>`).
//  3. Kills any Android emulators booted during the job (`adb -s <serial> emu kill`).
//  4. Sweeps and terminates all remaining job-scoped processes (including detached setsid
//     GradleDaemon, KotlinCompileDaemon, simulator, and emulator children).
func TeardownJob(ctx context.Context, scope JobTeardownScope) TeardownReport {
	var rep TeardownReport
	runner := scope.ToolRunner
	if runner == nil {
		runner = osTeardownRunner{}
	}
	log := scope.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	tearCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	// 1. Graceful Gradle daemon stop for Gradle jobs (Master Plan C13, Dev Plan §4.5 step 5).
	normTool := normalizeToolKey(scope.Tool)
	if (normTool == "gradle" || normTool == "gradlew") && strings.TrimSpace(scope.RealBinary) != "" {
		stopCtx, stopCancel := context.WithTimeout(tearCtx, 5*time.Second)
		_, _ = runner.Run(stopCtx, scope.Env, scope.RealBinary, "--stop")
		stopCancel()
		rep.GradleStopped = true
	}

	// 2. Shutdown newly booted simulators (Master Plan 12.3 step 8, C13).
	if needsSimulatorWatch(scope.Tool, scope.Kind, scope.Args) {
		postSims := listBootedSimulators(tearCtx, scope.Env, runner)
		for udid := range postSims {
			if scope.PreSimulators != nil && scope.PreSimulators[udid] {
				continue
			}
			sCtx, sCancel := context.WithTimeout(tearCtx, 5*time.Second)
			_, _ = runner.Run(sCtx, scope.Env, "xcrun", "simctl", "shutdown", udid)
			sCancel()
			rep.ShutdownSimulators = append(rep.ShutdownSimulators, udid)
		}
	}

	// 3. Kill newly booted Android emulators (Master Plan 12.3 step 8, C13).
	if needsEmulatorWatch(scope.Tool, scope.Kind, scope.Args) {
		postEmus := listRunningEmulators(tearCtx, scope.Env, runner)
		for serial := range postEmus {
			if scope.PreEmulators != nil && scope.PreEmulators[serial] {
				continue
			}
			eCtx, eCancel := context.WithTimeout(tearCtx, 5*time.Second)
			_, _ = runner.Run(eCtx, scope.Env, "adb", "-s", serial, "emu", "kill")
			eCancel()
			rep.KilledEmulators = append(rep.KilledEmulators, serial)
		}
	}

	// 4. Scoped survivor sweep: kills any lingering process in the job's PGID, descendant tree,
	// or detached setsid daemons carrying GUILDHALL_JOB_ID=<job_id> / job workspace / gradle-home.
	if killed := killScopedSurvivors(tearCtx, scope); len(killed) > 0 {
		rep.KilledPIDs = killed
		log.Info("buildd.leftover_killed",
			"job_id", scope.JobID,
			"count", len(killed),
			"pids", killed,
		)
	}

	return rep
}

func needsSimulatorWatch(tool string, kind buildq.Kind, args []string) bool {
	if runtime.GOOS != "darwin" {
		// Allow fake tests on any OS if explicit simulator args/kind are present.
		if kind != buildq.KindUITest && normalizeToolKey(tool) != "xcrun" {
			return false
		}
	}
	nt := normalizeToolKey(tool)
	if nt == "xcrun" {
		for _, a := range args {
			if a == "simctl" {
				return true
			}
		}
	}
	if nt == "xcodebuild" {
		if kind == buildq.KindUITest || kind == buildq.KindTest {
			return true
		}
		for _, a := range args {
			if strings.Contains(strings.ToLower(a), "simulator") {
				return true
			}
		}
	}
	return kind == buildq.KindUITest
}

func needsEmulatorWatch(tool string, kind buildq.Kind, args []string) bool {
	nt := normalizeToolKey(tool)
	if nt == "emulator" || nt == "adb" {
		return true
	}
	if nt == "gradle" || nt == "gradlew" {
		for _, a := range args {
			low := strings.ToLower(a)
			if strings.Contains(low, "connected") || strings.Contains(low, "androidtest") || strings.Contains(low, "manageddevice") {
				return true
			}
		}
	}
	return kind == buildq.KindUITest
}

type simctlDevicesJSON struct {
	Devices map[string][]struct {
		UDID  string `json:"udid"`
		State string `json:"state"`
	} `json:"devices"`
}

func listBootedSimulators(ctx context.Context, env []string, runner TeardownToolRunner) map[string]bool {
	out, err := runner.Run(ctx, env, "xcrun", "simctl", "list", "devices", "booted", "-j")
	if err != nil || len(out) == 0 {
		return nil
	}
	var parsed simctlDevicesJSON
	if err := json.Unmarshal(out, &parsed); err != nil {
		return nil
	}
	res := make(map[string]bool)
	for _, list := range parsed.Devices {
		for _, d := range list {
			if strings.EqualFold(d.State, "Booted") && strings.TrimSpace(d.UDID) != "" {
				res[strings.TrimSpace(d.UDID)] = true
			}
		}
	}
	return res
}

func listRunningEmulators(ctx context.Context, env []string, runner TeardownToolRunner) map[string]bool {
	out, err := runner.Run(ctx, env, "adb", "devices")
	if err != nil || len(out) == 0 {
		return nil
	}
	res := make(map[string]bool)
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && strings.HasPrefix(fields[0], "emulator-") && fields[1] != "offline" {
			res[fields[0]] = true
		}
	}
	return res
}
