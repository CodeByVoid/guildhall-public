package node

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// LaunchAgentConfig defines the parameters rendered into com.guildhall.buildnode.plist.
type LaunchAgentConfig struct {
	Label        string
	Binary       string
	NodeHome     string
	StdOutPath   string
	StdErrPath   string
	UserHome     string
	Path         string
	TemplatePath string
}

// ServiceStatus describes the current state of the macOS LaunchAgent `com.guildhall.buildnode`.
type ServiceStatus struct {
	Label     string `json:"label"`
	PlistPath string `json:"plist_path"`
	Installed bool   `json:"installed"`
	Loaded    bool   `json:"loaded"`
	PID       int    `json:"pid,omitempty"`
}

const defaultBuildNodePlistTemplate = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>{{LABEL}}</string>
	<key>ProgramArguments</key>
	<array>
		<string>{{BINARY}}</string>
		<string>--node</string>
		<string>run</string>
		<string>--home</string>
		<string>{{NODE_HOME}}</string>
	</array>
	<key>WorkingDirectory</key>
	<string>{{NODE_HOME}}</string>
	<key>LimitLoadToSessionType</key>
	<string>Aqua</string>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ProcessType</key>
	<string>Standard</string>
	<key>Nice</key>
	<integer>5</integer>
	<key>ThrottleInterval</key>
	<integer>10</integer>
	<key>ExitTimeOut</key>
	<integer>30</integer>
	<key>SoftResourceLimits</key>
	<dict>
		<key>NumberOfFiles</key>
		<integer>8192</integer>
	</dict>
	<key>StandardOutPath</key>
	<string>{{STDOUT_PATH}}</string>
	<key>StandardErrorPath</key>
	<string>{{STDERR_PATH}}</string>
	<key>EnvironmentVariables</key>
	<dict>
		<key>HOME</key>
		<string>{{USER_HOME}}</string>
		<key>PATH</key>
		<string>{{PATH}}</string>
	</dict>
</dict>
</plist>
`

// RenderLaunchAgentPlist renders a valid macOS LaunchAgent plist for `com.guildhall.buildnode`.
// If cfg.TemplatePath is set, it reads that template; otherwise it uses the built-in template
// identical to `ops/node/com.guildhall.buildnode.plist.tmpl`.
func RenderLaunchAgentPlist(cfg LaunchAgentConfig) ([]byte, error) {
	tmplText := defaultBuildNodePlistTemplate
	if strings.TrimSpace(cfg.TemplatePath) != "" {
		raw, err := os.ReadFile(cfg.TemplatePath)
		if err != nil {
			return nil, fmt.Errorf("node: read plist template %q: %w", cfg.TemplatePath, err)
		}
		tmplText = string(raw)
	}
	label := strings.TrimSpace(cfg.Label)
	if label == "" {
		label = LaunchAgentLabel
	}
	bin := strings.TrimSpace(cfg.Binary)
	if bin == "" {
		return nil, errors.New("node: launchagent binary path is required")
	}
	home := strings.TrimSpace(cfg.NodeHome)
	if home == "" {
		return nil, errors.New("node: launchagent node home is required")
	}
	layout := LayoutFor(home)
	stdoutPath := strings.TrimSpace(cfg.StdOutPath)
	if stdoutPath == "" {
		stdoutPath = filepath.Join(layout.LogsDir, "buildnode.stdout.log")
	}
	stderrPath := strings.TrimSpace(cfg.StdErrPath)
	if stderrPath == "" {
		stderrPath = filepath.Join(layout.LogsDir, "buildnode.stderr.log")
	}
	userHome := strings.TrimSpace(cfg.UserHome)
	if userHome == "" {
		userHome, _ = os.UserHomeDir()
	}
	envPath := strings.TrimSpace(cfg.Path)
	if envPath == "" {
		envPath = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	}

	rendered := strings.NewReplacer(
		"{{LABEL}}", xmlEscape(label),
		"{{BINARY}}", xmlEscape(bin),
		"{{NODE_HOME}}", xmlEscape(home),
		"{{STDOUT_PATH}}", xmlEscape(stdoutPath),
		"{{STDERR_PATH}}", xmlEscape(stderrPath),
		"{{USER_HOME}}", xmlEscape(userHome),
		"{{PATH}}", xmlEscape(envPath),
	).Replace(tmplText)

	data := []byte(rendered)
	if err := ValidatePlistXML(data); err != nil {
		return nil, err
	}
	return data, nil
}

// ValidatePlistXML checks that data is well-formed XML and passes Apple `plutil -lint -` when available.
func ValidatePlistXML(data []byte) error {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		if _, err := dec.Token(); err != nil {
			if err.Error() == "EOF" {
				break
			}
			return fmt.Errorf("node: invalid plist XML: %w", err)
		}
	}
	if plutil, err := exec.LookPath("plutil"); err == nil {
		cmd := exec.Command(plutil, "-lint", "-")
		cmd.Stdin = bytes.NewReader(data)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("node: plutil -lint failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
