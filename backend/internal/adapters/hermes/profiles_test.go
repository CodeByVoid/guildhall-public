package hermes_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/hermes"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

func repoOpsPaths(t *testing.T) (profilesDir, plistTmpl string) {
	t.Helper()
	profilesDir = filepath.Join("..", "..", "..", "..", "ops", "hermes", "profiles")
	plistTmpl = filepath.Join("..", "..", "..", "..", "ops", "launchd", "com.guildhall.hermes.plist.tmpl")
	if _, err := os.Stat(profilesDir); err != nil {
		t.Fatalf("ops/hermes/profiles missing at %s: %v", profilesDir, err)
	}
	if _, err := os.Stat(plistTmpl); err != nil {
		t.Fatalf("ops/launchd/com.guildhall.hermes.plist.tmpl missing at %s: %v", plistTmpl, err)
	}
	return profilesDir, plistTmpl
}

func TestProfileRenderAllProfilesStrictAndPermissions(t *testing.T) {
	profilesDir, _ := repoOpsPaths(t)
	homesBase := t.TempDir()
	renderer := hermes.ProfileRenderer{
		TemplatesDir: profilesDir,
		HomesBaseDir: homesBase,
	}

	for i, prof := range hermes.ValidProfiles() {
		t.Run(prof, func(t *testing.T) {
			port := hermes.PortMin + i
			homeDir, cfgPath, cfg, err := renderer.RenderToHome(hermes.ProfileRenderParams{
				Profile:           prof,
				OrgID:             "org_acme",
				Port:              port,
				MaxConcurrentRuns: 6,
				Model:             "claude-sonnet-4",
				ProviderVendor:    "anthropic",
			})
			if err != nil {
				t.Fatalf("RenderToHome(%s): %v", prof, err)
			}

			wantHome := filepath.Join(homesBase, fmt.Sprintf(".hermes-%s-org_acme", prof))
			if homeDir != wantHome {
				t.Fatalf("homeDir = %q, want %q", homeDir, wantHome)
			}
			if cfgPath != filepath.Join(wantHome, "config.yaml") {
				t.Fatalf("cfgPath = %q, want %q", cfgPath, filepath.Join(wantHome, "config.yaml"))
			}

			// Verify 0700 directories and 0600 config.yaml file permissions.
			for _, d := range []string{homeDir, filepath.Join(homeDir, "skills"), filepath.Join(homeDir, "memory")} {
				fi, err := os.Stat(d)
				if err != nil {
					t.Fatalf("stat %s: %v", d, err)
				}
				if got := fi.Mode().Perm(); got != 0o700 {
					t.Fatalf("dir %s mode = %04o, want 0700", d, got)
				}
			}
			fi, err := os.Stat(cfgPath)
			if err != nil {
				t.Fatalf("stat %s: %v", cfgPath, err)
			}
			if got := fi.Mode().Perm(); got != 0o600 {
				t.Fatalf("config file mode = %04o, want 0600", got)
			}

			raw, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatalf("read rendered config: %v", err)
			}
			if err := hermes.RejectSecretMaterial(raw); err != nil {
				t.Fatalf("rendered config failed secret scan: %v", err)
			}
			if strings.Contains(strings.ToLower(string(raw)), "api_key:") {
				t.Fatalf("rendered config must never contain api_key field:\n%s", raw)
			}

			// Verify parsed config invariants.
			if cfg.Profile != prof || cfg.OrgID != "org_acme" || cfg.Server.Port != port {
				t.Fatalf("unexpected parsed metadata: %+v", cfg)
			}
			if cfg.Server.Host != "127.0.0.1" || cfg.Server.SessionHeader != "X-Hermes-Session-Key" {
				t.Fatalf("unexpected server config: %+v", cfg.Server)
			}
			if cfg.Model.AuthSource != "env" || cfg.MCP.Auth != "per_turn_bearer" {
				t.Fatalf("unexpected auth config: model=%+v mcp=%+v", cfg.Model, cfg.MCP)
			}
			if !cfg.Cron.InternalMaintenanceOnly || cfg.Cron.ExternalDelivery {
				t.Fatalf("cron must be internal maintenance only: %+v", cfg.Cron)
			}

			switch prof {
			case hermes.ProfileCoordinator:
				if cfg.Capabilities.Terminal || !cfg.Capabilities.WebSearch || !cfg.Capabilities.KanbanOrchestrator || !cfg.Capabilities.AllowedInExclusiveWindow {
					t.Fatalf("unexpected coordinator capabilities: %+v", cfg.Capabilities)
				}
			case hermes.ProfileCoder:
				if !cfg.Capabilities.Terminal || cfg.Capabilities.TerminalBackend != "local" || !cfg.Capabilities.KanbanWorker {
					t.Fatalf("unexpected coder capabilities: %+v", cfg.Capabilities)
				}
			case hermes.ProfileReporter:
				if cfg.Capabilities.Terminal || cfg.Capabilities.WebSearch || cfg.Model.Effort != "low" || cfg.Capabilities.AllowedInExclusiveWindow {
					t.Fatalf("unexpected reporter config: caps=%+v model=%+v", cfg.Capabilities, cfg.Model)
				}
			case hermes.ProfileCoordinatorStaging:
				if cfg.Capabilities.Terminal || !cfg.Capabilities.Staging || cfg.Capabilities.AllowedInExclusiveWindow {
					t.Fatalf("unexpected coordinator-staging capabilities: %+v", cfg.Capabilities)
				}
			}
		})
	}
}

