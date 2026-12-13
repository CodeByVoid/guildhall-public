package buildrun

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// TestOutcome classifies a single test case result (Master Plan 12.3 step 5, C13).
type TestOutcome string

const (
	OutcomePassed  TestOutcome = "passed"
	OutcomeFailed  TestOutcome = "failed"
	OutcomeSkipped TestOutcome = "skipped"
	OutcomeFlaky   TestOutcome = "flaky"
)

// TestCaseResult is the unified structured outcome of a single test case across xcresulttool,
// JUnit XML, Visual Studio TRX, and `go test -json`.
type TestCaseResult struct {
	Suite          string      `json:"suite,omitempty"`
	Name           string      `json:"name"`
	Outcome        TestOutcome `json:"outcome"`
	DurationMs     int64       `json:"duration_ms,omitempty"`
	File           string      `json:"file,omitempty"`
	Line           int         `json:"line,omitempty"`
	FailureSnippet string      `json:"failure_snippet,omitempty"`
	Attempts       int         `json:"attempts,omitempty"`
}

// TestSummary aggregates structured test outcomes produced by any supported parser.
type TestSummary struct {
	Format      string           `json:"format"` // "xcresult" | "junit" | "trx" | "go_test_json" | "mixed"
	Total       int              `json:"total"`
	Passed      int              `json:"passed"`
	Failed      int              `json:"failed"`
	Skipped     int              `json:"skipped"`
	Flaky       int              `json:"flaky"`
	DurationMs  int64            `json:"duration_ms"`
	Cases       []TestCaseResult `json:"cases,omitempty"`
	NewFailures []TestCaseResult `json:"new_failures,omitempty"`
}

// FormatSummary renders a concise single-line summary suitable for build_job.summary.
func (s *TestSummary) FormatSummary() string {
	if s == nil {
		return ""
	}
	parts := []string{
		fmt.Sprintf("%d passed", s.Passed),
		fmt.Sprintf("%d failed", s.Failed),
		fmt.Sprintf("%d skipped", s.Skipped),
	}
	if s.Flaky > 0 {
		parts = append(parts, fmt.Sprintf("%d flaky", s.Flaky))
	}
	dur := fmt.Sprintf("%.2fs", float64(s.DurationMs)/1000.0)
	base := fmt.Sprintf("tests (%s): %s (%s)", s.Format, strings.Join(parts, ", "), dur)
	if s.Failed > 0 {
		for _, c := range s.Cases {
			if c.Outcome == OutcomeFailed {
				loc := c.Name
				if c.Suite != "" {
					loc = c.Suite + "." + c.Name
				}
				if c.File != "" && c.Line > 0 {
					loc += fmt.Sprintf(" (%s:%d)", filepath.Base(c.File), c.Line)
				}
				if c.FailureSnippet != "" {
					return fmt.Sprintf("%s — first failure: %s: %s", base, loc, truncateSnippet(c.FailureSnippet, 160))
				}
				return fmt.Sprintf("%s — first failure: %s", base, loc)
			}
		}
	}
	return base
}

// MarkNewFailures populates NewFailures with failed cases not present in prevFailedKeys
// (keys are `"<suite>::<name>"` or `"<name>"`).
func (s *TestSummary) MarkNewFailures(prevFailedKeys map[string]bool) {
	if s == nil {
		return
	}
	s.NewFailures = nil
	for _, c := range s.Cases {
		if c.Outcome != OutcomeFailed {
			continue
		}
		fullKey := c.Suite + "::" + c.Name
		if !prevFailedKeys[fullKey] && !prevFailedKeys[c.Name] {
			s.NewFailures = append(s.NewFailures, c)
		}
	}
}

// MergeSummaries combines multiple TestSummaries into one unified TestSummary.
func MergeSummaries(summaries ...*TestSummary) *TestSummary {
	var allCases []TestCaseResult
	formats := make(map[string]struct{})
	for _, s := range summaries {
		if s == nil || len(s.Cases) == 0 {
			continue
		}
		if s.Format != "" {
			formats[s.Format] = struct{}{}
		}
		allCases = append(allCases, s.Cases...)
	}
	if len(allCases) == 0 {
		return nil
	}
	format := "mixed"
	if len(formats) == 1 {
		for f := range formats {
			format = f
		}
	}
	return buildSummary(format, allCases)
}

