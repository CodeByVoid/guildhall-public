//go:build darwin

package node

import (
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
)

const userActiveIdleThresholdSeconds = 300.0 // 5 minutes (Master Plan C15)

// DarwinProber probes macOS toolchains, simulators, emulators, GUI session state, and host
// resources (Dev Plan §20.5, Master Plan C15). Every external hook is injectable for tests.
type DarwinProber struct {
	RunCmd        CmdRunner
	StatDiskFn    DiskStatFunc
	MemBytesFn    func() (uint64, error)
	Load1Fn       func() float64
	GlobFn        func(pattern string) ([]string, error)
	ReadFileFn    func(path string) ([]byte, error)
	CurrentUserFn func() string
	UserHomeFn    func() string
	NowFn         func() time.Time
}

// NewSystemProber returns the platform-native build-node prober.
func NewSystemProber() Prober {
	return &DarwinProber{}
}

func (p *DarwinProber) runCmd(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	if p.RunCmd != nil {
		return p.RunCmd(ctx, env, name, args...)
	}
	return DefaultCmdRunner(ctx, env, name, args...)
}

func (p *DarwinProber) statDisk(path string) (DiskStat, error) {
	if p.StatDiskFn != nil {
		return p.StatDiskFn(path)
	}
	return StatDisk(path)
}

func (p *DarwinProber) memBytes() uint64 {
	if p.MemBytesFn != nil {
		n, _ := p.MemBytesFn()
		return n
	}
	n, _ := profile.SystemProbe().MemBytes()
	return n
}

func (p *DarwinProber) load1() float64 {
	if p.Load1Fn != nil {
		return p.Load1Fn()
	}
	return darwinLoad1()
}

func (p *DarwinProber) now() time.Time {
	if p.NowFn != nil {
		return p.NowFn()
	}
	return time.Now()
}

func (p *DarwinProber) glob(pattern string) ([]string, error) {
	if p.GlobFn != nil {
		return p.GlobFn(pattern)
	}
	return filepath.Glob(pattern)
}

func (p *DarwinProber) readFile(path string) ([]byte, error) {
	if p.ReadFileFn != nil {
		return p.ReadFileFn(path)
	}
	return os.ReadFile(path)
}

func (p *DarwinProber) currentUser() string {
	if p.CurrentUserFn != nil {
		return p.CurrentUserFn()
	}
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return os.Getenv("USER")
}

func (p *DarwinProber) userHome() string {
	if p.UserHomeFn != nil {
		return p.UserHomeFn()
	}
	h, _ := os.UserHomeDir()
	return h
}

// SampleResources gathers CPU, memory, disk, load average, timestamp, and local console activity.
func (p *DarwinProber) SampleResources(ctx context.Context, homeDir string) (ResourceSample, error) {
	disk, diskErr := p.statDisk(homeDir)
	mem := p.memBytes()
	nowMs := p.now().UTC().UnixMilli()

	res := &v1.NodeResources{
		CpuCores:       int32(runtime.NumCPU()),
		MemBytes:       int64(mem),
		DiskFreeBytes:  disk.FreeBytes,
		DiskTotalBytes: disk.TotalBytes,
		Load1:          p.load1(),
		NodeTimeMs:     nowMs,
	}

	active := false
	idleCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	if out, err := p.runCmd(idleCtx, nil, "ioreg", "-c", "IOHIDSystem", "-d", "4"); err == nil {
		if idleSec, ok := ParseHIDIdleSeconds(string(out)); ok && idleSec < userActiveIdleThresholdSeconds {
			active = true
		}
	}
	cancel()

	return ResourceSample{
		Resources:  res,
		Disk:       disk,
		UserActive: active,
	}, diskErr
}

