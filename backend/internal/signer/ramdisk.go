package signer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// ExecFunc executes a system command without passing secret material in argv.
type ExecFunc func(ctx context.Context, stdin []byte, name string, args ...string) (stdout, stderr []byte, err error)

// DefaultExec runs a command via os/exec.
func DefaultExec(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.Bytes(), errBuf.Bytes(), err
}

// RAMDiskManager abstracts ephemeral 64 MiB signing RAM disk creation, teardown, and discovery.
type RAMDiskManager interface {
	Create(ctx context.Context, jobID string, sectors int64) (MountedRAMDisk, error)
	Detach(ctx context.Context, disk MountedRAMDisk) error
	ListMounted(ctx context.Context) ([]MountedRAMDisk, error)
}

// DarwinRAMDiskManager manages real macOS APFS RAM disks via `hdiutil` and `diskutil`
// (Dev Plan §21.7.3, Master Plan Part 22.8, WP-031).
//
// Command construction:
//  1. `hdiutil attach -nomount ram://131072` (64 MiB = 131072 × 512-byte sectors)
//  2. `diskutil erasevolume APFS guildsign-<job> <dev>`
//  3. Optional private mountpoint remount (`diskutil unmount`, `diskutil mount -mountOptions nobrowse,owners -mountPoint ...`)
//  4. `chmod 0700 <mountPoint>`
//  5. Teardown: `diskutil unmount force <mountPoint>` + `hdiutil detach <dev> -force`
type DarwinRAMDiskManager struct {
	// VolumePrefix defaults to DefaultRAMDiskPrefix ("guildsign-").
	VolumePrefix string
	// PrivateMountRoot optionally remounts the APFS RAM disk under a private 0700 directory
	// (e.g. "/Users/guildsign/ram") per Dev Plan §21.7.3. Empty keeps /Volumes/<volume>.
	PrivateMountRoot string
	// Exec overrides command execution for deterministic unit tests.
	Exec ExecFunc
	// SkipChmod disables os.Chmod in mock/unit tests where the mountpoint does not exist on disk.
	SkipChmod bool
}

// NewDarwinRAMDiskManager constructs the production macOS RAM disk manager.
func NewDarwinRAMDiskManager() *DarwinRAMDiskManager {
	return &DarwinRAMDiskManager{
		VolumePrefix: DefaultRAMDiskPrefix,
		Exec:         DefaultExec,
	}
}

func (m *DarwinRAMDiskManager) execFn() ExecFunc {
	if m.Exec != nil {
		return m.Exec
	}
	return DefaultExec
}

func (m *DarwinRAMDiskManager) prefix() string {
	if strings.TrimSpace(m.VolumePrefix) != "" {
		return m.VolumePrefix
	}
	return DefaultRAMDiskPrefix
}