func buildSummary(format string, rawCases []TestCaseResult) *TestSummary {
	// Collapse repeated attempts of the same (suite, name): failed then passed => flaky (MP 12.3).
	type agg struct {
		idx      int
		hadFail  bool
		hadPass  bool
		res      TestCaseResult
		totalDur int64
		attempts int
	}
	byKey := make(map[string]*agg, len(rawCases))
	ordered := make([]*agg, 0, len(rawCases))

	for _, c := range rawCases {
		key := c.Suite + "\x00" + c.Name
		cur, exists := byKey[key]
		if !exists {
			c.Attempts = max(1, c.Attempts)
			a := &agg{
				idx:      len(ordered),
				hadFail:  c.Outcome == OutcomeFailed,
				hadPass:  c.Outcome == OutcomePassed,
				res:      c,
				totalDur: c.DurationMs,
				attempts: c.Attempts,
			}
			byKey[key] = a
			ordered = append(ordered, a)
			continue
		}
		cur.attempts += max(1, c.Attempts)
		cur.totalDur += c.DurationMs
		if c.Outcome == OutcomeFailed {
			cur.hadFail = true
			// Retain failure metadata if latest attempt failed.
			cur.res.File = firstNonEmpty(c.File, cur.res.File)
			if c.Line > 0 {
				cur.res.Line = c.Line
			}
			cur.res.FailureSnippet = firstNonEmpty(c.FailureSnippet, cur.res.FailureSnippet)
		}
		if c.Outcome == OutcomePassed {
			cur.hadPass = true
		}
		cur.res.Outcome = c.Outcome
		cur.res.DurationMs = cur.totalDur
		cur.res.Attempts = cur.attempts
	}

	summary := &TestSummary{
		Format: format,
		Cases:  make([]TestCaseResult, 0, len(ordered)),
	}
	for _, a := range ordered {
		c := a.res
		if a.hadFail && a.hadPass && c.Outcome == OutcomePassed {
			c.Outcome = OutcomeFlaky
		}
		summary.Cases = append(summary.Cases, c)
		summary.Total++
		summary.DurationMs += c.DurationMs
		switch c.Outcome {
		case OutcomePassed:
			summary.Passed++
		case OutcomeFailed:
			summary.Failed++
		case OutcomeSkipped:
			summary.Skipped++
		case OutcomeFlaky:
			summary.Flaky++
		}
	}
	return summary
}

// =========================================================================
// 1. xcresulttool JSON parser (modern Xcode 16+/26+ testNodes + classic _value)
// =========================================================================

// ParseXCResultJSON parses JSON exported by `xcrun xcresulttool get test-results tests --format json`
// (Xcode 16+/26+ `testNodes` schema) or classic `xcrun xcresulttool get --format json`
// (`summaries._values[].testableSummaries._values[]` schema).
func ParseXCResultJSON(data []byte) (*TestSummary, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("buildrun: empty xcresult JSON")
	}

	var probe map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return nil, fmt.Errorf("buildrun: parse xcresult JSON: %w", err)
	}

	if _, ok := probe["testNodes"]; ok {
		return parseXCResultTestNodes(trimmed)
	}
	if _, ok := probe["summaries"]; ok {
		return parseXCResultClassic(trimmed)
	}
	return nil, errors.New("buildrun: unrecognized xcresult JSON schema (missing testNodes or summaries)")
}

type xcTestNodesDoc struct {
	TestNodes []xcTestNode `json:"testNodes"`
}

type xcTestNode struct {
	NodeType          string       `json:"nodeType"`
	Name              string       `json:"name"`
	Result            string       `json:"result"`
	Duration          string       `json:"duration"`
	DurationInSeconds *float64     `json:"durationInSeconds"`
	Details           string       `json:"details"`
	Children          []xcTestNode `json:"children"`
}

func parseXCResultTestNodes(data []byte) (*TestSummary, error) {
	var doc xcTestNodesDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("buildrun: decode xcresult testNodes: %w", err)
	}
	var cases []TestCaseResult
	var walk func(nodes []xcTestNode, suitePath []string)
	walk = func(nodes []xcTestNode, suitePath []string) {
		for _, n := range nodes {
			nt := strings.ToLower(strings.TrimSpace(n.NodeType))
			switch nt {
			case "test case":
				res := TestCaseResult{
					Suite:      strings.Join(suitePath, "."),
					Name:       strings.TrimSpace(n.Name),
					Outcome:    mapXCResultOutcome(n.Result),
					DurationMs: parseXCDurationMs(n.Duration, n.DurationInSeconds),
				}
				if res.Outcome == OutcomeFailed {
					file, line, snippet := extractXCNodeFailure(n)
					res.File = file
					res.Line = line
					res.FailureSnippet = snippet
				}
				cases = append(cases, res)
			case "test suite", "unit test bundle", "ui test bundle":
				nextSuite := suitePath
				if name := strings.TrimSpace(n.Name); name != "" {
					nextSuite = append(append([]string(nil), suitePath...), name)
				}
				walk(n.Children, nextSuite)
			default:
				walk(n.Children, suitePath)
			}
		}
	}
	walk(doc.TestNodes, nil)
	return buildSummary("xcresult", cases), nil
}

