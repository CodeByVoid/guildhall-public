//go:build unix

package acp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
)

// ExecLauncher runs an ACP agent binary (e.g. `agy acp`) in its own Unix process group
// (`Setpgid: true`), injecting non-secret env plus redacted `*secrets.Secrets` strictly via
// `cmd.Env`, and tearing down the entire process group via negative-PGID signals (Master Plan C5).
type ExecLauncher struct {
	Binary    string        // fallback binary when spec.Binary is empty
	Args      []string      // fallback args when spec.Args is empty
	ExtraArgs []string      // optional extra flags appended to args
	KillGrace time.Duration // default adapters.DefaultKillGrace (5 s)
}

var _ ProcessLauncher = (*ExecLauncher)(nil)

// Start spawns the ACP agent subprocess in its own process group.
func (e *ExecLauncher) Start(_ context.Context, spec ProcessStartSpec) (Process, error) {
	bin := strings.TrimSpace(spec.Binary)
	if bin == "" {
		bin = strings.TrimSpace(e.Binary)
	}
	if bin == "" {
		return nil, errors.New("acp: agent binary is required")
	}
	args := make([]string, 0, len(spec.Args)+len(e.Args)+len(e.ExtraArgs))
	if len(spec.Args) > 0 {
		args = append(args, spec.Args...)
	} else if len(e.Args) > 0 {
		args = append(args, e.Args...)
	}
	args = append(args, e.ExtraArgs...)

	cmd := exec.Command(bin, args...)
	if strings.TrimSpace(spec.WorkDir) != "" {
		cmd.Dir = spec.WorkDir
	} else if strings.TrimSpace(spec.HomeDir) != "" {
		cmd.Dir = spec.HomeDir
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = buildEnvSlice(spec.Env, spec.Secrets)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("acp: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("acp: stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("acp: stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("acp: start %s: %w", bin, err)
	}

	grace := e.KillGrace
	if grace <= 0 {
		grace = adapters.DefaultKillGrace
	}

	p := &execProcess{
		pid:      cmd.Process.Pid,
		stdin:    stdin,
		stdout:   stdout,
		stderr:   stderr,
		grace:    grace,
		waitDone: make(chan struct{}),
	}
	go func() {
		p.waitErr = cmd.Wait()
		close(p.waitDone)
	}()
	return p, nil
}

type execProcess struct {
	pid      int
	stdin    io.WriteCloser
	stdout   io.ReadCloser
	stderr   io.ReadCloser
	grace    time.Duration
	waitDone chan struct{}
	waitErr  error
	killOnce sync.Once
}

func (p *execProcess) PID() int              { return p.pid }
func (p *execProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *execProcess) Stdout() io.ReadCloser { return p.stdout }
func (p *execProcess) Stderr() io.ReadCloser { return p.stderr }

// Kill terminates the entire process group (`SIGTERM`, grace window, `SIGKILL`) so no child
// or grandchild processes survive stop, eviction, or hibernation (Master Plan C5, WP-303).
func (p *execProcess) Kill(ctx context.Context) error {
	if p.pid <= 0 {
		return nil
	}
	var killErr error
	p.killOnce.Do(func() {
		_ = p.stdin.Close()
		if err := syscall.Kill(-p.pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			killErr = err
		}
		timer := time.NewTimer(p.grace)
		defer timer.Stop()
		if ctx == nil {
			ctx = context.Background()
		}
		select {
		case <-p.waitDone:
		case <-timer.C:
			if err := syscall.Kill(-p.pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) && killErr == nil {
				killErr = err
			}
			<-p.waitDone
		case <-ctx.Done():
			_ = syscall.Kill(-p.pid, syscall.SIGKILL)
			<-p.waitDone
			if killErr == nil {
				killErr = ctx.Err()
			}
		}
	})
	<-p.waitDone
	return killErr
}

// Wait blocks until the subprocess exits and returns its exit error. Safe to call multiple times.
func (p *execProcess) Wait() error {
	<-p.waitDone
	return p.waitErr
}

func buildEnvSlice(env map[string]string, sec interface{ ApplyEnv([]string) []string }) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	base := make([]string, 0, len(keys))
	for _, k := range keys {
		base = append(base, k+"="+env[k])
	}
	if sec == nil {
		return base
	}
	return sec.ApplyEnv(base)
}
