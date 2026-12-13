package targets

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Mounter mounts and unmounts an SMB or NFS share onto mountPoint for the duration of an operation
// (Master Plan C22: "NAS shares are mounted only for the duration of a copy or test under
// $GH/run/mnt/<target_id>/ and unmounted afterwards").
type Mounter interface {
	Mount(ctx context.Context, cfg NASConfig, creds Credentials, mountPoint string) error
	Unmount(ctx context.Context, mountPoint string) error
}

// LookupHostFunc resolves a hostname to IP addresses (injectable for deterministic DNS tests).
type LookupHostFunc func(ctx context.Context, host string) ([]string, error)

// DialFunc opens a TCP connection (injectable for deterministic port checks).
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// NASOptions configures NASDriver.
type NASOptions struct {
	// MountBaseDir is the parent directory for temporary NAS mounts (e.g. $GH/run/mnt).
	// Defaults to os.TempDir()/guildhall-mnt when unset.
	MountBaseDir  string
	Mounter       Mounter
	LookupHost    LookupHostFunc
	Dial          DialFunc
	ReadFreeSpace FreeSpaceReader
	Now           func() time.Time
}

// NASDriver implements off-site backup storage over SMB or NFS shares (R41, Master Plan C22).
type NASDriver struct {
	mountBase     string
	mounter       Mounter
	lookupHost    LookupHostFunc
	dial          DialFunc
	readFreeSpace FreeSpaceReader
	now           func() time.Time
}

// NewNASDriver creates a NASDriver.
func NewNASDriver(opts NASOptions) *NASDriver {
	base := strings.TrimSpace(opts.MountBaseDir)
	if base == "" {
		base = filepath.Join(os.TempDir(), "guildhall-mnt")
	}
	mounter := opts.Mounter
	if mounter == nil {
		mounter = OSMounter{}
	}
	lookup := opts.LookupHost
	if lookup == nil {
		lookup = net.DefaultResolver.LookupHost
	}
	dial := opts.Dial
	if dial == nil {
		d := &net.Dialer{Timeout: 5 * time.Second}
		dial = d.DialContext
	}
	readFree := opts.ReadFreeSpace
	if readFree == nil {
		readFree = FreeSpaceBytes
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &NASDriver{
		mountBase:     base,
		mounter:       mounter,
		lookupHost:    lookup,
		dial:          dial,
		readFreeSpace: readFree,
		now:           nowFn,
	}
}

// Kind returns KindNAS.
func (*NASDriver) Kind() Kind { return KindNAS }

// OSMounter invokes macOS/Unix mount_smbfs, mount_nfs, and umount.
// Credentials are never logged and are scrubbed from any command stderr output.
type OSMounter struct{}

// Mount mounts an SMB or NFS share onto mountPoint.
func (OSMounter) Mount(ctx context.Context, cfg NASConfig, creds Credentials, mountPoint string) error {
	if err := os.MkdirAll(mountPoint, 0o700); err != nil {
		return fmt.Errorf("targets: create mount point %s: %w", mountPoint, err)
	}
	proto := strings.ToLower(strings.TrimSpace(cfg.Protocol))
	var cmd *exec.Cmd
	switch proto {
	case "smb":
		u, err := url.Parse(strings.TrimSpace(cfg.Path))
		if err != nil {
			return fmt.Errorf("%w: parse smb url: %v", ErrInvalidConfig, err)
		}
		if cfg.Username != "" {
			if !creds.Value.IsEmpty() {
				u.User = url.UserPassword(cfg.Username, creds.Value.Value())
			} else {
				u.User = url.User(cfg.Username)
			}
		}
		cmd = exec.CommandContext(ctx, "mount_smbfs", u.String(), mountPoint)
	case "nfs":
		src := strings.TrimPrefix(strings.TrimSpace(cfg.Path), "nfs://")
		cmd = exec.CommandContext(ctx, "mount_nfs", "-o", "resvport,soft,timeo=50", src, mountPoint)
	default:
		return fmt.Errorf("%w: unsupported nas protocol %q", ErrInvalidConfig, cfg.Protocol)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := creds.Scrub(strings.TrimSpace(string(out)))
		lower := strings.ToLower(msg)
		if strings.Contains(lower, "auth") || strings.Contains(lower, "denied") || strings.Contains(lower, "permission") {
			return fmt.Errorf("%w: nas mount failed: %s", ErrAuthFailed, msg)
		}
		return fmt.Errorf("%w: nas mount failed: %s (%v)", ErrUnreachable, msg, err)
	}
	return nil
}

// Unmount detaches mountPoint.
func (OSMounter) Unmount(ctx context.Context, mountPoint string) error {
	cmd := exec.CommandContext(ctx, "umount", mountPoint)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("targets: umount %s: %s (%w)", mountPoint, strings.TrimSpace(string(out)), err)
	}
	return nil
}