func extractXCNodeFailure(n xcTestNode) (file string, line int, snippet string) {
	var msgs []string
	var scan func(children []xcTestNode)
	scan = func(children []xcTestNode) {
		for _, ch := range children {
			nt := strings.ToLower(strings.TrimSpace(ch.NodeType))
			if strings.Contains(nt, "failure") || strings.Contains(nt, "error") {
				text := strings.TrimSpace(firstNonEmpty(ch.Details, ch.Name))
				if text != "" {
					msgs = append(msgs, text)
				}
			}
			scan(ch.Children)
		}
	}
	scan(n.Children)
	if len(msgs) == 0 && strings.TrimSpace(n.Details) != "" {
		msgs = append(msgs, strings.TrimSpace(n.Details))
	}
	joined := strings.Join(msgs, "; ")
	file, line = extractFileLine(joined)
	return file, line, truncateSnippet(joined, 300)
}

type xcClassicDoc struct {
	Summaries struct {
		Values []struct {
			TestableSummaries struct {
				Values []struct {
					TargetName xcVal `json:"targetName"`
					Tests      struct {
						Values []xcClassicTest `json:"_values"`
					} `json:"tests"`
				} `json:"_values"`
			} `json:"testableSummaries"`
		} `json:"_values"`
	} `json:"summaries"`
}

type xcVal struct {
	Value string `json:"_value"`
}

type xcClassicTest struct {
	Name       xcVal `json:"name"`
	Identifier xcVal `json:"identifier"`
	TestStatus xcVal `json:"testStatus"`
	Duration   xcVal `json:"duration"`
	Subtests   struct {
		Values []xcClassicTest `json:"_values"`
	} `json:"subtests"`
	FailureSummaries struct {
		Values []struct {
			FileName   xcVal `json:"fileName"`
			LineNumber xcVal `json:"lineNumber"`
			Message    xcVal `json:"message"`
		} `json:"_values"`
	} `json:"failureSummaries"`
}

func parseXCResultClassic(data []byte) (*TestSummary, error) {
	var doc xcClassicDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("buildrun: decode classic xcresult JSON: %w", err)
	}
	var cases []TestCaseResult
	var walk func(tests []xcClassicTest, suitePath []string)
	walk = func(tests []xcClassicTest, suitePath []string) {
		for _, t := range tests {
			if len(t.Subtests.Values) > 0 {
				next := suitePath
				if name := strings.TrimSpace(t.Name.Value); name != "" {
					next = append(append([]string(nil), suitePath...), name)
				}
				walk(t.Subtests.Values, next)
				continue
			}
			if strings.TrimSpace(t.TestStatus.Value) == "" {
				continue
			}
			res := TestCaseResult{
				Suite:      strings.Join(suitePath, "."),
				Name:       strings.TrimSpace(firstNonEmpty(t.Name.Value, t.Identifier.Value)),
				Outcome:    mapXCResultOutcome(t.TestStatus.Value),
				DurationMs: parseSecondsStringMs(t.Duration.Value),
			}
			if len(t.FailureSummaries.Values) > 0 {
				f := t.FailureSummaries.Values[0]
				res.File = strings.TrimSpace(f.FileName.Value)
				res.Line, _ = strconv.Atoi(strings.TrimSpace(f.LineNumber.Value))
				res.FailureSnippet = truncateSnippet(strings.TrimSpace(f.Message.Value), 300)
			}
			cases = append(cases, res)
		}
	}
	for _, s := range doc.Summaries.Values {
		for _, ts := range s.TestableSummaries.Values {
			var root []string
			if tgt := strings.TrimSpace(ts.TargetName.Value); tgt != "" {
				root = []string{tgt}
			}
			walk(ts.Tests.Values, root)
		}
	}
	return buildSummary("xcresult", cases), nil
}

func mapXCResultOutcome(raw string) TestOutcome {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "passed", "success", "expected failure":
		return OutcomePassed
	case "skipped":
		return OutcomeSkipped
	default:
		return OutcomeFailed
	}
}

