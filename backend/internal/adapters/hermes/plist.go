package hermes

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/template"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
)

const (
	defaultLaunchdPath = "/Users/guildhall/GuildHall/shims:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	defaultHermesPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>{{xml .Label}}</string>
	<key>ProgramArguments</key>
	<array>
		<string>{{xml .Binary}}</string>
		<string>serve</string>
		<string>--config</string>
		<string>{{xml .ConfigPath}}</string>
		<string>--host</string>
		<string>127.0.0.1</string>
		<string>--port</string>
		<string>{{.Port}}</string>
	</array>
	<key>WorkingDirectory</key>
	<string>{{xml .WorkingDir}}</string>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ThrottleInterval</key>
	<integer>{{.ThrottleInterval}}</integer>
	<key>ExitTimeOut</key>
	<integer>{{.ExitTimeOut}}</integer>
	<key>ProcessType</key>
	<string>Interactive</string>
	<key>SoftResourceLimits</key>
	<dict>
		<key>NumberOfFiles</key>
		<integer>{{.NumberOfFiles}}</integer>
	</dict>
	<key>StandardOutPath</key>
	<string>{{xml .StdOutPath}}</string>
	<key>StandardErrorPath</key>
	<string>{{xml .StdErrPath}}</string>
	<key>EnvironmentVariables</key>
	<dict>
		<key>HOME</key>
		<string>{{xml .HomeDir}}</string>
		<key>HERMES_HOME</key>
		<string>{{xml .HermesHome}}</string>
		<key>PATH</key>
		<string>{{xml .Path}}</string>
		<key>HTTP_PROXY</key>
		<string>{{xml .ProxyURL}}</string>
		<key>HTTPS_PROXY</key>
		<string>{{xml .ProxyURL}}</string>
	</dict>
</dict>
</plist>
`
)

// PlistParams populates ops/launchd/com.guildhall.hermes.plist.tmpl (Dev Plan §3.3, Master Plan C5.1).
// It contains ONLY non-secret paths and flags; credentials are never written into launchd plists.
type PlistParams struct {
	Label            string
	Binary           string
	ConfigPath       string
	Port             int
	WorkingDir       string
	StdOutPath       string
	StdErrPath       string
	HomeDir          string
	HermesHome       string
	Path             string
	ProxyURL         string
	ThrottleInterval int
	ExitTimeOut      int
	NumberOfFiles    int
}

// RenderPlist renders and validates a LaunchAgent plist for a Hermes (profile, org) server.
// If tmplPath is empty, the embedded default template is used.
func RenderPlist(tmplPath string, p PlistParams) ([]byte, error) {
	if strings.TrimSpace(p.Label) == "" {
		return nil, errors.New("hermes: plist label is required")
	}
	if strings.TrimSpace(p.Binary) == "" {
		p.Binary = "/Users/guildhall/GuildHall/bin/hermes"
	}
	if p.Port < PortMin || p.Port > PortMax {
		return nil, fmt.Errorf("hermes: plist port %d outside %d-%d", p.Port, PortMin, PortMax)
	}
	if strings.TrimSpace(p.ConfigPath) == "" {
		return nil, errors.New("hermes: plist config path is required")
	}
	if strings.TrimSpace(p.HermesHome) == "" {
		return nil, errors.New("hermes: plist hermes home is required")
	}
	if strings.TrimSpace(p.HomeDir) == "" {
		p.HomeDir = p.HermesHome
	}
	if strings.TrimSpace(p.WorkingDir) == "" {
		p.WorkingDir = p.HermesHome
	}
	if strings.TrimSpace(p.Path) == "" {
		p.Path = defaultLaunchdPath
	}
	if strings.TrimSpace(p.ProxyURL) == "" {
		p.ProxyURL = DefaultProxyURL
	}
	if strings.TrimSpace(p.StdOutPath) == "" {
		p.StdOutPath = filepath.Join(p.HermesHome, "hermes.stdout.log")
	}
	if strings.TrimSpace(p.StdErrPath) == "" {
		p.StdErrPath = filepath.Join(p.HermesHome, "hermes.stderr.log")
	}
	if p.ThrottleInterval <= 0 {
		p.ThrottleInterval = 10
	}
	if p.ExitTimeOut <= 0 {
		p.ExitTimeOut = 10
	}
	if p.NumberOfFiles <= 0 {
		p.NumberOfFiles = 4096
	}

	rawTmpl := []byte(defaultHermesPlist)
	name := "com.guildhall.hermes.plist.tmpl"
	if strings.TrimSpace(tmplPath) != "" {
		var err error
		rawTmpl, err = os.ReadFile(tmplPath)
		if err != nil {
			return nil, fmt.Errorf("hermes: read plist template %s: %w", tmplPath, err)
		}
		name = filepath.Base(tmplPath)
	}

	funcs := template.FuncMap{
		"xml": func(s string) (string, error) {
			var b bytes.Buffer
			if err := xml.EscapeText(&b, []byte(s)); err != nil {
				return "", err
			}
			return b.String(), nil
		},
	}
	t, err := template.New(name).Funcs(funcs).Option("missingkey=error").Parse(string(rawTmpl))
	if err != nil {
		return nil, fmt.Errorf("hermes: parse plist template %s: %w", name, err)
	}
	var out bytes.Buffer
	if err := t.Execute(&out, p); err != nil {
		return nil, fmt.Errorf("hermes: execute plist template %s: %w", name, err)
	}
	rendered := out.Bytes()
	if err := ValidatePlistBytes(rendered); err != nil {
		return nil, err
	}
	return rendered, nil
}

// ValidatePlistBytes validates XML structure, required launchd keys, absence of secret patterns,
// and on macOS (darwin) runs `plutil -lint -`.
func ValidatePlistBytes(data []byte) error {
	if err := RejectSecretMaterial(data); err != nil {
		return err
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	var (
		inPlist bool
		inDict  bool
		depth   int
		keys    = map[string]bool{}
	)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("hermes: invalid plist XML: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "plist":
				inPlist = true
			case "dict":
				if inPlist && depth == 0 {
					inDict = true
				}
				depth++
			case "key":
				if inDict && depth == 1 {
					var k string
					if err := dec.DecodeElement(&k, &t); err != nil {
						return fmt.Errorf("hermes: decode plist key: %w", err)
					}
					keys[k] = true
				}
			}
		case xml.EndElement:
			if t.Name.Local == "dict" {
				depth--
			}
		}
	}
	if !inPlist || !inDict {
		return errors.New("hermes: plist missing <plist><dict> root structure")
	}
	for _, req := range []string{"Label", "ProgramArguments", "RunAtLoad", "KeepAlive", "ProcessType", "EnvironmentVariables"} {
		if !keys[req] {
			return fmt.Errorf("hermes: plist missing required key %q", req)
		}
	}
	if runtime.GOOS == "darwin" {
		if plutilPath, err := exec.LookPath("plutil"); err == nil {
			cmd := exec.Command(plutilPath, "-lint", "-")
			cmd.Stdin = bytes.NewReader(data)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("hermes: plutil -lint failed: %v (%s)", err, strings.TrimSpace(string(out)))
			}
		}
	}
	return nil
}

// CmdRunner executes a subprocess command (injectable for LaunchdLauncher unit tests).
type CmdRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

func defaultCmdRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// LaunchdLauncher manages per-(profile, org) Hermes LaunchAgents via `launchctl bootstrap`,
// `launchctl kickstart`, and `launchctl bootout` (Master Plan C5, Dev Plan §3.3).
type LaunchdLauncher struct {
	LaunchAgentsDir string // e.g. /Users/guildhall/Library/LaunchAgents
	UID             int    // defaults to os.Getuid()
	LaunchctlPath   string // defaults to "launchctl"
	Run             CmdRunner
}

var _ ProcessLauncher = (*LaunchdLauncher)(nil)

// Start writes the LaunchAgent plist (mode 0600, zero secrets) and boots it into the user GUI domain.
func (l *LaunchdLauncher) Start(ctx context.Context, spec ProcessStartSpec) (RunningProcess, error) {
	if strings.TrimSpace(l.LaunchAgentsDir) == "" {
		return RunningProcess{}, errors.New("hermes: launchd launcher requires LaunchAgentsDir")
	}
	if len(spec.PlistXML) == 0 {
		return RunningProcess{}, errors.New("hermes: launchd launcher requires rendered PlistXML")
	}
	if err := ValidatePlistBytes(spec.PlistXML); err != nil {
		return RunningProcess{}, err
	}
	if err := os.MkdirAll(l.LaunchAgentsDir, 0o700); err != nil {
		return RunningProcess{}, fmt.Errorf("hermes: mkdir launch agents dir: %w", err)
	}
	plistPath := spec.PlistPath
	if strings.TrimSpace(plistPath) == "" {
		plistPath = filepath.Join(l.LaunchAgentsDir, spec.Label+".plist")
	}
	if err := writeFileAtomic0600(plistPath, spec.PlistXML); err != nil {
		return RunningProcess{}, fmt.Errorf("hermes: write launchd plist %s: %w", plistPath, err)
	}

	runner := l.Run
	if runner == nil {
		runner = defaultCmdRunner
	}
	launchctl := l.LaunchctlPath
	if launchctl == "" {
		launchctl = "launchctl"
	}
	uid := l.UID
	if uid == 0 {
		uid = os.Getuid()
	}
	domain := fmt.Sprintf("gui/%d", uid)
	serviceTarget := domain + "/" + spec.Label

	// Best-effort bootout any stale previous instance before bootstrap.
	_, _ = runner(ctx, launchctl, "bootout", serviceTarget)

	if out, err := runner(ctx, launchctl, "bootstrap", domain, plistPath); err != nil {
		_ = os.Remove(plistPath)
		return RunningProcess{}, fmt.Errorf("hermes: launchctl bootstrap %s: %w (%s)",
			spec.Label, err, strings.TrimSpace(string(out)))
	}
	if out, err := runner(ctx, launchctl, "kickstart", "-k", serviceTarget); err != nil {
		_, _ = runner(context.Background(), launchctl, "bootout", serviceTarget)
		_ = os.Remove(plistPath)
		return RunningProcess{}, fmt.Errorf("hermes: launchctl kickstart %s: %w (%s)",
			spec.Label, err, strings.TrimSpace(string(out)))
	}

	return RunningProcess{
		Endpoint: fmt.Sprintf("http://%s:%d", DefaultHost, spec.Port),
		Stop: func(stopCtx context.Context) error {
			out, err := runner(stopCtx, launchctl, "bootout", serviceTarget)
			rmErr := os.Remove(plistPath)
			if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				if err == nil {
					err = rmErr
				}
			}
			if err != nil {
				return fmt.Errorf("hermes: launchctl bootout %s: %w (%s)",
					spec.Label, err, strings.TrimSpace(string(out)))
			}
			return nil
		},
	}, nil
}

// ExecLauncher runs a Hermes API server directly as a child process in its own process group
// (Setpgid: true), injecting non-secret env + redacted *secrets.Secrets strictly via process env
// and terminating the full process group cleanly (SIGTERM -> KillGrace -> SIGKILL).
type ExecLauncher struct {
	Binary    string
	ExtraArgs []string
	KillGrace time.Duration
}

var _ ProcessLauncher = (*ExecLauncher)(nil)

// Start spawns the Hermes binary in its own process group.
func (e *ExecLauncher) Start(_ context.Context, spec ProcessStartSpec) (RunningProcess, error) {
	bin := strings.TrimSpace(e.Binary)
	if bin == "" {
		bin = "hermes"
	}
	args := []string{
		"serve",
		"--config", spec.ConfigPath,
		"--host", DefaultHost,
		"--port", strconv.Itoa(spec.Port),
	}
	args = append(args, e.ExtraArgs...)

	cmd := exec.Command(bin, args...)
	cmd.Dir = spec.HermesHome
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	// Build isolated environment: only explicit non-secret env + redacted *secrets.Secrets (never logged).
	baseEnv := make([]string, 0, len(spec.Env)+4)
	if len(spec.Env) > 0 {
		keys := make([]string, 0, len(spec.Env))
		for k := range spec.Env {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			baseEnv = append(baseEnv, k+"="+spec.Env[k])
		}
	}
	baseEnv = setOrAppendEnv(baseEnv, "HERMES_HOME", spec.HermesHome)
	if !hasEnvKey(baseEnv, "HOME") {
		baseEnv = setOrAppendEnv(baseEnv, "HOME", spec.HermesHome)
	}
	if !hasEnvKey(baseEnv, "PATH") {
		baseEnv = setOrAppendEnv(baseEnv, "PATH", defaultLaunchdPath)
	}
	cmd.Env = spec.Secrets.ApplyEnv(baseEnv)

	if err := cmd.Start(); err != nil {
		return RunningProcess{}, fmt.Errorf("hermes: start %s: %w", spec.Label, err)
	}
	pid := cmd.Process.Pid
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	grace := e.KillGrace
	if grace <= 0 {
		grace = adapters.DefaultKillGrace
	}

	return RunningProcess{
		Endpoint: fmt.Sprintf("http://%s:%d", DefaultHost, spec.Port),
		PID:      pid,
		Stop: func(stopCtx context.Context) error {
			// Signal the whole process group so no child processes become orphans (Master Plan C5).
			_ = syscall.Kill(-pid, syscall.SIGTERM)
			timer := time.NewTimer(grace)
			defer timer.Stop()
			select {
			case <-waitDone:
				return nil
			case <-timer.C:
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				<-waitDone
				return nil
			case <-stopCtx.Done():
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				<-waitDone
				return stopCtx.Err()
			}
		},
	}, nil
}

func hasEnvKey(env []string, key string) bool {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return true
		}
	}
	return false
}

func setOrAppendEnv(env []string, key, val string) []string {
	prefix := key + "="
	for i, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			env[i] = prefix + val
			return env
		}
	}
	return append(env, prefix+val)
}
