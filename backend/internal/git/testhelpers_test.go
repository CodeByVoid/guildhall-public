package git_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/cleanup"
	"github.com/CodeByVoid/guildhall/backend/internal/git"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type testEnv struct {
	t       *testing.T
	hubRoot string
	store   *store.Store
	locks   *locks.Manager
	deleter *cleanup.Deleter
	audit   *audit.Log
	audSink *auditAdapter
	reg     *metrics.Registry
	metrics *git.PromMetrics
	svc     *git.Service
}

type auditAdapter struct {
	log    *audit.Log
	mu     sync.Mutex
	events []git.AuditEvent
}

func (a *auditAdapter) Record(ctx context.Context, ev git.AuditEvent) error {
	a.mu.Lock()
	a.events = append(a.events, ev)
	a.mu.Unlock()
	if a.log != nil {
		_, err := a.log.Append(ctx, audit.Entry{
			Actor:      ev.Actor,
			OnBehalfOf: ev.OnBehalfOf,
			Action:     ev.Action,
			Target:     ev.Target,
			Details:    ev.Detail,
		})
		return err
	}
	return nil
}

func (a *auditAdapter) Events() []git.AuditEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]git.AuditEvent, len(a.events))
	copy(out, a.events)
	return out
}

func newTestEnv(t *testing.T, caps limits.Caps, mutateOpts func(*git.Options)) *testEnv {
	t.Helper()
	ctx := context.Background()
	hubRoot := filepath.Join(t.TempDir(), "gh")
	if err := os.MkdirAll(hubRoot, 0o755); err != nil {
		t.Fatalf("mkdir hubRoot: %v", err)
	}
	sizes, err := store.SizesForProfile(string(caps.Name()))
	if err != nil {
		t.Fatalf("store.SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path: filepath.Join(hubRoot, "db", "guildhall.db"),
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	lm, err := locks.New(st, "boot_test_01", locks.Options{})
	if err != nil {
		t.Fatalf("locks.New: %v", err)
	}
	del, err := cleanup.NewDeleter(cleanup.DeleterOptions{HubRoot: hubRoot})
	if err != nil {
		t.Fatalf("cleanup.NewDeleter: %v", err)
	}
	audLog, err := audit.Open(st, audit.Options{SegmentFsync: -1})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = audLog.Close() })
	audSink := &auditAdapter{log: audLog}

	reg := metrics.NewRegistry(metrics.Options{BootID: "boot_test_01", Profile: string(caps.Name()), Version: "test"})
	pm, err := git.RegisterMetrics(reg)
	if err != nil {
		t.Fatalf("git.RegisterMetrics: %v", err)
	}

	opts := git.Options{
		HubRoot: hubRoot,
		Store:   st,
		Caps:    caps,
		Locks:   lm,
		Deleter: del,
		Audit:   audSink,
		Metrics: pm,
	}
	if mutateOpts != nil {
		mutateOpts(&opts)
	}
	svc, err := git.New(opts)
	if err != nil {
		t.Fatalf("git.New: %v", err)
	}
	t.Cleanup(svc.Close)

	return &testEnv{
		t:       t,
		hubRoot: svc.HubRoot(),
		store:   st,
		locks:   lm,
		deleter: del,
		audit:   audLog,
		audSink: audSink,
		reg:     reg,
		metrics: pm,
		svc:     svc,
	}
}

// initBareRemote creates a real temporary bare git remote on disk seeded with an initial commit
// on branch `main` (containing optional extra files such as guild.yaml).
func initBareRemote(t *testing.T, extraFiles map[string]string) (remotePath string, initialSHA string) {
	t.Helper()
	base := t.TempDir()
	remotePath = filepath.Join(base, "origin.git")
	seedDir := filepath.Join(base, "seed")

	mustRunGit(t, "", nil, "init", "--bare", "-b", "main", remotePath)
	mustRunGit(t, "", nil, "init", "-b", "main", seedDir)
	mustRunGit(t, seedDir, nil, "config", "user.name", "Seed Author")
	mustRunGit(t, seedDir, nil, "config", "user.email", "seed@example.com")

	if err := os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("# Guild Hall Test Repo\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	for rel, content := range extraFiles {
		p := filepath.Join(seedDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	mustRunGit(t, seedDir, nil, "add", ".")
	mustRunGit(t, seedDir, nil, "commit", "-m", "chore: initial seed commit")
	mustRunGit(t, seedDir, nil, "remote", "add", "origin", remotePath)
	mustRunGit(t, seedDir, nil, "push", "-u", "origin", "main")
	initialSHA = strings.TrimSpace(mustRunGit(t, seedDir, nil, "rev-parse", "HEAD"))
	return remotePath, initialSHA
}

// pushUpstreamCommit clones remotePath into a fresh scratch dir, commits file=content on main,
// pushes to remotePath, and returns the new commit SHA.
func pushUpstreamCommit(t *testing.T, remotePath, relPath, content, message string) string {
	t.Helper()
	scratch := filepath.Join(t.TempDir(), "upstream")
	mustRunGit(t, "", nil, "clone", remotePath, scratch)
	mustRunGit(t, scratch, nil, "config", "user.name", "Upstream Dev")
	mustRunGit(t, scratch, nil, "config", "user.email", "upstream@example.com")

	full := filepath.Join(scratch, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir upstream file: %v", err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write upstream file: %v", err)
	}
	mustRunGit(t, scratch, nil, "add", relPath)
	mustRunGit(t, scratch, nil, "commit", "-m", message)
	mustRunGit(t, scratch, nil, "push", "origin", "main")
	return strings.TrimSpace(mustRunGit(t, scratch, nil, "rev-parse", "HEAD"))
}

func runGitCmd(dir string, extraEnv map[string]string, args ...string) (stdout, stderr string, err error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func mustRunGit(t *testing.T, dir string, extraEnv map[string]string, args ...string) string {
	t.Helper()
	out, errOut, err := runGitCmd(dir, extraEnv, args...)
	if err != nil {
		t.Fatalf("git %s failed: %v\nstdout: %s\nstderr: %s", strings.Join(args, " "), err, out, errOut)
	}
	return out
}

func seedMemberAndThread(t *testing.T, st *store.Store, projectID, threadID, visibility, memberID, feishuOpenID, name, email string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT OR IGNORE INTO organization (id, name, kind, created_at)
			VALUES ('org_01TEST', 'Test Org', 'company', ?)`, now); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT OR IGNORE INTO member (id, feishu_open_id, name, language, git_name, git_email, status)
			VALUES (?, ?, ?, 'zh-Hans', ?, ?, 'active')`,
			memberID, feishuOpenID, name, name, email); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT OR IGNORE INTO project (id, org_id, name, stage, default_backend, created_at)
			VALUES (?, 'org_01TEST', ?, 'dev', 'hermes', ?)`,
			projectID, projectID, now); err != nil {
			return err
		}
		if threadID != "" {
			if _, err := w.ExecContext(ctx, `
				INSERT OR IGNORE INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
				VALUES (?, ?, ?, ?, 'Site fixes', 'open', ?, ?)`,
				threadID, projectID, visibility, memberID, now, now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seedMemberAndThread: %v", err)
	}
}

func writeWorktreeFile(t *testing.T, wtPath, relPath, content string) {
	t.Helper()
	full := filepath.Join(wtPath, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", relPath, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", relPath, err)
	}
}