func parseXCDurationMs(raw string, secPtr *float64) int64 {
	if secPtr != nil {
		return int64(math.Round(*secPtr * 1000))
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if strings.HasSuffix(s, "ms") {
		if v, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(s, "ms")), 64); err == nil {
			return int64(math.Round(v))
		}
	}
	// Handle formats like "1m 2.5s" or "0.42s" or "12s".
	if strings.Contains(s, "m") || strings.Contains(s, "s") {
		compact := strings.ReplaceAll(s, " ", "")
		if d, err := time.ParseDuration(compact); err == nil {
			return d.Milliseconds()
		}
	}
	return parseSecondsStringMs(s)
}

// =========================================================================
// 2. JUnit XML parser (<testsuites> or standalone <testsuite>)
// =========================================================================

type junitTestSuites struct {
	XMLName xml.Name         `xml:"testsuites"`
	Suites  []junitTestSuite `xml:"testsuite"`
}

type junitTestSuite struct {
	XMLName xml.Name         `xml:"testsuite"`
	Name    string           `xml:"name,attr"`
	Suites  []junitTestSuite `xml:"testsuite"`
	Cases   []junitTestCase  `xml:"testcase"`
}

type junitTestCase struct {
	ClassName string         `xml:"classname,attr"`
	Name      string         `xml:"name,attr"`
	Time      string         `xml:"time,attr"`
	File      string         `xml:"file,attr"`
	Line      string         `xml:"line,attr"`
	Failures  []junitMessage `xml:"failure"`
	Errors    []junitMessage `xml:"error"`
	Skipped   []junitSkipped `xml:"skipped"`
}

type junitMessage struct {
	Message string `xml:"message,attr"`
	Type    string `xml:"type,attr"`
	Body    string `xml:",chardata"`
}

type junitSkipped struct {
	Message string `xml:"message,attr"`
	Body    string `xml:",chardata"`
}

// ParseJUnitXML parses JUnit XML produced by Gradle, pytest, Jest, Surefire, or Swift/Xcode bridges.
func ParseJUnitXML(data []byte) (*TestSummary, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("buildrun: empty JUnit XML")
	}

	rootName, err := xmlRootLocalName(trimmed)
	if err != nil {
		return nil, fmt.Errorf("buildrun: parse JUnit XML root: %w", err)
	}

	var suites []junitTestSuite
	switch rootName {
	case "testsuites":
		var doc junitTestSuites
		if err := xml.Unmarshal(trimmed, &doc); err != nil {
			return nil, fmt.Errorf("buildrun: decode JUnit testsuites: %w", err)
		}
		suites = doc.Suites
	case "testsuite":
		var suite junitTestSuite
		if err := xml.Unmarshal(trimmed, &suite); err != nil {
			return nil, fmt.Errorf("buildrun: decode JUnit testsuite: %w", err)
		}
		suites = []junitTestSuite{suite}
	default:
		return nil, fmt.Errorf("buildrun: unexpected JUnit root element <%s>", rootName)
	}

	var cases []TestCaseResult
	var walk func(list []junitTestSuite)
	walk = func(list []junitTestSuite) {
		for _, suite := range list {
			for _, tc := range suite.Cases {
				suiteName := strings.TrimSpace(firstNonEmpty(tc.ClassName, suite.Name))
				res := TestCaseResult{
					Suite:      suiteName,
					Name:       strings.TrimSpace(tc.Name),
					Outcome:    OutcomePassed,
					DurationMs: parseSecondsStringMs(tc.Time),
					File:       strings.TrimSpace(tc.File),
				}
				if tc.Line != "" {
					res.Line, _ = strconv.Atoi(strings.TrimSpace(tc.Line))
				}

				switch {
				case len(tc.Failures) > 0:
					res.Outcome = OutcomeFailed
					res.FailureSnippet = formatJUnitFailure(tc.Failures[0])
					if res.File == "" || res.Line == 0 {
						f, l := extractFileLine(tc.Failures[0].Message + "\n" + tc.Failures[0].Body)
						if res.File == "" {
							res.File = f
						}
						if res.Line == 0 {
							res.Line = l
						}
					}
				case len(tc.Errors) > 0:
					res.Outcome = OutcomeFailed
					res.FailureSnippet = formatJUnitFailure(tc.Errors[0])
					if res.File == "" || res.Line == 0 {
						f, l := extractFileLine(tc.Errors[0].Message + "\n" + tc.Errors[0].Body)
						if res.File == "" {
							res.File = f
						}
						if res.Line == 0 {
							res.Line = l
						}
					}
				case len(tc.Skipped) > 0:
					res.Outcome = OutcomeSkipped
				}
				cases = append(cases, res)
			}
			if len(suite.Suites) > 0 {
				walk(suite.Suites)
			}
		}
	}
	walk(suites)
	return buildSummary("junit", cases), nil
}

