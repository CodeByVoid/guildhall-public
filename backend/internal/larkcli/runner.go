package larkcli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const (
	// DefaultBinary is the lark-cli executable name invoked directly via exec.CommandContext.
	DefaultBinary = "lark-cli"
	// MaxOutputBytes caps captured stdout and stderr per child invocation to respect the 8 GB hub budget.
	MaxOutputBytes = 4 << 20
)

// CommandSpec describes a single `lark-cli` process invocation. Env holds scoped environment
// variables including the single invocation token; formatting and slog methods ALWAYS redact Env.
type CommandSpec struct {
	Binary string
	Args   []string
	Env    []string
	Stdin  []byte
}

// String redacts Env so tokens can never leak via fmt formatting.
func (s CommandSpec) String() string {
	return fmt.Sprintf("CommandSpec{Binary:%q, Args:%q, Env:%s, StdinLen:%d}",
		s.Binary, s.Args, secrets.Redacted, len(s.Stdin))
}

// GoString redacts Env.
func (s CommandSpec) GoString() string { return s.String() }

// LogValue redacts Env in slog structured logs.
func (s CommandSpec) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("binary", s.Binary),
		slog.Any("args", s.Args),
		slog.String("env", secrets.Redacted),
		slog.Int("stdin_bytes", len(s.Stdin)),
	)
}

// CommandOutput captures stdout, stderr, and exit status from one CommandRunner invocation.
type CommandOutput struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// CommandRunner executes a `lark-cli` invocation. Production code uses ExecRunner; tests inject
// FakeBaseServer or custom runners so every path runs hermetically without spawning external binaries.
type CommandRunner interface {
	Run(ctx context.Context, spec CommandSpec) (CommandOutput, error)
}

// CommandRunnerFunc adapts a function to CommandRunner.
type CommandRunnerFunc func(ctx context.Context, spec CommandSpec) (CommandOutput, error)

// Run invokes f(ctx, spec).
func (f CommandRunnerFunc) Run(ctx context.Context, spec CommandSpec) (CommandOutput, error) {
	return f(ctx, spec)
}

// ExecRunner invokes spec.Binary directly using os/exec.CommandContext (NEVER through a shell).
type ExecRunner struct {
	// MaxBytes caps stdout and stderr individually (defaults to MaxOutputBytes = 4 MiB).
	MaxBytes int
}

var _ CommandRunner = (*ExecRunner)(nil)

// Run spawns spec.Binary with spec.Args and isolated spec.Env directly via exec.CommandContext.
func (r *ExecRunner) Run(ctx context.Context, spec CommandSpec) (CommandOutput, error) {
	bin := strings.TrimSpace(spec.Binary)
	if bin == "" {
		bin = DefaultBinary
	}
	if strings.ContainsAny(bin, "\x00\n\r") {
		return CommandOutput{}, newError(0, "", ErrShellMetacharacter, "", "invalid binary path", nil)
	}
	maxBytes := r.MaxBytes
	if maxBytes <= 0 {
		maxBytes = MaxOutputBytes
	}

	// Direct execution without sh -c (AGENTS.md & WP-126 security contract).
	cmd := exec.CommandContext(ctx, bin, spec.Args...)
	cmd.Env = spec.Env
	if len(spec.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(spec.Stdin)
	}
	stdout := &limitedBuffer{limit: maxBytes}
	stderr := &limitedBuffer{limit: maxBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	out := CommandOutput{
		Stdout: stdout.Bytes(),
		Stderr: stderr.Bytes(),
	}
	if err == nil {
		return out, nil
	}
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		out.ExitCode = exitErr.ExitCode()
		return out, err
	}
	return out, err
}

// limitedBuffer captures at most limit bytes without unbounded heap growth.
type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	rem := b.limit - b.buf.Len()
	if rem <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > rem {
		_, _ = b.buf.Write(p[:rem])
		b.truncated = true
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) Bytes() []byte {
	return b.buf.Bytes()
}

var _ io.Writer = (*limitedBuffer)(nil)