// Create attaches a 64 MiB RAM disk, formats it as APFS, and enforces mode 0700.
func (m *DarwinRAMDiskManager) Create(ctx context.Context, jobID string, sectors int64) (MountedRAMDisk, error) {
	if err := ValidateJobID(jobID); err != nil {
		return MountedRAMDisk{}, err
	}
	if m.Exec == nil && runtime.GOOS != "darwin" {
		return MountedRAMDisk{}, fmt.Errorf("signer: macOS hdiutil RAM disk is unavailable on %s", runtime.GOOS)
	}
	if sectors <= 0 {
		sectors = DefaultRAMDiskSectors
	}

	volName := m.prefix() + jobID
	ramURL := "ram://" + strconv.FormatInt(sectors, 10)

	out, stderr, err := m.execFn()(ctx, nil, "hdiutil", "attach", "-nomount", ramURL)
	if err != nil {
		return MountedRAMDisk{}, fmt.Errorf("signer: hdiutil attach %s failed: %s (%w)", ramURL, strings.TrimSpace(string(stderr)), err)
	}
	device := parseAttachedDevice(out)
	if device == "" {
		return MountedRAMDisk{}, fmt.Errorf("signer: hdiutil attach returned unexpected output")
	}

	rollback := func() {
		_, _, _ = m.execFn()(ctx, nil, "hdiutil", "detach", device, "-force")
	}

	if _, eStderr, eErr := m.execFn()(ctx, nil, "diskutil", "erasevolume", "APFS", volName, device); eErr != nil {
		rollback()
		return MountedRAMDisk{}, fmt.Errorf("signer: diskutil erasevolume APFS %s %s failed: %s (%w)", volName, device, strings.TrimSpace(string(eStderr)), eErr)
	}

	mountPoint := filepath.Join("/Volumes", volName)
	if strings.TrimSpace(m.PrivateMountRoot) != "" {
		targetMount := filepath.Join(filepath.Clean(m.PrivateMountRoot), jobID)
		if !m.SkipChmod {
			if err := os.MkdirAll(targetMount, 0o700); err != nil {
				rollback()
				return MountedRAMDisk{}, fmt.Errorf("signer: create private mount point %s: %w", targetMount, err)
			}
		}
		if _, uStderr, uErr := m.execFn()(ctx, nil, "diskutil", "unmount", mountPoint); uErr != nil {
			rollback()
			return MountedRAMDisk{}, fmt.Errorf("signer: diskutil unmount %s failed: %s (%w)", mountPoint, strings.TrimSpace(string(uStderr)), uErr)
		}
		sliceDev := device + "s1"
		if _, mStderr, mErr := m.execFn()(ctx, nil, "diskutil", "mount", "-mountOptions", "nobrowse,owners", "-mountPoint", targetMount, sliceDev); mErr != nil {
			rollback()
			return MountedRAMDisk{}, fmt.Errorf("signer: diskutil mount %s failed: %s (%w)", targetMount, strings.TrimSpace(string(mStderr)), mErr)
		}
		mountPoint = targetMount
	}

	if !m.SkipChmod {
		if err := os.Chmod(mountPoint, 0o700); err != nil {
			rollback()
			return MountedRAMDisk{}, fmt.Errorf("signer: chmod 0700 %s: %w", mountPoint, err)
		}
	}

	return MountedRAMDisk{
		JobID:      jobID,
		VolumeName: volName,
		Device:     device,
		MountPoint: mountPoint,
		SizeBytes:  sectors * SectorSizeBytes,
	}, nil
}

// Detach unmounts and force-detaches a signing RAM disk. Idempotent when already absent.
func (m *DarwinRAMDiskManager) Detach(ctx context.Context, disk MountedRAMDisk) error {
	if m.Exec == nil && runtime.GOOS != "darwin" {
		return fmt.Errorf("signer: macOS hdiutil RAM disk detach is unavailable on %s", runtime.GOOS)
	}
	target := strings.TrimSpace(disk.Device)
	if target == "" {
		target = strings.TrimSpace(disk.MountPoint)
	}
	if target == "" && disk.JobID != "" {
		target = filepath.Join("/Volumes", m.prefix()+disk.JobID)
	}
	if target == "" {
		return nil
	}

	if strings.TrimSpace(disk.MountPoint) != "" {
		// Best-effort force unmount before detach (Dev Plan §21.7.7).
		_, _, _ = m.execFn()(ctx, nil, "diskutil", "unmount", "force", disk.MountPoint)
	}
	_, stderr, err := m.execFn()(ctx, nil, "hdiutil", "detach", target, "-force")
	if err != nil {
		low := strings.ToLower(string(stderr))
		if strings.Contains(low, "no such file") || strings.Contains(low, "not mounted") || strings.Contains(low, "could not find") {
			return nil
		}
		return fmt.Errorf("signer: hdiutil detach %s -force failed: %s (%w)", target, strings.TrimSpace(string(stderr)), err)
	}
	return nil
}

