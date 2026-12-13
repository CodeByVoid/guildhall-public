package buildrun_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
	"github.com/CodeByVoid/guildhall/backend/internal/cleanup"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

// =========================================================================
// 1. All 4 structured test & build result parsers (xcresulttool, JUnit, TRX, go test -json)
// =========================================================================

func TestParseXCResultJSONModernAndClassic(t *testing.T) {
	// Modern Xcode 16+/26+ `xcrun xcresulttool get test-results tests --format json`
	modern := `{
  "testNodes": [
    {
      "nodeType": "Test Plan",
      "name": "AllTests",
      "children": [
        {
          "nodeType": "Unit test bundle",
          "name": "GuildKitTests",
          "children": [
            {
              "nodeType": "Test Suite",
              "name": "AuthTests",
              "children": [
                {
                  "nodeType": "Test Case",
                  "name": "testLogin()",
                  "result": "Passed",
                  "duration": "0.12s",
                  "durationInSeconds": 0.12
                },
                {
                  "nodeType": "Test Case",
                  "name": "testRefresh()",
                  "result": "Failed",
                  "duration": "0.45s",
                  "children": [
                    {
                      "nodeType": "Failure Message",
                      "name": "AuthTests.swift:42: XCTAssertEqual failed: (\"401\") is not equal to (\"200\")"
                    }
                  ]
                },
                {
                  "nodeType": "Test Case",
                  "name": "testOfflineSkip()",
                  "result": "Skipped",
                  "duration": "5ms"
                },
                {
                  "nodeType": "Test Case",
                  "name": "testFlaky()",
                  "result": "Failed",
                  "duration": "0.10s",
                  "children": [
                    {"nodeType": "Failure Message", "name": "AuthTests.swift:99: transient timeout"}
                  ]
                },
                {
                  "nodeType": "Test Case",
                  "name": "testFlaky()",
                  "result": "Passed",
                  "duration": "0.08s"
                }
              ]
            }
          ]
        }
      ]
    }
  ]
}`
	sum, err := buildrun.ParseXCResultJSON([]byte(modern))
	if err != nil {
		t.Fatalf("ParseXCResultJSON modern: %v", err)
	}
	if sum.Format != "xcresult" || sum.Total != 4 || sum.Passed != 1 || sum.Failed != 1 || sum.Skipped != 1 || sum.Flaky != 1 {
		t.Fatalf("unexpected modern xcresult summary: %+v", sum)
	}
	var failCase *buildrun.TestCaseResult
	for i := range sum.Cases {
		if sum.Cases[i].Name == "testRefresh()" {
			failCase = &sum.Cases[i]
		}
	}
	if failCase == nil {
		t.Fatalf("missing testRefresh() case in %+v", sum.Cases)
	}
	if failCase.Suite != "GuildKitTests.AuthTests" || failCase.File != "AuthTests.swift" || failCase.Line != 42 || failCase.DurationMs != 450 {
		t.Fatalf("unexpected failure case details: %+v", failCase)
	}
	if !strings.Contains(failCase.FailureSnippet, "XCTAssertEqual failed") {
		t.Fatalf("missing failure snippet: %q", failCase.FailureSnippet)
	}
	if !strings.Contains(sum.FormatSummary(), "1 passed, 1 failed, 1 skipped, 1 flaky") {
		t.Fatalf("FormatSummary = %q", sum.FormatSummary())
	}

	// Classic `xcrun xcresulttool get --format json` ActionTestPlanRunSummaries
	classic := `{
  "summaries": {
    "_values": [
      {
        "testableSummaries": {
          "_values": [
            {
              "targetName": {"_value": "GuildHallMacTests"},
              "tests": {
                "_values": [
                  {
                    "name": {"_value": "WindowTests"},
                    "subtests": {
                      "_values": [
                        {
                          "name": {"_value": "testHeaderVisible()"},
                          "testStatus": {"_value": "Success"},
                          "duration": {"_value": "0.25"}
                        },
                        {
                          "name": {"_value": "testWindowBanner()"},
                          "testStatus": {"_value": "Failure"},
                          "duration": {"_value": "0.50"},
                          "failureSummaries": {
                            "_values": [
                              {
                                "fileName": {"_value": "WindowTests.swift"},
                                "lineNumber": {"_value": "81"},
                                "message": {"_value": "XCTAssertTrue failed: banner missing"}
                              }
                            ]
                          }
                        }
                      ]
                    }
                  }
                ]
              }
            }
          ]
        }
      }
    ]
  }
}`
	csum, err := buildrun.ParseXCResultJSON([]byte(classic))
	if err != nil {
		t.Fatalf("ParseXCResultJSON classic: %v", err)
	}
	if csum.Total != 2 || csum.Passed != 1 || csum.Failed != 1 || csum.DurationMs != 750 {
		t.Fatalf("unexpected classic xcresult summary: %+v", csum)
	}
	if csum.Cases[1].File != "WindowTests.swift" || csum.Cases[1].Line != 81 {
		t.Fatalf("unexpected classic failure location: %+v", csum.Cases[1])
	}
}

