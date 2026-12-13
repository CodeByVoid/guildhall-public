package hermes

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	connect "connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
)

const (
	// DefaultWorkOrderMaxSteps is applied when a Work Order YAML omits `max_steps`.
	DefaultWorkOrderMaxSteps = 25
	// MaxWorkOrderSteps caps `max_steps` so a Work Order cannot spin unboundedly.
	MaxWorkOrderSteps = 200
	// ReasonInvalidWorkOrderYAML is the canonical lower_snake wire error reason for malformed Work Orders.
	ReasonInvalidWorkOrderYAML = "invalid_work_order_yaml"
)

// WorkOrderSpec is the strict YAML contract produced by a Hermes coordinator turn and dispatched
// through Hermes Kanban to a coder run (Master Plan 3.4, Dev Plan §3.4, WP-106).
//
// By design (Dev Plan §0.2 item 5), WorkOrderSpec contains ZERO sender identity fields; unknown
// fields (including `sender_id`, `initiator_id`, `member_id`, `email`, `feishu_open_id`) are
// rejected strictly by `ParseWorkOrderContract`.
type WorkOrderSpec struct {
	ID                 string   `yaml:"id,omitempty" json:"id,omitempty"`
	Title              string   `yaml:"title" json:"title"`
	Goal               string   `yaml:"goal" json:"goal"`
	AcceptanceCriteria []string `yaml:"acceptance_criteria" json:"acceptance_criteria"`
	Worktree           string   `yaml:"worktree,omitempty" json:"worktree,omitempty"`
	Branch             string   `yaml:"branch,omitempty" json:"branch,omitempty"`
	ExecutorProfile    string   `yaml:"executor_profile,omitempty" json:"executor_profile,omitempty"`
	MaxSteps           int      `yaml:"max_steps,omitempty" json:"max_steps,omitempty"`
	AllowedPaths       []string `yaml:"allowed_paths,omitempty" json:"allowed_paths,omitempty"`
	ForbiddenPaths     []string `yaml:"forbidden_paths,omitempty" json:"forbidden_paths,omitempty"`
	TestCommand        string   `yaml:"test_command,omitempty" json:"test_command,omitempty"`
	Context            string   `yaml:"context,omitempty" json:"context,omitempty"`
	Priority           string   `yaml:"priority,omitempty" json:"priority,omitempty"`
}

// FieldError describes one validation failure on a specific Work Order YAML field.
type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// ContractValidationError reports one or more field-level Work Order YAML validation errors.
// It unwraps to adapters.ErrInvalidArgument and implements api.WireError / mcp wire mapping.
type ContractValidationError struct {
	Errors []FieldError
}

func (e *ContractValidationError) Error() string {
	if len(e.Errors) == 0 {
		return "invalid work order yaml"
	}
	parts := make([]string, 0, len(e.Errors))
	for _, fe := range e.Errors {
		if fe.Field != "" {
			parts = append(parts, fe.Field+": "+fe.Message)
		} else {
			parts = append(parts, fe.Message)
		}
	}
	return "invalid work order yaml: " + strings.Join(parts, "; ")
}

// Unwrap allows errors.Is(err, adapters.ErrInvalidArgument).
func (e *ContractValidationError) Unwrap() error { return adapters.ErrInvalidArgument }

// WireCode returns connect.CodeInvalidArgument.
func (e *ContractValidationError) WireCode() connect.Code { return connect.CodeInvalidArgument }

// WireReason returns ReasonInvalidWorkOrderYAML.
func (e *ContractValidationError) WireReason() string { return ReasonInvalidWorkOrderYAML }

// WireMessage returns the user-safe validation summary.
func (e *ContractValidationError) WireMessage() string { return e.Error() }

var (
	workOrderIDRe      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	woDirectGitPushRe  = regexp.MustCompile(`(?i)(^|[;&|(\s])git\s+([^;&|\n]*\s)?push(\s|$|[;&|)])`)
	woProtectedCmdRe   = regexp.MustCompile(`(?i)(^|[\s"'=/])(\.ssh(/|$)|guildhall/secrets(/|$)|\.git/hooks(/|$))`)
	allowedWOExecutors = map[string]string{
		"":             ProfileCoder,
		"coder":        ProfileCoder,
		"hermes:coder": ProfileCoder,
		"claudecode":   adapters.KindClaudeCode,
		"codex":        adapters.KindCodex,
		"acp":          adapters.KindACP,
	}
)