func parseNASHostPort(cfg NASConfig) (host string, port int, subpath string, err error) {
	proto := strings.ToLower(strings.TrimSpace(cfg.Protocol))
	p := strings.TrimSpace(cfg.Path)
	switch proto {
	case "smb":
		u, uerr := url.Parse(p)
		if uerr != nil || u.Host == "" {
			return "", 0, "", fmt.Errorf("%w: invalid smb path", ErrInvalidConfig)
		}
		host = u.Hostname()
		port = 445
		if ps := u.Port(); ps != "" {
			if parsed, perr := strconv.Atoi(ps); perr == nil && parsed > 0 {
				port = parsed
			}
		}
		// smb://host/share/optional/subpath -> optional/subpath after share
		segs := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(segs) > 1 {
			subpath = strings.Join(segs[1:], "/")
		}
		return host, port, subpath, nil
	case "nfs":
		port = 2049
		if strings.HasPrefix(p, "nfs://") {
			u, uerr := url.Parse(p)
			if uerr != nil || u.Host == "" {
				return "", 0, "", fmt.Errorf("%w: invalid nfs url", ErrInvalidConfig)
			}
			host = u.Hostname()
			if ps := u.Port(); ps != "" {
				if parsed, perr := strconv.Atoi(ps); perr == nil && parsed > 0 {
					port = parsed
				}
			}
			return host, port, "", nil
		}
		h, _, ok := strings.Cut(p, ":")
		if !ok || strings.TrimSpace(h) == "" {
			return "", 0, "", fmt.Errorf("%w: invalid nfs path", ErrInvalidConfig)
		}
		return strings.TrimSpace(h), port, "", nil
	default:
		return "", 0, "", fmt.Errorf("%w: unsupported nas protocol %q", ErrInvalidConfig, cfg.Protocol)
	}
}

func (d *NASDriver) mountPointFor(spec TargetSpec) string {
	id := strings.TrimSpace(spec.ID)
	if id == "" {
		id = "nas-draft"
	}
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, id)
	return filepath.Join(d.mountBase, safe)
}

func (d *NASDriver) withMount(ctx context.Context, spec TargetSpec, creds Credentials, fn func(root string) error) error {
	if err := ParseConfig(&spec); err != nil {
		return err
	}
	cfg := *spec.NAS
	mp := d.mountPointFor(spec)
	if err := os.MkdirAll(mp, 0o700); err != nil {
		return fmt.Errorf("targets: prepare mount dir %s: %w", mp, err)
	}
	if err := d.mounter.Mount(ctx, cfg, creds, mp); err != nil {
		return fmt.Errorf("%w", err)
	}
	defer func() {
		_ = d.mounter.Unmount(context.WithoutCancel(ctx), mp)
	}()
	root := filepath.Join(mp, filepath.FromSlash(hubNamespace(spec.HubID)))
	return fn(root)
}

