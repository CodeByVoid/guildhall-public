package winbuild

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// TRXOutcome is the normalized outcome of one Visual Studio TRX test case.
type TRXOutcome string

const (
	TRXOutcomePassed  TRXOutcome = "passed"
	TRXOutcomeFailed  TRXOutcome = "failed"
	TRXOutcomeSkipped TRXOutcome = "skipped"
)

// TRXTestCase holds one parsed test result from a Visual Studio `.trx` report.
type TRXTestCase struct {
	Suite          string     `json:"suite,omitempty"`
	Name           string     `json:"name"`
	Outcome        TRXOutcome `json:"outcome"`
	DurationMs     int64      `json:"duration_ms,omitempty"`
	FailureSnippet string     `json:"failure_snippet,omitempty"`
}

// TRXSummary aggregates test counts and individual cases parsed from one or more `.trx` files.
type TRXSummary struct {
	Format     string        `json:"format"`
	Total      int           `json:"total"`
	Passed     int           `json:"passed"`
	Failed     int           `json:"failed"`
	Skipped    int           `json:"skipped"`
	DurationMs int64         `json:"duration_ms"`
	Cases      []TRXTestCase `json:"cases,omitempty"`
}

// FormatLine returns a concise one-line human summary (e.g. "trx: 12 passed, 0 failed, 1 skipped (13 total)").
func (s *TRXSummary) FormatLine() string {
	if s == nil {
		return ""
	}
	return fmt.Sprintf("trx: %d passed, %d failed, %d skipped (%d total)", s.Passed, s.Failed, s.Skipped, s.Total)
}

type trxTestRunXML struct {
	XMLName xml.Name `xml:"TestRun"`
	Results struct {
		UnitTestResults []trxUnitTestResultXML `xml:"UnitTestResult"`
	} `xml:"Results"`
	TestDefinitions struct {
		UnitTests []trxUnitTestDefXML `xml:"UnitTest"`
	} `xml:"TestDefinitions"`
}

type trxUnitTestResultXML struct {
	TestID   string `xml:"testId,attr"`
	TestName string `xml:"testName,attr"`
	Duration string `xml:"duration,attr"`
	Outcome  string `xml:"outcome,attr"`
	Output   struct {
		ErrorInfo struct {
			Message    string `xml:"Message"`
			StackTrace string `xml:"StackTrace"`
		} `xml:"ErrorInfo"`
	} `xml:"Output"`
}

type trxUnitTestDefXML struct {
	ID         string `xml:"id,attr"`
	TestMethod struct {
		ClassName string `xml:"className,attr"`
		Name      string `xml:"name,attr"`
	} `xml:"TestMethod"`
}

// ParseTRX parses a Visual Studio Test Results XML (`.trx`) document emitted by `dotnet test`
// or VSTest/MSBuild (pure-Go mirror of buildrun.ParseTRX).
func ParseTRX(data []byte) (*TRXSummary, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("winbuild: empty TRX XML")
	}
	rootName, err := xmlRootElementName(trimmed)
	if err != nil {
		return nil, fmt.Errorf("winbuild: parse TRX root: %w", err)
	}
	if rootName != "TestRun" {
		return nil, fmt.Errorf("winbuild: unexpected TRX root element <%s>", rootName)
	}

	var run trxTestRunXML
	if err := xml.Unmarshal(trimmed, &run); err != nil {
		return nil, fmt.Errorf("winbuild: decode TRX XML: %w", err)
	}

	classByTestID := make(map[string]string, len(run.TestDefinitions.UnitTests))
	for _, def := range run.TestDefinitions.UnitTests {
		cls := strings.TrimSpace(def.TestMethod.ClassName)
		if comma := strings.IndexByte(cls, ','); comma > 0 {
			cls = strings.TrimSpace(cls[:comma])
		}
		if def.ID != "" && cls != "" {
			classByTestID[def.ID] = cls
		}
	}

	sum := &TRXSummary{
		Format: "trx",
		Cases:  make([]TRXTestCase, 0, len(run.Results.UnitTestResults)),
	}
	for _, r := range run.Results.UnitTestResults {
		outcome := mapTRXOutcome(r.Outcome)
		durMs := parseTRXDurationMs(r.Duration)
		tc := TRXTestCase{
			Suite:      classByTestID[r.TestID],
			Name:       strings.TrimSpace(r.TestName),
			Outcome:    outcome,
			DurationMs: durMs,
		}
		if outcome == TRXOutcomeFailed {
			msg := strings.TrimSpace(r.Output.ErrorInfo.Message)
			stack := strings.TrimSpace(r.Output.ErrorInfo.StackTrace)
			tc.FailureSnippet = buildFailureSnippet(msg, stack, 300)
		}
		sum.Cases = append(sum.Cases, tc)
		sum.Total++
		sum.DurationMs += durMs
		switch outcome {
		case TRXOutcomePassed:
			sum.Passed++
		case TRXOutcomeSkipped:
			sum.Skipped++
		default:
			sum.Failed++
		}
	}
	return sum, nil
}

// ParseTRXFilesInDir scans root for `.trx` test report files and merges their summaries.
func ParseTRXFilesInDir(root string) (*TRXSummary, error) {
	var trxFiles []string
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if strings.EqualFold(filepath.Ext(d.Name()), ".trx") {
			trxFiles = append(trxFiles, p)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(trxFiles) == 0 {
		return nil, nil
	}
	sort.Strings(trxFiles)

	merged := &TRXSummary{Format: "trx"}
	for _, f := range trxFiles {
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		part, err := ParseTRX(raw)
		if err != nil {
			continue
		}
		merged.Total += part.Total
		merged.Passed += part.Passed
		merged.Failed += part.Failed
		merged.Skipped += part.Skipped
		merged.DurationMs += part.DurationMs
		merged.Cases = append(merged.Cases, part.Cases...)
	}
	if merged.Total == 0 {
		return nil, nil
	}
	return merged, nil
}

func xmlRootElementName(data []byte) (string, error) {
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

func mapTRXOutcome(raw string) TRXOutcome {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "passed":
		return TRXOutcomePassed
	case "notexecuted", "skipped", "inconclusive", "notrunnable", "pending":
		return TRXOutcomeSkipped
	default:
		return TRXOutcomeFailed
	}
}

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
		if sec, err := strconv.ParseFloat(s, 64); err == nil && sec >= 0 {
			return int64(math.Round(sec * 1000))
		}
		return 0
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

func buildFailureSnippet(msg, stack string, maxLen int) string {
	var firstStack string
	for _, line := range strings.Split(stack, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			firstStack = t
			break
		}
	}
	combined := msg
	if msg != "" && firstStack != "" {
		combined = msg + " | " + firstStack
	} else if combined == "" {
		combined = firstStack
	}
	if len(combined) > maxLen {
		return combined[:maxLen]
	}
	return combined
}