// ParseWorkOrderContract strictly parses and validates a Work Order YAML document.
// Malformed YAML, unknown fields (including any sender identity key), missing required fields,
// path traversal, protected secret paths, invalid executor profiles, or direct `git push`
// commands are rejected with a structured `*ContractValidationError`.
func ParseWorkOrderContract(rawYAML string) (WorkOrderSpec, error) {
	trimmed := strings.TrimSpace(rawYAML)
	if trimmed == "" {
		return WorkOrderSpec{}, &ContractValidationError{
			Errors: []FieldError{{Field: "yaml", Message: "work order yaml must not be empty"}},
		}
	}

	// Ensure root YAML node is a mapping (not a scalar or sequence).
	var rootNode yaml.Node
	if err := yaml.Unmarshal([]byte(trimmed), &rootNode); err != nil {
		return WorkOrderSpec{}, &ContractValidationError{
			Errors: []FieldError{{Field: "yaml", Message: "malformed YAML syntax: " + err.Error()}},
		}
	}
	if rootNode.Kind != yaml.DocumentNode || len(rootNode.Content) != 1 || rootNode.Content[0].Kind != yaml.MappingNode {
		return WorkOrderSpec{}, &ContractValidationError{
			Errors: []FieldError{{Field: "yaml", Message: "work order yaml must be a YAML mapping"}},
		}
	}

	var spec WorkOrderSpec
	dec := yaml.NewDecoder(bytes.NewBufferString(trimmed))
	dec.KnownFields(true)
	if err := dec.Decode(&spec); err != nil {
		return WorkOrderSpec{}, &ContractValidationError{
			Errors: []FieldError{{Field: "yaml", Message: err.Error()}},
		}
	}
	// Reject trailing extra YAML documents.
	var extra any
	if err := dec.Decode(&extra); err != nil && !errors.Is(err, io.EOF) {
		return WorkOrderSpec{}, &ContractValidationError{
			Errors: []FieldError{{Field: "yaml", Message: "multiple YAML documents are not allowed"}},
		}
	} else if err == nil {
		return WorkOrderSpec{}, &ContractValidationError{
			Errors: []FieldError{{Field: "yaml", Message: "multiple YAML documents are not allowed"}},
		}
	}

	var errs []FieldError

	spec.ID = strings.TrimSpace(spec.ID)
	if spec.ID != "" && !workOrderIDRe.MatchString(spec.ID) {
		errs = append(errs, FieldError{Field: "id", Message: "must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$"})
	}

	spec.Title = strings.TrimSpace(spec.Title)
	if spec.Title == "" {
		errs = append(errs, FieldError{Field: "title", Message: "is required"})
	} else if len(spec.Title) > 200 {
		errs = append(errs, FieldError{Field: "title", Message: "must be at most 200 characters"})
	}

	spec.Goal = strings.TrimSpace(spec.Goal)
	if spec.Goal == "" {
		errs = append(errs, FieldError{Field: "goal", Message: "is required"})
	}

	cleanCriteria := make([]string, 0, len(spec.AcceptanceCriteria))
	for i, c := range spec.AcceptanceCriteria {
		tc := strings.TrimSpace(c)
		if tc == "" {
			errs = append(errs, FieldError{Field: fmt.Sprintf("acceptance_criteria[%d]", i), Message: "must not be empty"})
			continue
		}
		cleanCriteria = append(cleanCriteria, tc)
	}
	if len(cleanCriteria) == 0 {
		errs = append(errs, FieldError{Field: "acceptance_criteria", Message: "must include at least one criterion"})
	}
	spec.AcceptanceCriteria = cleanCriteria

	normExec := strings.ToLower(strings.TrimSpace(spec.ExecutorProfile))
	canonicalExec, ok := allowedWOExecutors[normExec]
	if !ok {
		errs = append(errs, FieldError{
			Field:   "executor_profile",
			Message: fmt.Sprintf("unsupported coder executor_profile %q (allowed: coder, hermes:coder, claudecode, codex, acp)", spec.ExecutorProfile),
		})
	} else {
		spec.ExecutorProfile = canonicalExec
	}

	if spec.MaxSteps < 0 {
		errs = append(errs, FieldError{Field: "max_steps", Message: "must be >= 0"})
	} else if spec.MaxSteps == 0 {
		spec.MaxSteps = DefaultWorkOrderMaxSteps
	} else if spec.MaxSteps > MaxWorkOrderSteps {
		errs = append(errs, FieldError{Field: "max_steps", Message: fmt.Sprintf("must be <= %d", MaxWorkOrderSteps)})
	}

	spec.Priority = strings.ToLower(strings.TrimSpace(spec.Priority))
	if spec.Priority == "" {
		spec.Priority = "normal"
	} else if spec.Priority != "p0" && spec.Priority != "normal" && spec.Priority != "background" {
		errs = append(errs, FieldError{Field: "priority", Message: "must be one of p0, normal, background"})
	}

	spec.Branch = strings.TrimSpace(spec.Branch)
	if spec.Branch != "" {
		if strings.ContainsAny(spec.Branch, " \t\r\n") || strings.Contains(spec.Branch, "..") || strings.HasPrefix(spec.Branch, "-") {
			errs = append(errs, FieldError{Field: "branch", Message: "contains invalid git ref characters"})
		}
	}

	spec.Worktree = strings.TrimSpace(spec.Worktree)
	if spec.Worktree != "" {
		if hasTraversalSegment(spec.Worktree) {
			errs = append(errs, FieldError{Field: "worktree", Message: "must not contain '..' path traversal"})
		}
		if isProtectedRelOrAbs(spec.Worktree) {
			errs = append(errs, FieldError{Field: "worktree", Message: "must not target protected secrets, SSH, or .git/hooks paths"})
		}
	}

	cleanAllowed := make([]string, 0, len(spec.AllowedPaths))
	for i, p := range spec.AllowedPaths {
		cp, verr := validateWorkOrderPathPattern(p, true)
		if verr != "" {
			errs = append(errs, FieldError{Field: fmt.Sprintf("allowed_paths[%d]", i), Message: verr})
			continue
		}
		cleanAllowed = append(cleanAllowed, cp)
	}
	spec.AllowedPaths = cleanAllowed

	cleanForbidden := make([]string, 0, len(spec.ForbiddenPaths))
	for i, p := range spec.ForbiddenPaths {
		cp, verr := validateWorkOrderPathPattern(p, false)
		if verr != "" {
			errs = append(errs, FieldError{Field: fmt.Sprintf("forbidden_paths[%d]", i), Message: verr})
			continue
		}
		cleanForbidden = append(cleanForbidden, cp)
	}
	spec.ForbiddenPaths = cleanForbidden

	spec.TestCommand = strings.TrimSpace(spec.TestCommand)
	if spec.TestCommand != "" {
		if woDirectGitPushRe.MatchString(spec.TestCommand) {
			errs = append(errs, FieldError{Field: "test_command", Message: "direct git push is blocked; push through Guild Hall MCP git.push"})
		}
		if woProtectedCmdRe.MatchString(spec.TestCommand) {
			errs = append(errs, FieldError{Field: "test_command", Message: "must not target protected secrets, SSH, or .git/hooks paths"})
		}
	}

	if len(errs) > 0 {
		return WorkOrderSpec{}, &ContractValidationError{Errors: errs}
	}
	return spec, nil
}