func formatJUnitFailure(m junitMessage) string {
	msg := strings.TrimSpace(m.Message)
	body := firstNonEmptyLine(m.Body)
	if msg != "" && body != "" && !strings.Contains(body, msg) {
		return truncateSnippet(msg+" | "+body, 300)
	}
	return truncateSnippet(firstNonEmpty(msg, body, m.Type), 300)
}

// =========================================================================
// 3. Visual Studio .trx XML parser (`dotnet test --logger trx`)
// =========================================================================

type trxTestRun struct {
	XMLName         xml.Name `xml:"TestRun"`
	Results         trxResults
	TestDefinitions trxDefinitions
}

type trxResults struct {
	UnitTestResults []trxUnitTestResult `xml:"UnitTestResult"`
}

type trxUnitTestResult struct {
	TestID   string    `xml:"testId,attr"`
	TestName string    `xml:"testName,attr"`
	Outcome  string    `xml:"outcome,attr"`
	Duration string    `xml:"duration,attr"`
	Output   trxOutput `xml:"Output"`
}

type trxOutput struct {
	ErrorInfo trxErrorInfo `xml:"ErrorInfo"`
}

type trxErrorInfo struct {
	Message    string `xml:"Message"`
	StackTrace string `xml:"StackTrace"`
}

type trxDefinitions struct {
	UnitTests []trxUnitTestDef `xml:"UnitTest"`
}

type trxUnitTestDef struct {
	ID         string        `xml:"id,attr"`
	Name       string        `xml:"name,attr"`
	TestMethod trxTestMethod `xml:"TestMethod"`
}

type trxTestMethod struct {
	ClassName string `xml:"className,attr"`
	Name      string `xml:"name,attr"`
}

// ParseTRX parses a Visual Studio Test Results XML (`.trx`) document emitted by `dotnet test`
// or VSTest/MSBuild.
func ParseTRX(data []byte) (*TestSummary, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("buildrun: empty TRX XML")
	}
	rootName, err := xmlRootLocalName(trimmed)
	if err != nil {
		return nil, fmt.Errorf("buildrun: parse TRX root: %w", err)
	}
	if rootName != "TestRun" {
		return nil, fmt.Errorf("buildrun: unexpected TRX root element <%s>", rootName)
	}

	var run trxTestRun
	if err := xml.Unmarshal(trimmed, &run); err != nil {
		return nil, fmt.Errorf("buildrun: decode TRX XML: %w", err)
	}

	classByTestID := make(map[string]string, len(run.TestDefinitions.UnitTests))
	for _, def := range run.TestDefinitions.UnitTests {
		cls := strings.TrimSpace(def.TestMethod.ClassName)
		// Strip assembly-qualified suffix if present ("Namespace.Class, Assembly, Version=...").
		if comma := strings.IndexByte(cls, ','); comma > 0 {
			cls = strings.TrimSpace(cls[:comma])
		}
		if def.ID != "" && cls != "" {
			classByTestID[def.ID] = cls
		}
	}

	cases := make([]TestCaseResult, 0, len(run.Results.UnitTestResults))
	for _, r := range run.Results.UnitTestResults {
		res := TestCaseResult{
			Suite:      classByTestID[r.TestID],
			Name:       strings.TrimSpace(r.TestName),
			Outcome:    mapTRXOutcome(r.Outcome),
			DurationMs: parseTRXDurationMs(r.Duration),
		}
		if res.Outcome == OutcomeFailed {
			msg := strings.TrimSpace(r.Output.ErrorInfo.Message)
			stack := strings.TrimSpace(r.Output.ErrorInfo.StackTrace)
			res.File, res.Line = extractFileLine(stack + "\n" + msg)
			if msg != "" && stack != "" {
				res.FailureSnippet = truncateSnippet(msg+" | "+firstNonEmptyLine(stack), 300)
			} else {
				res.FailureSnippet = truncateSnippet(firstNonEmpty(msg, firstNonEmptyLine(stack)), 300)
			}
		}
		cases = append(cases, res)
	}
	return buildSummary("trx", cases), nil
}

func mapTRXOutcome(raw string) TestOutcome {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "passed":
		return OutcomePassed
	case "notexecuted", "skipped", "inconclusive", "notrunnable", "pending":
		return OutcomeSkipped
	default:
		return OutcomeFailed
	}
}