func TestProfileValidationRejectsSecretsAndInvalidParams(t *testing.T) {
	profilesDir, _ := repoOpsPaths(t)
	renderer := hermes.ProfileRenderer{
		TemplatesDir: profilesDir,
		HomesBaseDir: t.TempDir(),
	}

	// Reject bad render params.
	badCases := []struct {
		name   string
		params hermes.ProfileRenderParams
	}{
		{
			name:   "unknown_profile",
			params: hermes.ProfileRenderParams{Profile: "root-shell", OrgID: "org1", Port: 8640, MaxConcurrentRuns: 2, HermesHome: "/tmp/h"},
		},
		{
			name:   "path_traversal_org",
			params: hermes.ProfileRenderParams{Profile: hermes.ProfileCoordinator, OrgID: "../etc", Port: 8640, MaxConcurrentRuns: 2, HermesHome: "/tmp/h"},
		},
		{
			name:   "port_below_range",
			params: hermes.ProfileRenderParams{Profile: hermes.ProfileCoordinator, OrgID: "org1", Port: 8639, MaxConcurrentRuns: 2, HermesHome: "/tmp/h"},
		},
		{
			name:   "port_above_range",
			params: hermes.ProfileRenderParams{Profile: hermes.ProfileCoordinator, OrgID: "org1", Port: 8660, MaxConcurrentRuns: 2, HermesHome: "/tmp/h"},
		},
		{
			name:   "non_loopback_mcp",
			params: hermes.ProfileRenderParams{Profile: hermes.ProfileCoordinator, OrgID: "org1", Port: 8640, MaxConcurrentRuns: 2, MCPURL: "http://0.0.0.0:8481/mcp", HermesHome: "/tmp/h"},
		},
		{
			name:   "secret_in_model_value",
			params: hermes.ProfileRenderParams{Profile: hermes.ProfileCoordinator, OrgID: "org1", Port: 8640, MaxConcurrentRuns: 2, Model: "sk-ant-api03-SECRETVALUE123456789", HermesHome: "/tmp/h"},
		},
		{
			name:   "invalid_effort",
			params: hermes.ProfileRenderParams{Profile: hermes.ProfileCoordinator, OrgID: "org1", Port: 8640, MaxConcurrentRuns: 2, Effort: "ultra", HermesHome: "/tmp/h"},
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := renderer.RenderBytes(tc.params); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}

	// Reject YAML containing forbidden secret keys or secret patterns or capability violations.
	validYAML, _, err := renderer.RenderBytes(hermes.ProfileRenderParams{
		Profile:           hermes.ProfileCoordinator,
		OrgID:             "org1",
		Port:              8640,
		MaxConcurrentRuns: 6,
		HermesHome:        "/tmp/.hermes-coordinator-org1",
	})
	if err != nil {
		t.Fatalf("baseline RenderBytes: %v", err)
	}

	if _, err := hermes.ValidateProfileYAML(append(validYAML, []byte("\napi_key: test\n")...), hermes.ProfileCoordinator); err == nil {
		t.Fatal("expected ValidateProfileYAML to reject forbidden api_key field")
	}
	if _, err := hermes.ValidateProfileYAML([]byte(strings.ReplaceAll(string(validYAML), "terminal: false", "terminal: true")), hermes.ProfileCoordinator); err == nil {
		t.Fatal("expected ValidateProfileYAML to reject coordinator with terminal: true")
	}
	if _, err := hermes.ValidateProfileYAML([]byte(strings.ReplaceAll(string(validYAML), "external_delivery: false", "external_delivery: true")), hermes.ProfileCoordinator); err == nil {
		t.Fatal("expected ValidateProfileYAML to reject external_delivery: true")
	}
	if _, err := hermes.ValidateProfileYAML([]byte(strings.ReplaceAll(string(validYAML), "127.0.0.1", "0.0.0.0")), hermes.ProfileCoordinator); err == nil {
		t.Fatal("expected ValidateProfileYAML to reject non-loopback host")
	}
}

func TestPlistRenderAndLaunchdLauncher(t *testing.T) {
	_, plistTmpl := repoOpsPaths(t)
	tmp := t.TempDir()
	key := hermes.ProcessKey{Profile: hermes.ProfileCoordinator, OrgID: "org_acme"}
	if got := key.LaunchdLabel(); got != "com.guildhall.hermes.coordinator.org_acme" {
		t.Fatalf("LaunchdLabel = %q", got)
	}

	rendered, err := hermes.RenderPlist(plistTmpl, hermes.PlistParams{
		Label:      key.LaunchdLabel(),
		Binary:     "/Users/guildhall/GuildHall/bin/hermes",
		ConfigPath: filepath.Join(tmp, ".hermes-coordinator-org_acme", "config.yaml"),
		Port:       8642,
		WorkingDir: filepath.Join(tmp, ".hermes-coordinator-org_acme"),
		StdOutPath: filepath.Join(tmp, "stdout.log"),
		StdErrPath: filepath.Join(tmp, "stderr.log"),
		HomeDir:    filepath.Join(tmp, "home"),
		HermesHome: filepath.Join(tmp, ".hermes-coordinator-org_acme"),
		ProxyURL:   "http://127.0.0.1:8482",
	})
	if err != nil {
		t.Fatalf("RenderPlist: %v", err)
	}
	if !bytes.Contains(rendered, []byte("<string>com.guildhall.hermes.coordinator.org_acme</string>")) {
		t.Fatalf("rendered plist missing expected label:\n%s", rendered)
	}
	if !bytes.Contains(rendered, []byte("<string>8642</string>")) {
		t.Fatalf("rendered plist missing port:\n%s", rendered)
	}

	// Verify LaunchdLauncher invokes bootstrap, kickstart, and bootout cleanly and writes mode 0600 plist.
	var cmds [][]string
	agentsDir := filepath.Join(tmp, "LaunchAgents")
	launcher := &hermes.LaunchdLauncher{
		LaunchAgentsDir: agentsDir,
		UID:             501,
		Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			line := append([]string{name}, args...)
			cmds = append(cmds, line)
			return nil, nil
		},
	}
	proc, err := launcher.Start(context.Background(), hermes.ProcessStartSpec{
		Key:      key,
		Label:    key.LaunchdLabel(),
		Port:     8642,
		PlistXML: rendered,
	})
	if err != nil {
		t.Fatalf("LaunchdLauncher.Start: %v", err)
	}
	if proc.Endpoint != "http://127.0.0.1:8642" {
		t.Fatalf("endpoint = %q, want http://127.0.0.1:8642", proc.Endpoint)
	}
	plistFile := filepath.Join(agentsDir, key.LaunchdLabel()+".plist")
	fi, err := os.Stat(plistFile)
	if err != nil {
		t.Fatalf("plist file not written: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("plist mode = %04o, want 0600", fi.Mode().Perm())
	}

	if err := proc.Stop(context.Background()); err != nil {
		t.Fatalf("LaunchdLauncher Stop: %v", err)
	}
	if _, err := os.Stat(plistFile); !os.IsNotExist(err) {
		t.Fatalf("expected plist file removed on Stop, stat err=%v", err)
	}
	if len(cmds) < 4 {
		t.Fatalf("expected bootout(stale), bootstrap, kickstart, bootout(stop); got %v", cmds)
	}
	if cmds[1][1] != "bootstrap" || cmds[2][1] != "kickstart" || cmds[len(cmds)-1][1] != "bootout" {
		t.Fatalf("unexpected launchctl sequence: %v", cmds)
	}
}

func TestExecLauncherProcessGroupAndSecretEnv(t *testing.T) {
	tmp := t.TempDir()
	// Create a tiny shell script pretending to be a hermes binary that dumps a marker file and sleeps.
	script := filepath.Join(tmp, "fake-hermes.sh")
	marker := filepath.Join(tmp, "env-check.txt")
	body := fmt.Sprintf("#!/bin/sh\necho \"$ANTHROPIC_API_KEY|$HERMES_HOME\" > %q\nsleep 30\n", marker)
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatalf("write fake script: %v", err)
	}

	sec := secrets.NewSecrets(map[string]string{
		"ANTHROPIC_API_KEY": "sk-ant-canary-secret-999",
	})
	homeDir := filepath.Join(tmp, ".hermes-coordinator-org1")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatalf("mkdir homeDir: %v", err)
	}

	launcher := &hermes.ExecLauncher{
		Binary:    script,
		KillGrace: 500 * time.Millisecond,
	}
	proc, err := launcher.Start(context.Background(), hermes.ProcessStartSpec{
		Key:        hermes.ProcessKey{Profile: hermes.ProfileCoordinator, OrgID: "org1"},
		Label:      "com.guildhall.hermes.coordinator.org1",
		Port:       8645,
		HermesHome: homeDir,
		ConfigPath: filepath.Join(homeDir, "config.yaml"),
		Secrets:    sec,
	})
	if err != nil {
		t.Fatalf("ExecLauncher.Start: %v", err)
	}
	if proc.PID <= 0 {
		t.Fatalf("expected positive PID, got %d", proc.PID)
	}

	// Wait briefly for the marker file to confirm secret injection worked in child env.
	deadline := time.Now().Add(3 * time.Second)
	var content []byte
	for time.Now().Before(deadline) {
		var rerr error
		content, rerr = os.ReadFile(marker)
		if rerr == nil && len(bytes.TrimSpace(content)) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := strings.TrimSpace(string(content)); got != "sk-ant-canary-secret-999|"+homeDir {
		t.Fatalf("child env marker = %q, want %q", got, "sk-ant-canary-secret-999|"+homeDir)
	}

	// Stop must terminate the process group promptly without hanging.
	stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := proc.Stop(stopCtx); err != nil {
		t.Fatalf("ExecLauncher Stop: %v", err)
	}
}

