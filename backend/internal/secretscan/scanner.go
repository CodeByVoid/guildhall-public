package secretscan

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// WireErrorReason is the canonical contracts/errors.md reason for secret findings.
const WireErrorReason = "secret_detected"

// PRCheckContext is the required GitHub commit status context name (Master Plan 23.9).
const PRCheckContext = "guildhall/secret-scan"

// AuditEventKind is the C11 audit event recorded when a commit/push is blocked (Master Plan 23.9).
const AuditEventKind = "git.secret_blocked"

// ErrSecretDetected is returned when a commit, diff, or push contains one or more secret findings.
var ErrSecretDetected = errors.New(WireErrorReason)

// EngineMode selects how Scanner evaluates input.
type EngineMode string

const (
	// EngineBuiltin uses only the pure-Go gitleaks-compatible rule engine.
	EngineBuiltin EngineMode = "builtin"
	// EngineBinary uses the external gitleaks CLI exclusively.
	EngineBinary EngineMode = "binary"
	// EngineAuto uses the external gitleaks CLI when available on PATH, falling back to builtin.
	EngineAuto EngineMode = "auto"
)

// Finding describes a single secret match with the matched value masked.
// Raw secret material is never stored in Finding.
type Finding struct {
	RuleID      string  `json:"rule_id"`
	Description string  `json:"description,omitempty"`
	File        string  `json:"file"`
	Line        int     `json:"line"`
	MaskedValue string  `json:"masked_value"`
	Entropy     float64 `json:"entropy,omitempty"`
	Engine      string  `json:"engine"`
}

// RejectionError wraps ErrSecretDetected with actionable finding metadata (never raw secrets).
type RejectionError struct {
	Findings []Finding
}

func (e *RejectionError) Error() string {
	if len(e.Findings) == 0 {
		return WireErrorReason + ": commit blocked due to detected secret"
	}
	f := e.Findings[0]
	if len(e.Findings) == 1 {
		return fmt.Sprintf("%s: Commit blocked: possible secret in %s:%d (rule: %s, match: %s)",
			WireErrorReason, f.File, f.Line, f.RuleID, f.MaskedValue)
	}
	return fmt.Sprintf("%s: Commit blocked: %d possible secrets detected (first: %s:%d rule=%s match=%s)",
		WireErrorReason, len(e.Findings), f.File, f.Line, f.RuleID, f.MaskedValue)
}

func (e *RejectionError) Unwrap() error { return ErrSecretDetected }

// Reason returns the canonical lower_snake wire reason (R1).
func (e *RejectionError) Reason() string { return WireErrorReason }

// CheckResult is the publishable status for the required PR check `guildhall/secret-scan`.
type CheckResult struct {
	Context     string    `json:"context"`
	State       string    `json:"state"` // "success" or "failure"
	Description string    `json:"description"`
	Findings    []Finding `json:"findings,omitempty"`
}

// AuditRecord is a secret-free payload suitable for C11 audit (`git.secret_blocked`).
type AuditRecord struct {
	Event      string    `json:"event"`
	Repository string    `json:"repository,omitempty"`
	Ref        string    `json:"ref,omitempty"`
	CommitSHA  string    `json:"commit_sha,omitempty"`
	Count      int       `json:"count"`
	RuleIDs    []string  `json:"rule_ids"`
	Findings   []Finding `json:"findings"`
}

// CommandRunner abstracts subprocess invocation for git and gitleaks so tests stay hermetic.
type CommandRunner interface {
	Run(ctx context.Context, dir string, stdin []byte, name string, args ...string) (stdout, stderr []byte, exitCode int, err error)
	LookPath(file string) (string, error)
}

type execCommandRunner struct{}

func (execCommandRunner) LookPath(file string) (string, error) { return exec.LookPath(file) }

