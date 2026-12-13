//go:build darwin

package node

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDarwinProberFullMacOSCapabilitiesAndResources(t *testing.T) {
	prober := &DarwinProber{
		GlobFn: func(pattern string) ([]string, error) {
			if pattern == "/Applications/Xcode*.app" {
				return []string{"/Applications/Xcode-27.2.app"}, nil
			}
			return nil, nil
		},
		ReadFileFn: func(path string) ([]byte, error) {
			if strings.HasSuffix(path, "Pixel_9_API_36.avd/config.ini") {
				return []byte("target=android-36\n"), nil
			}
			return nil, os.ErrNotExist
		},
		RunCmd: func(_ context.Context, env []string, name string, args ...string) ([]byte, error) {
			joined := name + " " + strings.Join(args, " ")
			switch {
			case joined == "sw_vers -productVersion":
				return []byte("26.6\n"), nil
			case joined == "xcodebuild -version":
				for _, kv := range env {
					if kv == "DEVELOPER_DIR=/Applications/Xcode-27.2.app/Contents/Developer" {
						return []byte("Xcode 27.2\nBuild version 27C100\n"), nil
					}
				}
				return nil, fmt.Errorf("missing DEVELOPER_DIR")
			case joined == "xcrun simctl list runtimes -j":
				return []byte(`{"runtimes":[{"name":"iOS 27.2","identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-2","version":"27.2","platform":"iOS","isAvailable":true}]}`), nil
			case joined == "sdkmanager --list_installed":
				return []byte("platforms;android-36 | 2 | Android 36\n"), nil
			case joined == "emulator -list-avds":
				return []byte("Pixel_9_API_36\n"), nil
			case joined == "/usr/libexec/java_home -V":
				return []byte("    21.0.5 (arm64) \"Eclipse Temurin\"\n"), nil
			case joined == "go version":
				return []byte("go version go1.26.0 darwin/arm64\n"), nil
			case joined == "swift --version":
				return []byte("Apple Swift version 6.2 (swiftlang-6.2)\n"), nil
			case joined == "node -v":
				return []byte("v24.1.0\n"), nil
			case joined == "dotnet --list-sdks":
				return []byte("10.0.100 [/usr/local/share/dotnet/sdk]\n"), nil
			case joined == "stat -f %Su /dev/console":
				return []byte("guildnode\n"), nil
			case strings.HasPrefix(joined, "ioreg -c IOHIDSystem"):
				return []byte(`  "HIDIdleTime" = 600000000000`), nil // 600 s idle -> not user active
			default:
				return nil, fmt.Errorf("unexpected cmd: %s", joined)
			}
		},
		StatDiskFn: func(string) (DiskStat, error) {
			return DiskStat{TotalBytes: 512 << 30, FreeBytes: 300 << 30}, nil
		},
		MemBytesFn:    func() (uint64, error) { return 32 << 30, nil },
		Load1Fn:       func() float64 { return 0.75 },
		CurrentUserFn: func() string { return "guildnode" },
		UserHomeFn:    func() string { return "/Users/guildnode" },
		NowFn:         func() time.Time { return time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC) },
	}

	res, err := prober.Probe(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("DarwinProber.Probe: %v", err)
	}
	wantCaps := []string{
		"os:macos-26.6",
		"xcode:27.2",
		"sim:iOS-27",
		"android-sdk:36",
		"android-emulator:api-36",
		"jdk:21",
		"go:1.26",
		"swift:6.2",
		"node:24",
		"dotnet:10",
		"gui:yes",
	}
	capSet := make(map[string]bool, len(res.Capabilities))
	for _, c := range res.Capabilities {
		capSet[c] = true
	}
	for _, w := range wantCaps {
		if !capSet[w] {
			t.Fatalf("probed capabilities %v missing %q", res.Capabilities, w)
		}
	}
	if res.UserActive {
		t.Fatal("expected UserActive=false for 600s HID idle time")
	}
	if len(res.ToolchainEntries) == 0 || res.ToolchainEntries[0].DeveloperDir != "/Applications/Xcode-27.2.app/Contents/Developer" {
		t.Fatalf("expected synthesized Xcode ToolchainEntry, got %+v", res.ToolchainEntries)
	}
}

func TestDarwinLaunchAgentManagerLifecycleAndRealDiskStat(t *testing.T) {
	// Verify real macOS StatDisk and darwinLoad1 work cleanly.
	ds, err := StatDisk(t.TempDir())
	if err != nil || ds.TotalBytes <= 0 || ds.FreeBytes < 0 {
		t.Fatalf("StatDisk failed: %+v, err=%v", ds, err)
	}
	if ld := darwinLoad1(); ld < 0 {
		t.Fatalf("darwinLoad1 returned negative load: %v", ld)
	}

	home := filepath.Join(t.TempDir(), "GuildHallNode")
	plistDir := filepath.Join(t.TempDir(), "LaunchAgents")
	var cmds []string
	loaded := false

	mgr := &LaunchAgentManager{
		PlistDir: plistDir,
		UID:      501,
		RunCmd: func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
			cmd := name + " " + strings.Join(args, " ")
			cmds = append(cmds, cmd)
			if name == "launchctl" && len(args) > 0 {
				switch args[0] {
				case "bootstrap":
					loaded = true
					return []byte("ok"), nil
				case "bootout":
					loaded = false
					return []byte("ok"), nil
				case "print":
					if loaded {
						return []byte("gui/501/com.guildhall.buildnode = {\n\tpid = 4242\n}\n"), nil
					}
					return nil, fmt.Errorf("not loaded")
				}
			}
			return nil, nil
		},
	}

	plistPath, err := mgr.Install(context.Background(), LaunchAgentConfig{
		Label:    LaunchAgentLabel,
		Binary:   filepath.Join(home, "bin", "guild-buildd"),
		NodeHome: home,
	}, true)
	if err != nil {
		t.Fatalf("LaunchAgentManager.Install: %v", err)
	}
	st := mgr.Status(context.Background(), LaunchAgentLabel)
	if !st.Installed || !st.Loaded || st.PID != 4242 || st.PlistPath != plistPath {
		t.Fatalf("unexpected LaunchAgent status after install: %+v", st)
	}

	if err := mgr.Uninstall(context.Background(), LaunchAgentLabel); err != nil {
		t.Fatalf("LaunchAgentManager.Uninstall: %v", err)
	}
	stAfter := mgr.Status(context.Background(), LaunchAgentLabel)
	if stAfter.Installed || stAfter.Loaded {
		t.Fatalf("expected LaunchAgent uninstalled & unloaded, got %+v", stAfter)
	}
	if len(cmds) < 4 {
		t.Fatalf("expected launchctl bootout/bootstrap/print/bootout sequence, got %v", cmds)
	}
}
