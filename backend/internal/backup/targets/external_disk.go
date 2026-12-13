package targets

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const volumeUUIDMarkerFile = ".guildhall-volume-uuid"

// VolumeUUIDReader inspects the mounted volume at mountPath and returns its UUID.
type VolumeUUIDReader func(ctx context.Context, mountPath string) (string, error)

// FreeSpaceReader returns available free bytes on the filesystem at path.
type FreeSpaceReader func(path string) (uint64, error)

// ExternalDiskOptions configures ExternalDiskDriver.
type ExternalDiskOptions struct {
	// ReadVolumeUUID overrides the default volume UUID probe (useful in deterministic tests).
	ReadVolumeUUID VolumeUUIDReader
	// ReadFreeSpace overrides statfs (useful in deterministic tests).
	ReadFreeSpace FreeSpaceReader
	// Now provides timestamps for TestConnection.
	Now func() time.Time
}

// ExternalDiskDriver stores encrypted backup sets under <mount>/guildhall/<hub_id>/
// and refuses to write when a different volume is mounted at the path (Master Plan C22, R41).
type ExternalDiskDriver struct {
	readUUID      VolumeUUIDReader
	readFreeSpace FreeSpaceReader
	now           func() time.Time
}

// NewExternalDiskDriver creates an ExternalDiskDriver with sensible OS defaults.
func NewExternalDiskDriver(opts ExternalDiskOptions) *ExternalDiskDriver {
	readUUID := opts.ReadVolumeUUID
	if readUUID == nil {
		readUUID = DefaultVolumeUUIDReader
	}
	readFree := opts.ReadFreeSpace
	if readFree == nil {
		readFree = FreeSpaceBytes
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &ExternalDiskDriver{
		readUUID:      readUUID,
		readFreeSpace: readFree,
		now:           nowFn,
	}
}

// Kind returns KindExternalDisk.
func (*ExternalDiskDriver) Kind() Kind { return KindExternalDisk }

// DefaultVolumeUUIDReader checks for a local .guildhall-volume-uuid marker first (helpful for
// portable external volumes and fake test mounts), and on macOS falls back to `diskutil info`.
func DefaultVolumeUUIDReader(ctx context.Context, mountPath string) (string, error) {
	markerPath := filepath.Join(mountPath, volumeUUIDMarkerFile)
	if raw, err := os.ReadFile(markerPath); err == nil {
		if u := strings.TrimSpace(string(raw)); u != "" {
			return u, nil
		}
	}
	if runtime.GOOS == "darwin" {
		cmd := exec.CommandContext(ctx, "diskutil", "info", mountPath)
		out, err := cmd.Output()
		if err == nil {
			for _, line := range strings.Split(string(out), "\n") {
				k, v, ok := strings.Cut(line, ":")
				if !ok {
					continue
				}
				if strings.TrimSpace(k) == "Volume UUID" {
					if u := strings.TrimSpace(v); u != "" {
						return u, nil
					}
				}
			}
		}
	}
	return "", fmt.Errorf("unable to determine volume UUID for %s", mountPath)
}

func (d *ExternalDiskDriver) verifyMountAndUUID(ctx context.Context, cfg ExternalDiskConfig) error {
	fi, err := os.Stat(cfg.MountPath)
	if err != nil {
		return fmt.Errorf("%w: mount path %s unavailable: %v", ErrUnreachable, cfg.MountPath, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: mount path %s is not a directory", ErrUnreachable, cfg.MountPath)
	}
	if strings.TrimSpace(cfg.VolumeUUID) == "" {
		return nil
	}
	actual, err := d.readUUID(ctx, cfg.MountPath)
	if err != nil {
		return fmt.Errorf("%w: read volume UUID for %s: %v", ErrVolumeMismatch, cfg.MountPath, err)
	}
	if !strings.EqualFold(strings.TrimSpace(actual), strings.TrimSpace(cfg.VolumeUUID)) {
		return fmt.Errorf("%w: mounted volume UUID %q does not match expected %q at %s",
			ErrVolumeMismatch, actual, cfg.VolumeUUID, cfg.MountPath)
	}
	return nil
}

func (d *ExternalDiskDriver) resolveObjectPath(spec TargetSpec, cfg ExternalDiskConfig, key string) (string, error) {
	ck, err := cleanObjectKey(key)
	if err != nil {
		return "", err
	}
	root := filepath.Join(cfg.MountPath, filepath.FromSlash(hubNamespace(spec.HubID)))
	full := filepath.Join(root, filepath.FromSlash(ck))
	rel, err := filepath.Rel(root, full)
	if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", fmt.Errorf("%w: object key %q escapes target root", ErrInvalidConfig, key)
	}
	return full, nil
}

// TestConnection runs the Master Plan C22 checks in order:
// 1. mount_path: path exists and is a directory
// 2. volume_uuid: matches configured volume UUID (if set)
// 3. write_probe: write, read back, verify SHA-256, and delete a probe file
// 4. free_space: warn when free space < opts.MinFreeBytes
func (d *ExternalDiskDriver) TestConnection(ctx context.Context, spec TargetSpec, _ Credentials, opts ProbeOptions) TestResult {
	res := TestResult{CheckedAt: d.now().UTC().UnixMilli()}
	if err := ParseConfig(&spec); err != nil {
		res.Checks = []CheckResult{{Check: "mount_path", Status: CheckFail, Message: err.Error()}}
		res.Summary = err.Error()
		return res
	}
	cfg := *spec.ExternalDisk

	// 1. mount_path
	t0 := time.Now()
	fi, err := os.Stat(cfg.MountPath)
	if err != nil || !fi.IsDir() {
		msg := fmt.Sprintf("mount path %s is not reachable", cfg.MountPath)
		if err != nil {
			msg = err.Error()
		}
		res.Checks = []CheckResult{
			{Check: "mount_path", Status: CheckFail, DurationMs: time.Since(t0).Milliseconds(), Message: msg},
			{Check: "volume_uuid", Status: CheckSkipped},
			{Check: "write_probe", Status: CheckSkipped},
			{Check: "free_space", Status: CheckSkipped},
		}
		res.Summary = msg
		return res
	}
	res.Checks = append(res.Checks, CheckResult{
		Check:      "mount_path",
		Status:     CheckPass,
		DurationMs: time.Since(t0).Milliseconds(),
		Message:    "mount path available",
	})

	// 2. volume_uuid
	t1 := time.Now()
	if strings.TrimSpace(cfg.VolumeUUID) != "" {
		actual, uerr := d.readUUID(ctx, cfg.MountPath)
		if uerr != nil || !strings.EqualFold(strings.TrimSpace(actual), strings.TrimSpace(cfg.VolumeUUID)) {
			msg := fmt.Sprintf("a different disk is mounted at %s", cfg.MountPath)
			detail := ""
			if uerr != nil {
				detail = uerr.Error()
			} else {
				detail = fmt.Sprintf("expected UUID %s, found %s", cfg.VolumeUUID, actual)
			}
			res.Checks = append(res.Checks,
				CheckResult{Check: "volume_uuid", Status: CheckFail, DurationMs: time.Since(t1).Milliseconds(), Message: msg, Detail: detail},
				CheckResult{Check: "write_probe", Status: CheckSkipped},
				CheckResult{Check: "free_space", Status: CheckSkipped},
			)
			res.Summary = msg
			return res
		}
		res.Checks = append(res.Checks, CheckResult{
			Check:      "volume_uuid",
			Status:     CheckPass,
			DurationMs: time.Since(t1).Milliseconds(),
			Message:    "volume UUID verified",
		})
	} else {
		msg := "volume UUID not pinned"
		if detected, derr := d.readUUID(ctx, cfg.MountPath); derr == nil && detected != "" {
			msg = "detected volume UUID " + detected
		}
		res.Checks = append(res.Checks, CheckResult{
			Check:      "volume_uuid",
			Status:     CheckPass,
			DurationMs: time.Since(t1).Milliseconds(),
			Message:    msg,
		})
	}

	// 3. write_probe
	t2 := time.Now()
	if err := runFilesystemProbe(ctx, d, spec, Credentials{}, safeProbeBytes(opts), d.now()); err != nil {
		res.Checks = append(res.Checks,
			CheckResult{Check: "write_probe", Status: CheckFail, DurationMs: time.Since(t2).Milliseconds(), Message: "write probe failed", Detail: err.Error()},
			CheckResult{Check: "free_space", Status: CheckSkipped},
		)
		res.Summary = err.Error()
		return res
	}
	res.Checks = append(res.Checks, CheckResult{
		Check:      "write_probe",
		Status:     CheckPass,
		DurationMs: time.Since(t2).Milliseconds(),
		Message:    "probe write, read-back and delete succeeded",
	})

	// 4. free_space
	t3 := time.Now()
	freeBytes, ferr := d.readFreeSpace(cfg.MountPath)
	if ferr != nil {
		res.Checks = append(res.Checks, CheckResult{
			Check:      "free_space",
			Status:     CheckWarn,
			DurationMs: time.Since(t3).Milliseconds(),
			Message:    "unable to read free space",
			Detail:     ferr.Error(),
		})
	} else if opts.MinFreeBytes > 0 && freeBytes < opts.MinFreeBytes {
		res.Checks = append(res.Checks, CheckResult{
			Check:      "free_space",
			Status:     CheckWarn,
			DurationMs: time.Since(t3).Milliseconds(),
			Message:    fmt.Sprintf("low free space: %d bytes available, %d bytes recommended", freeBytes, opts.MinFreeBytes),
		})
	} else {
		res.Checks = append(res.Checks, CheckResult{
			Check:      "free_space",
			Status:     CheckPass,
			DurationMs: time.Since(t3).Milliseconds(),
			Message:    fmt.Sprintf("%d bytes free", freeBytes),
		})
	}

	res.OK = true
	res.Summary = "external_disk checks passed"
	return res
}

// PutObject streams r atomically to <mount>/guildhall/<hub_id>/<key>.
func (d *ExternalDiskDriver) PutObject(ctx context.Context, spec TargetSpec, _ Credentials, key string, r io.Reader, _ int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ParseConfig(&spec); err != nil {
		return err
	}
	cfg := *spec.ExternalDisk
	if err := d.verifyMountAndUUID(ctx, cfg); err != nil {
		return err
	}
	dst, err := d.resolveObjectPath(spec, cfg, key)
	if err != nil {
		return err
	}
	return atomicStreamWriteFile(ctx, dst, r)
}

// GetObject streams <mount>/guildhall/<hub_id>/<key> to w.
func (d *ExternalDiskDriver) GetObject(ctx context.Context, spec TargetSpec, _ Credentials, key string, w io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ParseConfig(&spec); err != nil {
		return err
	}
	cfg := *spec.ExternalDisk
	if err := d.verifyMountAndUUID(ctx, cfg); err != nil {
		return err
	}
	src, err := d.resolveObjectPath(spec, cfg, key)
	if err != nil {
		return err
	}
	return streamReadFile(ctx, src, w)
}

// ListObjects lists all objects under <mount>/guildhall/<hub_id>/ whose key starts with prefix.
func (d *ExternalDiskDriver) ListObjects(ctx context.Context, spec TargetSpec, _ Credentials, prefix string) ([]ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ParseConfig(&spec); err != nil {
		return nil, err
	}
	cfg := *spec.ExternalDisk
	if err := d.verifyMountAndUUID(ctx, cfg); err != nil {
		return nil, err
	}
	root := filepath.Join(cfg.MountPath, filepath.FromSlash(hubNamespace(spec.HubID)))
	return listDirObjects(ctx, root, prefix)
}

// DeleteObject removes a single file at <mount>/guildhall/<hub_id>/<key> and prunes empty parent dirs up to root.
func (d *ExternalDiskDriver) DeleteObject(ctx context.Context, spec TargetSpec, _ Credentials, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ParseConfig(&spec); err != nil {
		return err
	}
	cfg := *spec.ExternalDisk
	if err := d.verifyMountAndUUID(ctx, cfg); err != nil {
		return err
	}
	root := filepath.Join(cfg.MountPath, filepath.FromSlash(hubNamespace(spec.HubID)))
	target, err := d.resolveObjectPath(spec, cfg, key)
	if err != nil {
		return err
	}
	return removeFileAndEmptyParents(root, target)
}

// Shared local filesystem helpers used by ExternalDiskDriver and NASDriver (never calling os.RemoveAll).

func atomicStreamWriteFile(ctx context.Context, dst string, r io.Reader) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("targets: mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".gh-obj-*.tmp")
	if err != nil {
		return fmt.Errorf("targets: create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("targets: chmod temp file: %w", err)
	}
	if _, err := copyContext(ctx, tmp, r); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("targets: write %s: %w", dst, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("targets: sync %s: %w", dst, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("targets: close %s: %w", dst, err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return fmt.Errorf("targets: rename %s: %w", dst, err)
	}
	keep = true
	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}

func streamReadFile(ctx context.Context, src string, w io.Writer) error {
	f, err := os.Open(src)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrNotFound, src)
		}
		return fmt.Errorf("targets: open %s: %w", src, err)
	}
	defer func() { _ = f.Close() }()
	if _, err := copyContext(ctx, w, f); err != nil {
		return fmt.Errorf("targets: read %s: %w", src, err)
	}
	return nil
}

func listDirObjects(ctx context.Context, root, prefix string) ([]ObjectInfo, error) {
	if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("targets: stat %s: %w", root, err)
	}
	normPrefix := strings.TrimPrefix(strings.TrimSpace(prefix), "/")
	var out []ObjectInfo
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".gh-obj-") && strings.HasSuffix(d.Name(), ".tmp") {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if normPrefix != "" && !strings.HasPrefix(key, normPrefix) {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, ObjectInfo{
			Key:        key,
			Size:       fi.Size(),
			ModifiedAt: fi.ModTime().UTC().UnixMilli(),
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("targets: list %s: %w", root, err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func removeFileAndEmptyParents(root, target string) error {
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("targets: remove %s: %w", target, err)
	}
	cleanRoot := filepath.Clean(root)
	cur := filepath.Dir(filepath.Clean(target))
	for cur != cleanRoot && strings.HasPrefix(cur, cleanRoot+string(filepath.Separator)) {
		if err := os.Remove(cur); err != nil {
			break // non-empty or cannot remove: stop pruning parents
		}
		cur = filepath.Dir(cur)
	}
	return nil
}

func copyContext(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	buf := make([]byte, 32*1024)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		nr, rerr := src.Read(buf)
		if nr > 0 {
			nw, werr := dst.Write(buf[:nr])
			written += int64(nw)
			if werr != nil {
				return written, werr
			}
			if nr != nw {
				return written, io.ErrShortWrite
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return written, nil
			}
			return written, rerr
		}
	}
}

func runFilesystemProbe(ctx context.Context, drv Driver, spec TargetSpec, creds Credentials, probeBytes int, now time.Time) error {
	payload := make([]byte, probeBytes)
	if _, err := rand.Read(payload); err != nil {
		return fmt.Errorf("generate probe bytes: %w", err)
	}
	wantSum := sha256.Sum256(payload)
	key := fmt.Sprintf(".probe/probe-%d.bin", now.UTC().UnixNano())
	if err := drv.PutObject(ctx, spec, creds, key, bytes.NewReader(payload), int64(len(payload))); err != nil {
		return fmt.Errorf("put probe: %w", err)
	}
	defer func() {
		_ = drv.DeleteObject(context.WithoutCancel(ctx), spec, creds, key)
	}()
	var got bytes.Buffer
	if err := drv.GetObject(ctx, spec, creds, key, &got); err != nil {
		return fmt.Errorf("read back probe: %w", err)
	}
	gotSum := sha256.Sum256(got.Bytes())
	if gotSum != wantSum {
		return fmt.Errorf("probe checksum mismatch: want %s got %s",
			hex.EncodeToString(wantSum[:]), hex.EncodeToString(gotSum[:]))
	}
	if err := drv.DeleteObject(ctx, spec, creds, key); err != nil {
		return fmt.Errorf("delete probe: %w", err)
	}
	return nil
}