func (execCommandRunner) Run(ctx context.Context, dir string, stdin []byte, name string, args ...string) ([]byte, []byte, int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return outBuf.Bytes(), errBuf.Bytes(), exitErr.ExitCode(), nil
		}
		return outBuf.Bytes(), errBuf.Bytes(), -1, err
	}
	return outBuf.Bytes(), errBuf.Bytes(), 0, nil
}

// Options configures a Scanner instance.
type Options struct {
	Config       *Config
	ConfigPath   string // optional .gitleaks.toml path for both built-in parser and binary adapter
	Mode         EngineMode
	GitleaksBin  string // defaults to "gitleaks"
	Runner       CommandRunner
	SkipDirNames []string
}

// Scanner scans diffs, text, staged worktree changes, commit ranges, and directories for secrets.
type Scanner struct {
	cfg         *Config
	configPath  string
	mode        EngineMode
	gitleaksBin string
	runner      CommandRunner
	skipDirs    map[string]bool
}

// NewScanner constructs a Scanner. If Config is nil and ConfigPath is provided,
// ConfigPath is parsed as a .gitleaks.toml file; otherwise DefaultConfig() is used.
func NewScanner(opts Options) (*Scanner, error) {
	cfg := opts.Config
	if cfg == nil {
		if strings.TrimSpace(opts.ConfigPath) != "" {
			loaded, err := LoadConfigFile(opts.ConfigPath)
			if err != nil {
				return nil, err
			}
			cfg = loaded
		} else {
			cfg = DefaultConfig()
		}
	}
	mode := opts.Mode
	if mode == "" {
		mode = EngineBuiltin
	}
	bin := strings.TrimSpace(opts.GitleaksBin)
	if bin == "" {
		bin = "gitleaks"
	}
	runner := opts.Runner
	if runner == nil {
		runner = execCommandRunner{}
	}
	skip := map[string]bool{
		".git":         true,
		"node_modules": true,
		"vendor":       true,
		".build":       true,
		"DerivedData":  true,
		"dist":         true,
	}
	for _, d := range opts.SkipDirNames {
		skip[d] = true
	}
	return &Scanner{
		cfg:         cfg,
		configPath:  opts.ConfigPath,
		mode:        mode,
		gitleaksBin: bin,
		runner:      runner,
		skipDirs:    skip,
	}, nil
}

// ScanText scans a single file's content line-by-line using the built-in engine.
func (s *Scanner) ScanText(filePath, content string) []Finding {
	normPath := filepath.ToSlash(strings.TrimPrefix(filePath, "./"))
	if s.cfg.Allowlist.matchesPath(normPath) {
		return nil
	}
	var findings []Finding
	sc := bufio.NewScanner(strings.NewReader(content))
	// Allow long lines (e.g., minified assets or lockfiles).
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNum := 0
	for sc.Scan() {
		lineNum++
		findings = append(findings, s.scanLine(normPath, lineNum, sc.Text())...)
	}
	return sortAndDedupeFindings(findings)
}

var reDiffHunkHeader = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

// ScanDiff scans added lines ('+' lines) in a unified git diff and returns every
// finding with its exact post-patch file path and line number.
func (s *Scanner) ScanDiff(diff string) []Finding {
	var findings []Finding
	sc := bufio.NewScanner(strings.NewReader(diff))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	currentFile := ""
	newLine := 0
	inHunk := false

	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "diff --git "):
			inHunk = false
			currentFile = ""
		case strings.HasPrefix(line, "+++ "):
			target := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
			if target == "/dev/null" {
				currentFile = ""
				inHunk = false
				continue
			}
			target = strings.TrimPrefix(target, "b/")
			currentFile = filepath.ToSlash(target)
		case strings.HasPrefix(line, "@@ "):
			m := reDiffHunkHeader.FindStringSubmatch(line)
			if len(m) == 2 {
				start, err := strconv.Atoi(m[1])
				if err == nil {
					newLine = start
					inHunk = true
				}
			}
		case inHunk && currentFile != "":
			if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
				if !s.cfg.Allowlist.matchesPath(currentFile) {
					findings = append(findings, s.scanLine(currentFile, newLine, line[1:])...)
				}
				newLine++
			} else if strings.HasPrefix(line, " ") {
				newLine++
			}
			// '-' lines and '\ No newline at end of file' do not advance newLine.
		}
	}
	return sortAndDedupeFindings(findings)
}

