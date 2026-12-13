//go:build !darwin && !windows && !linux

package node

import (
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
)

// GenericProber provides cross-platform capability and resource probing for non-macOS builds
// (Dev Plan §20.1 R20.1, CGO_ENABLED=0).
type GenericProber struct {
	RunCmd     CmdRunner
	StatDiskFn DiskStatFunc
	NowFn      func() time.Time
}

// NewSystemProber returns the platform-native build-node prober.
func NewSystemProber() Prober {
	return &GenericProber{}
}

func (p *GenericProber) runCmd(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	if p.RunCmd != nil {
		return p.RunCmd(ctx, env, name, args...)
	}
	return DefaultCmdRunner(ctx, env, name, args...)
}

func (p *GenericProber) statDisk(path string) (DiskStat, error) {
	if p.StatDiskFn != nil {
		return p.StatDiskFn(path)
	}
	return StatDisk(path)
}

func (p *GenericProber) now() time.Time {
	if p.NowFn != nil {
		return p.NowFn()
	}
	return time.Now()
}

// SampleResources gathers CPU, memory, disk, and timestamp on non-macOS hosts.
func (p *GenericProber) SampleResources(_ context.Context, homeDir string) (ResourceSample, error) {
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

// Probe gathers basic cross-platform capabilities (OS, arch, Go, Node, .NET, Android SDK).
func (p *GenericProber) Probe(ctx context.Context, homeDir string) (ProbeResult, error) {
	sample, _ := p.SampleResources(ctx, homeDir)
	nodeOS := canonicalNodeOS(runtime.GOOS)
	caps := []string{
		"os:" + nodeOS,
		"arch:" + runtime.GOARCH,
		"gui:no",
	}
	var entries []buildrun.ToolchainEntry

	tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	if out, err := p.runCmd(tctx, nil, "go", "version"); err == nil {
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
	cancel()

	return ProbeResult{
		OS:               nodeOS,
		Arch:             runtime.GOARCH,
		Capabilities:     nodes.SanitizeCapabilities(caps),
		Resources:        sample.Resources,
		Disk:             sample.Disk,
		ToolchainEntries: entries,
	}, nil
}