func TestParseJUnitXMLSuitesAndSingleSuite(t *testing.T) {
	multiXML := `<?xml version="1.0" encoding="UTF-8"?>
<testsuites>
  <testsuite name="com.guildhall.android.QueueTest" tests="3" failures="1" skipped="1" time="1.25">
    <testcase classname="com.guildhall.android.QueueTest" name="testOrdering" time="0.20"/>
    <testcase classname="com.guildhall.android.QueueTest" name="testRetry" time="0.80">
      <failure message="expected position 2" type="AssertionError">java.lang.AssertionError: expected position 2
	at com.guildhall.android.QueueTest.testRetry(QueueTest.kt:64)</failure>
    </testcase>
    <testcase classname="com.guildhall.android.QueueTest" name="testSkipped" time="0.01">
      <skipped message="no emulator"/>
    </testcase>
  </testsuite>
</testsuites>`

	sum, err := buildrun.ParseJUnitXML([]byte(multiXML))
	if err != nil {
		t.Fatalf("ParseJUnitXML multi: %v", err)
	}
	if sum.Format != "junit" || sum.Total != 3 || sum.Passed != 1 || sum.Failed != 1 || sum.Skipped != 1 {
		t.Fatalf("unexpected JUnit summary: %+v", sum)
	}
	fail := sum.Cases[1]
	if fail.File != "QueueTest.kt" || fail.Line != 64 || fail.DurationMs != 800 {
		t.Fatalf("unexpected JUnit failure details: %+v", fail)
	}
	if !strings.Contains(fail.FailureSnippet, "expected position 2") {
		t.Fatalf("unexpected failure snippet: %q", fail.FailureSnippet)
	}

	// Standalone <testsuite> root (Gradle / pytest output).
	singleXML := `<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="pytest" tests="2" errors="1" time="0.30">
  <testcase classname="tests.test_sync" name="test_ok" file="tests/test_sync.py" line="12" time="0.10"/>
  <testcase classname="tests.test_sync" name="test_err" time="0.20">
    <error message="RuntimeError: boom">Traceback (most recent call last):
  File "tests/test_sync.py", line 29, in test_err
    raise RuntimeError("boom")</error>
  </testcase>
</testsuite>`
	ssum, err := buildrun.ParseJUnitXML([]byte(singleXML))
	if err != nil {
		t.Fatalf("ParseJUnitXML single: %v", err)
	}
	if ssum.Total != 2 || ssum.Passed != 1 || ssum.Failed != 1 {
		t.Fatalf("unexpected standalone JUnit summary: %+v", ssum)
	}
	if ssum.Cases[1].File != "tests/test_sync.py" || ssum.Cases[1].Line != 29 {
		t.Fatalf("unexpected python file/line extraction: %+v", ssum.Cases[1])
	}
}

func TestParseTRXVisualStudioResults(t *testing.T) {
	trx := `<?xml version="1.0" encoding="utf-8"?>
<TestRun id="run-1" name="GuildHallWin" xmlns="http://microsoft.com/schemas/VisualStudio/TeamTest/2010">
  <Results>
    <UnitTestResult testId="t1" testName="LoginWorks" duration="00:00:00.1500000" outcome="Passed" />
    <UnitTestResult testId="t2" testName="QueueRendersETA" duration="00:00:01.2340000" outcome="Failed">
      <Output>
        <ErrorInfo>
          <Message>Assert.Equal() Failure: Expected 2, Actual 3</Message>
          <StackTrace>   at GuildHall.Win.Tests.QueueTests.QueueRendersETA() in C:\src\QueueTests.cs:line 117</StackTrace>
        </ErrorInfo>
      </Output>
    </UnitTestResult>
    <UnitTestResult testId="t3" testName="SkippedTest" duration="00:00:00.0010000" outcome="NotExecuted" />
  </Results>
  <TestDefinitions>
    <UnitTest name="LoginWorks" id="t1">
      <TestMethod className="GuildHall.Win.Tests.AuthTests, GuildHall.Win.Tests" name="LoginWorks" />
    </UnitTest>
    <UnitTest name="QueueRendersETA" id="t2">
      <TestMethod className="GuildHall.Win.Tests.QueueTests, GuildHall.Win.Tests" name="QueueRendersETA" />
    </UnitTest>
    <UnitTest name="SkippedTest" id="t3">
      <TestMethod className="GuildHall.Win.Tests.QueueTests" name="SkippedTest" />
    </UnitTest>
  </TestDefinitions>
</TestRun>`

	sum, err := buildrun.ParseTRX([]byte(trx))
	if err != nil {
		t.Fatalf("ParseTRX: %v", err)
	}
	if sum.Format != "trx" || sum.Total != 3 || sum.Passed != 1 || sum.Failed != 1 || sum.Skipped != 1 {
		t.Fatalf("unexpected TRX summary: %+v", sum)
	}
	if sum.Cases[0].Suite != "GuildHall.Win.Tests.AuthTests" || sum.Cases[0].DurationMs != 150 {
		t.Fatalf("unexpected TRX passed case: %+v", sum.Cases[0])
	}
	fail := sum.Cases[1]
	if fail.Suite != "GuildHall.Win.Tests.QueueTests" || fail.DurationMs != 1234 ||
		fail.File != `C:\src\QueueTests.cs` || fail.Line != 117 {
		t.Fatalf("unexpected TRX failed case: %+v", fail)
	}
	if !strings.Contains(fail.FailureSnippet, "Expected 2, Actual 3") {
		t.Fatalf("unexpected TRX failure snippet: %q", fail.FailureSnippet)
	}
	sum.MarkNewFailures(map[string]bool{})
	if len(sum.NewFailures) != 1 || sum.NewFailures[0].Name != "QueueRendersETA" {
		t.Fatalf("unexpected NewFailures: %+v", sum.NewFailures)
	}
}

