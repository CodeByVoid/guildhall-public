package evals

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// LoadSuite loads and validates all golden task YAML files under `<opsEvalsRoot>/<projectType>/`.
func LoadSuite(opsEvalsRoot string, ptype ProjectType) ([]GoldenTask, error) {
	dir := filepath.Join(opsEvalsRoot, string(ptype))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("evals: read suite dir %s: %w", dir, err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml") {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	tasks := make([]GoldenTask, 0, len(names))
	seenIDs := make(map[string]bool, len(names))
	for _, name := range names {
		full := filepath.Join(dir, name)
		raw, err := os.ReadFile(full)
		if err != nil {
			return nil, fmt.Errorf("evals: read %s: %w", full, err)
		}
		var task GoldenTask
		if err := yaml.Unmarshal(raw, &task); err != nil {
			return nil, fmt.Errorf("evals: parse %s: %w", full, err)
		}
		if task.ProjectType == "" {
			task.ProjectType = ptype
		}
		if task.ProjectType != ptype {
			return nil, fmt.Errorf("evals: %s has project_type %q, want %q", full, task.ProjectType, ptype)
		}
		if err := ValidateTask(task); err != nil {
			return nil, fmt.Errorf("evals: %s invalid: %w", full, err)
		}
		if seenIDs[task.ID] {
			return nil, fmt.Errorf("evals: duplicate task id %q in %s", task.ID, dir)
		}
		seenIDs[task.ID] = true
		tasks = append(tasks, task)
	}
	return tasks, nil
}

// LoadAllSuites loads all canonical project types (`backend`, `mobile`, `web`) from opsEvalsRoot.
func LoadAllSuites(opsEvalsRoot string) (map[ProjectType][]GoldenTask, error) {
	out := make(map[ProjectType][]GoldenTask, len(CanonicalProjectTypes))
	for _, pt := range CanonicalProjectTypes {
		suite, err := LoadSuite(opsEvalsRoot, pt)
		if err != nil {
			return nil, err
		}
		out[pt] = suite
	}
	return out, nil
}

// ValidateTask checks that a GoldenTask satisfies the WP-508 schema contract.
func ValidateTask(t GoldenTask) error {
	if strings.TrimSpace(t.ID) == "" {
		return fmt.Errorf("id is required")
	}
	if strings.TrimSpace(t.Title) == "" {
		return fmt.Errorf("title is required")
	}
	if strings.TrimSpace(t.Prompt) == "" {
		return fmt.Errorf("prompt is required")
	}
	if strings.TrimSpace(t.FixtureRepo) == "" {
		return fmt.Errorf("fixture_repo is required")
	}
	if strings.TrimSpace(t.BaseCommit) == "" {
		return fmt.Errorf("base_commit is required")
	}
	if len(t.PassCriteria.RequiredTests) == 0 {
		return fmt.Errorf("pass_criteria.required_tests must be non-empty")
	}
	if t.PassCriteria.MaxToolErrors < 0 {
		return fmt.Errorf("pass_criteria.max_tool_errors must be >= 0")
	}
	return nil
}

// EvaluateCriteria checks whether exec satisfies every deterministic criterion of task.
func EvaluateCriteria(task GoldenTask, exec TaskExecutionResult) (bool, string) {
	c := task.PassCriteria
	// 1. All required tests must pass.
	for _, reqTest := range c.RequiredTests {
		if !exec.PassedTests[reqTest] {
			return false, fmt.Sprintf("required test failed: %s", reqTest)
		}
	}
	// 2. Forbidden files must not be modified.
	for _, changed := range exec.ChangedFiles {
		norm := filepath.ToSlash(strings.TrimSpace(changed))
		for _, forbid := range c.MustNotChange {
			if matchGlob(forbid, norm) {
				return false, fmt.Sprintf("forbidden file modified: %s (matches %s)", norm, forbid)
			}
		}
	}
	// 3. At least one changed file must match must_change_globs when configured.
	if len(c.MustChangeGlobs) > 0 {
		matchedAny := false
		for _, changed := range exec.ChangedFiles {
			norm := filepath.ToSlash(strings.TrimSpace(changed))
			for _, allow := range c.MustChangeGlobs {
				if matchGlob(allow, norm) {
					matchedAny = true
					break
				}
			}
			if matchedAny {
				break
			}
		}
		if !matchedAny {
			return false, fmt.Sprintf("no changed file matched must_change_globs %v", c.MustChangeGlobs)
		}
	}
	// 4. Tool error budget.
	if exec.ToolErrors > c.MaxToolErrors {
		return false, fmt.Sprintf("tool errors %d exceeded limit %d", exec.ToolErrors, c.MaxToolErrors)
	}
	// 5. Duration budget.
	if c.MaxDurationMs > 0 && exec.DurationMs > c.MaxDurationMs {
		return false, fmt.Sprintf("duration %dms exceeded limit %dms", exec.DurationMs, c.MaxDurationMs)
	}
	return true, ""
}

// matchGlob supports standard path.Match plus `**` directory wildcards.
func matchGlob(pattern, filePath string) bool {
	pattern = filepath.ToSlash(strings.TrimSpace(pattern))
	filePath = filepath.ToSlash(strings.TrimSpace(filePath))
	if pattern == filePath {
		return true
	}
	if strings.Contains(pattern, "**") {
		parts := strings.Split(pattern, "**")
		prefix := strings.TrimSuffix(parts[0], "/")
		suffix := strings.TrimPrefix(parts[len(parts)-1], "/")
		if prefix != "" && !strings.HasPrefix(filePath, prefix+"/") && filePath != prefix {
			return false
		}
		if suffix == "" {
			return true
		}
		if ok, _ := path.Match(suffix, path.Base(filePath)); ok {
			return true
		}
		return strings.HasSuffix(filePath, suffix)
	}
	ok, _ := path.Match(pattern, filePath)
	return ok
}
