package limits_test

import (
	"bufio"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

// Dev Plan §19.12: limits.For is compared with the tables parsed from the v6 Master Plan Markdown at
// test time, so a spec edit that is not carried into limits.yaml fails here.

const masterPlan = "../../../idea_docs/Guild_Hall_Master_Plan_v6_EN.md"

var firstNumber = regexp.MustCompile(`\d+(\.\d+)?`)

// cell parsers turn one Markdown cell into the value the Caps entry holds.
func count(cell string) any {
	m := firstNumber.FindString(cell)
	if m == "" {
		return 0 // "all cores", "no cap", "never"
	}
	return mustAtoi(m)
}

// mustAtoi panics on a malformed number; the regexp makes that a test bug, and the panic fails the test.
func mustAtoi(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		panic(err)
	}
	return n
}

func gib(cell string) any {
	m := firstNumber.FindString(cell)
	if m == "" {
		return uint64(0)
	}
	f, err := strconv.ParseFloat(m, 64)
	if err != nil {
		panic(err)
	}
	return uint64(f*1024) << 20
}

func minutes(cell string) any {
	return time.Duration(count(cell).(int)) * time.Minute
}

func offsiteDays(cell string) any {
	m := regexp.MustCompile(`after (\d+) days`).FindStringSubmatch(cell)
	if m == nil {
		return 0
	}
	return mustAtoi(m[1])
}

func required(cell string) any { return strings.HasPrefix(cell, "required") }

type specRow struct {
	cap   string
	parse func(string) any
}

// Every row of Master Plan 21.5; an unknown row label fails the test.
var concurrencyRows = map[string]specRow{
	"Turns per thread":                        {"TurnsPerThread", count},
	"Concurrent Hermes runs (all profiles)":   {"HermesRuns", count},
	"Live Hermes processes":                   {"HermesProcesses", count},
	"Live Claude Code processes":              {"ClaudeProcesses", count},
	"Live Codex app-server processes":         {"CodexProcesses", count},
	"Live ACP processes":                      {"ACPProcesses", count},
	"Live coding executor processes, total":   {"ExecutorProcessesTotal", count},
	"Total concurrent agent turns":            {"AgentTurnsTotal", count},
	"Concurrent reporter runs":                {"ReporterRuns", count},
	"Light inline checks at once":             {"LightChecks", count},
	"Idle executor stop after":                {"ClaudeIdleStop", minutes},
	"Build jobs at once":                      {"BuildJobsOnHub", count},
	"Gradle heap (`-Xmx`)":                    {"GradleXmxBytes", gib},
	"xcodebuild `-jobs`":                      {"XcodebuildJobs", count},
	"Simulators/emulators at once on the hub": {"SimulatorsOnHub", count},
	"Windows VM on the hub":                   {"WindowsVMRAMBytes", gib},
}

// Every row of the Master Plan 21.11 retention table.
var retentionRows = map[string]specRow{
	"Job logs in full":                {"JobLogDays", count},
	"Artifacts of non-release builds": {"NonReleaseArtifactDays", count},
	"DerivedData of a worktree":       {"DerivedDataIdleDays", count},
	"Gradle caches":                   {"GradleCacheCapBytes", gib},
	"Release archives":                {"ReleaseArchiveOffsiteAfterDays", offsiteDays},
	"Active worktrees":                {"WorktreesActiveCap", count},
	"Offsite backup":                  {"OffsiteBackupRequired", required},
}

func TestForMatchesMasterPlan21_5(t *testing.T) {
	rows := readTable(t, "### 21.5 ", "| Limit |")
	if len(rows) != len(concurrencyRows) {
		t.Errorf("Master Plan 21.5 has %d rows, test maps %d", len(rows), len(concurrencyRows))
	}
	for i, p := range []limits.Name{limits.Lean, limits.Standard, limits.Plus} {
		checkRows(t, string(p), entries(limits.For(p, limits.DiskNormal)), rows, concurrencyRows, i)
	}
}

func TestForMatchesMasterPlan21_11(t *testing.T) {
	rows := readTable(t, "### 21.11 ", "| Item | disk-small | disk-normal")
	if len(rows) != len(retentionRows) {
		t.Errorf("Master Plan 21.11 retention has %d rows, test maps %d", len(rows), len(retentionRows))
	}
	for i, d := range []limits.DiskClass{limits.DiskSmall, limits.DiskNormal} {
		checkRows(t, string(d), entries(limits.For(limits.Lean, d)), rows, retentionRows, i)
	}
}

func checkRows(t *testing.T, col string, got map[string]any, rows map[string][]string, spec map[string]specRow, i int) {
	t.Helper()
	for label, cells := range rows {
		r, ok := spec[label]
		if !ok {
			t.Errorf("Master Plan row %q is not mapped to a cap", label)
			continue
		}
		want := r.parse(cells[i])
		if !reflect.DeepEqual(got[r.cap], want) {
			t.Errorf("%s %s (%q): Caps %#v, Master Plan %#v", col, r.cap, cells[i], got[r.cap], want)
		}
	}
}

func entries(c limits.Caps) map[string]any {
	out := map[string]any{}
	for _, e := range c.Entries() {
		out[e.Name] = e.Value
	}
	return out
}

// readTable returns the body rows (label -> value cells) of the first table after the heading whose
// header row starts with header.
func readTable(t *testing.T, heading, header string) map[string][]string {
	t.Helper()
	f, err := os.Open(masterPlan)
	if err != nil {
		t.Fatalf("open Master Plan: %v", err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Errorf("close Master Plan: %v", err)
		}
	}()
	rows := map[string][]string{}
	state := 0 // 0 before heading, 1 in section, 2 in table
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case state == 0 && strings.HasPrefix(line, heading):
			state = 1
		case state == 1 && strings.HasPrefix(line, header):
			state = 2
		case state == 2 && !strings.HasPrefix(line, "|"):
			return rows
		case state == 2 && !strings.HasPrefix(line, "|---"):
			cells := strings.Split(strings.Trim(line, "|"), "|")
			for i := range cells {
				cells[i] = strings.TrimSpace(strings.ReplaceAll(cells[i], "**[V6]** ", ""))
			}
			rows[cells[0]] = cells[1:]
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read Master Plan: %v", err)
	}
	t.Fatalf("table %q under %q not found", header, heading)
	return nil
}