// TestConnection runs the Master Plan C22 NAS checks in order:
// 1. dns: resolve NAS host
// 2. tcp: dial port 445 (SMB) or 2049 (NFS)
// 3. mount_auth: mount share & authenticate (and always unmount afterwards)
// 4. write_probe: write, read back, verify SHA-256, delete probe file
// 5. free_space: warn when free space < opts.MinFreeBytes
func (d *NASDriver) TestConnection(ctx context.Context, spec TargetSpec, creds Credentials, opts ProbeOptions) TestResult {
	res := TestResult{CheckedAt: d.now().UTC().UnixMilli()}
	if err := ParseConfig(&spec); err != nil {
		res.Checks = []CheckResult{{Check: "dns", Status: CheckFail, Message: err.Error()}}
		res.Summary = err.Error()
		return res
	}
	cfg := *spec.NAS
	host, port, _, err := parseNASHostPort(cfg)
	if err != nil {
		res.Checks = []CheckResult{{Check: "dns", Status: CheckFail, Message: err.Error()}}
		res.Summary = err.Error()
		return res
	}

	// 1. DNS
	t0 := time.Now()
	if net.ParseIP(host) == nil {
		if _, err := d.lookupHost(ctx, host); err != nil {
			msg := creds.Scrub(err.Error())
			res.Checks = []CheckResult{
				{Check: "dns", Status: CheckFail, DurationMs: time.Since(t0).Milliseconds(), Message: "DNS lookup failed", Detail: msg},
				{Check: "tcp", Status: CheckSkipped},
				{Check: "mount_auth", Status: CheckSkipped},
				{Check: "write_probe", Status: CheckSkipped},
				{Check: "free_space", Status: CheckSkipped},
			}
			res.Summary = msg
			return res
		}
	}
	res.Checks = append(res.Checks, CheckResult{
		Check:      "dns",
		Status:     CheckPass,
		DurationMs: time.Since(t0).Milliseconds(),
		Message:    "resolved " + host,
	})

	// 2. TCP port 445 / 2049
	t1 := time.Now()
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := d.dial(ctx, "tcp", addr)
	if err != nil {
		msg := creds.Scrub(err.Error())
		res.Checks = append(res.Checks,
			CheckResult{Check: "tcp", Status: CheckFail, DurationMs: time.Since(t1).Milliseconds(), Message: "TCP connection failed", Detail: msg},
			CheckResult{Check: "mount_auth", Status: CheckSkipped},
			CheckResult{Check: "write_probe", Status: CheckSkipped},
			CheckResult{Check: "free_space", Status: CheckSkipped},
		)
		res.Summary = msg
		return res
	}
	_ = conn.Close()
	res.Checks = append(res.Checks, CheckResult{
		Check:      "tcp",
		Status:     CheckPass,
		DurationMs: time.Since(t1).Milliseconds(),
		Message:    "connected to " + addr,
	})

	// 3. Mount and authenticate
	t2 := time.Now()
	mp := d.mountPointFor(spec)
	if err := os.MkdirAll(mp, 0o700); err != nil {
		msg := creds.Scrub(err.Error())
		res.Checks = append(res.Checks,
			CheckResult{Check: "mount_auth", Status: CheckFail, DurationMs: time.Since(t2).Milliseconds(), Message: "mount point error", Detail: msg},
			CheckResult{Check: "write_probe", Status: CheckSkipped},
			CheckResult{Check: "free_space", Status: CheckSkipped},
		)
		res.Summary = msg
		return res
	}
	if err := d.mounter.Mount(ctx, cfg, creds, mp); err != nil {
		msg := creds.Scrub(err.Error())
		res.Checks = append(res.Checks,
			CheckResult{Check: "mount_auth", Status: CheckFail, DurationMs: time.Since(t2).Milliseconds(), Message: "mount/authentication failed", Detail: msg},
			CheckResult{Check: "write_probe", Status: CheckSkipped},
			CheckResult{Check: "free_space", Status: CheckSkipped},
		)
		res.Summary = msg
		return res
	}
	defer func() {
		_ = d.mounter.Unmount(context.WithoutCancel(ctx), mp)
	}()
	res.Checks = append(res.Checks, CheckResult{
		Check:      "mount_auth",
		Status:     CheckPass,
		DurationMs: time.Since(t2).Milliseconds(),
		Message:    "mounted and authenticated",
	})

	// 4. Probe write/read/delete directly on the already-mounted directory
	t3 := time.Now()
	mountedDrv := NewExternalDiskDriver(ExternalDiskOptions{
		ReadFreeSpace: d.readFreeSpace,
		Now:           d.now,
	})
	mountedSpec := TargetSpec{
		ID:           spec.ID,
		Name:         spec.Name,
		Kind:         KindExternalDisk,
		HubID:        spec.HubID,
		ExternalDisk: &ExternalDiskConfig{MountPath: mp},
	}
	if err := runFilesystemProbe(ctx, mountedDrv, mountedSpec, Credentials{}, safeProbeBytes(opts), d.now()); err != nil {
		msg := creds.Scrub(err.Error())
		res.Checks = append(res.Checks,
			CheckResult{Check: "write_probe", Status: CheckFail, DurationMs: time.Since(t3).Milliseconds(), Message: "write probe failed", Detail: msg},
			CheckResult{Check: "free_space", Status: CheckSkipped},
		)
		res.Summary = msg
		return res
	}
	res.Checks = append(res.Checks, CheckResult{
		Check:      "write_probe",
		Status:     CheckPass,
		DurationMs: time.Since(t3).Milliseconds(),
		Message:    "probe write, read-back and delete succeeded",
	})

	// 5. Free space
	t4 := time.Now()
	freeBytes, ferr := d.readFreeSpace(mp)
	if ferr != nil {
		res.Checks = append(res.Checks, CheckResult{
			Check:      "free_space",
			Status:     CheckWarn,
			DurationMs: time.Since(t4).Milliseconds(),
			Message:    "unable to read free space",
			Detail:     ferr.Error(),
		})
	} else if opts.MinFreeBytes > 0 && freeBytes < opts.MinFreeBytes {
		res.Checks = append(res.Checks, CheckResult{
			Check:      "free_space",
			Status:     CheckWarn,
			DurationMs: time.Since(t4).Milliseconds(),
			Message:    fmt.Sprintf("low free space: %d bytes available, %d bytes recommended", freeBytes, opts.MinFreeBytes),
		})
	} else {
		res.Checks = append(res.Checks, CheckResult{
			Check:      "free_space",
			Status:     CheckPass,
			DurationMs: time.Since(t4).Milliseconds(),
			Message:    fmt.Sprintf("%d bytes free", freeBytes),
		})
	}

	res.OK = true
	res.Summary = "nas checks passed"
	return res
}

