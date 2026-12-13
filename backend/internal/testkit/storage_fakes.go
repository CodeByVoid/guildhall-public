package testkit

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// FakeS3 is an in-memory HTTP S3-compatible bucket fake supporting PUT, GET, HEAD, DELETE,
// and ListObjectsV2 (`GET /{bucket}?list-type=2&prefix=...`) plus error injection for V6 backup
// target tests (Dev Plan §3.10 Storage, R41).
type FakeS3 struct {
	srv *httptest.Server

	mu         sync.RWMutex
	objects    map[string]map[string][]byte // bucket -> key -> bytes
	failStatus int
	failMethod string // optional method filter ("" = all)
}

// NewFakeS3 starts a loopback FakeS3 HTTP server. Call Close() when done.
func NewFakeS3(buckets ...string) *FakeS3 {
	f := &FakeS3{
		objects: make(map[string]map[string][]byte),
	}
	for _, b := range buckets {
		f.objects[b] = make(map[string][]byte)
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	return f
}

// URL returns the loopback S3 endpoint URL.
func (f *FakeS3) URL() string { return f.srv.URL }

// Close shuts down the underlying httptest.Server.
func (f *FakeS3) Close() { f.srv.Close() }

// CreateBucket ensures bucket exists in FakeS3.
func (f *FakeS3) CreateBucket(bucket string) {
	f.mu.Lock()
	if _, ok := f.objects[bucket]; !ok {
		f.objects[bucket] = make(map[string][]byte)
	}
	f.mu.Unlock()
}

// SetFailure injects an HTTP status code on all requests (or only requests matching method).
// Passing status==0 clears the failure.
func (f *FakeS3) SetFailure(method string, status int) {
	f.mu.Lock()
	f.failMethod = strings.ToUpper(strings.TrimSpace(method))
	f.failStatus = status
	f.mu.Unlock()
}

// GetObject returns a copy of stored bytes for bucket/key.
func (f *FakeS3) GetObject(bucket, key string) ([]byte, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	b, ok := f.objects[bucket]
	if !ok {
		return nil, false
	}
	data, ok := b[key]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), data...), true
}