// VerifyDiff enforces that a unified commit diff contains no secret findings.
// On findings, it returns *RejectionError wrapping ErrSecretDetected.
func (s *Scanner) VerifyDiff(diff string) error {
	findings := s.ScanDiff(diff)
	if len(findings) > 0 {
		return &RejectionError{Findings: findings}
	}
	return nil
}

// ScanStaged scans staged changes in repoDir (the pre-commit hook path).
// When mode is EngineBinary or EngineAuto (and gitleaks is installed), it invokes
// the gitleaks binary adapter; otherwise it runs `git diff --cached -U0` through ScanDiff.
func (s *Scanner) ScanStaged(ctx context.Context, repoDir string) ([]Finding, error) {
	if s.shouldUseBinary() {
		findings, err := s.runGitleaksBinary(ctx, repoDir, []string{"protect", "--staged"})
		if err == nil || s.mode == EngineBinary {
			return findings, err
		}
	}
	stdout, stderr, code, err := s.runner.Run(ctx, repoDir, nil, "git", "diff", "--cached", "--no-color", "-U0")
	if err != nil {
		return nil, fmt.Errorf("secretscan: git diff --cached: %w", err)
	}
	if code != 0 {
		return nil, fmt.Errorf("secretscan: git diff --cached failed (exit %d): %s", code, strings.TrimSpace(string(stderr)))
	}
	return s.ScanDiff(string(stdout)), nil
}

// VerifyStaged rejects staged changes containing secrets with *RejectionError.
func (s *Scanner) VerifyStaged(ctx context.Context, repoDir string) error {
	findings, err := s.ScanStaged(ctx, repoDir)
	if err != nil {
		return err
	}
	if len(findings) > 0 {
		return &RejectionError{Findings: findings}
	}
	return nil
}

// ScanCommitRange scans a git revision range (for example "base..head") before push verification.
func (s *Scanner) ScanCommitRange(ctx context.Context, repoDir, revRange string) ([]Finding, error) {
	revRange = strings.TrimSpace(revRange)
	if revRange == "" {
		return nil, fmt.Errorf("secretscan: revision range is required")
	}
	if s.shouldUseBinary() {
		findings, err := s.runGitleaksBinary(ctx, repoDir, []string{"detect", "--log-opts=" + revRange})
		if err == nil || s.mode == EngineBinary {
			return findings, err
		}
	}
	stdout, stderr, code, err := s.runner.Run(ctx, repoDir, nil, "git", "diff", "--no-color", "-U0", revRange)
	if err != nil {
		return nil, fmt.Errorf("secretscan: git diff %s: %w", revRange, err)
	}
	if code != 0 {
		return nil, fmt.Errorf("secretscan: git diff %s failed (exit %d): %s", revRange, code, strings.TrimSpace(string(stderr)))
	}
	return s.ScanDiff(string(stdout)), nil
}

// VerifyCommitRange enforces that revRange introduces no secret findings.
func (s *Scanner) VerifyCommitRange(ctx context.Context, repoDir, revRange string) error {
	findings, err := s.ScanCommitRange(ctx, repoDir, revRange)
	if err != nil {
		return err
	}
	if len(findings) > 0 {
		return &RejectionError{Findings: findings}
	}
	return nil
}