// ListMounted queries `hdiutil info` and returns every mounted signing RAM disk.
func (m *DarwinRAMDiskManager) ListMounted(ctx context.Context) ([]MountedRAMDisk, error) {
	if m.Exec == nil && runtime.GOOS != "darwin" {
		return nil, nil
	}
	out, stderr, err := m.execFn()(ctx, nil, "hdiutil", "info")
	if err != nil {
		return nil, fmt.Errorf("signer: hdiutil info failed: %s (%w)", strings.TrimSpace(string(stderr)), err)
	}
	return ParseHdiutilInfo(out), nil
}

// parseAttachedDevice extracts the first `/dev/diskN` token from `hdiutil attach -nomount` output.
func parseAttachedDevice(out []byte) string {
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if strings.HasPrefix(fields[0], "/dev/disk") {
			return fields[0]
		}
	}
	return ""
}

var signingVolumePrefixes = []string{
	"guildsign-",
	"gsign-",
	"guild-sign-",
}

func extractSigningJobFromMount(mountPoint string) (volumeName, jobID string, ok bool) {
	base := filepath.Base(strings.TrimRight(mountPoint, "/"))
	low := strings.ToLower(base)
	for _, pref := range signingVolumePrefixes {
		if strings.HasPrefix(low, pref) && len(base) > len(pref) {
			return base, base[len(pref):], true
		}
	}
	return "", "", false
}

// ParseHdiutilInfo parses `hdiutil info` text output and returns all mounted Guild Hall
// signing RAM disk volumes (`guildsign-*`, `gsign-*`, `guild-sign-*`).
func ParseHdiutilInfo(out []byte) []MountedRAMDisk {
	lines := strings.Split(string(out), "\n")
	var results []MountedRAMDisk
	var curRootDev string
	var curImagePath string

	flushBlock := func() {
		curRootDev = ""
		curImagePath = ""
	}

	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "====") {
			flushBlock()
			continue
		}
		if strings.HasPrefix(line, "image-path") {
			if _, val, ok := strings.Cut(line, ":"); ok {
				curImagePath = strings.TrimSpace(val)
			}
			continue
		}
		if !strings.HasPrefix(line, "/dev/disk") {
			continue
		}
		// Lines under `hdiutil info` look like:
		//   /dev/disk7          	GUID_partition_scheme
		//   /dev/disk7s1        	41504653-0000-11AA-AA11-00306543ECAC	/Volumes/guildsign-job_01
		// or with APFS synthesized container:
		//   /dev/disk8s1        	APFS Volume                     	/Volumes/guildsign-job_01
		parts := strings.Split(rawLine, "\t")
		dev := strings.TrimSpace(parts[0])
		if fields := strings.Fields(dev); len(fields) > 0 {
			dev = fields[0]
		}
		if curRootDev == "" && strings.HasPrefix(dev, "/dev/disk") {
			curRootDev = baseDiskDevice(dev)
		}

		var mountPoint string
		if len(parts) >= 3 {
			mountPoint = strings.TrimSpace(parts[len(parts)-1])
		} else {
			// Fallback for space-separated hdiutil output.
			if idx := strings.Index(rawLine, "/Volumes/"); idx >= 0 {
				mountPoint = strings.TrimSpace(rawLine[idx:])
			} else if idx := strings.Index(rawLine, "/Users/guildsign/ram/"); idx >= 0 {
				mountPoint = strings.TrimSpace(rawLine[idx:])
			}
		}
		if mountPoint == "" || !strings.HasPrefix(mountPoint, "/") {
			continue
		}

		volName, jobID, ok := extractSigningJobFromMount(mountPoint)
		if !ok && strings.Contains(mountPoint, "/Users/guildsign/ram/") {
			jobID = filepath.Base(strings.TrimRight(mountPoint, "/"))
			volName = DefaultRAMDiskPrefix + jobID
			ok = jobID != "" && jobID != "ram"
		}
		if !ok {
			continue
		}

		rootDev := curRootDev
		if rootDev == "" {
			rootDev = baseDiskDevice(dev)
		}
		var sizeBytes int64
		if strings.HasPrefix(curImagePath, "ram://") {
			if secs, err := strconv.ParseInt(strings.TrimPrefix(curImagePath, "ram://"), 10, 64); err == nil && secs > 0 {
				sizeBytes = secs * SectorSizeBytes
			}
		}
		results = append(results, MountedRAMDisk{
			JobID:      jobID,
			VolumeName: volName,
			Device:     rootDev,
			MountPoint: mountPoint,
			SizeBytes:  sizeBytes,
		})
	}
	return results
}