// ListKeys returns sorted keys in bucket matching prefix.
func (f *FakeS3) ListKeys(bucket, prefix string) []string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	b := f.objects[bucket]
	keys := make([]string, 0, len(b))
	for k := range b {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

func (f *FakeS3) serveHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.RLock()
	failSt := f.failStatus
	failMethod := f.failMethod
	f.mu.RUnlock()
	if failSt != 0 && (failMethod == "" || failMethod == r.Method) {
		http.Error(w, fmt.Sprintf("simulated S3 HTTP %d", failSt), failSt)
		return
	}

	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, hasKey := strings.Cut(trimmed, "/")
	if bucket == "" {
		http.NotFound(w, r)
		return
	}

	if !hasKey || key == "" {
		switch r.Method {
		case http.MethodHead:
			f.mu.RLock()
			_, ok := f.objects[bucket]
			f.mu.RUnlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		case http.MethodPut:
			f.CreateBucket(bucket)
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			f.handleListObjects(w, r, bucket)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
		return
	}

	switch r.Method {
	case http.MethodPut:
		data, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
		if err != nil {
			http.Error(w, "read body failed", http.StatusInternalServerError)
			return
		}
		f.mu.Lock()
		b, ok := f.objects[bucket]
		if !ok {
			f.mu.Unlock()
			http.Error(w, "NoSuchBucket", http.StatusNotFound)
			return
		}
		b[key] = data
		f.mu.Unlock()
		w.Header().Set("ETag", fmt.Sprintf(`"%x"`, len(data)))
		w.WriteHeader(http.StatusOK)

	case http.MethodGet, http.MethodHead:
		data, ok := f.GetObject(bucket, key)
		if !ok {
			http.Error(w, "NoSuchKey", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = io.Copy(w, bytes.NewReader(data))
		}

	case http.MethodDelete:
		f.mu.Lock()
		if b, ok := f.objects[bucket]; ok {
			delete(b, key)
		}
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

type s3ListResult struct {
	XMLName  xml.Name        `xml:"ListBucketResult"`
	Name     string          `xml:"Name"`
	Prefix   string          `xml:"Prefix"`
	Contents []s3ListContent `xml:"Contents"`
}

type s3ListContent struct {
	Key  string `xml:"Key"`
	Size int    `xml:"Size"`
}

func (f *FakeS3) handleListObjects(w http.ResponseWriter, r *http.Request, bucket string) {
	prefix := r.URL.Query().Get("prefix")
	f.mu.RLock()
	b, ok := f.objects[bucket]
	if !ok {
		f.mu.RUnlock()
		http.Error(w, "NoSuchBucket", http.StatusNotFound)
		return
	}
	keys := make([]string, 0, len(b))
	for k := range b {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	contents := make([]s3ListContent, 0, len(keys))
	for _, k := range keys {
		contents = append(contents, s3ListContent{Key: k, Size: len(b[k])})
	}
	f.mu.RUnlock()

	res := s3ListResult{Name: bucket, Prefix: prefix, Contents: contents}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(res)
}

// FakeGitRemote simulates the ordered R40 Git archive/devinfo remote connectivity checks
// (`dns`, `tcp_tls` or `ssh_host_key`, `auth`, `read`, `write`) with configurable failure injection
// at any single step so tests can verify each check fails cleanly with its own error text (Dev Plan §3.10, §18.2).
type FakeGitRemote struct {
	mu          sync.RWMutex
	clock       func() time.Time
	sshHostKey  string
	failAtCheck string // "", "dns", "tcp_tls", "ssh_host_key", "auth", "read", "write"
	failError   string
}

// NewFakeGitRemote returns a FakeGitRemote whose checks all pass by default.
func NewFakeGitRemote(clock func() time.Time) *FakeGitRemote {
	if clock == nil {
		clock = time.Now
	}
	return &FakeGitRemote{
		clock:      clock,
		sshHostKey: "SHA256:FakeHostKeyFingerprintGuildHallTest000001",
	}
}

// SetFailure configures which ordered check fails (e.g. "dns", "tcp_tls", "ssh_host_key", "auth",
// "read", "write") and its error text. Pass "" to restore all-pass behavior.
func (g *FakeGitRemote) SetFailure(checkKey, errText string) {
	g.mu.Lock()
	g.failAtCheck = strings.TrimSpace(checkKey)
	g.failError = errText
	g.mu.Unlock()
}

// RunChecks executes the ordered R40 connectivity checks and returns a canonical `*v1.TestResult`.
func (g *FakeGitRemote) RunChecks(testID string, authKind v1.GitAuthKind) *v1.TestResult {
	g.mu.RLock()
	failAt := g.failAtCheck
	failErr := g.failError
	hostKey := g.sshHostKey
	nowMs := g.clock().UTC().UnixMilli()
	g.mu.RUnlock()

	transportKey := "tcp_tls"
	if authKind == v1.GitAuthKind_GIT_AUTH_KIND_SSH_DEPLOY_KEY {
		transportKey = "ssh_host_key"
	}
	order := []string{"dns", transportKey, "auth", "read", "write"}

	checks := make([]*v1.TestCheck, 0, len(order))
	failed := false
	for _, key := range order {
		if failed {
			checks = append(checks, &v1.TestCheck{
				Key:   key,
				State: v1.CheckState_CHECK_STATE_SKIPPED,
			})
			continue
		}
		if failAt != "" && key == failAt {
			failed = true
			msg := failErr
			if msg == "" {
				msg = fmt.Sprintf("simulated %s check failure", key)
			}
			checks = append(checks, &v1.TestCheck{
				Key:        key,
				State:      v1.CheckState_CHECK_STATE_FAIL,
				ErrorText:  msg,
				DurationMs: 18,
			})
			continue
		}
		var facts map[string]string
		if key == "ssh_host_key" {
			facts = map[string]string{"fingerprint": hostKey}
		}
		if key == "write" {
			facts = map[string]string{"probe_ref_deleted": "true"}
		}
		checks = append(checks, &v1.TestCheck{
			Key:        key,
			State:      v1.CheckState_CHECK_STATE_PASS,
			DurationMs: 12,
			Facts:      facts,
		})
	}

	state := v1.TestState_TEST_STATE_PASSED
	summary := "All archive remote checks passed"
	if failed {
		state = v1.TestState_TEST_STATE_FAILED
		summary = fmt.Sprintf("Archive remote check failed at %s", failAt)
	}
	return &v1.TestResult{
		TestId:    testID,
		State:     state,
		Checks:    checks,
		StartedAt: nowMs,
		EndedAt:   proto.Int64(nowMs + 60),
		Summary:   summary,
	}
}