func validateWorkOrderPathPattern(raw string, checkProtected bool) (string, string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "must not be empty"
	}
	slashed := filepath.ToSlash(s)
	if strings.HasPrefix(slashed, "/") || filepath.IsAbs(s) {
		return "", "must be a relative path inside the thread worktree"
	}
	if hasTraversalSegment(slashed) {
		return "", "must not contain '..' path traversal"
	}
	cleaned := path.Clean(slashed)
	if cleaned == "." {
		return ".", ""
	}
	if checkProtected && isProtectedRelOrAbs(cleaned) {
		return "", "must not allow protected secrets, SSH, or .git/hooks paths"
	}
	return cleaned, ""
}

func hasTraversalSegment(p string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(p), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func isProtectedRelOrAbs(p string) bool {
	norm := strings.ToLower(filepath.ToSlash(p))
	return strings.Contains(norm, "/.ssh/") || strings.HasSuffix(norm, "/.ssh") || norm == ".ssh" || strings.HasPrefix(norm, ".ssh/") ||
		strings.Contains(norm, "/.git/hooks/") || strings.HasSuffix(norm, "/.git/hooks") || norm == ".git/hooks" || strings.HasPrefix(norm, ".git/hooks/") ||
		strings.Contains(norm, "guildhall/secrets") || norm == "secrets" || strings.HasPrefix(norm, "secrets/")
}

// ValidateEditedPath enforces a Work Order's `forbidden_paths` and `allowed_paths` boundaries
// against a file path modified by a coder run.
func ValidateEditedPath(spec WorkOrderSpec, workDir, editedPath string) error {
	rel := normalizeRelPath(workDir, editedPath)
	if rel == "" || hasTraversalSegment(rel) || strings.HasPrefix(rel, "/") {
		return fmt.Errorf("edited path %q escapes the thread worktree", editedPath)
	}
	if isProtectedRelOrAbs(rel) {
		return fmt.Errorf("edited path %q targets a protected location", editedPath)
	}
	for _, forb := range spec.ForbiddenPaths {
		if matchWorkOrderPath(forb, rel) {
			return fmt.Errorf("edited path %q is forbidden by work order contract (%s)", rel, forb)
		}
	}
	if len(spec.AllowedPaths) > 0 {
		matched := false
		for _, allow := range spec.AllowedPaths {
			if matchWorkOrderPath(allow, rel) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("edited path %q is outside allowed_paths %v", rel, spec.AllowedPaths)
		}
	}
	return nil
}

func normalizeRelPath(workDir, target string) string {
	s := strings.TrimSpace(target)
	if s == "" {
		return ""
	}
	if filepath.IsAbs(s) && strings.TrimSpace(workDir) != "" {
		absWork, err1 := filepath.Abs(workDir)
		absTarget, err2 := filepath.Abs(s)
		if err1 == nil && err2 == nil {
			if r, err := filepath.Rel(absWork, absTarget); err == nil {
				s = r
			}
		}
	}
	return path.Clean(filepath.ToSlash(s))
}

func matchWorkOrderPath(pattern, candidate string) bool {
	pattern = path.Clean(filepath.ToSlash(pattern))
	candidate = path.Clean(filepath.ToSlash(candidate))
	if pattern == "." || pattern == "*" || pattern == "**" {
		return true
	}
	if strings.HasSuffix(pattern, "/**") {
		prefix := strings.TrimSuffix(pattern, "/**")
		return candidate == prefix || strings.HasPrefix(candidate, prefix+"/")
	}
	if strings.ContainsAny(pattern, "*?[") {
		if ok, err := path.Match(pattern, candidate); err == nil && ok {
			return true
		}
	}
	return candidate == pattern || strings.HasPrefix(candidate, pattern+"/")
}

// RenderCoderPrompt renders the deterministic coder prompt from a validated WorkOrderSpec.
// By construction (Dev Plan §0.2 item 5), it contains ZERO sender identity.
func RenderCoderPrompt(workOrderID string, spec WorkOrderSpec) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Work Order %s: %s\n\nGoal:\n%s\n\nAcceptance Criteria:\n", workOrderID, spec.Title, spec.Goal)
	for i, c := range spec.AcceptanceCriteria {
		fmt.Fprintf(&b, "%d. %s\n", i+1, c)
	}
	if len(spec.AllowedPaths) > 0 {
		fmt.Fprintf(&b, "\nAllowed paths: %s\n", strings.Join(spec.AllowedPaths, ", "))
	}
	if len(spec.ForbiddenPaths) > 0 {
		fmt.Fprintf(&b, "Forbidden paths: %s\n", strings.Join(spec.ForbiddenPaths, ", "))
	}
	if spec.TestCommand != "" {
		fmt.Fprintf(&b, "Verification command: %s\n", spec.TestCommand)
	}
	if spec.Context != "" {
		fmt.Fprintf(&b, "\nAdditional context:\n%s\n", spec.Context)
	}
	fmt.Fprintf(&b, "\nStep budget: %d steps.\n", spec.MaxSteps)
	return b.String()
}
