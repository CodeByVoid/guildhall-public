//go:build linux

package node

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/winbuild"
)

// LinuxProber probes Linux Android-only build node capabilities (`os:linux`, `arch:*`, `jdk:*`,
// `android-sdk:*`, `go:*`, no emulator advertised by default per WP-190 step 2).
type LinuxProber struct {
	Prober     *winbuild.LinuxAndroidProber
	StatDiskFn DiskStatFunc
	NowFn      func() time.Time
}

// NewSystemProber returns the Linux Android-only build-node prober.
func NewSystemProber() Prober {
	return &LinuxProber{}
}

func (p *LinuxProber) statDisk(path string) (DiskStat, error) {
	if p.StatDiskFn != nil {
		return p.StatDiskFn(path)
	}
	return StatDisk(path)
}

func (p *LinuxProber) now() time.Time {
	if p.NowFn != nil {
		return p.NowFn()
	}
	return time.Now()
}

// SampleResources gathers Linux CPU, memory, disk, and timestamp telemetry.
func (p *LinuxProber) SampleResources(_ context.Context, homeDir string) (ResourceSample, error) {
	disk, diskErr := p.statDisk(homeDir)
	mem, _ := profile.SystemProbe().MemBytes()
	return ResourceSample{
		Resources: &v1.NodeResources{
			CpuCores:       int32(runtime.NumCPU()),
			MemBytes:       int64(mem),
			DiskFreeBytes:  disk.FreeBytes,
			DiskTotalBytes: disk.TotalBytes,
			NodeTimeMs:     p.now().UTC().UnixMilli(),
		},
		Disk: disk,
	}, diskErr
}

// Probe inspects JDK, Android SDK command-line tools, and Go on Linux nodes.
func (p *LinuxProber) Probe(ctx context.Context, homeDir string) (ProbeResult, error) {
	sample, _ := p.SampleResources(ctx, homeDir)
	lp := p.Prober
	if lp == nil {
		lp = &winbuild.LinuxAndroidProber{}
	}
	rep := lp.Probe(ctx)

	var entries []buildrun.ToolchainEntry
	if javaHome := os.Getenv("JAVA_HOME"); javaHome != "" && len(rep.JDKMajors) > 0 {
		entries = append(entries, buildrun.ToolchainEntry{
			Name:     "jdk",
			Version:  rep.JDKMajors[0],
			JavaHome: javaHome,
			BinDir:   filepath.Join(javaHome, "bin"),
		})
	}
	if androidHome := os.Getenv("ANDROID_HOME"); androidHome != "" && len(rep.AndroidAPIs) > 0 {
		entries = append(entries, buildrun.ToolchainEntry{
			Name:        "android-sdk",
			Version:     rep.AndroidAPIs[len(rep.AndroidAPIs)-1],
			AndroidHome: androidHome,
		})
	}
	if rep.GoVersion != "" {
		if goPath, err := exec.LookPath("go"); err == nil {
			entries = append(entries, buildrun.ToolchainEntry{
				Name:    "go",
				Version: rep.GoVersion,
				Path:    goPath,
				BinDir:  filepath.Dir(goPath),
			})
		}
	}

	return ProbeResult{
		OS:               nodes.OSLinux,
		Arch:             rep.Arch,
		Capabilities:     nodes.SanitizeCapabilities(rep.Capabilities),
		Resources:        sample.Resources,
		Disk:             sample.Disk,
		ToolchainEntries: entries,
	}, nil
}