// parseTRXDurationMs parses `HH:MM:SS.fffffff` (or `D.HH:MM:SS.fffffff`) into milliseconds.
func parseTRXDurationMs(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	var days int64
	if dot := strings.IndexByte(s, '.'); dot > 0 {
		if colon := strings.IndexByte(s, ':'); colon > dot {
			if d, err := strconv.ParseInt(s[:dot], 10, 64); err == nil {
				days = d
				s = s[dot+1:]
			}
		}
	}
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return parseSecondsStringMs(s)
	}
	h, err1 := strconv.ParseInt(parts[0], 10, 64)
	m, err2 := strconv.ParseInt(parts[1], 10, 64)
	sec, err3 := strconv.ParseFloat(parts[2], 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0
	}
	totalSec := float64(days*86400+h*3600+m*60) + sec
	return int64(math.Round(totalSec * 1000))
}

// =========================================================================
// 4. `go test -json` NDJSON parser
// =========================================================================

type goTestEvent struct {
	Time    string  `json:"Time"`
	Action  string  `json:"Action"`
	Package string  `json:"Package"`
	Test    string  `json:"Test"`
	Elapsed float64 `json:"Elapsed"`
	Output  string  `json:"Output"`
}

// ParseGoTestJSON parses NDJSON emitted by `go test -json`.
func ParseGoTestJSON(data []byte) (*TestSummary, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("buildrun: empty go test -json output")
	}

	type key struct {
		pkg  string
		test string
	}
	outputs := make(map[key][]string)
	pkgOutputs := make(map[string][]string)
	pkgHadFailedTest := make(map[string]bool)

	var cases []TestCaseResult
	validEvents := 0

	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var ev goTestEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		if ev.Action == "" {
			continue
		}
		validEvents++

		switch ev.Action {
		case "output", "build-output":
			if ev.Test != "" {
				k := key{pkg: ev.Package, test: ev.Test}
				outputs[k] = append(outputs[k], ev.Output)
			} else if ev.Package != "" {
				pkgOutputs[ev.Package] = append(pkgOutputs[ev.Package], ev.Output)
			}
		case "pass", "fail", "skip":
			if ev.Test == "" {
				// Package-level event: emit synthetic failure only when package failed without any test failure
				// (e.g. build error or TestMain panic).
				if ev.Action == "fail" && !pkgHadFailedTest[ev.Package] {
					rawOut := strings.Join(pkgOutputs[ev.Package], "")
					f, l := extractFileLine(rawOut)
					cases = append(cases, TestCaseResult{
						Suite:          ev.Package,
						Name:           "(package)",
						Outcome:        OutcomeFailed,
						DurationMs:     int64(math.Round(ev.Elapsed * 1000)),
						File:           f,
						Line:           l,
						FailureSnippet: extractGoFailureSnippet(pkgOutputs[ev.Package]),
					})
				}
				continue
			}
			k := key{pkg: ev.Package, test: ev.Test}
			outLines := outputs[k]
			delete(outputs, k)

			var outcome TestOutcome
			switch ev.Action {
			case "pass":
				outcome = OutcomePassed
			case "skip":
				outcome = OutcomeSkipped
			case "fail":
				outcome = OutcomeFailed
				pkgHadFailedTest[ev.Package] = true
			}
			res := TestCaseResult{
				Suite:      ev.Package,
				Name:       ev.Test,
				Outcome:    outcome,
				DurationMs: int64(math.Round(ev.Elapsed * 1000)),
			}
			if outcome == OutcomeFailed {
				rawOut := strings.Join(outLines, "")
				res.File, res.Line = extractFileLine(rawOut)
				res.FailureSnippet = extractGoFailureSnippet(outLines)
			}
			cases = append(cases, res)
		case "build-fail":
			rawOut := strings.Join(pkgOutputs[ev.Package], "")
			f, l := extractFileLine(rawOut)
			pkgHadFailedTest[ev.Package] = true
			cases = append(cases, TestCaseResult{
				Suite:          ev.Package,
				Name:           "(build)",
				Outcome:        OutcomeFailed,
				File:           f,
				Line:           l,
				FailureSnippet: extractGoFailureSnippet(pkgOutputs[ev.Package]),
			})
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("buildrun: scan go test -json: %w", err)
	}
	if validEvents == 0 {
		return nil, errors.New("buildrun: no valid go test -json events found")
	}
	return buildSummary("go_test_json", cases), nil
}

func extractGoFailureSnippet(lines []string) string {
	var useful []string
	for _, raw := range lines {
		s := strings.TrimSpace(raw)
		if s == "" ||
			strings.HasPrefix(s, "=== RUN") ||
			strings.HasPrefix(s, "=== PAUSE") ||
			strings.HasPrefix(s, "=== CONT") ||
			strings.HasPrefix(s, "--- FAIL:") ||
			strings.HasPrefix(s, "--- PASS:") ||
			strings.HasPrefix(s, "--- SKIP:") ||
			strings.HasPrefix(s, "FAIL\t") {
			continue
		}
		useful = append(useful, s)
		if len(useful) >= 3 {
			break
		}
	}
	return truncateSnippet(strings.Join(useful, " | "), 300)
}