func TestParseGoTestJSONAndExecutorAutoCollect(t *testing.T) {
	ndjson := strings.Join([]string{
		`# preamble line ignored cleanly`,
		`{"Action":"run","Package":"example.com/pkg","Test":"TestPass"}`,
		`{"Action":"output","Package":"example.com/pkg","Test":"TestPass","Output":"=== RUN   TestPass\n"}`,
		`{"Action":"pass","Package":"example.com/pkg","Test":"TestPass","Elapsed":0.05}`,
		`{"Action":"run","Package":"example.com/pkg","Test":"TestFail"}`,
		`{"Action":"output","Package":"example.com/pkg","Test":"TestFail","Output":"=== RUN   TestFail\n"}`,
		`{"Action":"output","Package":"example.com/pkg","Test":"TestFail","Output":"    pkg_test.go:42: got 1, want 2\n"}`,
		`{"Action":"output","Package":"example.com/pkg","Test":"TestFail","Output":"--- FAIL: TestFail (0.12s)\n"}`,
		`{"Action":"fail","Package":"example.com/pkg","Test":"TestFail","Elapsed":0.12}`,
		`{"Action":"run","Package":"example.com/pkg","Test":"TestSkip"}`,
		`{"Action":"skip","Package":"example.com/pkg","Test":"TestSkip","Elapsed":0.00}`,
		`{"Action":"fail","Package":"example.com/pkg","Elapsed":0.17}`,
	}, "\n")

	sum, err := buildrun.ParseGoTestJSON([]byte(ndjson))
	if err != nil {
		t.Fatalf("ParseGoTestJSON: %v", err)
	}
	if sum.Format != "go_test_json" || sum.Total != 3 || sum.Passed != 1 || sum.Failed != 1 || sum.Skipped != 1 {
		t.Fatalf("unexpected go test -json summary: %+v", sum)
	}
	fail := sum.Cases[1]
	if fail.File != "pkg_test.go" || fail.Line != 42 || fail.DurationMs != 120 {
		t.Fatalf("unexpected go test failure case: %+v", fail)
	}
	if !strings.Contains(fail.FailureSnippet, "got 1, want 2") {
		t.Fatalf("unexpected go test failure snippet: %q", fail.FailureSnippet)
	}

	// End-to-end Executor run with REAL `go test -json` verifying FinishReport.Summary & OnTestSummary.
	tmp := t.TempDir()
	pkgDir := filepath.Join(tmp, "samplepkg")
	_ = os.MkdirAll(pkgDir, 0o755)
	_ = os.WriteFile(filepath.Join(pkgDir, "go.mod"), []byte("module example.com/samplepkg\n\ngo 1.26\n"), 0o644)
	_ = os.WriteFile(filepath.Join(pkgDir, "sample_test.go"), []byte(`package samplepkg
import "testing"
func TestOne(t *testing.T) {}
func TestTwo(t *testing.T) { t.Fatalf("expected alpha, got beta") }
`), 0o644)

	execr, err := buildrun.NewExecutor(buildrun.ExecutorConfig{
		WorkRoot: filepath.Join(tmp, "hub"),
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
	})
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}

	var gotSummary *buildrun.TestSummary
	rep := execr.Execute(context.Background(), &buildq.ClaimedJob{
		JobID:    "job_gotestjson",
		Kind:     buildq.KindTest,
		Tool:     "go",
		Args:     []string{"test", "-json", "./..."},
		WorkDir:  pkgDir,
		TimeoutS: 60,
	}, buildrun.ExecutionHooks{
		OnTestSummary: func(_ context.Context, s *buildrun.TestSummary) {
			gotSummary = s
		},
	})
	if rep.State != buildq.StateFailed || rep.ExitCode == 0 {
		t.Fatalf("expected failing go test job, got %+v", rep)
	}
	if gotSummary == nil || gotSummary.Passed != 1 || gotSummary.Failed != 1 {
		t.Fatalf("OnTestSummary = %+v, want 1 passed 1 failed", gotSummary)
	}
	if !strings.Contains(rep.Summary, "1 passed, 1 failed") || !strings.Contains(rep.Summary, "sample_test.go:4") {
		t.Fatalf("FinishReport.Summary = %q", rep.Summary)
	}
}