// PutObject mounts the NAS share, atomically writes key, and unmounts.
func (d *NASDriver) PutObject(ctx context.Context, spec TargetSpec, creds Credentials, key string, r io.Reader, _ int64) error {
	ck, err := cleanObjectKey(key)
	if err != nil {
		return err
	}
	return d.withMount(ctx, spec, creds, func(root string) error {
		dst := filepath.Join(root, filepath.FromSlash(ck))
		return atomicStreamWriteFile(ctx, dst, r)
	})
}

// GetObject mounts the NAS share, streams key to w, and unmounts.
func (d *NASDriver) GetObject(ctx context.Context, spec TargetSpec, creds Credentials, key string, w io.Writer) error {
	ck, err := cleanObjectKey(key)
	if err != nil {
		return err
	}
	return d.withMount(ctx, spec, creds, func(root string) error {
		src := filepath.Join(root, filepath.FromSlash(ck))
		return streamReadFile(ctx, src, w)
	})
}

// ListObjects mounts the NAS share, lists objects matching prefix, and unmounts.
func (d *NASDriver) ListObjects(ctx context.Context, spec TargetSpec, creds Credentials, prefix string) ([]ObjectInfo, error) {
	var objs []ObjectInfo
	err := d.withMount(ctx, spec, creds, func(root string) error {
		var lerr error
		objs, lerr = listDirObjects(ctx, root, prefix)
		return lerr
	})
	return objs, err
}

// DeleteObject mounts the NAS share, removes key, and unmounts.
func (d *NASDriver) DeleteObject(ctx context.Context, spec TargetSpec, creds Credentials, key string) error {
	ck, err := cleanObjectKey(key)
	if err != nil {
		return err
	}
	return d.withMount(ctx, spec, creds, func(root string) error {
		target := filepath.Join(root, filepath.FromSlash(ck))
		return removeFileAndEmptyParents(root, target)
	})
}