func baseDiskDevice(dev string) string {
	// Convert /dev/disk7s1 -> /dev/disk7.
	if !strings.HasPrefix(dev, "/dev/disk") {
		return dev
	}
	rest := strings.TrimPrefix(dev, "/dev/disk")
	if idx := strings.IndexByte(rest, 's'); idx > 0 {
		return "/dev/disk" + rest[:idx]
	}
	return dev
}

// EphemeralRAMDiskManager implements RAMDiskManager using mode-0700 directories under an
// isolated root for hermetic tests and Linux CI (never calling os.RemoveAll; files are
// explicitly overwritten with zeros and unlinked one by one via os.Remove).
type EphemeralRAMDiskManager struct {
	rootDir string

	mu         sync.Mutex
	mounted    map[string]MountedRAMDisk
	nextDisk   int
	failDetach map[string]error
}

// NewEphemeralRAMDiskManager creates an ephemeral RAMDiskManager rooted at rootDir.
func NewEphemeralRAMDiskManager(rootDir string) (*EphemeralRAMDiskManager, error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, wrapWireError(ErrInvalidArgument, "ephemeral RAM disk rootDir is required", nil)
	}
	clean := filepath.Clean(rootDir)
	if err := os.MkdirAll(clean, 0o700); err != nil {
		return nil, fmt.Errorf("signer: create ephemeral ramdisk root %s: %w", clean, err)
	}
	return &EphemeralRAMDiskManager{
		rootDir:    clean,
		mounted:    make(map[string]MountedRAMDisk),
		nextDisk:   100,
		failDetach: make(map[string]error),
	}, nil
}

// SetDetachError injects a simulated detach failure for jobID (or "*" for all jobs) in tests.
func (e *EphemeralRAMDiskManager) SetDetachError(jobID string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err == nil {
		delete(e.failDetach, jobID)
		return
	}
	e.failDetach[jobID] = err
}

// PlantOrphan registers an already-mounted orphan RAM disk (for crash-recovery tests).
func (e *EphemeralRAMDiskManager) PlantOrphan(ctx context.Context, jobID string) (MountedRAMDisk, error) {
	return e.Create(ctx, jobID, DefaultRAMDiskSectors)
}

