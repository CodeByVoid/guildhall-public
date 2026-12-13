package git

import (
	"fmt"
	"regexp"
	"strings"
)

// Exact commit attribution constants (Master Plan 9.2, Part 20 C10).
const (
	// CommitterName and CommitterEmail identify the hub as the git committer (Master Plan 9.2).
	CommitterName  = "Guild Hall Hub"
	CommitterEmail = "hub@guildhall.invalid"

	// Exact five Master Plan 9.2 trailer keys.
	TrailerCoAuthoredBy = "Co-authored-by"
	TrailerInitiatedBy  = "Guild-Hall-Initiated-By"
	TrailerThread       = "Guild-Hall-Thread"
	TrailerTurn         = "Guild-Hall-Turn"
	TrailerBackend      = "Guild-Hall-Backend"
)

var (
	turnIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	trailerLineRe = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9-]*):[ \t]+(.+)$`)
)

// CoSender identifies a member whose steered message joined a turn (Master Plan 9.1–9.2).
type CoSender struct {
	MemberID string `json:"member_id"`
	Name     string `json:"name"`
	Email    string `json:"email"`
}

// TurnCommitContext is the guildd-owned attribution record written to
// $GH/run/turns/<turn_id>/commit-context.json (Master Plan 9.2, Part 20 C10).
type TurnCommitContext struct {
	TurnID                string     `json:"turn_id"`
	ThreadID              string     `json:"thread_id"`
	ThreadSlug            string     `json:"thread_slug"`
	Private               bool       `json:"private"`
	RepositoryID          string     `json:"repository_id"`
	Branch                string     `json:"branch"`
	WorktreePath          string     `json:"worktree_path"`
	InitiatorID           string     `json:"initiator_id"`
	InitiatorName         string     `json:"initiator_name"`
	InitiatorEmail        string     `json:"initiator_email"`
	InitiatorFeishuOpenID string     `json:"initiator_feishu_open_id"`
	Cosenders             []CoSender `json:"cosenders,omitempty"`
	Backend               string     `json:"backend"`        // e.g. "hermes" or "hermes/coder"
	Role                  string     `json:"role,omitempty"` // e.g. "coder" (appended as backend/role when Backend has no '/')
	Model                 string     `json:"model"`          // e.g. "claude-sonnet-4-6"
	FencingToken          int64      `json:"fencing_token"`
}

// Trailer is a parsed RFC 822 / git commit trailer key-value pair.
type Trailer struct {
	Key   string
	Value string
}

// Line returns the canonical "Key: Value" trailer line.
func (t Trailer) Line() string {
	return t.Key + ": " + t.Value
}

// Validate checks that TurnCommitContext contains all required fields without control characters
// or path traversal sequences.
func (c TurnCommitContext) Validate() error {
	if !turnIDPattern.MatchString(c.TurnID) {
		return fmt.Errorf("%w: invalid turn_id %q", ErrInvalidArgument, c.TurnID)
	}
	if strings.TrimSpace(c.ThreadID) == "" {
		return fmt.Errorf("%w: thread_id is required", ErrInvalidArgument)
	}
	if strings.TrimSpace(c.InitiatorID) == "" {
		return fmt.Errorf("%w: initiator_id is required", ErrInvalidArgument)
	}
	if strings.TrimSpace(c.Backend) == "" {
		return fmt.Errorf("%w: backend is required", ErrInvalidArgument)
	}
	for _, s := range []string{
		c.TurnID, c.ThreadID, c.ThreadSlug, c.RepositoryID, c.Branch,
		c.InitiatorID, c.InitiatorName, c.InitiatorEmail, c.InitiatorFeishuOpenID,
		c.Backend, c.Role, c.Model,
	} {
		if hasForbiddenLineChars(s) {
			return fmt.Errorf("%w: control character in turn commit context field", ErrInvalidArgument)
		}
	}
	for i, cs := range c.Cosenders {
		if strings.TrimSpace(cs.Name) == "" || strings.TrimSpace(cs.Email) == "" {
			return fmt.Errorf("%w: cosender[%d] requires name and email", ErrInvalidArgument, i)
		}
		if hasForbiddenLineChars(cs.MemberID) || hasForbiddenLineChars(cs.Name) || hasForbiddenLineChars(cs.Email) {
			return fmt.Errorf("%w: control character in cosender[%d]", ErrInvalidArgument, i)
		}
	}
	return nil
}

// FormatInitiatedBy returns the Master Plan 9.2 Guild-Hall-Initiated-By value:
// `<email> (feishu:<open_id>)` (or graceful fallback for system accounts like `guildhall-hub`).
func (c TurnCommitContext) FormatInitiatedBy() string {
	email := strings.TrimSpace(c.InitiatorEmail)
	openID := strings.TrimSpace(c.InitiatorFeishuOpenID)
	id := strings.TrimSpace(c.InitiatorID)
	switch {
	case email != "" && openID != "":
		return fmt.Sprintf("%s (feishu:%s)", email, openID)
	case email != "":
		return email
	case openID != "":
		return fmt.Sprintf("%s (feishu:%s)", id, openID)
	default:
		return id
	}
}

// FormatThreadTrailer returns the Master Plan 9.2 Guild-Hall-Thread value:
// `private (<thread_id>)` for private threads, or `<thread-slug> (<thread_id>)` for shared threads.
func (c TurnCommitContext) FormatThreadTrailer() string {
	if c.Private {
		return fmt.Sprintf("private (%s)", strings.TrimSpace(c.ThreadID))
	}
	slug := strings.TrimSpace(c.ThreadSlug)
	if slug == "" {
		slug = strings.TrimSpace(c.ThreadID)
	}
	return fmt.Sprintf("%s (%s)", slug, strings.TrimSpace(c.ThreadID))
}

// FormatBackendTrailer returns the Master Plan 9.2 Guild-Hall-Backend value:
// `<backend>/<role> model=<model>` (or `<backend> model=<model>` if backend already carries a role
// or role is empty).
func (c TurnCommitContext) FormatBackendTrailer() string {
	backend := strings.TrimSpace(c.Backend)
	role := strings.TrimSpace(c.Role)
	if role != "" && !strings.Contains(backend, "/") {
		backend = backend + "/" + role
	}
	model := strings.TrimSpace(c.Model)
	if model == "" {
		return backend
	}
	return fmt.Sprintf("%s model=%s", backend, model)
}

// ExpectedTrailers returns the exact ordered Master Plan 9.2 trailer lines for this turn:
//  1. Co-authored-by: <Name> <<Email>> (one line per unique co-sender, if any)
//  2. Guild-Hall-Initiated-By: <email> (feishu:<open_id>)
//  3. Guild-Hall-Thread: <thread-slug> (<thread_id>)  [or "private (<thread_id>)"]
//  4. Guild-Hall-Turn: <turn_id>
//  5. Guild-Hall-Backend: <backend>/<role> model=<model>
func (c TurnCommitContext) ExpectedTrailers() []Trailer {
	out := make([]Trailer, 0, len(c.Cosenders)+4)
	seen := make(map[string]struct{}, len(c.Cosenders))
	for _, cs := range c.Cosenders {
		// Never duplicate the initiator or emit duplicate Co-authored-by lines.
		if cs.MemberID != "" && cs.MemberID == c.InitiatorID {
			continue
		}
		val := fmt.Sprintf("%s <%s>", strings.TrimSpace(cs.Name), strings.TrimSpace(cs.Email))
		dedupeKey := strings.ToLower(val)
		if cs.MemberID != "" {
			dedupeKey = "id:" + cs.MemberID
		}
		if _, dup := seen[dedupeKey]; dup {
			continue
		}
		seen[dedupeKey] = struct{}{}
		out = append(out, Trailer{Key: TrailerCoAuthoredBy, Value: val})
	}
	out = append(out,
		Trailer{Key: TrailerInitiatedBy, Value: c.FormatInitiatedBy()},
		Trailer{Key: TrailerThread, Value: c.FormatThreadTrailer()},
		Trailer{Key: TrailerTurn, Value: strings.TrimSpace(c.TurnID)},
		Trailer{Key: TrailerBackend, Value: c.FormatBackendTrailer()},
	)
	return out
}

// ExpectedTrailerLines returns ExpectedTrailers rendered as canonical "Key: Value" lines.
func (c TurnCommitContext) ExpectedTrailerLines() []string {
	ts := c.ExpectedTrailers()
	lines := make([]string, len(ts))
	for i, t := range ts {
		lines[i] = t.Line()
	}
	return lines
}

// ExecutorEnv builds the git author/committer and Guild Hall turn environment variables to pass to
// coding executors so commits carry the initiator as Author and Guild Hall Hub as Committer
// (Master Plan 9.2, Part 20 C10).
func ExecutorEnv(c TurnCommitContext, turnToken, internalURL string) map[string]string {
	authorName := strings.TrimSpace(c.InitiatorName)
	if authorName == "" {
		authorName = strings.TrimSpace(c.InitiatorID)
	}
	authorEmail := strings.TrimSpace(c.InitiatorEmail)
	if authorEmail == "" {
		authorEmail = CommitterEmail
	}
	env := map[string]string{
		"GIT_AUTHOR_NAME":     authorName,
		"GIT_AUTHOR_EMAIL":    authorEmail,
		"GIT_COMMITTER_NAME":  CommitterName,
		"GIT_COMMITTER_EMAIL": CommitterEmail,
		"GUILDHALL_TURN_ID":   c.TurnID,
	}
	if turnToken != "" {
		env["GUILDHALL_TURN_TOKEN"] = turnToken
	}
	if internalURL != "" {
		env["GUILDHALL_INTERNAL_URL"] = strings.TrimRight(internalURL, "/")
	}
	return env
}

// ParseTrailers extracts the git trailers from the final trailer paragraph of commitMessage,
// stripping `#` comment lines and anything after the git scissors line.
func ParseTrailers(commitMessage string) []Trailer {
	body := cleanCommitMessageLines(commitMessage)
	paraStart := finalParagraphStart(body)
	if paraStart <= 0 || paraStart >= len(body) {
		return nil
	}
	out := make([]Trailer, 0, len(body)-paraStart)
	for _, line := range body[paraStart:] {
		m := trailerLineRe.FindStringSubmatch(line)
		if m == nil {
			// A final paragraph that is not purely trailers is not a git trailer block.
			return nil
		}
		out = append(out, Trailer{Key: m[1], Value: strings.TrimSpace(m[2])})
	}
	return out
}

