package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCrashSuiteQuickEndToEnd(t *testing.T) {
	ctx := context.Background()

	// Build a real crashtest binary so re-exec child subprocesses are genuine OS binaries killed with SIGKILL.
	binPath := filepath.Join(t.TempDir(), "crashtest-bin")
	buildCmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build cmd/crashtest: %v\n%s", err, string(out))
	}

	var stdout, stderr bytes.Buffer
	rc := Run(ctx, []string{"--quick", "--json", "--work-dir", t.TempDir()}, Runtime{
		Stdout:     &stdout,
		Stderr:     &stderr,
		Executable: binPath,
	})
	if rc != exitOK {
		t.Fatalf("crashtest --quick exited %d\nstdout:\n%s\nstderr:\n%s", rc, stdout.String(), stderr.String())
	}

	var rep SuiteReport
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("decode JSON suite report: %v\nraw:\n%s", err, stdout.String())
	}
	if !rep.Passed || rep.Failed != 0 || rep.Total != len(allScenarios) || rep.Succeeded != len(allScenarios) {
		t.Fatalf("unexpected suite report: %+v", rep)
	}
	for _, r := range rep.Results {
		if !r.Passed {
			t.Errorf("scenario %s failed: %s", r.Name, r.Error)
		}
	}
}

func TestCrashSuiteUnknownScenarioReturnsUsage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rc := Run(context.Background(), []string{"--scenario", "nonexistent"}, Runtime{
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if rc != exitUsage {
		t.Fatalf("unknown scenario exit code = %d, want %d (stderr=%s)", rc, exitUsage, stderr.String())
	}
}
