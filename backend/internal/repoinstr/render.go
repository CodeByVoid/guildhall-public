package repoinstr

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/template"

	ghgit "github.com/CodeByVoid/guildhall/backend/internal/git"
)

// Standard rendered and template filenames (Master Plan 23.11, WP-511).
const (
	AgentsFileName   = "AGENTS.md"
	ClaudeFileName   = "CLAUDE.md"
	AgentsTmplName   = "AGENTS.md.tmpl"
	ClaudeTmplName   = "CLAUDE.md.tmpl"
	DefaultADRIndex  = "docs/decisions/INDEX.md"
	DefaultWPPlanRef = "idea_docs/Guild_Hall_Development_Plan_v6_EN.md (§22)"
)

// KV represents a sorted key-value pair for deterministic template tables.
type KV struct {
	Key   string
	Value string
}

// TemplateData is the view model supplied to AGENTS.md.tmpl and CLAUDE.md.tmpl.
type TemplateData struct {
	RepoName           string
	Description        string
	DevinfoApp         string
	ReleaseChecklist   string
	HeavyCleanBuild    bool
	HeavyTargets       []string
	BuildClasses       []KV
	BuildPins          []KV
	SigningPlatforms   []string
	ProtectedBranches  []string
	ReleaseTags        []string
	TestRules          []string
	ExtraMustNotChange []string
	Conventions        []string
	ADRIndexPath       string
	WorkPackagesRef    string
}

// RenderOptions configures instruction rendering from guild.yaml + team templates.
type RenderOptions struct {
	RepoName           string
	Description        string
	TemplateDir        string // directory containing AGENTS.md.tmpl and CLAUDE.md.tmpl (required if templates not passed inline)
	AgentsTemplate     string // optional inline override for AGENTS.md.tmpl
	ClaudeTemplate     string // optional inline override for CLAUDE.md.tmpl
	RequireGuildYAML   bool   // if true, return an error when guild.yaml is missing
	TestRules          []string
	ExtraMustNotChange []string
	Conventions        []string
	ADRIndexPath       string
	WorkPackagesRef    string
}

// RenderResult holds the deterministically rendered AGENTS.md and CLAUDE.md outputs.
type RenderResult struct {
	AgentsMD    []byte
	ClaudeMD    []byte
	GuildConfig *ghgit.GuildConfig
	AgentsSHA   string
	ClaudeSHA   string
}

// FreshnessReport reports whether a worktree's AGENTS.md and CLAUDE.md match
// the current guild.yaml and team templates (Master Plan 23.11 light check).
type FreshnessReport struct {
	Fresh            bool     `json:"fresh"`
	AgentsMissing    bool     `json:"agents_missing,omitempty"`
	ClaudeMissing    bool     `json:"claude_missing,omitempty"`
	OlderThanGuild   bool     `json:"older_than_guild_yaml,omitempty"`
	ContentDrifted   bool     `json:"content_drifted,omitempty"`
	Warnings         []string `json:"warnings,omitempty"`
	ExpectedAgentsID string   `json:"expected_agents_sha256,omitempty"`
	ExpectedClaudeID string   `json:"expected_claude_sha256,omitempty"`
}

// RenderWorktree loads guild.yaml from worktreeDir (if present) and renders AGENTS.md
// and CLAUDE.md in memory without modifying disk.
func RenderWorktree(ctx context.Context, worktreeDir string, opts RenderOptions) (*RenderResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(worktreeDir) == "" {
		return nil, fmt.Errorf("repoinstr: worktree directory is required")
	}

	guildPath := filepath.Join(worktreeDir, ghgit.GuildYAMLFile)
	cfg, err := loadGuildConfig(guildPath, opts.RequireGuildYAML)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(opts.RepoName) == "" {
		if cfg.Devinfo.App != "" {
			opts.RepoName = cfg.Devinfo.App
		} else {
			opts.RepoName = filepath.Base(filepath.Clean(worktreeDir))
		}
	}
	return Render(cfg, opts)
}