// =========================================================================
// Auto-collector invoked by Executor after test/build commands finish
// =========================================================================

// XCResultExporter converts an `.xcresult` bundle path to xcresulttool JSON bytes.
type XCResultExporter func(ctx context.Context, bundlePath string) ([]byte, error)

// DefaultXCResultExporter runs `xcrun xcresulttool get test-results tests --path <bundle> --format json`.
func DefaultXCResultExporter(ctx context.Context, bundlePath string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "xcrun", "xcresulttool", "get", "test-results", "tests", "--path", bundlePath, "--format", "json")
	return cmd.Output()
}

// CollectTestResults inspects stdout (for `go test -json`), declared report specs from
// `.guildhall/build.yml`, and well-known output files inside workspaceDir created or updated
// after since, returning a unified *TestSummary (or nil if no structured results were produced).
func CollectTestResults(
	ctx context.Context,
	workspaceDir string,
	tool string,
	args []string,
	stdout []byte,
	declared []TestReportSpec,
	since time.Time,
	exporter XCResultExporter,
) *TestSummary {
	var collected []*TestSummary

	// 1. `go test -json` from stdout.
	if normalizeToolKey(tool) == "go" && hasArg(args, "test") && hasArg(args, "-json") && len(stdout) > 0 {
		if sum, err := ParseGoTestJSON(stdout); err == nil && sum.Total > 0 {
			collected = append(collected, sum)
		}
	}

	if exporter == nil {
		exporter = DefaultXCResultExporter
	}

	seenPaths := make(map[string]bool)
	parseFile := func(path, hintFormat string) {
		clean := filepath.Clean(path)
		if seenPaths[clean] {
			return
		}
		seenPaths[clean] = true

		info, err := os.Stat(clean)
		if err != nil {
			return
		}
		if !since.IsZero() && info.ModTime().Before(since.Add(-2*time.Second)) {
			return
		}

		fmtHint := strings.ToLower(strings.TrimSpace(hintFormat))
		if fmtHint == "" {
			fmtHint = inferReportFormat(clean)
		}

		switch fmtHint {
		case "xcresult":
			if info.IsDir() {
				if raw, err := exporter(ctx, clean); err == nil {
					if sum, perr := ParseXCResultJSON(raw); perr == nil && sum.Total > 0 {
						collected = append(collected, sum)
					}
				}
			} else if raw, err := os.ReadFile(clean); err == nil {
				if sum, perr := ParseXCResultJSON(raw); perr == nil && sum.Total > 0 {
					collected = append(collected, sum)
				}
			}
		case "junit":
			if !info.IsDir() {
				if raw, err := os.ReadFile(clean); err == nil {
					if sum, perr := ParseJUnitXML(raw); perr == nil && sum.Total > 0 {
						collected = append(collected, sum)
					}
				}
			}
		case "trx":
			if !info.IsDir() {
				if raw, err := os.ReadFile(clean); err == nil {
					if sum, perr := ParseTRX(raw); perr == nil && sum.Total > 0 {
						collected = append(collected, sum)
					}
				}
			}
		case "go_test_json":
			if !info.IsDir() {
				if raw, err := os.ReadFile(clean); err == nil {
					if sum, perr := ParseGoTestJSON(raw); perr == nil && sum.Total > 0 {
						collected = append(collected, sum)
					}
				}
			}
		}
	}

	// 2. Declared report paths/globs from `.guildhall/build.yml`.
	for _, spec := range declared {
		pattern := strings.TrimSpace(spec.Path)
		if pattern == "" {
			continue
		}
		if !filepath.IsAbs(pattern) && workspaceDir != "" {
			pattern = filepath.Join(workspaceDir, filepath.FromSlash(pattern))
		}
		for _, match := range matchReportPaths(workspaceDir, pattern) {
			parseFile(match, spec.Format)
		}
	}

	// 3. Explicit `-resultBundlePath <path>` passed to `xcodebuild`.
	if normalizeToolKey(tool) == "xcodebuild" {
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "-resultBundlePath" {
				p := args[i+1]
				if !filepath.IsAbs(p) && workspaceDir != "" {
					p = filepath.Join(workspaceDir, p)
				}
				parseFile(p, "xcresult")
			}
		}
	}

	// 4. Auto-discover common result files in workspaceDir (bounded walk skipping .git/node_modules).
	if workspaceDir != "" && len(collected) == 0 {
		discovered := discoverReportFiles(workspaceDir, since)
		sort.Strings(discovered)
		for _, p := range discovered {
			parseFile(p, "")
		}
	}

	return MergeSummaries(collected...)
}

