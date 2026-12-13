//go:build windows

package node

import (
	"context"
	"path/filepath"
	"runtime"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/winbuild"
)

// WindowsProber probes Windows Build Tools (vswhere/MSBuild), Windows App SDK, .NET LTS SDKs,
// signtool, and disk telemetry via the shared internal/winbuild prober (WP-118).
type WindowsProber struct {
	Prober     *winbuild.WindowsProber
	StatDiskFn DiskStatFunc
	NowFn      func() time.Time
}

// NewSystemProber returns the Windows build-node prober.
func NewSystemProber() Prober {
	return &WindowsProber{}
}

func (p *WindowsProber) statDisk(path string) (DiskStat, error) {
	if p.StatDiskFn != nil {
		return p.StatDiskFn(path)
	}
	return StatDisk(path)
}

func (p *WindowsProber) now() time.Time {
	if p.NowFn != nil {
		return p.NowFn()
	}
	return time.Now()
}

// SampleResources gathers Windows CPU, memory, disk, and timestamp telemetry.
func (p *WindowsProber) SampleResources(_ context.Context, homeDir string) (ResourceSample, error) {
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

// Probe detects Windows build capabilities (`os:windows`, `arch:*`, `windows:msbuild`, `dotnet:*`,
// `windows:msix`, `windows-sdk:*`) via winbuild.WindowsProber.
func (p *WindowsProber) Probe(ctx context.Context, homeDir string) (ProbeResult, error) {
	sample, _ := p.SampleResources(ctx, homeDir)
	wp := p.Prober
	if wp == nil {
		wp = &winbuild.WindowsProber{}
	}
	rep := wp.Probe(ctx)

	var entries []buildrun.ToolchainEntry
	if rep.MSBuildPath != "" {
		entries = append(entries, buildrun.ToolchainEntry{
			Name:    "msbuild",
			Version: rep.MSBuildVersion,
			Path:    rep.MSBuildPath,
			BinDir:  filepath.Dir(rep.MSBuildPath),
		})
	}
	for _, major := range rep.DotNetSDKs {
		entries = append(entries, buildrun.ToolchainEntry{
			Name:    "dotnet",
			Version: major,
		})
	}

	return ProbeResult{
		OS:               nodes.OSWindows,
		Arch:             rep.Arch,
		Capabilities:     nodes.SanitizeCapabilities(rep.Capabilities),
		Resources:        sample.Resources,
		Disk:             sample.Disk,
		ToolchainEntries: entries,
	}, nil
}