// Render renders AGENTS.md and CLAUDE.md from a parsed GuildConfig and template options.
func Render(cfg *ghgit.GuildConfig, opts RenderOptions) (*RenderResult, error) {
	if cfg == nil {
		cfg = ghgit.DefaultGuildConfig()
	}
	agentsTmplSrc, claudeTmplSrc, err := loadTemplates(opts)
	if err != nil {
		return nil, err
	}

	data := buildTemplateData(cfg, opts)

	agentsBytes, err := executeTemplate(AgentsTmplName, agentsTmplSrc, data)
	if err != nil {
		return nil, err
	}
	claudeBytes, err := executeTemplate(ClaudeTmplName, claudeTmplSrc, data)
	if err != nil {
		return nil, err
	}

	return &RenderResult{
		AgentsMD:    agentsBytes,
		ClaudeMD:    claudeBytes,
		GuildConfig: cfg,
		AgentsSHA:   sha256Hex(agentsBytes),
		ClaudeSHA:   sha256Hex(claudeBytes),
	}, nil
}

// RenderToWorktree renders AGENTS.md and CLAUDE.md from worktreeDir/guild.yaml and
// atomically writes both files into worktreeDir.
func RenderToWorktree(ctx context.Context, worktreeDir string, opts RenderOptions) (*RenderResult, error) {
	res, err := RenderWorktree(ctx, worktreeDir, opts)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(filepath.Join(worktreeDir, AgentsFileName), res.AgentsMD, 0o644); err != nil {
		return nil, fmt.Errorf("repoinstr: write %s: %w", AgentsFileName, err)
	}
	if err := writeFileAtomic(filepath.Join(worktreeDir, ClaudeFileName), res.ClaudeMD, 0o644); err != nil {
		return nil, fmt.Errorf("repoinstr: write %s: %w", ClaudeFileName, err)
	}
	return res, nil
}

// CheckFreshness verifies that AGENTS.md and CLAUDE.md in worktreeDir exist, are not
// older than guild.yaml, and match the deterministic render of guild.yaml + team templates.
func CheckFreshness(ctx context.Context, worktreeDir string, opts RenderOptions) (*FreshnessReport, error) {
	res, err := RenderWorktree(ctx, worktreeDir, opts)
	if err != nil {
		return nil, err
	}
	rep := &FreshnessReport{
		Fresh:            true,
		ExpectedAgentsID: res.AgentsSHA,
		ExpectedClaudeID: res.ClaudeSHA,
	}

	guildPath := filepath.Join(worktreeDir, ghgit.GuildYAMLFile)
	guildInfo, guildErr := os.Stat(guildPath)
	hasGuild := guildErr == nil

	checkOne := func(fileName string, expected []byte, missingFlag *bool) error {
		p := filepath.Join(worktreeDir, fileName)
		info, statErr := os.Stat(p)
		if errors.Is(statErr, os.ErrNotExist) {
			*missingFlag = true
			rep.Fresh = false
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s is missing; re-render instructions", fileName))
			return nil
		}
		if statErr != nil {
			return fmt.Errorf("repoinstr: stat %s: %w", p, statErr)
		}
		if hasGuild && info.ModTime().Before(guildInfo.ModTime()) {
			rep.OlderThanGuild = true
			rep.Fresh = false
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s is older than %s; re-render instructions", fileName, ghgit.GuildYAMLFile))
		}
		actual, readErr := os.ReadFile(p)
		if readErr != nil {
			return fmt.Errorf("repoinstr: read %s: %w", p, readErr)
		}
		if !bytes.Equal(actual, expected) {
			rep.ContentDrifted = true
			rep.Fresh = false
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s content differs from guild.yaml + template render", fileName))
		}
		return nil
	}

	if err := checkOne(AgentsFileName, res.AgentsMD, &rep.AgentsMissing); err != nil {
		return nil, err
	}
	if err := checkOne(ClaudeFileName, res.ClaudeMD, &rep.ClaudeMissing); err != nil {
		return nil, err
	}
	return rep, nil
}