func inferReportFormat(path string) string {
	low := strings.ToLower(path)
	switch {
	case strings.HasSuffix(low, ".trx"):
		return "trx"
	case strings.HasSuffix(low, ".xcresult"), strings.HasSuffix(low, ".xcresult.json"):
		return "xcresult"
	case strings.HasSuffix(low, ".xml"):
		return "junit"
	case strings.HasSuffix(low, ".jsonl"), strings.HasSuffix(low, ".ndjson"):
		return "go_test_json"
	default:
		return ""
	}
}

func matchReportPaths(workspaceDir, pattern string) []string {
	if !strings.Contains(pattern, "**") {
		matches, _ := filepath.Glob(pattern)
		return matches
	}
	// Simple recursive glob fallback for `**` patterns inside workspaceDir.
	if workspaceDir == "" {
		return nil
	}
	basePat := filepath.Base(pattern)
	var out []string
	_ = filepath.WalkDir(workspaceDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && shouldSkipDiscoverDir(d.Name()) {
			return filepath.SkipDir
		}
		if ok, _ := filepath.Match(basePat, d.Name()); ok {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func discoverReportFiles(workspaceDir string, since time.Time) []string {
	var out []string
	const maxFiles = 64
	_ = filepath.WalkDir(workspaceDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || len(out) >= maxFiles {
			return nil
		}
		name := d.Name()
		low := strings.ToLower(name)
		if d.IsDir() {
			if strings.HasSuffix(low, ".xcresult") {
				if info, serr := d.Info(); serr == nil && (since.IsZero() || !info.ModTime().Before(since.Add(-2*time.Second))) {
					out = append(out, p)
				}
				return filepath.SkipDir
			}
			if shouldSkipDiscoverDir(name) {
				return filepath.SkipDir
			}
			return nil
		}
		if info, serr := d.Info(); serr != nil || (!since.IsZero() && info.ModTime().Before(since.Add(-2*time.Second))) {
			return nil
		}
		switch {
		case strings.HasSuffix(low, ".trx"),
			strings.HasSuffix(low, ".xcresult.json"),
			(strings.HasPrefix(name, "TEST-") && strings.HasSuffix(low, ".xml")),
			(strings.Contains(low, "junit") && strings.HasSuffix(low, ".xml")):
			out = append(out, p)
		}
		return nil
	})
	return out
}

func shouldSkipDiscoverDir(name string) bool {
	switch name {
	case ".git", "node_modules", ".gradle", "DerivedData", "vendor", ".build":
		return true
	default:
		return false
	}
}

func hasArg(args []string, needle string) bool {
	for _, a := range args {
		if a == needle {
			return true
		}
	}
	return false
}

// =========================================================================
// Shared parser helpers
// =========================================================================

func xmlRootLocalName(data []byte) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return "", errors.New("no root element")
			}
			return "", err
		}
		if se, ok := tok.(xml.StartElement); ok {
			return se.Name.Local, nil
		}
	}
}

func parseSecondsStringMs(raw string) int64 {
	s := strings.TrimSpace(strings.ReplaceAll(raw, ",", ""))
	if s == "" {
		return 0
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return int64(math.Round(v * 1000))
}

var (
	reColonFileLine  = regexp.MustCompile(`([A-Za-z0-9_./\\-]+\.(?:go|swift|kt|kts|java|cs|py|ts|tsx|js|jsx|rs|c|cc|cpp|m|mm|h)):(\d+)`)
	reDotnetFileLine = regexp.MustCompile(`in\s+([^\r\n]+?\.(?:cs|fs|vb)):line\s+(\d+)`)
	rePythonFileLine = regexp.MustCompile(`File "([^"]+)", line (\d+)`)
)

func extractFileLine(text string) (string, int) {
	if text == "" {
		return "", 0
	}
	if m := reDotnetFileLine.FindStringSubmatch(text); len(m) == 3 {
		ln, _ := strconv.Atoi(m[2])
		return strings.TrimSpace(m[1]), ln
	}
	if m := rePythonFileLine.FindStringSubmatch(text); len(m) == 3 {
		ln, _ := strconv.Atoi(m[2])
		return strings.TrimSpace(m[1]), ln
	}
	if m := reColonFileLine.FindStringSubmatch(text); len(m) == 3 {
		ln, _ := strconv.Atoi(m[2])
		return strings.TrimSpace(m[1]), ln
	}
	return "", 0
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}

func truncateSnippet(s string, maxLen int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", " "), "\n", " "))
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}
