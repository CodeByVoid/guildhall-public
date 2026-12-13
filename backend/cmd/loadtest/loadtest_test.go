package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

func TestWP034_WP171_LeanQuickLoadTest(t *testing.T) {
	ctx := context.Background()
	reportPath := filepath.Join(t.TempDir(), "lean-report.json")

	var stdout, stderr bytes.Buffer
	code := runCLI(ctx, []string{
		"--profile", "lean",
		"--phase", "1",
		"--quick",
		"--report", reportPath,
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("lean quick loadtest failed (exit %d)\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}

	rep, err := ReadReportFile(reportPath)
	if err != nil {
		t.Fatalf("ReadReportFile: %v", err)
	}
	if !rep.Pass {
		t.Fatalf("expected lean report Pass=true, failing=%+v\n%s", FailingMeasures(rep), RenderTable(rep))
	}
	if rep.Profile != string(limits.Lean) {
		t.Fatalf("profile = %q, want lean", rep.Profile)
	}
	if rep.Metrics.MembersSimulated != 10 {
		t.Fatalf("members_simulated = %d, want 10", rep.Metrics.MembersSimulated)
	}
	if rep.Metrics.WSConnections < 31 {
		t.Fatalf("ws_connections = %d, want >= 31 (10x3 + 1 wall)", rep.Metrics.WSConnections)
	}
	if rep.Metrics.WSEventGaps != 0 || rep.Metrics.WSDuplicateEvents != 0 || rep.Metrics.WSDroppedFrames != 0 {
		t.Fatalf("expected zero WS gaps/dupes/drops, got gaps=%d dupes=%d drops=%d",
			rep.Metrics.WSEventGaps, rep.Metrics.WSDuplicateEvents, rep.Metrics.WSDroppedFrames)
	}
	if rep.Metrics.WSFanoutP95Ms > 30.0 {
		t.Fatalf("WS fanout p95 = %.2f ms > 30.0 ms", rep.Metrics.WSFanoutP95Ms)
	}
	if rep.Metrics.PeakTurns > 6 {
		t.Fatalf("lean peak turns = %d > 6", rep.Metrics.PeakTurns)
	}
	if rep.Metrics.PeakExecutors > 2 {
		t.Fatalf("lean peak executors = %d > 2", rep.Metrics.PeakExecutors)
	}
	if rep.Metrics.PeakCodexACP > 1 {
		t.Fatalf("lean shared Codex+ACP peak = %d > 1", rep.Metrics.PeakCodexACP)
	}
	if rep.Metrics.TurnsACP < 1 {
		t.Fatalf("expected >= 1 ACP turn in lean mix (WP-303 / WP-171 Run C), got %d", rep.Metrics.TurnsACP)
	}
	if rep.Metrics.PeakHubBuilds > 1 || rep.Metrics.BuildJobsCompleted < 1 {
		t.Fatalf("hub build slot invariant failed: peak=%d completed=%d",
			rep.Metrics.PeakHubBuilds, rep.Metrics.BuildJobsCompleted)
	}
	if rep.Metrics.BuildJobsHeavy < 1 || !rep.Metrics.WindowManualStart || !rep.Metrics.WindowChatStreamed {
		t.Fatalf("Scenario B heavy window check failed: heavy=%d manual=%v chat_streamed=%v",
			rep.Metrics.BuildJobsHeavy, rep.Metrics.WindowManualStart, rep.Metrics.WindowChatStreamed)
	}
	if !rep.Metrics.AuditChainVerified || rep.Metrics.AuditRowsVerified <= 0 {
		t.Fatalf("audit hash chain not verified: verified=%v rows=%d",
			rep.Metrics.AuditChainVerified, rep.Metrics.AuditRowsVerified)
	}

	// Verify `loadtest verdict <report>` exits 0 and prints PASS.
	var vOut, vErr bytes.Buffer
	vCode := runCLI(ctx, []string{"verdict", reportPath}, &vOut, &vErr)
	if vCode != 0 || !strings.Contains(vOut.String(), "PASS") {
		t.Fatalf("verdict exit=%d out=%q err=%q", vCode, vOut.String(), vErr.String())
	}
}

func TestWP170_StandardQuickLoadTest(t *testing.T) {
	ctx := context.Background()
	reportPath := filepath.Join(t.TempDir(), "standard-report.json")

	var stdout, stderr bytes.Buffer
	code := runCLI(ctx, []string{
		"--profile", "standard",
		"--phase", "1",
		"--quick",
		"--report", reportPath,
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("standard quick loadtest failed (exit %d)\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}

	rep, err := ReadReportFile(reportPath)
	if err != nil {
		t.Fatalf("ReadReportFile: %v", err)
	}
	if !rep.Pass {
		t.Fatalf("expected standard report Pass=true, failing=%+v\n%s", FailingMeasures(rep), RenderTable(rep))
	}
	if rep.Profile != string(limits.Standard) {
		t.Fatalf("profile = %q, want standard", rep.Profile)
	}
	if rep.Metrics.PeakTurns > 10 {
		t.Fatalf("standard peak turns = %d > 10", rep.Metrics.PeakTurns)
	}
	if rep.Metrics.PeakHubBuilds > 1 {
		t.Fatalf("standard peak hub builds = %d > 1", rep.Metrics.PeakHubBuilds)
	}
	if !rep.Metrics.AuditChainVerified {
		t.Fatalf("expected audit hash chain verified")
	}
}

func TestWP034_VerdictRejectsPlantedCapRegression(t *testing.T) {
	ctx := context.Background()
	// Planted regression: attempting to raise caps.hermes_runs to 8 on lean is refused by limits.ApplyOverrides
	// and recorded as CapRefusals > 0 -> report fails the caps_not_raised measure and verdict exits 1!
	reportPath := filepath.Join(t.TempDir(), "regression-report.json")
	var stdout, stderr bytes.Buffer
	code := runCLI(ctx, []string{
		"--profile", "lean",
		"--quick",
		"--cap-override", "caps.hermes_runs=8",
		"--report", reportPath,
	}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("expected planted cap raise regression to fail (exit 1), got 0\n%s", stdout.String())
	}

	var vOut, vErr bytes.Buffer
	vCode := runCLI(ctx, []string{"verdict", reportPath}, &vOut, &vErr)
	if vCode == 0 || !strings.Contains(vOut.String(), "FAIL") {
		t.Fatalf("expected verdict FAIL on planted regression, got exit=%d out=%q err=%q", vCode, vOut.String(), vErr.String())
	}

	// Also test a tampered JSON report that claims Pass=true with AgentTurnsTotal=8 on lean.
	tampered := Report{
		SchemaVersion: ReportSchemaVersion,
		Mode:          ModeReference,
		Profile:       "lean",
		DiskClass:     "disk-normal",
		Caps:          snapshotCaps(limits.For(limits.Lean, limits.DiskNormal), 0),
		Pass:          true,
	}
	tampered.Caps.AgentTurnsTotal = 8
	tamperedPath := filepath.Join(t.TempDir(), "tampered.json")
	raw, _ := json.MarshalIndent(tampered, "", "  ")
	if err := os.WriteFile(tamperedPath, raw, 0o644); err != nil {
		t.Fatalf("write tampered report: %v", err)
	}
	vOut.Reset()
	vErr.Reset()
	if rc := runCLI(ctx, []string{"verdict", tamperedPath}, &vOut, &vErr); rc == 0 {
		t.Fatalf("expected verdict to reject tampered raised cap, got exit 0: %s", vOut.String())
	}
}