// Probe inspects macOS version, Xcode installations, simulator runtimes, Android SDK/AVDs,
// JDK, Go, Swift, Node, .NET, GUI console ownership, and host resources (Dev Plan §20.5).
func (p *DarwinProber) Probe(ctx context.Context, homeDir string) (ProbeResult, error) {
	sample, _ := p.SampleResources(ctx, homeDir)

	var (
		caps    []string
		entries []buildrun.ToolchainEntry
		osVer   string
	)

	// 1. macOS version (`sw_vers -productVersion`) + arch.
	if out, err := p.runWithTimeout(ctx, 3*time.Second, nil, "sw_vers", "-productVersion"); err == nil {
		if v := strings.TrimSpace(string(out)); v != "" {
			osVer = v
			caps = append(caps, "os:macos-"+v)
		}
	}
	if osVer == "" {
		caps = append(caps, "os:macos")
	}
	caps = append(caps, "arch:"+runtime.GOARCH)

	// 2. Xcode installations in /Applications/Xcode*.app (and active xcode-select fallback).
	xcodeApps, _ := p.glob("/Applications/Xcode*.app")
	sort.Strings(xcodeApps)
	seenXcode := make(map[string]bool)
	for _, app := range xcodeApps {
		devDir := filepath.Join(app, "Contents", "Developer")
		env := append(os.Environ(), "DEVELOPER_DIR="+devDir)
		out, err := p.runWithTimeout(ctx, 5*time.Second, env, "xcodebuild", "-version")
		if err != nil {
			continue
		}
		ver := ParseXcodeVersion(string(out))
		if ver == "" || seenXcode[ver] {
			continue
		}
		seenXcode[ver] = true
		caps = append(caps, "xcode:"+ver)
		entries = append(entries, buildrun.ToolchainEntry{
			Name:         "xcode",
			Version:      ver,
			DeveloperDir: devDir,
			BinDir:       filepath.Join(devDir, "usr", "bin"),
		})
	}
	if len(seenXcode) == 0 {
		if out, err := p.runWithTimeout(ctx, 5*time.Second, nil, "xcodebuild", "-version"); err == nil {
			if ver := ParseXcodeVersion(string(out)); ver != "" {
				caps = append(caps, "xcode:"+ver)
				if selOut, serr := p.runWithTimeout(ctx, 2*time.Second, nil, "xcode-select", "-p"); serr == nil {
					if devDir := strings.TrimSpace(string(selOut)); devDir != "" {
						entries = append(entries, buildrun.ToolchainEntry{
							Name:         "xcode",
							Version:      ver,
							DeveloperDir: devDir,
							BinDir:       filepath.Join(devDir, "usr", "bin"),
						})
					}
				}
			}
		}
	}

	// 3. Available Apple simulator runtimes (`xcrun simctl list runtimes -j`).
	if out, err := p.runWithTimeout(ctx, 5*time.Second, nil, "xcrun", "simctl", "list", "runtimes", "-j"); err == nil {
		caps = append(caps, ParseSimctlRuntimes(out)...)
	}

	// 4. Android SDK platforms & emulator AVDs.
	if out, err := p.runWithTimeout(ctx, 5*time.Second, nil, "sdkmanager", "--list_installed"); err == nil {
		caps = append(caps, ParseSDKManagerPackages(string(out))...)
	}
	if out, err := p.runWithTimeout(ctx, 5*time.Second, nil, "emulator", "-list-avds"); err == nil {
		uh := p.userHome()
		for _, line := range strings.Split(string(out), "\n") {
			avd := strings.TrimSpace(line)
			if avd == "" || strings.HasPrefix(avd, "INFO") {
				continue
			}
			for _, cfgPath := range []string{
				filepath.Join(uh, ".android", "avd", avd+".avd", "config.ini"),
				filepath.Join(uh, ".android", "avd", avd+".ini"),
			} {
				if raw, rerr := p.readFile(cfgPath); rerr == nil {
					if api := ParseAVDConfigAPI(string(raw)); api != "" {
						caps = append(caps, "android-emulator:api-"+api)
						break
					}
				}
			}
		}
	}

	// 5. JDK (`/usr/libexec/java_home -V`).
	if out, err := p.runWithTimeout(ctx, 3*time.Second, nil, "/usr/libexec/java_home", "-V"); err == nil || len(out) > 0 {
		caps = append(caps, ParseJavaHomeV(string(out))...)
	}

	// 6. Go (`go version`).
	if out, err := p.runWithTimeout(ctx, 3*time.Second, nil, "go", "version"); err == nil {
		if ver := ParseGoVersion(string(out)); ver != "" {
			caps = append(caps, "go:"+ver)
			if goPath, lerr := exec.LookPath("go"); lerr == nil {
				entries = append(entries, buildrun.ToolchainEntry{
					Name:    "go",
					Version: ver,
					Path:    goPath,
					BinDir:  filepath.Dir(goPath),
				})
			}
		}
	}

	// 7. Swift (`swift --version`).
	if out, err := p.runWithTimeout(ctx, 3*time.Second, nil, "swift", "--version"); err == nil {
		if ver := ParseSwiftVersion(string(out)); ver != "" {
			caps = append(caps, "swift:"+ver)
		}
	}

	// 8. Node.js (`node -v`).
	if out, err := p.runWithTimeout(ctx, 3*time.Second, nil, "node", "-v"); err == nil {
		if ver := ParseNodeVersion(string(out)); ver != "" {
			caps = append(caps, "node:"+ver)
		}
	}

	// 9. .NET SDKs (`dotnet --list-sdks`).
	if out, err := p.runWithTimeout(ctx, 3*time.Second, nil, "dotnet", "--list-sdks"); err == nil {
		caps = append(caps, ParseDotnetSDKs(string(out))...)
	}

	// 10. GUI console session ownership (`stat -f %Su /dev/console` vs current user, Dev Plan §20.5).
	guiCap := "gui:no"
	if out, err := p.runWithTimeout(ctx, 2*time.Second, nil, "stat", "-f", "%Su", "/dev/console"); err == nil {
		consoleUser := strings.TrimSpace(string(out))
		curUser := strings.TrimSpace(p.currentUser())
		if consoleUser != "" && curUser != "" && consoleUser == curUser {
			guiCap = "gui:yes"
		}
	}
	caps = append(caps, guiCap)

	return ProbeResult{
		OS:               nodes.OSMacOS,
		OSVersion:        osVer,
		Arch:             runtime.GOARCH,
		Capabilities:     nodes.SanitizeCapabilities(caps),
		Resources:        sample.Resources,
		Disk:             sample.Disk,
		UserActive:       sample.UserActive,
		ToolchainEntries: entries,
	}, nil
}

func (p *DarwinProber) runWithTimeout(ctx context.Context, d time.Duration, env []string, name string, args ...string) ([]byte, error) {
	tctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return p.runCmd(tctx, env, name, args...)
}

func darwinLoad1() float64 {
	raw, err := unix.SysctlRaw("vm.loadavg")
	if err != nil || len(raw) < 24 {
		return 0
	}
	ld0 := binary.LittleEndian.Uint32(raw[0:4])
	fscale := binary.LittleEndian.Uint64(raw[16:24])
	if fscale == 0 {
		return 0
	}
	return float64(ld0) / float64(fscale)
}