// =========================================================================
// 2. Profile-specific build flags (lean, standard, plus) from limits.Caps
// =========================================================================

func TestProfileBuildFlagsLeanStandardPlus(t *testing.T) {
	leanCaps := limits.For(limits.Lean, limits.DiskSmall)
	stdCaps := limits.For(limits.Standard, limits.DiskNormal)
	plusCaps := limits.For(limits.Plus, limits.DiskNormal)

	// --- Gradle: lean ---
	// Caller attempts to raise heap & re-enable daemon; profile cap MUST win!
	leanGradle := buildrun.TuneCommand("gradlew", []string{
		"assembleDebug", "--daemon", "-Dorg.gradle.jvmargs=-Xmx8g", "--max-workers=8",
	}, buildrun.TuneOptions{
		Caps:       leanCaps,
		Kind:       buildq.KindCompile,
		JobID:      "job_gradle_lean",
		GradleHome: "/tmp/job/gradle-home",
	})
	leanJoined := strings.Join(leanGradle.Args, " ")
	for _, want := range []string{
		"assembleDebug",
		"--no-daemon",
		"-Dorg.gradle.daemon=false",
		"-Dorg.gradle.jvmargs=-Xmx1536m",
		"--max-workers=2",
		"-Dorg.gradle.workers.max=2",
		"-Dkotlin.compiler.execution.strategy=in-process",
		"-Dguildhall.job.id=job_gradle_lean",
	} {
		if !strings.Contains(leanJoined, want) {
			t.Fatalf("lean gradle args missing %q:\n%s", want, leanJoined)
		}
	}
	if strings.Contains(leanJoined, "-Xmx8g") || strings.Contains(leanJoined, " --daemon") {
		t.Fatalf("lean gradle failed to strip caller override:\n%s", leanJoined)
	}
	if leanGradle.Env["GRADLE_OPTS"] != "-Xmx64m" || leanGradle.Env["GRADLE_USER_HOME"] != "/tmp/job/gradle-home" {
		t.Fatalf("unexpected lean gradle env: %+v", leanGradle.Env)
	}
	for _, prop := range []string{
		"org.gradle.daemon=false",
		"org.gradle.jvmargs=-Xmx1536m",
		"org.gradle.workers.max=2",
		"kotlin.compiler.execution.strategy=in-process",
	} {
		if !strings.Contains(leanGradle.GradleProperties, prop) {
			t.Fatalf("lean gradle.properties missing %q:\n%s", prop, leanGradle.GradleProperties)
		}
	}

	// --- Gradle: standard ---
	stdGradle := buildrun.TuneCommand("gradle", []string{"test"}, buildrun.TuneOptions{Caps: stdCaps, Kind: buildq.KindTest})
	stdJoined := strings.Join(stdGradle.Args, " ")
	for _, want := range []string{
		"--no-daemon",
		"-Dorg.gradle.daemon=false",
		"-Dorg.gradle.jvmargs=-Xmx3072m",
		"-Dkotlin.compiler.execution.strategy=daemon",
		"-Dkotlin.daemon.jvmargs=-Xmx1g",
	} {
		if !strings.Contains(stdJoined, want) {
			t.Fatalf("standard gradle args missing %q:\n%s", want, stdJoined)
		}
	}
	if strings.Contains(stdJoined, "workers.max") {
		t.Fatalf("standard gradle should not cap workers.max:\n%s", stdJoined)
	}

	// --- Gradle: plus ---
	plusGradle := buildrun.TuneCommand("gradle", []string{"assembleRelease"}, buildrun.TuneOptions{Caps: plusCaps, Kind: buildq.KindPackage})
	plusJoined := strings.Join(plusGradle.Args, " ")
	for _, want := range []string{
		"-Dorg.gradle.jvmargs=-Xmx4096m",
		"-Dkotlin.compiler.execution.strategy=daemon",
		"-Dkotlin.daemon.jvmargs=-Xmx1536m",
	} {
		if !strings.Contains(plusJoined, want) {
			t.Fatalf("plus gradle args missing %q:\n%s", want, plusJoined)
		}
	}

	// --- xcodebuild: lean vs standard ---
	leanXC := buildrun.TuneCommand("xcodebuild", []string{"test", "-scheme", "GuildHall", "-jobs", "12"}, buildrun.TuneOptions{
		Caps:            leanCaps,
		Kind:            buildq.KindTest,
		Route:           buildq.RouteWindow,
		DerivedDataPath: "/tmp/cache/derived/app/main",
	})
	leanXCJoined := strings.Join(leanXC.Args, " ")
	for _, want := range []string{
		"test -scheme GuildHall -jobs 4",
		"-derivedDataPath /tmp/cache/derived/app/main",
		"-maximum-concurrent-test-simulator-destinations 1",
		"-parallel-testing-enabled NO",
		"COMPILER_INDEX_STORE_ENABLE=NO",
		"ONLY_ACTIVE_ARCH=YES",
		"DEBUG_INFORMATION_FORMAT=dwarf",
	} {
		if !strings.Contains(leanXCJoined, want) {
			t.Fatalf("lean xcodebuild args missing %q:\n%s", want, leanXCJoined)
		}
	}

	stdXC := buildrun.TuneCommand("xcodebuild", []string{"archive", "-scheme", "GuildHall"}, buildrun.TuneOptions{
		Caps:            stdCaps,
		Kind:            buildq.KindPackage,
		DerivedDataPath: "/tmp/cache/derived/app/main",
	})
	stdXCJoined := strings.Join(stdXC.Args, " ")
	if strings.Contains(stdXCJoined, "-jobs") || strings.Contains(stdXCJoined, "ONLY_ACTIVE_ARCH=YES") {
		t.Fatalf("standard archive xcodebuild should not cap -jobs or force ONLY_ACTIVE_ARCH:\n%s", stdXCJoined)
	}

	// --- Go / Swift / Cargo parallelism caps on lean vs standard ---
	leanGo := buildrun.TuneCommand("go", []string{"build", "./..."}, buildrun.TuneOptions{Caps: leanCaps})
	if leanGo.Env["GOMAXPROCS"] != "4" {
		t.Fatalf("lean go GOMAXPROCS = %q, want 4", leanGo.Env["GOMAXPROCS"])
	}
	stdGo := buildrun.TuneCommand("go", []string{"build", "./..."}, buildrun.TuneOptions{Caps: stdCaps})
	if stdGo.Env["GOMAXPROCS"] != "" {
		t.Fatalf("standard go should not cap GOMAXPROCS, got %q", stdGo.Env["GOMAXPROCS"])
	}

	leanSwift := buildrun.TuneCommand("swift", []string{"build", "-j", "16"}, buildrun.TuneOptions{Caps: leanCaps})
	if strings.Join(leanSwift.Args, " ") != "build -j 4" {
		t.Fatalf("lean swift args = %v, want [build -j 4]", leanSwift.Args)
	}
	leanSwiftDefault := buildrun.TuneCommand("swift", []string{"test"}, buildrun.TuneOptions{Caps: leanCaps})
	if strings.Join(leanSwiftDefault.Args, " ") != "test -j 4" {
		t.Fatalf("lean swift test args = %v, want [test -j 4]", leanSwiftDefault.Args)
	}
	stdSwift := buildrun.TuneCommand("swift", []string{"build"}, buildrun.TuneOptions{Caps: stdCaps})
	if strings.Join(stdSwift.Args, " ") != "build" {
		t.Fatalf("standard swift args = %v, want [build]", stdSwift.Args)
	}
}

