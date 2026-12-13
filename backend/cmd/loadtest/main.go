package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

func main() {
	os.Exit(runCLI(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

func runCLI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "verdict" {
		return runVerdictCLI(args[1:], stdout, stderr)
	}

	fs := flag.NewFlagSet("loadtest", flag.ContinueOnError)
	fs.SetOutput(stderr)

	profStr := fs.String("profile", string(limits.Lean), "hub profile: lean|standard|plus (default lean = 8 GB baseline)")
	diskStr := fs.String("disk-class", string(limits.DiskNormal), "disk class: disk-normal|disk-small")
	target := fs.String("target", "inproc", "target mode: inproc|fakehub|hub")
	targetURL := fs.String("url", "", "optional target hub HTTP base URL for healthz verification")
	phase := fs.Int("phase", 1, "phase scope (0..4) per Dev Plan §19.11")
	mode := fs.String("mode", ModeCIFake, "report mode: ci-fake|reference")
	duration := fs.Duration("duration", 10*time.Second, "Scenario A active workload duration (overridden by --quick)")
	quick := fs.Bool("quick", false, "fast sub-10s CI & verification run covering Scenario A + Scenario B + audit verification")
	reportPath := fs.String("report", "", "optional file path to write the machine-readable JSON report")
	jsonOut := fs.Bool("json", false, "print machine-readable JSON report to stdout instead of the human-readable table")
	ballast := fs.Bool("ballast", false, "mark report as produced under tools/ballast rehearsal (rejected by phase-gate-check.sh)")

	var capOverrides multiFlag
	fs.Var(&capOverrides, "cap-override", "optional key=value cap override passed through limits.ApplyOverrides (repeatable)")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	prof := limits.Name(strings.ToLower(strings.TrimSpace(*profStr)))
	diskClass := limits.DiskClass(strings.ToLower(strings.TrimSpace(*diskStr)))
	switch diskClass {
	case "normal":
		diskClass = limits.DiskNormal
	case "small":
		diskClass = limits.DiskSmall
	}

	if _, err := limits.Lookup(prof, diskClass); err != nil {
		_, _ = fmt.Fprintf(stderr, "loadtest: invalid profile/disk-class: %v\n", err)
		return 2
	}
	if *mode != ModeCIFake && *mode != ModeReference {
		_, _ = fmt.Fprintf(stderr, "loadtest: invalid --mode %q (want %q or %q)\n", *mode, ModeCIFake, ModeReference)
		return 2
	}
	if *phase < 0 || *phase > 4 {
		_, _ = fmt.Fprintf(stderr, "loadtest: invalid --phase %d (want 0..4)\n", *phase)
		return 2
	}

	overrides := make(map[string]string, len(capOverrides))
	for _, kv := range capOverrides {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(k) == "" {
			_, _ = fmt.Fprintf(stderr, "loadtest: invalid --cap-override %q (want key=value)\n", kv)
			return 2
		}
		overrides[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}

	rep, err := RunLoadTest(ctx, RunConfig{
		Profile:      prof,
		DiskClass:    diskClass,
		Target:       *target,
		URL:          *targetURL,
		Phase:        *phase,
		Mode:         *mode,
		Duration:     *duration,
		Quick:        *quick,
		BallastUsed:  *ballast || os.Getenv("GUILDHALL_BALLAST") != "",
		CapOverrides: overrides,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "loadtest: %v\n", err)
		return 1
	}

	rawJSON, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "loadtest: marshal report: %v\n", err)
		return 1
	}
	rawJSON = append(rawJSON, '\n')

	if *reportPath != "" {
		if dir := filepath.Dir(*reportPath); dir != "" && dir != "." {
			if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil {
				_, _ = fmt.Fprintf(stderr, "loadtest: mkdir %s: %v\n", dir, mkErr)
				return 1
			}
		}
		if werr := os.WriteFile(*reportPath, rawJSON, 0o644); werr != nil {
			_, _ = fmt.Fprintf(stderr, "loadtest: write report %s: %v\n", *reportPath, werr)
			return 1
		}
	}

	if *jsonOut {
		_, _ = stdout.Write(rawJSON)
	} else {
		_, _ = io.WriteString(stdout, RenderTable(rep))
		if *reportPath != "" {
			_, _ = fmt.Fprintf(stdout, "JSON report written to: %s\n", *reportPath)
		}
	}

	if !rep.Pass {
		return 1
	}
	return 0
}

func runVerdictCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		_, _ = fmt.Fprintf(stderr, "usage: loadtest verdict <report.json>\n")
		return 2
	}
	rep, err := ReadReportFile(args[0])
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "FAIL: %v\n", err)
		return 1
	}
	if capErr := ValidateCapsNotRaised(rep); capErr != nil {
		_, _ = fmt.Fprintf(stdout, "FAIL (%s): cap budget violation: %v\n", args[0], capErr)
		return 1
	}
	failed := FailingMeasures(rep)
	if !rep.Pass || len(failed) > 0 {
		_, _ = fmt.Fprintf(stdout, "FAIL (%s): profile=%s mode=%s (%d failing measure(s))\n",
			args[0], rep.Profile, rep.Mode, len(failed))
		for _, mr := range failed {
			_, _ = fmt.Fprintf(stdout, "  - %s (%s): target=%s actual=%s\n", mr.ID, mr.Name, mr.Target, mr.Actual)
		}
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "PASS (%s): profile=%s (%s) mode=%s phase=%d (%d measures verified)\n",
		args[0], rep.Profile, rep.ProfileDisplayName, rep.Mode, rep.Phase, len(rep.Measures))
	return 0
}

type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}