// ScanDirectory scans regular text files under rootDir.
func (s *Scanner) ScanDirectory(ctx context.Context, rootDir string) ([]Finding, error) {
	if s.shouldUseBinary() {
		findings, err := s.runGitleaksBinary(ctx, rootDir, []string{"detect", "--no-git", "--source", rootDir})
		if err == nil || s.mode == EngineBinary {
			return findings, err
		}
	}
	var findings []Finding
	err := filepath.WalkDir(rootDir, func(fullPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if s.skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(rootDir, fullPath)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if s.cfg.Allowlist.matchesPath(rel) {
			return nil
		}
		data, err := os.ReadFile(fullPath)
		if err != nil {
			return err
		}
		if isLikelyBinary(data) {
			return nil
		}
		findings = append(findings, s.ScanText(rel, string(data))...)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("secretscan: walk %q: %w", rootDir, err)
	}
	return sortAndDedupeFindings(findings), nil
}

// BuildCheckResult constructs the required PR status check result (`guildhall/secret-scan`).
func BuildCheckResult(findings []Finding) CheckResult {
	if len(findings) == 0 {
		return CheckResult{
			Context:     PRCheckContext,
			State:       "success",
			Description: "No secrets detected",
		}
	}
	return CheckResult{
		Context:     PRCheckContext,
		State:       "failure",
		Description: FormatThreadBlockMessage(findings),
		Findings:    findings,
	}
}

// FormatThreadBlockMessage formats the user-visible thread message per Master Plan 23.9:
// "Commit blocked: possible secret in <file>:<line>" (with rule name, value masked).
func FormatThreadBlockMessage(findings []Finding) string {
	if len(findings) == 0 {
		return ""
	}
	first := findings[0]
	if len(findings) == 1 {
		return fmt.Sprintf("Commit blocked: possible secret in %s:%d (rule: %s, match: %s)",
			first.File, first.Line, first.RuleID, first.MaskedValue)
	}
	return fmt.Sprintf("Commit blocked: possible secret in %s:%d (rule: %s, match: %s) and %d more finding(s)",
		first.File, first.Line, first.RuleID, first.MaskedValue, len(findings)-1)
}

// BuildAuditRecord creates a C11 `git.secret_blocked` audit event with masked findings only.
func BuildAuditRecord(repo, ref, commitSHA string, findings []Finding) AuditRecord {
	seen := make(map[string]struct{}, len(findings))
	var ruleIDs []string
	for _, f := range findings {
		if _, ok := seen[f.RuleID]; !ok {
			seen[f.RuleID] = struct{}{}
			ruleIDs = append(ruleIDs, f.RuleID)
		}
	}
	sort.Strings(ruleIDs)
	return AuditRecord{
		Event:      AuditEventKind,
		Repository: repo,
		Ref:        ref,
		CommitSHA:  commitSHA,
		Count:      len(findings),
		RuleIDs:    ruleIDs,
		Findings:   findings,
	}
}

func (s *Scanner) scanLine(filePath string, lineNum int, line string) []Finding {
	if strings.Contains(line, "gitleaks:allow") {
		return nil
	}
	lowerLine := strings.ToLower(line)
	var out []Finding
	for _, rule := range s.cfg.Rules {
		if rule.Allowlist.matchesPath(filePath) {
			continue
		}
		if len(rule.Keywords) > 0 && !containsAny(lowerLine, rule.Keywords) {
			continue
		}
		matches := rule.Regex.FindAllStringSubmatch(line, -1)
		for _, m := range matches {
			groupIdx := rule.SecretGroup
			if groupIdx < 0 || groupIdx >= len(m) {
				groupIdx = 0
			}
			secret := m[groupIdx]
			if secret == "" {
				continue
			}
			if s.cfg.Allowlist.matchesValueOrLine(secret, line) || rule.Allowlist.matchesValueOrLine(secret, line) {
				continue
			}
			ent := ShannonEntropy(secret)
			if rule.MinEntropy > 0 && ent < rule.MinEntropy {
				continue
			}
			out = append(out, Finding{
				RuleID:      rule.ID,
				Description: rule.Description,
				File:        filePath,
				Line:        lineNum,
				MaskedValue: MaskSecret(secret),
				Entropy:     round2(ent),
				Engine:      string(EngineBuiltin),
			})
		}
	}
	return out
}

func (s *Scanner) shouldUseBinary() bool {
	if s.mode == EngineBuiltin {
		return false
	}
	if s.mode == EngineBinary {
		return true
	}
	_, err := s.runner.LookPath(s.gitleaksBin)
	return err == nil
}

type gitleaksJSONFinding struct {
	RuleID      string  `json:"RuleID"`
	Description string  `json:"Description"`
	File        string  `json:"File"`
	StartLine   int     `json:"StartLine"`
	Secret      string  `json:"Secret"`
	Match       string  `json:"Match"`
	Entropy     float64 `json:"Entropy"`
}

func (s *Scanner) runGitleaksBinary(ctx context.Context, dir string, baseArgs []string) ([]Finding, error) {
	if _, err := s.runner.LookPath(s.gitleaksBin); err != nil {
		return nil, fmt.Errorf("secretscan: gitleaks binary %q not found: %w", s.gitleaksBin, err)
	}
	args := append([]string(nil), baseArgs...)
	args = append(args, "--no-banner", "--redact", "--report-format", "json", "--report-path", "-")
	if strings.TrimSpace(s.configPath) != "" {
		args = append(args, "--config", s.configPath)
	} else if dir != "" {
		candidate := filepath.Join(dir, ".gitleaks.toml")
		if _, err := os.Stat(candidate); err == nil {
			args = append(args, "--config", candidate)
		}
	}
	stdout, stderr, exitCode, err := s.runner.Run(ctx, dir, nil, s.gitleaksBin, args...)
	if err != nil {
		return nil, fmt.Errorf("secretscan: run gitleaks: %w", err)
	}
	// gitleaks exits 0 on clean, 1 on leaks found, other codes on invocation/config error.
	if exitCode != 0 && exitCode != 1 {
		return nil, fmt.Errorf("secretscan: gitleaks exited %d: %s", exitCode, strings.TrimSpace(string(stderr)))
	}
	trimmed := bytes.TrimSpace(stdout)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var rawFindings []gitleaksJSONFinding
	if err := json.Unmarshal(trimmed, &rawFindings); err != nil {
		return nil, fmt.Errorf("secretscan: decode gitleaks json report: %w", err)
	}
	findings := make([]Finding, 0, len(rawFindings))
	for _, rf := range rawFindings {
		val := rf.Secret
		if val == "" || val == "REDACTED" {
			val = rf.Match
		}
		masked := "****"
		if val != "" && val != "REDACTED" {
			masked = MaskSecret(val)
		}
		findings = append(findings, Finding{
			RuleID:      rf.RuleID,
			Description: rf.Description,
			File:        filepath.ToSlash(rf.File),
			Line:        rf.StartLine,
			MaskedValue: masked,
			Entropy:     round2(rf.Entropy),
			Engine:      string(EngineBinary),
		})
	}
	return sortAndDedupeFindings(findings), nil
}

func containsAny(s string, substrs []string) bool {
	for _, sub := range substrs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func isLikelyBinary(data []byte) bool {
	limit := len(data)
	if limit > 8000 {
		limit = 8000
	}
	return bytes.IndexByte(data[:limit], 0) >= 0
}

func round2(v float64) float64 {
	return float64(int(v*100+0.5)) / 100
}

func sortAndDedupeFindings(in []Finding) []Finding {
	if len(in) == 0 {
		return nil
	}
	sort.Slice(in, func(i, j int) bool {
		if in[i].File != in[j].File {
			return in[i].File < in[j].File
		}
		if in[i].Line != in[j].Line {
			return in[i].Line < in[j].Line
		}
		if in[i].RuleID != in[j].RuleID {
			return in[i].RuleID < in[j].RuleID
		}
		return in[i].MaskedValue < in[j].MaskedValue
	})
	out := make([]Finding, 0, len(in))
	for _, f := range in {
		if len(out) > 0 {
			prev := out[len(out)-1]
			if prev.File == f.File && prev.Line == f.Line && prev.RuleID == f.RuleID && prev.MaskedValue == f.MaskedValue {
				continue
			}
		}
		out = append(out, f)
	}
	return out
}
