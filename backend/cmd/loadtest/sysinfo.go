package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// MachineInfo records the host hardware and build identity inside every WP-034 JSON report.
type MachineInfo struct {
	Model        string `json:"model"`
	Chip         string `json:"chip"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	OSVersion    string `json:"os_version,omitempty"`
	MemBytes     uint64 `json:"mem_bytes"`
	LockfileHash string `json:"lockfile_hash,omitempty"`
	BallastUsed  bool   `json:"ballast_used"`
}

func collectMachineInfo(ctx context.Context, ballastUsed bool) MachineInfo {
	info := MachineInfo{
		Model:       runtime.GOOS + "-" + runtime.GOARCH,
		Chip:        runtime.GOARCH,
		OS:          runtime.GOOS,
		Arch:        runtime.GOARCH,
		BallastUsed: ballastUsed,
	}

	if raw := strings.TrimSpace(os.Getenv("GUILDHALL_FAKE_MEMSIZE")); raw != "" {
		if n, err := strconv.ParseUint(raw, 10, 64); err == nil && n > 0 {
			info.MemBytes = n
		}
	}

	switch runtime.GOOS {
	case "darwin":
		if info.MemBytes == 0 {
			if out := runShortCmd(ctx, "sysctl", "-n", "hw.memsize"); out != "" {
				if n, err := strconv.ParseUint(out, 10, 64); err == nil {
					info.MemBytes = n
				}
			}
		}
		if out := runShortCmd(ctx, "sysctl", "-n", "hw.model"); out != "" {
			info.Model = out
		}
		if out := runShortCmd(ctx, "sysctl", "-n", "machdep.cpu.brand_string"); out != "" {
			info.Chip = out
		}
		if out := runShortCmd(ctx, "sw_vers", "-productVersion"); out != "" {
			info.OSVersion = "macOS " + out
		}
	case "linux":
		if info.MemBytes == 0 {
			info.MemBytes = readLinuxMemTotalBytes()
		}
		if data, err := os.ReadFile("/sys/devices/virtual/dmi/id/product_name"); err == nil {
			if s := strings.TrimSpace(string(data)); s != "" {
				info.Model = s
			}
		}
		if out := runShortCmd(ctx, "uname", "-r"); out != "" {
			info.OSVersion = "Linux " + out
		}
	}

	if info.MemBytes == 0 {
		info.MemBytes = 8 * 1024 * 1024 * 1024
	}
	info.LockfileHash = computeLimitsHash()
	return info
}

func readLinuxMemTotalBytes() uint64 {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			if kb, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				return kb * 1024
			}
		}
	}
	return 0
}

func currentGitCommit(ctx context.Context) string {
	if out := runShortCmd(ctx, "git", "rev-parse", "HEAD"); out != "" {
		return out
	}
	return "unknown"
}

func runShortCmd(ctx context.Context, name string, args ...string) string {
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, name, args...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func computeLimitsHash() string {
	candidates := []string{
		filepath.Join("internal", "limits", "limits.yaml"),
		filepath.Join("backend", "internal", "limits", "limits.yaml"),
	}
	for _, p := range candidates {
		raw, err := os.ReadFile(p)
		if err == nil && len(raw) > 0 {
			sum := sha256.Sum256(raw)
			return hex.EncodeToString(sum[:])
		}
	}
	return ""
}

// sampleProcessMemory returns current Go heap-in-use bytes and OS resident set size (RSS) bytes.
func sampleProcessMemory() (heapInuse uint64, rssBytes uint64) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	heapInuse = ms.HeapInuse

	if runtime.GOOS == "linux" {
		if data, err := os.ReadFile("/proc/self/statm"); err == nil {
			fields := strings.Fields(string(data))
			if len(fields) >= 2 {
				if pages, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
					rssBytes = pages * uint64(os.Getpagesize())
					return heapInuse, rssBytes
				}
			}
		}
	}

	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err == nil && ru.Maxrss > 0 {
		// macOS reports Maxrss in bytes; Linux reports KiB.
		if runtime.GOOS == "darwin" {
			rssBytes = uint64(ru.Maxrss)
		} else {
			rssBytes = uint64(ru.Maxrss) * 1024
		}
		return heapInuse, rssBytes
	}
	return heapInuse, ms.Sys
}

// removeTempDirSafely removes an ephemeral directory created under os.TempDir() using bottom-up
// os.Remove only (obeying AGENTS.md §3 and forbidigo against os.RemoveAll outside internal/cleanup).
func removeTempDirSafely(target string) error {
	if strings.TrimSpace(target) == "" {
		return nil
	}
	baseAbs, err := filepath.Abs(os.TempDir())
	if err != nil {
		return err
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(baseAbs, targetAbs)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return fmt.Errorf("loadtest: refusing cleanup outside temp root: %s", targetAbs)
	}

	var paths []string
	walkErr := filepath.WalkDir(targetAbs, func(p string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		paths = append(paths, p)
		return nil
	})
	if walkErr != nil && !os.IsNotExist(walkErr) {
		return walkErr
	}
	for i := len(paths) - 1; i >= 0; i-- {
		if remErr := os.Remove(paths[i]); remErr != nil && !os.IsNotExist(remErr) {
			return remErr
		}
	}
	return nil
}