// VerifyCommitMessageTrailers verifies that commitMessage contains the exact Master Plan 9.2
// trailers for expected in its final trailer block, with no forged, duplicated, altered, or
// misplaced Guild-Hall-* or Co-authored-by trailers anywhere in the message.
func VerifyCommitMessageTrailers(commitMessage string, expected TurnCommitContext) error {
	if err := expected.Validate(); err != nil {
		return err
	}
	body := cleanCommitMessageLines(commitMessage)
	if len(body) == 0 {
		return &TrailerMismatchError{Detail: "empty commit message"}
	}
	paraStart := finalParagraphStart(body)
	if paraStart <= 0 {
		return &TrailerMismatchError{Detail: "missing blank line before trailer block"}
	}
	// Reject any forged/misplaced attribution line above the final trailer paragraph.
	for _, line := range body[:paraStart] {
		if isAttributionTrailerLine(line) {
			return &TrailerMismatchError{Detail: fmt.Sprintf("misplaced attribution trailer outside trailer block: %q", line)}
		}
	}
	// Every line in the final paragraph must be a valid trailer line.
	var got []string
	for _, line := range body[paraStart:] {
		if !trailerLineRe.MatchString(line) {
			return &TrailerMismatchError{Detail: fmt.Sprintf("non-trailer line %q in trailer block", line)}
		}
		if isAttributionTrailerLine(line) {
			got = append(got, line)
		}
	}
	want := expected.ExpectedTrailerLines()
	if len(got) != len(want) {
		return &TrailerMismatchError{
			Detail: fmt.Sprintf("attribution trailer count mismatch: got %d, want %d", len(got), len(want)),
		}
	}
	for i := range want {
		if got[i] != want[i] {
			return &TrailerMismatchError{
				Detail: fmt.Sprintf("trailer %d mismatch: got %q, want %q", i+1, got[i], want[i]),
			}
		}
	}
	return nil
}