// =========================================================================
// 3. Toolchain selection (.guildhall/toolchains.yml > guild.yaml > .mise.toml)
// =========================================================================

func TestToolchainSelectionAndMissingToolchainError(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "proj")
	_ = os.MkdirAll(filepath.Join(repoDir, ".guildhall"), 0o755)

	// .mise.toml pins go=1.25 and java=openjdk-17
	_ = os.WriteFile(filepath.Join(repoDir, ".mise.toml"), []byte(`
[tools]
go = "1.25"
java = "openjdk-17"
node = "22"
`), 0o644)

	// guild.yaml overrides go=1.26 and adds xcode=26.4
	_ = os.WriteFile(filepath.Join(repoDir, "guild.yaml"), []byte(`
toolchains:
  go: "1.26"
  xcode: "26.4"
`), 0o644)

	// .guildhall/toolchains.yml overrides xcode=27.2 and jdk=21 (highest precedence!)
	_ = os.WriteFile(filepath.Join(repoDir, ".guildhall", "toolchains.yml"), []byte(`
xcode: "27.2"
jdk: "21"
`), 0o644)

	pins, err := buildrun.LoadProjectToolchains(repoDir)
	if err != nil {
		t.Fatalf("LoadProjectToolchains: %v", err)
	}
	if pins["xcode"] != "27.2" || pins["jdk"] != "21" || pins["go"] != "1.26" || pins["node"] != "22" {
		t.Fatalf("unexpected merged pins: %+v", pins)
	}

	// Fake lockfile with multi-version entries.
	fakeGoBin := filepath.Join(tmp, "tc", "go-1.26.5", "bin", "go")
	_ = os.MkdirAll(filepath.Dir(fakeGoBin), 0o755)
	_ = os.WriteFile(fakeGoBin, []byte("#!/bin/sh\necho \"DEV=$DEVELOPER_DIR JAVA=$JAVA_HOME GO=$GOROOT\"\n"), 0o755)
	fakeNodeBin := filepath.Join(tmp, "tc", "node-22", "bin", "node")
	_ = os.MkdirAll(filepath.Dir(fakeNodeBin), 0o755)
	_ = os.WriteFile(fakeNodeBin, []byte("#!/bin/sh\necho node\n"), 0o755)

	lock, err := buildrun.ParseToolchainLock([]byte(fmt.Sprintf(`
version: 1
versions:
  xcode:
    "26.4":
      developer_dir: "/Applications/Xcode-26.4.app/Contents/Developer"
    "27.2":
      developer_dir: "/Applications/Xcode-27.2.app/Contents/Developer"
  jdk:
    "21.0.2":
      java_home: "/opt/jdk-21"
  go:
    "1.26.5":
      path: %q
      goroot: "/opt/go-1.26.5"
  node:
    "22.14.0":
      path: %q
`, fakeGoBin, fakeNodeBin)))
	if err != nil {
		t.Fatalf("ParseToolchainLock: %v", err)
	}

	execr, err := buildrun.NewExecutor(buildrun.ExecutorConfig{
		WorkRoot: filepath.Join(tmp, "hub"),
		Lock:     lock,
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
	})
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}

	var out bytes.Buffer
	rep := execr.Execute(context.Background(), &buildq.ClaimedJob{
		JobID:    "job_tc_ok",
		Kind:     buildq.KindCompile,
		Tool:     "go",
		Args:     []string{"build", "."},
		WorkDir:  repoDir,
		TimeoutS: 30,
	}, buildrun.ExecutionHooks{
		OnLogChunk: func(_ context.Context, c buildq.LogChunk) error {
			out.Write(c.Data)
			return nil
		},
	})
	if rep.State != buildq.StateSucceeded {
		t.Fatalf("job with pinned toolchains failed: %+v\nlogs:\n%s", rep, out.String())
	}
	wantLine := "DEV=/Applications/Xcode-27.2.app/Contents/Developer JAVA=/opt/jdk-21 GO=/opt/go-1.26.5"
	if strings.TrimSpace(out.String()) != wantLine {
		t.Fatalf("toolchain env output = %q, want %q", strings.TrimSpace(out.String()), wantLine)
	}

	// Pinning an uninstalled Xcode version MUST fail with EndReasonToolchainMissing + install hint!
	_ = os.WriteFile(filepath.Join(repoDir, ".guildhall", "toolchains.yml"), []byte("xcode: \"99.0\"\njdk: \"21\"\n"), 0o644)
	var missOut bytes.Buffer
	missRep := execr.Execute(context.Background(), &buildq.ClaimedJob{
		JobID:    "job_tc_missing",
		Kind:     buildq.KindCompile,
		Tool:     "go",
		Args:     []string{"build", "."},
		WorkDir:  repoDir,
		TimeoutS: 30,
	}, buildrun.ExecutionHooks{
		OnLogChunk: func(_ context.Context, c buildq.LogChunk) error {
			missOut.Write(c.Data)
			return nil
		},
	})
	if missRep.State != buildq.StateFailed || missRep.EndReason != buildq.EndReasonToolchainMissing || missRep.ExitCode != 127 {
		t.Fatalf("expected toolchain_missing failure, got %+v", missRep)
	}
	if !strings.Contains(missOut.String(), "guildctl toolchain install xcode@99.0") {
		t.Fatalf("expected install hint in stderr, got: %q", missOut.String())
	}
}

