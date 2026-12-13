//go:build !unix

package codex

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
)

// ExecLauncher runs `codex app-server` on non-Unix platforms.
type ExecLauncher struct {
	Binary    string
	ExtraArgs []string
	KillGrace time.Duration
}

var _ ProcessLauncher = (*ExecLauncher)(nil)

func (e *ExecLauncher) Start(_ context.Context, spec ProcessStartSpec) (Process, error) {
	bin := strings.TrimSpace(e.Binary)
	if bin == "" {
		bin = "codex"
	}
	args := make([]string, 0, len(spec.Args)+len(e.ExtraArgs))
	if len(spec.Args) == 0 {
		args = append(args, "app-server")
	} else {
		args = append(args, spec.Args...)
	}
	args = append(args, e.ExtraArgs...)

	cmd := exec.Command(bin, args...)
	if strings.TrimSpace(spec.HomeDir) != "" {
		cmd.Dir = spec.HomeDir
	}
	cmd.Env = buildEnvSlice(spec.Env, spec.Secrets)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("codex: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("codex: stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("codex: stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("codex: start %s: %w", bin, err)
	}
	grace := e.KillGrace
	if grace <= 0 {
		grace = adapters.DefaultKillGrace
	}
	p := &execProcess{
		cmd:      cmd,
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
	cmd      *exec.Cmd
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
func (p *execProcess) Kill(_ context.Context) error {
	var err error
	p.killOnce.Do(func() {
		_ = p.stdin.Close()
		err = p.cmd.Process.Kill()
	})
	<-p.waitDone
	return err
}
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
