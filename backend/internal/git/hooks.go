package git

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	hookPrepareCommitMsg = "prepare-commit-msg"
	hookCommitMsg        = "commit-msg"
	hookPostCommit       = "post-commit"
	hookPrePush          = "pre-push"
)

// TurnContextHandle is returned by BeginTurnCommitContext so turn runners and tests can inspect
// the active turn's context file path, HMAC authentication token, and executor environment.
type TurnContextHandle struct {
	TurnID       string
	ContextPath  string
	TrailersPath string
	TurnToken    string
	InternalURL  string
	Context      TurnCommitContext
}

// Env returns the executor environment variables for this turn (GIT_AUTHOR_*, GIT_COMMITTER_*,
// GUILDHALL_TURN_ID, GUILDHALL_TURN_TOKEN, and GUILDHALL_INTERNAL_URL when configured).
func (h TurnContextHandle) Env() map[string]string {
	return ExecutorEnv(h.Context, h.TurnToken, h.InternalURL)
}

type storedCommitContext struct {
	TurnCommitContext
	Trailers   []string `json:"trailers"`
	HMACSHA256 string   `json:"hmac_sha256"`
}

// HooksDir returns the canonical directory where Guild Hall installs git hooks ($GH/hooks).
func (s *Service) HooksDir() string {
	return filepath.Join(s.hubRoot, "hooks")
}