// Create provisions a mode-0700 ephemeral directory mimicking `/Volumes/guildsign-<job>`.
func (e *EphemeralRAMDiskManager) Create(_ context.Context, jobID string, sectors int64) (MountedRAMDisk, error) {
	if err := ValidateJobID(jobID); err != nil {
		return MountedRAMDisk{}, err
	}
	if sectors <= 0 {
		sectors = DefaultRAMDiskSectors
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	volName := DefaultRAMDiskPrefix + jobID
	mountPoint := filepath.Join(e.rootDir, volName)
	if err := os.MkdirAll(mountPoint, 0o700); err != nil {
		return MountedRAMDisk{}, fmt.Errorf("signer: create ephemeral ramdisk %s: %w", mountPoint, err)
	}
	if err := os.Chmod(mountPoint, 0o700); err != nil {
		return MountedRAMDisk{}, fmt.Errorf("signer: chmod 0700 %s: %w", mountPoint, err)
	}

	dev := fmt.Sprintf("/dev/ramdisk%d", e.nextDisk)
	e.nextDisk++
	disk := MountedRAMDisk{
		JobID:      jobID,
		VolumeName: volName,
		Device:     dev,
		MountPoint: mountPoint,
		SizeBytes:  sectors * SectorSizeBytes,
	}
	e.mounted[jobID] = disk
	return disk, nil
}

// Detach securely overwrites every file in the ephemeral RAM disk with zeros and removes
// every file and directory using os.Remove (zero calls to os.RemoveAll).
func (e *EphemeralRAMDiskManager) Detach(_ context.Context, disk MountedRAMDisk) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	jobID := disk.JobID
	if jobID == "" && disk.MountPoint != "" {
		if _, parsed, ok := extractSigningJobFromMount(disk.MountPoint); ok {
			jobID = parsed
		}
	}
	if err, ok := e.failDetach[jobID]; ok && err != nil {
		return err
	}
	if err, ok := e.failDetach["*"]; ok && err != nil {
		return err
	}

	mountPoint := disk.MountPoint
	if existing, ok := e.mounted[jobID]; ok {
		if mountPoint == "" {
			mountPoint = existing.MountPoint
		}
	}
	if mountPoint != "" {
		if err := zeroAndUnlinkTree(e.rootDir, mountPoint); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("signer: secure wipe ephemeral ramdisk %s: %w", mountPoint, err)
		}
	}
	if jobID != "" {
		delete(e.mounted, jobID)
	} else {
		for k, v := range e.mounted {
			if (disk.Device != "" && v.Device == disk.Device) || (mountPoint != "" && v.MountPoint == mountPoint) {
				delete(e.mounted, k)
			}
		}
	}
	return nil
}

// ListMounted returns all currently mounted ephemeral RAM disks sorted by JobID.
func (e *EphemeralRAMDiskManager) ListMounted(_ context.Context) ([]MountedRAMDisk, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	out := make([]MountedRAMDisk, 0, len(e.mounted))
	for _, d := range e.mounted {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].JobID < out[j].JobID })
	return out, nil
}

// zeroAndUnlinkTree securely overwrites regular files under target (which MUST stay inside
// allowedRoot) with zeros and removes files and empty directories bottom-up using os.Remove.
func zeroAndUnlinkTree(allowedRoot, target string) error {
	rootAbs, err := filepath.Abs(allowedRoot)
	if err != nil {
		return err
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(rootAbs, targetAbs)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("signer: refusing wipe outside allowed root: %s", target)
	}

	if _, err := os.Lstat(targetAbs); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	var files []string
	var dirs []string
	err = filepath.WalkDir(targetAbs, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			if errors.Is(werr, os.ErrNotExist) {
				return nil
			}
			return werr
		}
		if d.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		files = append(files, p)
		return nil
	})
	if err != nil {
		return err
	}

	var firstErr error
	for _, f := range files {
		_ = overwriteFileZeros(f)
		if rerr := os.Remove(f); rerr != nil && !errors.Is(rerr, os.ErrNotExist) && firstErr == nil {
			firstErr = rerr
		}
	}
	// Remove directories deepest-first.
	for i := len(dirs) - 1; i >= 0; i-- {
		if rerr := os.Remove(dirs[i]); rerr != nil && !errors.Is(rerr, os.ErrNotExist) && firstErr == nil {
			firstErr = rerr
		}
	}
	return firstErr
}

func overwriteFileZeros(path string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return err
	}
	_ = os.Chmod(path, 0o600)
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	size := info.Size()
	if size <= 0 {
		return nil
	}
	zeros := make([]byte, min(size, 64*1024))
	defer secrets.ZeroBytes(zeros)
	remaining := size
	for remaining > 0 {
		chunk := zeros
		if remaining < int64(len(chunk)) {
			chunk = zeros[:remaining]
		}
		n, werr := f.Write(chunk)
		if werr != nil {
			return werr
		}
		remaining -= int64(n)
	}
	return f.Sync()
}