func loadGuildConfig(guildPath string, required bool) (*ghgit.GuildConfig, error) {
	raw, err := os.ReadFile(guildPath)
	if errors.Is(err, os.ErrNotExist) {
		if required {
			return nil, fmt.Errorf("repoinstr: %s not found", guildPath)
		}
		return ghgit.DefaultGuildConfig(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("repoinstr: read %s: %w", guildPath, err)
	}
	cfg, err := ghgit.ParseGuildYAML(raw)
	if err != nil {
		return nil, fmt.Errorf("repoinstr: parse %s: %w", guildPath, err)
	}
	return cfg, nil
}

func loadTemplates(opts RenderOptions) (agentsSrc, claudeSrc string, err error) {
	agentsSrc = opts.AgentsTemplate
	claudeSrc = opts.ClaudeTemplate

	if agentsSrc == "" && strings.TrimSpace(opts.TemplateDir) != "" {
		raw, rErr := os.ReadFile(filepath.Join(opts.TemplateDir, AgentsTmplName))
		if rErr != nil {
			return "", "", fmt.Errorf("repoinstr: read %s: %w", AgentsTmplName, rErr)
		}
		agentsSrc = string(raw)
	}
	if claudeSrc == "" && strings.TrimSpace(opts.TemplateDir) != "" {
		raw, rErr := os.ReadFile(filepath.Join(opts.TemplateDir, ClaudeTmplName))
		if rErr != nil {
			return "", "", fmt.Errorf("repoinstr: read %s: %w", ClaudeTmplName, rErr)
		}
		claudeSrc = string(raw)
	}
	if agentsSrc == "" {
		return "", "", fmt.Errorf("repoinstr: TemplateDir or AgentsTemplate is required")
	}
	if claudeSrc == "" {
		claudeSrc = "@AGENTS.md\n"
	}
	return agentsSrc, claudeSrc, nil
}

func buildTemplateData(cfg *ghgit.GuildConfig, opts RenderOptions) TemplateData {
	repoName := strings.TrimSpace(opts.RepoName)
	if repoName == "" {
		repoName = cfg.Devinfo.App
	}
	if repoName == "" {
		repoName = "repository"
	}
	adrIndex := strings.TrimSpace(opts.ADRIndexPath)
	if adrIndex == "" {
		adrIndex = DefaultADRIndex
	}
	checklist := cfg.Release.Checklist
	if checklist == "" {
		checklist = "default"
	}

	var platforms []string
	if cfg.Signing.IOS != nil {
		platforms = append(platforms, "ios")
	}
	if cfg.Signing.MacOS != nil {
		platforms = append(platforms, "macos")
	}
	if cfg.Signing.TVOS != nil {
		platforms = append(platforms, "tvos")
	}
	if cfg.Signing.Android != nil {
		platforms = append(platforms, "android")
	}
	if cfg.Signing.Windows != nil {
		platforms = append(platforms, "windows")
	}

	heavyTargets := append([]string(nil), cfg.Build.Heavy...)
	sort.Strings(heavyTargets)

	return TemplateData{
		RepoName:           repoName,
		Description:        strings.TrimSpace(opts.Description),
		DevinfoApp:         cfg.Devinfo.App,
		ReleaseChecklist:   checklist,
		HeavyCleanBuild:    cfg.Build.HeavyCleanBuild,
		HeavyTargets:       heavyTargets,
		BuildClasses:       sortedKVs(cfg.Build.Classes),
		BuildPins:          sortedKVs(cfg.Build.Pin),
		SigningPlatforms:   platforms,
		ProtectedBranches:  append([]string(nil), cfg.Signing.ProtectedBranches...),
		ReleaseTags:        append([]string(nil), cfg.Signing.ReleaseTags...),
		TestRules:          append([]string(nil), opts.TestRules...),
		ExtraMustNotChange: append([]string(nil), opts.ExtraMustNotChange...),
		Conventions:        append([]string(nil), opts.Conventions...),
		ADRIndexPath:       adrIndex,
		WorkPackagesRef:    strings.TrimSpace(opts.WorkPackagesRef),
	}
}

func sortedKVs(m map[string]string) []KV {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]KV, 0, len(keys))
	for _, k := range keys {
		out = append(out, KV{Key: k, Value: m[k]})
	}
	return out
}

func executeTemplate(name, src string, data TemplateData) ([]byte, error) {
	tmpl, err := template.New(name).Option("missingkey=error").Parse(src)
	if err != nil {
		return nil, fmt.Errorf("repoinstr: parse template %s: %w", name, err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("repoinstr: execute template %s: %w", name, err)
	}
	return buf.Bytes(), nil
}

func writeFileAtomic(dst string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, ".repoinstr-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	success := false
	defer func() {
		if !success {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	success = true
	return nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
