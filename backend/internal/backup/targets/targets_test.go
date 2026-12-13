package targets_test

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/backup/targets"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// fakeS3 is an in-memory S3-compatible HTTP handler that enforces AWS SigV4 signatures,
// supports HeadBucket, ListObjectsV2 (with pagination), GetBucketVersioning, PutObject,
// GetObject, DeleteObject, and injectable failure modes (read-only, unreachable).
type fakeS3 struct {
	mu          sync.RWMutex
	bucket      string
	region      string
	accessKey   string
	secretKey   string
	readOnly    bool
	unreachable bool
	pageSize    int
	objects     map[string][]byte
}

func newFakeS3(bucket, region, accessKey, secretKey string) *fakeS3 {
	return &fakeS3{
		bucket:    bucket,
		region:    region,
		accessKey: accessKey,
		secretKey: secretKey,
		objects:   make(map[string][]byte),
	}
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.RLock()
	unreach := f.unreachable
	ro := f.readOnly
	bucket := f.bucket
	ak := f.accessKey
	sk := f.secretKey
	region := f.region
	pageSize := f.pageSize
	f.mu.RUnlock()

	if unreach {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}

	body, _ := io.ReadAll(r.Body)
	if err := targets.VerifySigV4Signature(r, ak, sk, region, body); err != nil {
		http.Error(w, "SignatureDoesNotMatch: "+err.Error(), http.StatusForbidden)
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/")
	reqBucket, key, _ := strings.Cut(path, "/")
	if reqBucket != bucket {
		http.Error(w, "NoSuchBucket", http.StatusNotFound)
		return
	}

	switch {
	case r.Method == http.MethodHead && key == "":
		w.WriteHeader(http.StatusOK)

	case r.Method == http.MethodGet && key == "" && r.URL.Query().Has("versioning"):
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`)

	case r.Method == http.MethodGet && key == "" && r.URL.Query().Get("list-type") == "2":
		prefix := r.URL.Query().Get("prefix")
		cont := r.URL.Query().Get("continuation-token")

		f.mu.RLock()
		var keys []string
		for k := range f.objects {
			if strings.HasPrefix(k, prefix) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		start := 0
		if cont != "" {
			for i, k := range keys {
				if k >= cont {
					start = i
					break
				}
			}
		}
		end := len(keys)
		truncated := false
		nextToken := ""
		if pageSize > 0 && start+pageSize < end {
			end = start + pageSize
			truncated = true
			nextToken = keys[end]
		}
		type item struct {
			Key          string `xml:"Key"`
			Size         int64  `xml:"Size"`
			LastModified string `xml:"LastModified"`
		}
		type respXML struct {
			XMLName               xml.Name `xml:"ListBucketResult"`
			IsTruncated           bool     `xml:"IsTruncated"`
			NextContinuationToken string   `xml:"NextContinuationToken,omitempty"`
			Contents              []item   `xml:"Contents"`
		}
		out := respXML{IsTruncated: truncated, NextContinuationToken: nextToken}
		for _, k := range keys[start:end] {
			out.Contents = append(out.Contents, item{
				Key:          k,
				Size:         int64(len(f.objects[k])),
				LastModified: time.Now().UTC().Format(time.RFC3339),
			})
		}
		f.mu.RUnlock()

		w.Header().Set("Content-Type", "application/xml")
		_ = xml.NewEncoder(w).Encode(out)

	case r.Method == http.MethodPut && key != "":
		if ro {
			http.Error(w, "AccessDenied: read-only bucket", http.StatusForbidden)
			return
		}
		f.mu.Lock()
		cp := make([]byte, len(body))
		copy(cp, body)
		f.objects[key] = cp
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)

	case r.Method == http.MethodGet && key != "":
		f.mu.RLock()
		data, ok := f.objects[key]
		f.mu.RUnlock()
		if !ok {
			http.Error(w, "NoSuchKey", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)

	case r.Method == http.MethodDelete && key != "":
		if ro {
			http.Error(w, "AccessDenied: read-only bucket", http.StatusForbidden)
			return
		}
		f.mu.Lock()
		delete(f.objects, key)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "MethodNotAllowed", http.StatusMethodNotAllowed)
	}
}

func TestExternalDiskDriver(t *testing.T) {
	ctx := context.Background()
	mountDir := t.TempDir()
	const wantUUID = "11112222-3333-4444-5555-666677778888"
	if err := os.WriteFile(filepath.Join(mountDir, ".guildhall-volume-uuid"), []byte(wantUUID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	freeSpace := uint64(50 << 30)
	drv := targets.NewExternalDiskDriver(targets.ExternalDiskOptions{
		ReadFreeSpace: func(string) (uint64, error) { return freeSpace, nil },
	})
	spec := targets.TargetSpec{
		ID:    "bkt_ext1",
		Name:  "usb-drive",
		Kind:  targets.KindExternalDisk,
		HubID: "hub1",
		ExternalDisk: &targets.ExternalDiskConfig{
			MountPath:  mountDir,
			VolumeUUID: wantUUID,
		},
	}

	// Happy path TestConnection
	res := drv.TestConnection(ctx, spec, targets.Credentials{}, targets.ProbeOptions{
		ProbeBytes:   4096,
		MinFreeBytes: 1 << 30,
	})
	if !res.OK {
		t.Fatalf("expected TestConnection OK, got %+v", res)
	}
	if len(res.Checks) != 4 {
		t.Fatalf("expected 4 checks, got %d", len(res.Checks))
	}
	for _, c := range res.Checks {
		if c.Status != targets.CheckPass {
			t.Errorf("check %s status=%s, want pass (%s)", c.Check, c.Status, c.Message)
		}
	}

	// Put / List / Get / Delete
	payload := []byte("encrypted-backup-payload-bytes")
	if err := drv.PutObject(ctx, spec, targets.Credentials{}, "sets/daily/bks_1/bundle.tar.gz.age", bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	objs, err := drv.ListObjects(ctx, spec, targets.Credentials{}, "sets/daily/")
	if err != nil || len(objs) != 1 || objs[0].Key != "sets/daily/bks_1/bundle.tar.gz.age" {
		t.Fatalf("ListObjects = %+v, err=%v", objs, err)
	}
	var got bytes.Buffer
	if err := drv.GetObject(ctx, spec, targets.Credentials{}, "sets/daily/bks_1/bundle.tar.gz.age", &got); err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	if !bytes.Equal(got.Bytes(), payload) {
		t.Fatalf("payload mismatch: got %q want %q", got.Bytes(), payload)
	}
	if err := drv.DeleteObject(ctx, spec, targets.Credentials{}, "sets/daily/bks_1/bundle.tar.gz.age"); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	objs, err = drv.ListObjects(ctx, spec, targets.Credentials{}, "sets/")
	if err != nil || len(objs) != 0 {
		t.Fatalf("expected 0 objects after delete, got %+v err=%v", objs, err)
	}

	// Low free space emits CheckWarn while remaining OK.
	freeSpace = 512
	warnRes := drv.TestConnection(ctx, spec, targets.Credentials{}, targets.ProbeOptions{
		ProbeBytes:   512,
		MinFreeBytes: 1 << 20,
	})
	if !warnRes.OK || warnRes.Checks[3].Status != targets.CheckWarn {
		t.Fatalf("expected free_space warning, got %+v", warnRes)
	}

	// Swapped disk (different volume UUID) must be refused on both TestConnection and PutObject!
	if err := os.WriteFile(filepath.Join(mountDir, ".guildhall-volume-uuid"), []byte("DEADBEEF-0000-0000-0000-000000000000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	swapRes := drv.TestConnection(ctx, spec, targets.Credentials{}, targets.ProbeOptions{ProbeBytes: 512})
	if swapRes.OK || swapRes.Checks[1].Check != "volume_uuid" || swapRes.Checks[1].Status != targets.CheckFail || swapRes.Checks[2].Status != targets.CheckSkipped {
		t.Fatalf("expected swapped disk failure at volume_uuid with remaining skipped, got %+v", swapRes)
	}
	if err := drv.PutObject(ctx, spec, targets.Credentials{}, "sets/daily/bks_2/bundle.tar.gz.age", bytes.NewReader(payload), int64(len(payload))); !errors.Is(err, targets.ErrVolumeMismatch) {
		t.Fatalf("expected ErrVolumeMismatch on PutObject, got %v", err)
	}
}

type fakeMounter struct {
	mu          sync.Mutex
	backingDir  string
	failAuth    bool
	mountCount  int
	unmountCnt  int
	activeMount map[string]bool
}

func (m *fakeMounter) Mount(_ context.Context, _ targets.NASConfig, creds targets.Credentials, mountPoint string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failAuth {
		// Deliberately include secret in simulated stderr to prove driver scrubs it!
		return fmt.Errorf("%w: authentication failed for password=%s", targets.ErrAuthFailed, creds.Value.Value())
	}
	m.mountCount++
	if m.activeMount == nil {
		m.activeMount = map[string]bool{}
	}
	m.activeMount[mountPoint] = true
	// Redirect mountPoint to backingDir via symlink for test filesystem ops.
	_ = os.Remove(mountPoint)
	return os.Symlink(m.backingDir, mountPoint)
}

func (m *fakeMounter) Unmount(_ context.Context, mountPoint string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unmountCnt++
	delete(m.activeMount, mountPoint)
	_ = os.Remove(mountPoint)
	return nil
}

func TestNASDriver(t *testing.T) {
	ctx := context.Background()
	backing := t.TempDir()
	mountBase := t.TempDir()

	// Spin up a local TCP listener to satisfy port check.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	port := ln.Addr().(*net.TCPAddr).Port

	fm := &fakeMounter{backingDir: backing}
	drv := targets.NewNASDriver(targets.NASOptions{
		MountBaseDir:  mountBase,
		Mounter:       fm,
		LookupHost:    func(context.Context, string) ([]string, error) { return []string{"127.0.0.1"}, nil },
		ReadFreeSpace: func(string) (uint64, error) { return 10 << 30, nil },
	})

	const smbPassword = "SUPER-SECRET-SMB-PASSWORD-98765"
	spec := targets.TargetSpec{
		ID:    "bkt_nas1",
		Name:  "office-nas",
		Kind:  targets.KindNAS,
		HubID: "hub1",
		NAS: &targets.NASConfig{
			Protocol: "smb",
			Path:     fmt.Sprintf("smb://127.0.0.1:%d/backups/guildhall", port),
			Username: "guildhall",
		},
	}
	creds := targets.Credentials{Value: secrets.NewSecret(smbPassword)}

	res := drv.TestConnection(ctx, spec, creds, targets.ProbeOptions{ProbeBytes: 2048})
	if !res.OK {
		t.Fatalf("expected NAS TestConnection OK, got %+v", res)
	}
	if fm.mountCount != 1 || fm.unmountCnt != 1 {
		t.Fatalf("expected mount/unmount balance 1/1, got %d/%d", fm.mountCount, fm.unmountCnt)
	}

	// Put / Get / List / Delete
	if err := drv.PutObject(ctx, spec, creds, "sets/daily/bks_nas/data.age", strings.NewReader("hello-nas"), 9); err != nil {
		t.Fatalf("NAS PutObject: %v", err)
	}
	var got bytes.Buffer
	if err := drv.GetObject(ctx, spec, creds, "sets/daily/bks_nas/data.age", &got); err != nil {
		t.Fatalf("NAS GetObject: %v", err)
	}
	if got.String() != "hello-nas" {
		t.Fatalf("got %q want hello-nas", got.String())
	}
	if fm.mountCount != fm.unmountCnt {
		t.Fatalf("unbalanced mount/unmount: %d vs %d", fm.mountCount, fm.unmountCnt)
	}

	// Auth failure scrubs SMB password from TestResult!
	fm.failAuth = true
	failRes := drv.TestConnection(ctx, spec, creds, targets.ProbeOptions{ProbeBytes: 512})
	if failRes.OK || failRes.Checks[2].Check != "mount_auth" || failRes.Checks[2].Status != targets.CheckFail {
		t.Fatalf("expected mount_auth failure, got %+v", failRes)
	}
	if strings.Contains(failRes.Summary, smbPassword) || strings.Contains(failRes.Checks[2].Detail, smbPassword) {
		t.Fatalf("SMB password leaked in TestResult: %+v", failRes)
	}

	// DNS failure stops at dns and skips later checks.
	dnsFailDrv := targets.NewNASDriver(targets.NASOptions{
		MountBaseDir: mountBase,
		Mounter:      fm,
		LookupHost:   func(context.Context, string) ([]string, error) { return nil, errors.New("no such host") },
	})
	dnsSpec := spec
	dnsSpec.NAS = &targets.NASConfig{Protocol: "nfs", Path: "missing.nas.invalid:/exports/guild"}
	dnsRes := dnsFailDrv.TestConnection(ctx, dnsSpec, targets.Credentials{}, targets.ProbeOptions{ProbeBytes: 512})
	if dnsRes.OK || dnsRes.Checks[0].Check != "dns" || dnsRes.Checks[0].Status != targets.CheckFail || dnsRes.Checks[1].Status != targets.CheckSkipped {
		t.Fatalf("expected DNS failure with rest skipped, got %+v", dnsRes)
	}
}

func TestS3Driver(t *testing.T) {
	ctx := context.Background()
	const (
		bucket    = "guildhall-backups"
		region    = "us-east-1"
		accessKey = "AKIAIOSFODNN7EXAMPLE"
		secretKey = "wJalrXUtnFEMI/K7MDENG/bPxRfiCY-S3-SECRET"
	)

	fs3 := newFakeS3(bucket, region, accessKey, secretKey)
	fs3.pageSize = 2 // force ListObjectsV2 pagination!
	srv := httptest.NewServer(fs3)
	defer srv.Close()

	drv := targets.NewS3Driver(targets.S3Options{})
	spec := targets.TargetSpec{
		ID:    "bkt_s3_1",
		Name:  "minio-offsite",
		Kind:  targets.KindS3,
		HubID: "hub1",
		S3: &targets.S3Config{
			Endpoint:    srv.URL,
			Bucket:      bucket,
			Prefix:      "team-a",
			Region:      region,
			AccessKeyID: accessKey,
			PathStyle:   true,
		},
	}
	creds := targets.Credentials{Value: secrets.NewSecret(secretKey)}

	// 1. Happy path TestConnection
	res := drv.TestConnection(ctx, spec, creds, targets.ProbeOptions{ProbeBytes: 4096})
	if !res.OK {
		t.Fatalf("S3 TestConnection failed: %+v", res)
	}
	if len(res.Checks) != 6 {
		t.Fatalf("expected 6 S3 checks, got %d", len(res.Checks))
	}
	for _, c := range res.Checks {
		if c.Status != targets.CheckPass {
			t.Errorf("check %s status=%s (%s)", c.Check, c.Status, c.Message)
		}
	}

	// 2. Put multiple objects and verify paginated ListObjectsV2, GetObject, DeleteObject.
	for i := 1; i <= 5; i++ {
		key := fmt.Sprintf("sets/daily/bks_%02d/bundle.tar.gz.age", i)
		body := fmt.Sprintf("payload-%d", i)
		if err := drv.PutObject(ctx, spec, creds, key, strings.NewReader(body), int64(len(body))); err != nil {
			t.Fatalf("PutObject %s: %v", key, err)
		}
	}
	objs, err := drv.ListObjects(ctx, spec, creds, "sets/daily/")
	if err != nil || len(objs) != 5 {
		t.Fatalf("expected 5 paginated objects, got %d (err=%v)", len(objs), err)
	}
	var got bytes.Buffer
	if err := drv.GetObject(ctx, spec, creds, "sets/daily/bks_03/bundle.tar.gz.age", &got); err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	if got.String() != "payload-3" {
		t.Fatalf("got %q want payload-3", got.String())
	}
	if err := drv.DeleteObject(ctx, spec, creds, "sets/daily/bks_03/bundle.tar.gz.age"); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	objs, err = drv.ListObjects(ctx, spec, creds, "sets/daily/")
	if err != nil || len(objs) != 4 {
		t.Fatalf("expected 4 objects after delete, got %d (err=%v)", len(objs), err)
	}

	// 3. Bad credential fails at auth and NEVER leaks secret!
	badSecret := "BAD-SECRET-DO-NOT-LEAK-777"
	badRes := drv.TestConnection(ctx, spec, targets.Credentials{Value: secrets.NewSecret(badSecret)}, targets.ProbeOptions{ProbeBytes: 512})
	if badRes.OK || badRes.Checks[2].Check != "auth" || badRes.Checks[2].Status != targets.CheckFail || badRes.Checks[3].Status != targets.CheckSkipped {
		t.Fatalf("expected auth failure with remaining skipped, got %+v", badRes)
	}
	if strings.Contains(badRes.Summary, badSecret) || strings.Contains(badRes.Checks[2].Detail, badSecret) {
		t.Fatalf("bad S3 secret leaked: %+v", badRes)
	}

	// 4. Read-only bucket passes auth & list and fails at write_probe.
	fs3.mu.Lock()
	fs3.readOnly = true
	fs3.mu.Unlock()
	roRes := drv.TestConnection(ctx, spec, creds, targets.ProbeOptions{ProbeBytes: 512})
	if roRes.OK || roRes.Checks[4].Check != "write_probe" || roRes.Checks[4].Status != targets.CheckFail {
		t.Fatalf("expected write_probe failure on read-only bucket, got %+v", roRes)
	}
}

func TestGitDriver(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not found in PATH")
	}
	ctx := context.Background()
	bareRepo := filepath.Join(t.TempDir(), "backups.git")
	if out, err := exec.CommandContext(ctx, "git", "init", "--bare", "-q", bareRepo).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v (%s)", err, string(out))
	}

	drv := targets.NewGitDriver(targets.GitOptions{
		ScratchBaseDir: t.TempDir(),
		ChunkBytes:     1024, // 1 KiB chunks to exercise splitting cleanly
	})
	spec := targets.TargetSpec{
		ID:    "bkt_git1",
		Name:  "git-offsite",
		Kind:  targets.KindGit,
		HubID: "hub1",
		Git: &targets.GitConfig{
			URL:         bareRepo,
			MaxSetBytes: 16 * 1024,
		},
	}

	// 1. TestConnection passes all 5 checks and leaves zero connectivity-test refs behind!
	res := drv.TestConnection(ctx, spec, targets.Credentials{}, targets.ProbeOptions{})
	if !res.OK {
		t.Fatalf("Git TestConnection failed: %+v", res)
	}
	refsOut, err := exec.CommandContext(ctx, "git", "--git-dir", bareRepo, "show-ref").CombinedOutput()
	if err == nil && strings.Contains(string(refsOut), "connectivity-test") {
		t.Fatalf("connectivity-test ref was not deleted: %s", string(refsOut))
	}

	// 2. Chunked upload (> ChunkBytes) and exact reassembly on GetObject!
	chunkedPayload := bytes.Repeat([]byte("ABCDEF0123456789"), 220) // 3520 bytes (> 3 chunks of 1024)
	if err := drv.PutObject(ctx, spec, targets.Credentials{}, "sets/daily/bks_g1/bundle.tar.gz.age", bytes.NewReader(chunkedPayload), int64(len(chunkedPayload))); err != nil {
		t.Fatalf("Git PutObject chunked: %v", err)
	}
	if err := drv.PutObject(ctx, spec, targets.Credentials{}, "sets/daily/bks_g1/manifest.json", strings.NewReader(`{"set_id":"bks_g1"}`), 19); err != nil {
		t.Fatalf("Git PutObject manifest: %v", err)
	}
	objs, err := drv.ListObjects(ctx, spec, targets.Credentials{}, "sets/daily/")
	if err != nil || len(objs) != 2 {
		t.Fatalf("Git ListObjects = %+v, err=%v", objs, err)
	}
	var got bytes.Buffer
	if err := drv.GetObject(ctx, spec, targets.Credentials{}, "sets/daily/bks_g1/bundle.tar.gz.age", &got); err != nil {
		t.Fatalf("Git GetObject chunked: %v", err)
	}
	if !bytes.Equal(got.Bytes(), chunkedPayload) {
		t.Fatalf("reassembled payload length=%d want %d", got.Len(), len(chunkedPayload))
	}

	// 3. Oversized set rejected with ErrSetTooLarge.
	tooBig := bytes.Repeat([]byte("X"), 20*1024)
	if err := drv.PutObject(ctx, spec, targets.Credentials{}, "sets/daily/bks_big/bundle.tar.gz.age", bytes.NewReader(tooBig), int64(len(tooBig))); !errors.Is(err, targets.ErrSetTooLarge) {
		t.Fatalf("expected ErrSetTooLarge, got %v", err)
	}

	// 4. Deleting all files in a set removes the orphan branch completely.
	if err := drv.DeleteObject(ctx, spec, targets.Credentials{}, "sets/daily/bks_g1/bundle.tar.gz.age"); err != nil {
		t.Fatalf("Git DeleteObject bundle: %v", err)
	}
	if err := drv.DeleteObject(ctx, spec, targets.Credentials{}, "sets/daily/bks_g1/manifest.json"); err != nil {
		t.Fatalf("Git DeleteObject manifest: %v", err)
	}
	objs, err = drv.ListObjects(ctx, spec, targets.Credentials{}, "sets/daily/")
	if err != nil || len(objs) != 0 {
		t.Fatalf("expected 0 objects after deleting set branch, got %+v err=%v", objs, err)
	}
}

func TestConfigValidationAndKeyTraversalRejection(t *testing.T) {
	if err := targets.ValidateExternalDiskConfig(targets.ExternalDiskConfig{MountPath: "relative/path"}); !errors.Is(err, targets.ErrInvalidConfig) {
		t.Errorf("expected ErrInvalidConfig for relative mount path, got %v", err)
	}
	if err := targets.ValidateNASConfig(targets.NASConfig{Protocol: "ftp", Path: "ftp://nas/share"}); !errors.Is(err, targets.ErrInvalidConfig) {
		t.Errorf("expected ErrInvalidConfig for bad NAS protocol, got %v", err)
	}
	if err := targets.ValidateNASConfig(targets.NASConfig{Protocol: "nfs", Path: "nas.local:/export/backups"}); err != nil {
		t.Errorf("valid NFS path rejected: %v", err)
	}
	if err := targets.ValidateS3Config(targets.S3Config{Endpoint: "https://s3.example.com", Bucket: "BAD_BUCKET", AccessKeyID: "AK"}); !errors.Is(err, targets.ErrInvalidConfig) {
		t.Errorf("expected ErrInvalidConfig for invalid S3 bucket, got %v", err)
	}
	if err := targets.ValidateGitConfig(targets.GitConfig{URL: "not-a-valid-url"}); !errors.Is(err, targets.ErrInvalidConfig) {
		t.Errorf("expected ErrInvalidConfig for invalid git URL, got %v", err)
	}

	drv := targets.NewExternalDiskDriver(targets.ExternalDiskOptions{})
	spec := targets.TargetSpec{
		Kind:         targets.KindExternalDisk,
		HubID:        "hub1",
		ExternalDisk: &targets.ExternalDiskConfig{MountPath: t.TempDir()},
	}
	if err := drv.PutObject(context.Background(), spec, targets.Credentials{}, "../escape.txt", strings.NewReader("x"), 1); !errors.Is(err, targets.ErrInvalidConfig) {
		t.Errorf("expected ErrInvalidConfig for traversal key, got %v", err)
	}
}