// isAttributionTrailerLine reports whether line carries a Guild-Hall-* or Co-authored-by trailer key
// (matched case-insensitively so altered casing cannot slip past validation).
func isAttributionTrailerLine(line string) bool {
	colon := strings.IndexByte(line, ':')
	if colon <= 0 {
		return false
	}
	key := strings.ToLower(strings.TrimSpace(line[:colon]))
	return key == "co-authored-by" || strings.HasPrefix(key, "guild-hall-")
}

// cleanCommitMessageLines splits a commit message into lines, stripping \r, git scissors,
// `#` comments, and trailing blank lines.
func cleanCommitMessageLines(msg string) []string {
	raw := strings.Split(strings.ReplaceAll(msg, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		line = strings.TrimRight(line, "\r")
		if isScissorsLine(line) {
			break
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	for len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
		out = out[:len(out)-1]
	}
	return out
}

func isScissorsLine(line string) bool {
	if !strings.HasPrefix(line, "# ") {
		return false
	}
	rest := strings.TrimSpace(line[2:])
	return strings.HasPrefix(rest, "---") && strings.Contains(rest, ">8") && strings.HasSuffix(rest, "---")
}

// finalParagraphStart returns the starting index of the last non-empty paragraph in lines,
// or 0 if the message consists of a single paragraph without a preceding blank line.
func finalParagraphStart(lines []string) int {
	if len(lines) == 0 {
		return -1
	}
	i := len(lines) - 1
	for i >= 0 && strings.TrimSpace(lines[i]) != "" {
		i--
	}
	return i + 1
}

func hasForbiddenLineChars(s string) bool {
	return strings.ContainsAny(s, "\r\n\x00")
}