func TestProviderCredsAndInputsNeverLeakSecrets(t *testing.T) {
	canaryAPI := "sk-ant-canary-NEVER-LEAK-42"
	canaryMCP := "mcp-turn-token-canary-NEVER-LEAK-77"

	creds := adapters.ProviderCreds{
		AccountID: "acc_01",
		OrgID:     "org_01",
		Vendor:    "anthropic",
		Mode:      providers.ModeAPIKey,
		Secrets:   secrets.NewSecrets(map[string]string{"ANTHROPIC_API_KEY": canaryAPI}),
	}
	spec := adapters.SessionSpec{
		ThreadID:        "thr_01",
		OrgID:           "org_01",
		ProviderAccount: creds,
		MCPToken:        secrets.NewSecret(canaryMCP),
	}
	input := adapters.TurnInput{
		TurnID:   "trn_01",
		Text:     "hello",
		MCPToken: secrets.NewSecret(canaryMCP),
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	logger.Info("check", "creds", creds, "spec", spec, "input", input)

	jsonBytes, err := json.Marshal(creds)
	if err != nil {
		t.Fatalf("json.Marshal(creds): %v", err)
	}
	formatted := fmt.Sprintf("%s %v %+v %#v %s %s", creds, creds, creds, creds, string(jsonBytes), logBuf.String())
	if strings.Contains(formatted, canaryAPI) || strings.Contains(formatted, canaryMCP) {
		t.Fatalf("canary secret leaked in formatted/logged output:\n%s", formatted)
	}
}