// =========================================================================
// 4. Shared caches under build/cache/ & Gradle cache cap (8 GB disk-small)
// =========================================================================

func TestSharedCachesAndGradleCacheCapEnforcement(t *testing.T) {
	// Verify disk-small cap comes from limits.Caps (8 GiB vs 15 GiB).
	if got := limits.For(limits.Lean, limits.DiskSmall).GradleCacheCapBytes(); got != 8<<30 {
		t.Fatalf("disk-small GradleCacheCapBytes = %d, want %d (8 GiB)", got, uint64(8<<30))
	}
	if got := limits.For(limits.Lean, limits.DiskNormal).GradleCacheCapBytes(); got != 15<<30 {
		t.Fatalf("disk-normal GradleCacheCapBytes = %d, want %d (15 GiB)", got, uint64(15<<30))
	}

	tmp := t.TempDir()
	hubRoot := filepath.Join(tmp, "hub")
	caches, err := buildrun.PrepareCaches(hubRoot, "", "guild-android", "feat/login")
	if err != nil {
		t.Fatalf("PrepareCaches: %v", err)
	}
	if !strings.HasSuffix(caches.DerivedData, filepath.Join("build", "cache", "derived", "guild-android", "feat")) {
		t.Fatalf("unexpected DerivedData path: %s", caches.DerivedData)
	}

	// Populate Gradle build-cache with 3 files (old, mid, new) totaling 30 KiB, then enforce 15 KiB cap.
	bcDir := filepath.Join(caches.Gradle, "caches", "build-cache-1")
	_ = os.MkdirAll(bcDir, 0o750)
	oldFile := filepath.Join(bcDir, "entry-old")
	midFile := filepath.Join(bcDir, "entry-mid")
	newFile := filepath.Join(bcDir, "entry-new")
	payload := bytes.Repeat([]byte("A"), 10*1024)
	_ = os.WriteFile(oldFile, payload, 0o644)
	_ = os.WriteFile(midFile, payload, 0o644)
	_ = os.WriteFile(newFile, payload, 0o644)

	now := time.Now()
	_ = os.Chtimes(oldFile, now.Add(-3*time.Hour), now.Add(-3*time.Hour))
	_ = os.Chtimes(midFile, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	_ = os.Chtimes(newFile, now.Add(-1*time.Hour), now.Add(-1*time.Hour))

	del, err := cleanup.NewDeleter(cleanup.DeleterOptions{HubRoot: hubRoot})
	if err != nil {
		t.Fatalf("NewDeleter: %v", err)
	}
	prunedBytes, prunedCount, err := buildrun.EnforceGradleCacheCap(context.Background(), caches.Gradle, 15*1024, del)
	if err != nil {
		t.Fatalf("EnforceGradleCacheCap: %v", err)
	}
	if prunedCount != 2 || prunedBytes < 20*1024 {
		t.Fatalf("pruned = (%d entries, %d bytes), want 2 entries >= 20 KiB", prunedCount, prunedBytes)
	}
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("expected oldest entry to be evicted")
	}
	if _, err := os.Stat(midFile); !os.IsNotExist(err) {
		t.Fatalf("expected middle entry to be evicted")
	}
	if _, err := os.Stat(newFile); err != nil {
		t.Fatalf("expected newest entry to be kept, err=%v", err)
	}
}