// ensureHookKey loads or atomically generates the hub-local HMAC key at $GH/run/hooks.key (0600).
func (s *Service) ensureHookKey() (string, error) {
	runDir := filepath.Join(s.hubRoot, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return "", fmt.Errorf("git: create run dir: %w", err)
	}
	keyPath := filepath.Join(runDir, "hooks.key")
	if raw, err := os.ReadFile(keyPath); err == nil {
		trimmed := strings.TrimSpace(string(raw))
		if len(trimmed) >= 32 {
			return trimmed, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("git: read hooks key: %w", err)
	}

	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("git: generate hooks key: %w", err)
	}
	hexKey := hex.EncodeToString(buf)
	if err := writeFileAtomic(keyPath, []byte(hexKey+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("git: write hooks key: %w", err)
	}
	return hexKey, nil
}

// computeHookHMAC returns hex(HMAC-SHA256(hookKey, data)) matching `openssl dgst -sha256 -hmac <hookKey>`.
func (s *Service) computeHookHMAC(data []byte) string {
	mac := hmac.New(sha256.New, []byte(s.hookKey))
	_, _ = mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyTurnToken checks whether token matches the HMAC-signed turn token for turnID.
func (s *Service) VerifyTurnToken(turnID, token string) bool {
	if !turnIDPattern.MatchString(turnID) || token == "" {
		return false
	}
	expected := s.signTurnToken(turnID)
	return subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1
}

func (s *Service) signTurnToken(turnID string) string {
	return s.computeHookHMAC([]byte("turn-token:" + turnID))
}

// InstallHooks writes the four Guild Hall git hook scripts (prepare-commit-msg, commit-msg,
// post-commit, pre-push) into $GH/hooks/ with executable permissions (0755).
func (s *Service) InstallHooks() error {
	hooksDir := s.HooksDir()
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		return fmt.Errorf("git: create hooks dir: %w", err)
	}
	scripts := map[string]string{
		hookPrepareCommitMsg: renderPrepareCommitMsgHook(s.hubRoot),
		hookCommitMsg:        renderCommitMsgHook(s.hubRoot),
		hookPostCommit:       renderPostCommitHook(s.hubRoot),
		hookPrePush:          renderPrePushHook(),
	}
	for name, body := range scripts {
		p := filepath.Join(hooksDir, name)
		if err := writeFileAtomic(p, []byte(body), 0o755); err != nil {
			return fmt.Errorf("git: install hook %s: %w", name, err)
		}
	}
	return nil
}

// BeginTurnCommitContext writes the hub-owned turn attribution files under
// $GH/run/turns/<turn_id>/ (mode 0600 inside mode 0700 dir) and registers the active turn for
// the turn's worktree so prepare-commit-msg, commit-msg, and post-commit can authenticate and
// enforce Master Plan 9.2 trailers.
func (s *Service) BeginTurnCommitContext(ctx context.Context, tc TurnCommitContext) (TurnContextHandle, error) {
	if err := tc.Validate(); err != nil {
		return TurnContextHandle{}, err
	}
	if strings.TrimSpace(tc.WorktreePath) == "" {
		return TurnContextHandle{}, fmt.Errorf("%w: worktree_path is required", ErrInvalidArgument)
	}
	canonWT, err := canonicalPath(tc.WorktreePath)
	if err != nil {
		return TurnContextHandle{}, fmt.Errorf("git: canonicalize worktree path %q: %w", tc.WorktreePath, err)
	}
	tc.WorktreePath = canonWT

	turnsRoot := filepath.Join(s.hubRoot, "run", "turns")
	turnDir := filepath.Join(turnsRoot, tc.TurnID)
	if err := os.MkdirAll(turnDir, 0o700); err != nil {
		return TurnContextHandle{}, fmt.Errorf("git: create turn context dir: %w", err)
	}

	trailerLines := tc.ExpectedTrailerLines()
	trailersBytes := []byte(strings.Join(trailerLines, "\n") + "\n")
	trailersHMAC := s.computeHookHMAC(trailersBytes)

	turnToken := s.signTurnToken(tc.TurnID)
	internalURL := s.internalURL()

	// commit-meta.env uses TAB-separated key=value lines (never eval'd by the shell) and is
	// HMAC-protected against tampering.
	metaLines := []string{
		"TURN_ID=" + tc.TurnID,
		"WORKTREE_PATH=" + tc.WorktreePath,
		"REPOSITORY_ID=" + tc.RepositoryID,
		"THREAD_ID=" + tc.ThreadID,
		"BRANCH=" + tc.Branch,
		"INTERNAL_URL=" + internalURL,
		"TURN_TOKEN=" + turnToken,
	}
	metaBytes := []byte(strings.Join(metaLines, "\n") + "\n")
	metaHMAC := s.computeHookHMAC(metaBytes)

	stored := storedCommitContext{
		TurnCommitContext: tc,
		Trailers:          trailerLines,
		HMACSHA256:        trailersHMAC,
	}
	jsonBytes, err := json.MarshalIndent(stored, "", "  ")
	if err != nil {
		return TurnContextHandle{}, fmt.Errorf("git: marshal commit-context.json: %w", err)
	}
	jsonBytes = append(jsonBytes, '\n')

	contextPath := filepath.Join(turnDir, "commit-context.json")
	trailersPath := filepath.Join(turnDir, "commit-trailers")
	trailersHMACPath := filepath.Join(turnDir, "commit-trailers.hmac")
	metaPath := filepath.Join(turnDir, "commit-meta.env")
	metaHMACPath := filepath.Join(turnDir, "commit-meta.hmac")

	if err := writeFileAtomic(contextPath, jsonBytes, 0o600); err != nil {
		return TurnContextHandle{}, fmt.Errorf("git: write commit-context.json: %w", err)
	}
	if err := writeFileAtomic(trailersPath, trailersBytes, 0o600); err != nil {
		return TurnContextHandle{}, fmt.Errorf("git: write commit-trailers: %w", err)
	}
	if err := writeFileAtomic(trailersHMACPath, []byte(trailersHMAC+"\n"), 0o600); err != nil {
		return TurnContextHandle{}, fmt.Errorf("git: write commit-trailers.hmac: %w", err)
	}
	if err := writeFileAtomic(metaPath, metaBytes, 0o600); err != nil {
		return TurnContextHandle{}, fmt.Errorf("git: write commit-meta.env: %w", err)
	}
	if err := writeFileAtomic(metaHMACPath, []byte(metaHMAC+"\n"), 0o600); err != nil {
		return TurnContextHandle{}, fmt.Errorf("git: write commit-meta.hmac: %w", err)
	}

	s.turnMu.Lock()
	s.activeTurns[tc.TurnID] = tc
	s.worktreeTurns[tc.WorktreePath] = tc.TurnID
	mapErr := s.writeActiveWorktreeMapLocked()
	s.turnMu.Unlock()
	if mapErr != nil {
		return TurnContextHandle{}, mapErr
	}

	return TurnContextHandle{
		TurnID:       tc.TurnID,
		ContextPath:  contextPath,
		TrailersPath: trailersPath,
		TurnToken:    turnToken,
		InternalURL:  internalURL,
		Context:      tc,
	}, nil
}

// EndTurnCommitContext removes the active turn mapping and cleans up $GH/run/turns/<turn_id>
// without ever calling os.RemoveAll.
func (s *Service) EndTurnCommitContext(ctx context.Context, turnID string) error {
	if !turnIDPattern.MatchString(turnID) {
		return fmt.Errorf("%w: invalid turn_id %q", ErrInvalidArgument, turnID)
	}

	s.turnMu.Lock()
	if tc, ok := s.activeTurns[turnID]; ok {
		if s.worktreeTurns[tc.WorktreePath] == turnID {
			delete(s.worktreeTurns, tc.WorktreePath)
		}
		delete(s.activeTurns, turnID)
	} else {
		for wt, tid := range s.worktreeTurns {
			if tid == turnID {
				delete(s.worktreeTurns, wt)
			}
		}
	}
	mapErr := s.writeActiveWorktreeMapLocked()
	s.turnMu.Unlock()

	turnDir := filepath.Join(s.hubRoot, "run", "turns", turnID)
	var cleanErr error
	if s.deleter != nil {
		if err := s.deleter.Delete(ctx, turnDir); err != nil && !errors.Is(err, os.ErrNotExist) {
			cleanErr = fmt.Errorf("git: cleanup turn context dir: %w", err)
		}
	} else {
		for _, name := range []string{
			"commit-context.json",
			"commit-trailers",
			"commit-trailers.hmac",
			"commit-meta.env",
			"commit-meta.hmac",
		} {
			if err := os.Remove(filepath.Join(turnDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				cleanErr = errors.Join(cleanErr, err)
			}
		}
		if err := os.Remove(turnDir); err != nil && !errors.Is(err, os.ErrNotExist) {
			cleanErr = errors.Join(cleanErr, err)
		}
	}
	return errors.Join(mapErr, cleanErr)
}

// clearWorktreeTurnContext clears any active turn context associated with canonWT.
func (s *Service) clearWorktreeTurnContext(ctx context.Context, canonWT string) {
	s.turnMu.RLock()
	turnID := s.worktreeTurns[canonWT]
	s.turnMu.RUnlock()
	if turnID != "" {
		_ = s.EndTurnCommitContext(ctx, turnID)
	}
}

// loadTurnCommitContext returns the verified TurnCommitContext for turnID from memory or disk.
func (s *Service) loadTurnCommitContext(turnID string) (TurnCommitContext, error) {
	if !turnIDPattern.MatchString(turnID) {
		return TurnCommitContext{}, fmt.Errorf("%w: invalid turn_id %q", ErrInvalidArgument, turnID)
	}
	s.turnMu.RLock()
	if tc, ok := s.activeTurns[turnID]; ok {
		s.turnMu.RUnlock()
		return tc, nil
	}
	s.turnMu.RUnlock()

	turnDir := filepath.Join(s.hubRoot, "run", "turns", turnID)
	rawJSON, err := os.ReadFile(filepath.Join(turnDir, "commit-context.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return TurnCommitContext{}, fmt.Errorf("%w: turn context %s", ErrNotFound, turnID)
		}
		return TurnCommitContext{}, fmt.Errorf("git: read commit-context.json for %s: %w", turnID, err)
	}
	var stored storedCommitContext
	if err := json.Unmarshal(rawJSON, &stored); err != nil {
		return TurnCommitContext{}, fmt.Errorf("git: parse commit-context.json for %s: %w", turnID, err)
	}
	if err := stored.Validate(); err != nil {
		return TurnCommitContext{}, err
	}
	// Verify HMAC matches the canonical trailers to detect tampering on disk.
	trailersBytes := []byte(strings.Join(stored.ExpectedTrailerLines(), "\n") + "\n")
	wantMAC := s.computeHookHMAC(trailersBytes)
	if subtle.ConstantTimeCompare([]byte(stored.HMACSHA256), []byte(wantMAC)) != 1 {
		return TurnCommitContext{}, fmt.Errorf("%w: commit-context.json HMAC mismatch for %s", ErrInvalidTrailer, turnID)
	}
	return stored.TurnCommitContext, nil
}

func (s *Service) writeActiveWorktreeMapLocked() error {
	turnsRoot := filepath.Join(s.hubRoot, "run", "turns")
	if err := os.MkdirAll(turnsRoot, 0o700); err != nil {
		return fmt.Errorf("git: create run/turns dir: %w", err)
	}
	keys := make([]string, 0, len(s.worktreeTurns))
	for wt := range s.worktreeTurns {
		keys = append(keys, wt)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, wt := range keys {
		b.WriteString(wt)
		b.WriteByte('\t')
		b.WriteString(s.worktreeTurns[wt])
		b.WriteByte('\n')
	}
	mapPath := filepath.Join(turnsRoot, "active-worktrees.tsv")
	if err := writeFileAtomic(mapPath, []byte(b.String()), 0o600); err != nil {
		return fmt.Errorf("git: write active-worktrees.tsv: %w", err)
	}
	return nil
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func renderHookCommon(hubRoot string) string {
	return fmt.Sprintf(`HUB_ROOT=%s
RUN_DIR="$HUB_ROOT/run"
TURNS_DIR="$RUN_DIR/turns"
KEY_FILE="$RUN_DIR/hooks.key"
ACTIVE_MAP="$TURNS_DIR/active-worktrees.tsv"

resolve_turn_context() {
  WT_RAW=$(git rev-parse --show-toplevel 2>/dev/null || true)
  if [ -z "$WT_RAW" ]; then
    echo "guildhall $HOOK_NAME: not inside a git worktree" >&2
    return 1
  fi
  WT_TOP=$(cd "$WT_RAW" && pwd -P)

  TURN_ID="${GUILDHALL_TURN_ID:-}"
  if [ -n "$TURN_ID" ]; then
    case "$TURN_ID" in
      *[!A-Za-z0-9_-]*)
        echo "guildhall $HOOK_NAME: invalid GUILDHALL_TURN_ID" >&2
        return 1
        ;;
    esac
  else
    if [ -f "$ACTIVE_MAP" ]; then
      TURN_ID=$(awk -F '\t' -v wt="$WT_TOP" '$1 == wt { print $2; exit }' "$ACTIVE_MAP")
    fi
  fi

  if [ -z "$TURN_ID" ]; then
    echo "guildhall $HOOK_NAME: no active Guild Hall turn for worktree $WT_TOP" >&2
    return 1
  fi

  TURN_DIR="$TURNS_DIR/$TURN_ID"
  TRAILERS_FILE="$TURN_DIR/commit-trailers"
  TRAILERS_HMAC_FILE="$TURN_DIR/commit-trailers.hmac"
  META_FILE="$TURN_DIR/commit-meta.env"
  META_HMAC_FILE="$TURN_DIR/commit-meta.hmac"

  if [ ! -f "$TRAILERS_FILE" ] || [ ! -f "$TRAILERS_HMAC_FILE" ] || [ ! -f "$META_FILE" ] || [ ! -f "$META_HMAC_FILE" ] || [ ! -f "$KEY_FILE" ]; then
    echo "guildhall $HOOK_NAME: missing turn commit context for $TURN_ID" >&2
    return 1
  fi

  verify_hmac "$META_FILE" "$META_HMAC_FILE" || {
    echo "guildhall $HOOK_NAME: turn commit metadata HMAC verification failed" >&2
    return 1
  }
  verify_hmac "$TRAILERS_FILE" "$TRAILERS_HMAC_FILE" || {
    echo "guildhall $HOOK_NAME: turn commit trailers HMAC verification failed" >&2
    return 1
  }

  META_WORKTREE_PATH=$(read_meta_key "WORKTREE_PATH")
  if [ "$META_WORKTREE_PATH" != "$WT_TOP" ]; then
    echo "guildhall $HOOK_NAME: turn $TURN_ID is not bound to worktree $WT_TOP" >&2
    return 1
  fi
  return 0
}

verify_hmac() {
  f="$1"
  mf="$2"
  key=$(tr -d '\r\n' < "$KEY_FILE")
  want=$(tr -d ' \t\r\n' < "$mf")
  got=$(openssl dgst -sha256 -hmac "$key" "$f" 2>/dev/null | awk '{print $NF}')
  [ -n "$got" ] && [ "$got" = "$want" ]
}

read_meta_key() {
  k="$1"
  awk -v key="$k=" 'index($0, key) == 1 { print substr($0, length(key) + 1); exit }' "$META_FILE"
}
`, shellSingleQuote(hubRoot))
}

func renderPrepareCommitMsgHook(hubRoot string) string {
	return "#!/bin/sh\nset -eu\nHOOK_NAME=\"prepare-commit-msg\"\n" +
		renderHookCommon(hubRoot) + `
MSG_FILE="${1:-}"
if [ -z "$MSG_FILE" ] || [ ! -f "$MSG_FILE" ]; then
  echo "guildhall prepare-commit-msg: commit message file missing" >&2
  exit 1
fi

resolve_turn_context || exit 1

TMP_FILE="${MSG_FILE}.gh.$$"
trap 'rm -f "$TMP_FILE"' EXIT INT TERM

awk '
NR == FNR {
  sub(/\r$/, "")
  if ($0 != "") {
    exp_n++
    exp_lines[exp_n] = $0
  }
  next
}
{
  sub(/\r$/, "")
  raw_n++
  raw[raw_n] = $0
}
END {
  # Find whether any Guild-Hall-* or Co-authored-by trailer already exists outside comments/scissors.
  scissors = 0
  has_attr = 0
  for (i = 1; i <= raw_n; i++) {
    line = raw[i]
    if (line ~ /^# -+ >8 -+$/) {
      scissors = 1
    }
    if (scissors || line ~ /^#/) {
      continue
    }
    low = tolower(line)
    if (low ~ /^guild-hall-[a-z0-9-]*:/ || low ~ /^co-authored-by:/) {
      has_attr = 1
      break
    }
  }

  # If attribution trailers are already present (either valid same-turn amend or a forged trailer
  # injected via -m), leave the message untouched so amend is idempotent and commit-msg rejects forgeries.
  if (has_attr) {
    for (i = 1; i <= raw_n; i++) {
      print raw[i]
    }
    exit 0
  }

  # Split message into body (up to last non-comment, non-blank line before trailing comments/scissors)
  # and trailing comments.
  first_comment = raw_n + 1
  for (i = 1; i <= raw_n; i++) {
    if (raw[i] ~ /^#/) {
      # Check if all remaining lines are comments or blank lines (trailing git comment block).
      all_tail = 1
      for (j = i; j <= raw_n; j++) {
        if (raw[j] !~ /^#/ && raw[j] !~ /^[ \t]*$/) {
          all_tail = 0
          break
        }
      }
      if (all_tail) {
        first_comment = i
        break
      }
    }
  }

  body_end = first_comment - 1
  while (body_end > 0 && raw[body_end] ~ /^[ \t]*$/) {
    body_end--
  }

  # Determine whether the last paragraph of the body is already a pure trailer paragraph
  # preceded by a blank line (so we append directly to it without inserting an extra blank line).
  append_directly = 0
  if (body_end > 0) {
    p = body_end
    while (p > 0 && raw[p] !~ /^[ \t]*$/) {
      p--
    }
    para_start = p + 1
    if (para_start > 1) {
      all_trailers = 1
      for (i = para_start; i <= body_end; i++) {
        if (raw[i] !~ /^[A-Za-z0-9][A-Za-z0-9-]*:[ \t]+/) {
          all_trailers = 0
          break
        }
      }
      if (all_trailers) {
        append_directly = 1
      }
    }
  }

  if (body_end == 0) {
    print ""
    print ""
  } else {
    for (i = 1; i <= body_end; i++) {
      print raw[i]
    }
    if (!append_directly) {
      print ""
    }
  }

  for (i = 1; i <= exp_n; i++) {
    print exp_lines[i]
  }

  if (first_comment <= raw_n) {
    print ""
    for (i = first_comment; i <= raw_n; i++) {
      print raw[i]
    }
  }
}
' "$TRAILERS_FILE" "$MSG_FILE" > "$TMP_FILE"

mv "$TMP_FILE" "$MSG_FILE"
trap - EXIT INT TERM
`
}

func renderCommitMsgHook(hubRoot string) string {
	return "#!/bin/sh\nset -eu\nHOOK_NAME=\"commit-msg\"\n" +
		renderHookCommon(hubRoot) + `
MSG_FILE="${1:-}"
if [ -z "$MSG_FILE" ] || [ ! -f "$MSG_FILE" ]; then
  echo "guildhall commit-msg: commit message file missing" >&2
  exit 1
fi

resolve_turn_context || exit 1

ERR_OUT=$(awk '
NR == FNR {
  sub(/\r$/, "")
  if ($0 != "") {
    exp_n++
    exp_lines[exp_n] = $0
  }
  next
}
{
  sub(/\r$/, "")
  if (scissors) {
    next
  }
  if ($0 ~ /^# -+ >8 -+$/) {
    scissors = 1
    next
  }
  if ($0 ~ /^#/) {
    next
  }
  msg_n++
  msg[msg_n] = $0
}
END {
  while (msg_n > 0 && msg[msg_n] ~ /^[ \t]*$/) {
    msg_n--
  }
  if (msg_n == 0) {
    print "guildhall commit-msg: empty commit message"
    exit 1
  }

  p = msg_n
  while (p > 0 && msg[p] !~ /^[ \t]*$/) {
    p--
  }
  para_start = p + 1
  if (para_start <= 1) {
    print "guildhall commit-msg: missing blank line before Guild Hall trailers"
    exit 1
  }

  # Reject any forged or misplaced Guild-Hall-* / Co-authored-by trailer above the final paragraph.
  for (i = 1; i < para_start; i++) {
    low = tolower(msg[i])
    if (low ~ /^guild-hall-[a-z0-9-]*:/ || low ~ /^co-authored-by:/) {
      print "guildhall commit-msg: forged or misplaced trailer outside trailer block: " msg[i]
      exit 1
    }
  }

  # Validate final trailer paragraph and collect attribution trailers.
  got_n = 0
  for (i = para_start; i <= msg_n; i++) {
    if (msg[i] !~ /^[A-Za-z0-9][A-Za-z0-9-]*:[ \t]+/) {
      print "guildhall commit-msg: non-trailer line in trailer block: " msg[i]
      exit 1
    }
    low = tolower(msg[i])
    if (low ~ /^guild-hall-[a-z0-9-]*:/ || low ~ /^co-authored-by:/) {
      got_n++
      got[got_n] = msg[i]
    }
  }

  if (got_n != exp_n) {
    print "guildhall commit-msg: trailer count mismatch (got " got_n ", expected " exp_n ")"
    exit 1
  }
  for (i = 1; i <= exp_n; i++) {
    if (got[i] != exp_lines[i]) {
      print "guildhall commit-msg: forged or altered trailer: got [" got[i] "] expected [" exp_lines[i] "]"
      exit 1
    }
  }
  exit 0
}
' "$TRAILERS_FILE" "$MSG_FILE") || {
  echo "$ERR_OUT" >&2
  exit 1
}
`
}

func renderPostCommitHook(hubRoot string) string {
	return "#!/bin/sh\nset -eu\nHOOK_NAME=\"post-commit\"\n" +
		renderHookCommon(hubRoot) + `
resolve_turn_context || exit 0

INTERNAL_URL="${GUILDHALL_INTERNAL_URL:-}"
if [ -z "$INTERNAL_URL" ]; then
  INTERNAL_URL=$(read_meta_key "INTERNAL_URL")
fi
if [ -z "$INTERNAL_URL" ]; then
  exit 0
fi

TOKEN="${GUILDHALL_TURN_TOKEN:-}"
if [ -z "$TOKEN" ]; then
  TOKEN=$(read_meta_key "TURN_TOKEN")
fi
if [ -z "$TOKEN" ]; then
  exit 0
fi

if ! command -v curl >/dev/null 2>&1; then
  exit 0
fi

SHA=$(git rev-parse HEAD 2>/dev/null || true)
if [ -z "$SHA" ]; then
  exit 0
fi

curl -fsS --max-time 5 \
  -X POST \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $TOKEN" \
  -d "{\"sha\":\"$SHA\",\"turn_id\":\"$TURN_ID\"}" \
  "${INTERNAL_URL%/}/internal/git/v1/RecordCommit" >/dev/null || {
    echo "guildhall post-commit: warning: failed to record commit $SHA with guildd" >&2
  }
exit 0
`
}

func renderPrePushHook() string {
	return `#!/bin/sh
echo "guildhall: push through Guild Hall (use git.push)" >&2
exit 1
`
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".gh-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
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
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanupTmp = false
	return nil
}

// canonicalPath resolves symlinks on the longest existing prefix of p so Go paths match shell
// `pwd -P` on macOS (/var -> /private/var) and Linux.
func canonicalPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(eval), nil
	}
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if eval, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{filepath.Clean(eval)}, tail...)
			return filepath.Clean(filepath.Join(parts...)), nil
		}
	}
}
