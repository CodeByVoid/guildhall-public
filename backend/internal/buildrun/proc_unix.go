//go:build unix

package buildrun

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func signalProcessGroup(cmd *exec.Cmd, sig syscall.Signal) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	// Negative PID signals the entire process group created by Setpgid.
	_ = syscall.Kill(-cmd.Process.Pid, sig)
}

func terminateProcessGroup(cmd *exec.Cmd) {
	signalProcessGroup(cmd, syscall.SIGTERM)
}

func killProcessGroup(cmd *exec.Cmd) {
	signalProcessGroup(cmd, syscall.SIGKILL)
}

type procEntry struct {
	pid     int
	pgid    int
	ppid    int
	command string
	envLine string
}

// killScopedSurvivors finds every process owned by the current user that belongs to scope
// (same PGID, descendant of JobPID, or carrying GUILDHALL_JOB_ID=<JobID> / JobDir / GradleHome,
// even if it called setsid() to escape the job process group), terminates them with SIGTERM
// followed by SIGKILL, and waits until all matched PIDs are dead.
func killScopedSurvivors(ctx context.Context, scope JobTeardownScope) []int {
	grace := scope.SurvivorGrace
	if grace <= 0 {
		grace = 400 * time.Millisecond
	}

	targets := findJobSurvivorPIDs(ctx, scope)
	if len(targets) == 0 {
		return nil
	}

	selfPGID, _ := syscall.Getpgid(os.Getpid())

	// Phase 1: SIGTERM each survivor (and its own process group if detached from ours).
	for _, p := range targets {
		if p.pgid > 0 && p.pgid != selfPGID && p.pgid == p.pid {
			_ = syscall.Kill(-p.pgid, syscall.SIGTERM)
		}
		_ = syscall.Kill(p.pid, syscall.SIGTERM)
	}

	// Wait briefly for graceful exit.
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if !anyPIDAlive(targets) {
			return extractPIDs(targets)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Phase 2: SIGKILL any still-alive survivors plus any newly spawned children in scope.
	recheck := findJobSurvivorPIDs(ctx, scope)
	killedSet := make(map[int]struct{}, len(targets)+len(recheck))
	for _, p := range targets {
		killedSet[p.pid] = struct{}{}
	}
	for _, p := range recheck {
		killedSet[p.pid] = struct{}{}
		if p.pgid > 0 && p.pgid != selfPGID && p.pgid == p.pid {
			_ = syscall.Kill(-p.pgid, syscall.SIGKILL)
		}
		_ = syscall.Kill(p.pid, syscall.SIGKILL)
	}
	for _, p := range targets {
		_ = syscall.Kill(p.pid, syscall.SIGKILL)
	}

	// Poll briefly so killed processes are fully reaped before Execute returns.
	reapDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(reapDeadline) {
		alive := false
		for pid := range killedSet {
			if isPIDAlive(pid) {
				alive = true
				break
			}
		}
		if !alive {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	out := make([]int, 0, len(killedSet))
	for pid := range killedSet {
		out = append(out, pid)
	}
	return out
}

func findJobSurvivorPIDs(ctx context.Context, scope JobTeardownScope) []procEntry {
	procs := listUserProcesses(ctx)
	if len(procs) == 0 {
		return nil
	}

	byPID := make(map[int]procEntry, len(procs))
	childrenByPPID := make(map[int][]int, len(procs))
	for _, p := range procs {
		byPID[p.pid] = p
		childrenByPPID[p.ppid] = append(childrenByPPID[p.ppid], p.pid)
	}

	// Never touch our own process or any ancestor up to PID 1.
	protected := make(map[int]bool)
	cur := os.Getpid()
	for cur > 1 && !protected[cur] {
		protected[cur] = true
		if p, ok := byPID[cur]; ok {
			cur = p.ppid
		} else {
			break
		}
	}
	protected[1] = true

	// Build descendant set from JobPID if known.
	descendants := make(map[int]bool)
	if scope.JobPID > 0 {
		queue := []int{scope.JobPID}
		for len(queue) > 0 {
			pid := queue[0]
			queue = queue[1:]
			for _, ch := range childrenByPPID[pid] {
				if !descendants[ch] {
					descendants[ch] = true
					queue = append(queue, ch)
				}
			}
		}
	}

	envNeedle := ""
	propNeedle := ""
	if strings.TrimSpace(scope.JobID) != "" {
		envNeedle = "GUILDHALL_JOB_ID=" + strings.TrimSpace(scope.JobID)
		propNeedle = "guildhall.job.id=" + strings.TrimSpace(scope.JobID)
	}
	gradleEnvNeedle := ""
	if strings.TrimSpace(scope.GradleHome) != "" {
		gradleEnvNeedle = "GRADLE_USER_HOME=" + strings.TrimSpace(scope.GradleHome)
	}

	// Enrich with environment lines on macOS/Linux so detached setsid daemons carrying
	// GUILDHALL_JOB_ID=<job_id> or GRADLE_USER_HOME=<job_gradle_home> are always caught.
	var envMap map[int]string
	if envNeedle != "" || gradleEnvNeedle != "" {
		envMap = readUserProcessEnvs(ctx)
	}

	var matched []procEntry
	for _, p := range procs {
		if protected[p.pid] {
			continue
		}
		// Never match our own ps probe subprocess.
		if p.ppid == os.Getpid() && strings.HasPrefix(strings.TrimSpace(p.command), "ps ") {
			continue
		}
		if envMap != nil {
			p.envLine = envMap[p.pid]
		}
		if matchesJobScope(p, scope, descendants, envNeedle, propNeedle, gradleEnvNeedle) {
			matched = append(matched, p)
		}
	}
	return matched
}

func matchesJobScope(
	p procEntry,
	scope JobTeardownScope,
	descendants map[int]bool,
	envNeedle, propNeedle, gradleEnvNeedle string,
) bool {
	if scope.JobPGID > 0 && p.pgid == scope.JobPGID {
		return true
	}
	if descendants[p.pid] {
		return true
	}
	if propNeedle != "" && strings.Contains(p.command, propNeedle) {
		return true
	}
	if scope.JobDir != "" && strings.Contains(p.command, scope.JobDir) {
		return true
	}
	if scope.GradleHome != "" && strings.Contains(p.command, scope.GradleHome) {
		return true
	}
	if envNeedle != "" && containsEnvToken(p.envLine, envNeedle) {
		return true
	}
	if gradleEnvNeedle != "" && containsEnvToken(p.envLine, gradleEnvNeedle) {
		return true
	}
	return false
}

func containsEnvToken(envLine, needle string) bool {
	if envLine == "" || needle == "" {
		return false
	}
	idx := strings.Index(envLine, needle)
	if idx < 0 {
		return false
	}
	if idx > 0 {
		prev := envLine[idx-1]
		if prev != ' ' && prev != '\t' && prev != 0 && prev != '\n' {
			return false
		}
	}
	end := idx + len(needle)
	if end < len(envLine) {
		next := envLine[end]
		if next != ' ' && next != '\t' && next != 0 && next != '\n' && next != '\r' {
			return false
		}
	}
	return true
}

func listUserProcesses(ctx context.Context) []procEntry {
	uid := strconv.Itoa(os.Getuid())
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, "ps", "-u", uid, "-o", "pid=,pgid=,ppid=,command=")
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var res []procEntry
	for _, rawLine := range strings.Split(string(out), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		pgid, err2 := strconv.Atoi(fields[1])
		ppid, err3 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		res = append(res, procEntry{
			pid:     pid,
			pgid:    pgid,
			ppid:    ppid,
			command: strings.Join(fields[3:], " "),
		})
	}
	return res
}

func readUserProcessEnvs(ctx context.Context) map[int]string {
	out := make(map[int]string)
	if runtime.GOOS == "linux" {
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return out
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			pid, err := strconv.Atoi(e.Name())
			if err != nil {
				continue
			}
			raw, rerr := os.ReadFile("/proc/" + e.Name() + "/environ")
			if rerr == nil && len(raw) > 0 {
				out[pid] = string(bytes.ReplaceAll(raw, []byte{0}, []byte{' '}))
			}
		}
		return out
	}

	// macOS / BSD: `ps axeww` includes detached setsid() daemons (TT=??) and outputs
	// `PID TT STAT TIME COMMAND ENV...` without `-o`. Callers join against listUserProcesses
	// (already scoped to current UID via `ps -u <uid>`).
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, "ps", "axeww")
	raw, err := cmd.Output()
	if err != nil {
		return out
	}
	for _, rawLine := range strings.Split(string(raw), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		sp := strings.IndexAny(line, " \t")
		if sp <= 0 {
			continue
		}
		pid, err := strconv.Atoi(line[:sp])
		if err != nil {
			continue
		}
		out[pid] = line[sp+1:]
	}
	return out
}

func anyPIDAlive(procs []procEntry) bool {
	for _, p := range procs {
		if isPIDAlive(p.pid) {
			return true
		}
	}
	return false
}

func isPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err == nil || errors.Is(err, syscall.EPERM) {
		return true
	}
	return false
}

func extractPIDs(procs []procEntry) []int {
	out := make([]int, 0, len(procs))
	for _, p := range procs {
		out = append(out, p.pid)
	}
	return out
}