// =========================================================================
// 5. `.guildhall/build.yml` extension rules
// =========================================================================

func TestBuildConfigParsingAndMatching(t *testing.T) {
	raw := []byte(`
version: 1
rules:
  - match: "make dist"
    action: "job:package"
    timeout_s: 1800
  - match: "custom-lint --fast"
    action: "light"
  - match: "npm run dev"
    action: "passthrough"
make_targets:
  check: light
  deploy: package
jobs:
  - match: "bazel build //app:*"
    kind: compile
light:
  - "prettier --check"
passthrough:
  - "cargo doc"
tool_overrides:
  gradle:
    args: ["--stacktrace"]
    env:
      CI: "true"
`)
	cfg, err := buildrun.ParseBuildConfig(raw)
	if err != nil {
		t.Fatalf("ParseBuildConfig: %v", err)
	}

	cases := []struct {
		tool        string
		args        []string
		wantAction  buildrun.BuildAction
		wantKind    buildq.Kind
		wantTimeout int32
		wantMatch   bool
	}{
		{"make", []string{"dist"}, buildrun.ActionJob, buildq.KindPackage, 1800, true},
		{"make", []string{"-j", "4", "check"}, buildrun.ActionLight, "", 0, true},
		{"make", []string{"deploy"}, buildrun.ActionJob, buildq.KindPackage, 0, true},
		{"custom-lint", []string{"--fast", "src/"}, buildrun.ActionLight, "", 0, true},
		{"npm", []string{"run", "dev"}, buildrun.ActionPassthrough, "", 0, true},
		{"bazel", []string{"build", "//app:server"}, buildrun.ActionJob, buildq.KindCompile, 0, true},
		{"prettier", []string{"--check", "."}, buildrun.ActionLight, "", 0, true},
		{"cargo", []string{"doc", "--no-deps"}, buildrun.ActionPassthrough, "", 0, true},
		{"go", []string{"version"}, "", "", 0, false},
	}
	for _, tc := range cases {
		act, kind, to, ok := cfg.Match(tc.tool, tc.args)
		if ok != tc.wantMatch || act != tc.wantAction || kind != tc.wantKind || to != tc.wantTimeout {
			t.Errorf("Match(%q, %v) = (%q, %q, %d, %v), want (%q, %q, %d, %v)",
				tc.tool, tc.args, act, kind, to, ok, tc.wantAction, tc.wantKind, tc.wantTimeout, tc.wantMatch)
		}
	}

	ov, ok := cfg.ToolOverrideFor("gradle")
	if !ok || len(ov.Args) != 1 || ov.Args[0] != "--stacktrace" || ov.Env["CI"] != "true" {
		t.Fatalf("unexpected gradle tool override: (%+v, %v)", ov, ok)
	}

	if _, err := buildrun.ParseBuildConfig([]byte("rules:\n  - match: foo\n    action: bogus\n")); err == nil {
		t.Fatalf("expected error on invalid rule action")
	}
}

// =========================================================================
// 6. Auto-collection of JUnit, TRX, and xcresult bundles inside Executor
// =========================================================================

func TestExecutorAutoCollectsJUnitTRXAndXCResult(t *testing.T) {
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "reports-app")
	_ = os.MkdirAll(filepath.Join(workDir, "build", "test-results"), 0o755)
	_ = os.MkdirAll(filepath.Join(workDir, "out.xcresult"), 0o755)

	// Script writes JUnit XML and TRX file during the test job.
	junitPath := filepath.Join(workDir, "build", "test-results", "TEST-Sample.xml")
	trxPath := filepath.Join(workDir, "results.trx")
	script := fmt.Sprintf(`cat > %q <<'EOF'
<testsuite name="AppSuite" tests="1"><testcase classname="AppSuite" name="testJUnitOK" time="0.10"/></testsuite>
EOF
cat > %q <<'EOF'
<TestRun xmlns="http://microsoft.com/schemas/VisualStudio/TeamTest/2010">
  <Results><UnitTestResult testId="1" testName="TrxOK" duration="00:00:00.2000000" outcome="Passed"/></Results>
</TestRun>
EOF
`, junitPath, trxPath)

	execr, err := buildrun.NewExecutor(buildrun.ExecutorConfig{
		WorkRoot: filepath.Join(tmp, "hub"),
		Caps:     limits.For(limits.Standard, limits.DiskNormal),
		XCResultExporter: func(_ context.Context, bundlePath string) ([]byte, error) {
			if !strings.HasSuffix(bundlePath, "out.xcresult") {
				return nil, fmt.Errorf("unexpected bundle: %s", bundlePath)
			}
			return []byte(`{"testNodes":[{"nodeType":"Test Case","name":"testXCResultOK()","result":"Passed","duration":"0.30s"}]}`), nil
		},
	})
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}

	var got *buildrun.TestSummary
	rep := execr.Execute(context.Background(), &buildq.ClaimedJob{
		JobID:    "job_collect_all",
		Kind:     buildq.KindTest,
		Tool:     "/bin/sh",
		Args:     []string{"-c", script},
		WorkDir:  workDir,
		TimeoutS: 30,
	}, buildrun.ExecutionHooks{
		OnTestSummary: func(_ context.Context, s *buildrun.TestSummary) {
			got = s
		},
	})
	if rep.State != buildq.StateSucceeded {
		t.Fatalf("collect job failed: %+v", rep)
	}
	if got == nil || got.Total != 3 || got.Passed != 3 || got.Failed != 0 {
		t.Fatalf("expected 3 collected passed tests across JUnit/TRX/xcresult, got %+v", got)
	}
	if !strings.Contains(rep.Summary, "3 passed, 0 failed, 0 skipped") {
		t.Fatalf("FinishReport.Summary = %q", rep.Summary)
	}
}

func TestScrubLogBytesRedactsSecretsAndPreservesNormalOutput(t *testing.T) {
	normal := []byte("compiling pkg/foo.go\nok example.com/pkg 0.12s\n")
	if got := buildrun.ScrubLogBytes(normal); !bytes.Equal(got, normal) {
		t.Fatalf("normal output modified: %q", string(got))
	}

	secret := []byte("key=-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQE\n-----END RSA PRIVATE KEY-----\n" +
		"gh=ghp_1234567890abcdefghij1234567890\n" +
		"tok=ght1.abcDEF123.xyz789\n" +
		"api=sk-ant-api03-abcdefghijklmnopqrst\n")
	scrubbed := string(buildrun.ScrubLogBytes(secret))
	for _, leaked := range []string{"MIIEowIBAAKCAQE", "ghp_1234567890", "ght1.abcDEF123", "sk-ant-api03"} {
		if strings.Contains(scrubbed, leaked) {
			t.Fatalf("secret %q leaked in scrubbed output:\n%s", leaked, scrubbed)
		}
	}
	for _, marker := range []string{"[REDACTED:PRIVATE_KEY]", "[REDACTED:TOKEN]", "[REDACTED:TURN_TOKEN]", "[REDACTED:API_KEY]"} {
		if !strings.Contains(scrubbed, marker) {
			t.Fatalf("expected redaction marker %q in:\n%s", marker, scrubbed)
		}
	}
}
