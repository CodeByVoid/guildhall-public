package blob_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type fakeVerifier struct {
	sessions map[string]identity.Session
	errs     map[string]error
}

func (f *fakeVerifier) VerifyAccessToken(_ context.Context, rawToken string) (identity.Session, error) {
	if err, ok := f.errs[rawToken]; ok {
		return identity.Session{}, err
	}
	if sess, ok := f.sessions[rawToken]; ok {
		return sess, nil
	}
	return identity.Session{}, identity.ErrTokenExpired
}

type fakePrivacy struct {
	needs map[string]bool
}

func (f *fakePrivacy) NeedsPrivacyAck(_ context.Context, memberID string) (bool, error) {
	return f.needs[memberID], nil
}

func openTestBlobStore(t *testing.T, maxPut int64) (*store.Store, *blob.Store, string) {
	t.Helper()
	dir := t.TempDir()
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(context.Background(), store.Options{
		Path:      filepath.Join(dir, "guild.db"),
		BackupDir: filepath.Join(dir, "backups"),
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	blobRoot := filepath.Join(dir, "blobs")
	bs, err := blob.Open(st, blob.Config{
		Root:        blobRoot,
		MaxPutBytes: maxPut,
		Now:         func() time.Time { return time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("blob.Open: %v", err)
	}
	return st, bs, blobRoot
}

func TestStorePutStatRefAndDedup(t *testing.T) {
	db, bs, blobRoot := openTestBlobStore(t, 1024)
	ctx := context.Background()

	payload := []byte("hello guild hall blob payload 0123456789")
	sum := sha256.Sum256(payload)
	wantHash := hex.EncodeToString(sum[:])

	meta, err := bs.Put(ctx, bytes.NewReader(payload), blob.PutOptions{
		Class:          blob.ClassLog,
		ExpectedSHA256: wantHash,
	})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if meta.SHA256 != wantHash || meta.Size != int64(len(payload)) || meta.Class != blob.ClassLog {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	// Verify content-addressed sharded path <root>/<aa>/<bb>/<sha256>.
	wantPath := filepath.Join(blobRoot, wantHash[0:2], wantHash[2:4], wantHash)
	gotBytes, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("read sharded file: %v", err)
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("file content mismatch")
	}

	// Staging directory must have no leftover temp files.
	tmpEntries, err := os.ReadDir(filepath.Join(blobRoot, "tmp"))
	if err != nil {
		t.Fatalf("readdir tmp: %v", err)
	}
	if len(tmpEntries) != 0 {
		t.Fatalf("expected empty tmp dir, found %d files", len(tmpEntries))
	}

	// Duplicate upload deduplicates cleanly and preserves original class/created_at.
	meta2, err := bs.Put(ctx, bytes.NewReader(payload), blob.PutOptions{Class: blob.ClassAttachment})
	if err != nil {
		t.Fatalf("Put duplicate: %v", err)
	}
	if meta2.SHA256 != wantHash || meta2.Size != meta.Size {
		t.Fatalf("duplicate meta mismatch: %+v", meta2)
	}

	// AddRef and ReleaseRef inside store.Tx.
	if err := db.Tx(ctx, func(w *store.Writer) error {
		if err := bs.AddRef(ctx, w, wantHash); err != nil {
			return err
		}
		return bs.AddRef(ctx, w, wantHash)
	}); err != nil {
		t.Fatalf("AddRef: %v", err)
	}
	stMeta, err := bs.Stat(ctx, wantHash)
	if err != nil || stMeta.Refs != 2 {
		t.Fatalf("Stat after AddRef: meta=%+v err=%v", stMeta, err)
	}
	if err := db.Tx(ctx, func(w *store.Writer) error {
		return bs.ReleaseRef(ctx, w, wantHash)
	}); err != nil {
		t.Fatalf("ReleaseRef: %v", err)
	}
	stMeta, err = bs.Stat(ctx, wantHash)
	if err != nil || stMeta.Refs != 1 {
		t.Fatalf("Stat after ReleaseRef: meta=%+v err=%v", stMeta, err)
	}

	// Oversized payload fails cleanly and removes temp file.
	oversized := bytes.Repeat([]byte("A"), 1025)
	if _, err := bs.Put(ctx, bytes.NewReader(oversized), blob.PutOptions{}); !errors.Is(err, blob.ErrTooLarge) {
		t.Fatalf("expected ErrTooLarge, got %v", err)
	}
	tmpEntries, _ = os.ReadDir(filepath.Join(blobRoot, "tmp"))
	if len(tmpEntries) != 0 {
		t.Fatalf("temp file leaked after ErrTooLarge: %d", len(tmpEntries))
	}

	// Mismatched expected SHA-256 fails cleanly.
	wrongHash := strings.Repeat("0", 64)
	if _, err := bs.Put(ctx, bytes.NewReader(payload), blob.PutOptions{ExpectedSHA256: wrongHash}); !errors.Is(err, blob.ErrHashMismatch) {
		t.Fatalf("expected ErrHashMismatch, got %v", err)
	}

	// Path traversal / invalid hash rejected.
	for _, bad := range []string{"../etc/passwd", strings.ToUpper(wantHash), "abc123", wantHash + "0"} {
		if _, err := bs.Path(bad); !errors.Is(err, blob.ErrInvalidHash) {
			t.Fatalf("Path(%q): want ErrInvalidHash, got %v", bad, err)
		}
	}
}

func TestHTTPPutGetRangeAuthAndAccess(t *testing.T) {
	_, bs, _ := openTestBlobStore(t, 64)

	verifier := &fakeVerifier{
		sessions: map[string]identity.Session{
			"tok-alice": {MemberID: "mem_alice", DeviceID: "dev_1", ClientKind: identity.ClientKindMacOS},
			"tok-bob":   {MemberID: "mem_bob", DeviceID: "dev_2", ClientKind: identity.ClientKindIOS},
		},
		errs: map[string]error{
			"tok-revoked": identity.ErrDeviceRevoked,
		},
	}
	privacy := &fakePrivacy{needs: map[string]bool{}}
	recovering := false
	privateBlobs := map[string]string{} // sha256 -> creator memberID

	h, err := blob.NewHandler(bs, blob.HTTPConfig{
		Verifier: verifier,
		Privacy:  privacy,
		Recovering: func() bool {
			return recovering
		},
		AccessCheck: func(_ context.Context, sess identity.Session, digest string) error {
			if owner, isPriv := privateBlobs[digest]; isPriv && owner != sess.MemberID {
				return blob.ErrPrivateThread
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/blob", h)
	mux.Handle("/blob/", h)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// 1. Unauthenticated PUT is rejected with 401.
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/blob", strings.NewReader("0123456789abcdefghij"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("unauth PUT: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth PUT status = %d, want 401", resp.StatusCode)
	}

	// 2. Revoked device token gets 401 device_revoked.
	req, _ = http.NewRequest(http.MethodPut, ts.URL+"/blob", strings.NewReader("abc"))
	req.Header.Set("Authorization", "Bearer tok-revoked")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("revoked PUT: %v", err)
	}
	var errBody struct {
		Code   string `json:"code"`
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&errBody)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || errBody.Reason != "device_revoked" {
		t.Fatalf("revoked PUT: status=%d body=%+v", resp.StatusCode, errBody)
	}

	// 3. Authenticated PUT succeeds and returns ID, SHA-256, and size.
	data := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	req, _ = http.NewRequest(http.MethodPut, ts.URL+"/blob?name=report.txt", bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer tok-alice")
	req.Header.Set("Content-Type", "text/plain")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT /blob: %v", err)
	}
	var putResp blob.PutResponse
	if err := json.NewDecoder(resp.Body).Decode(&putResp); err != nil {
		t.Fatalf("decode put response: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200", resp.StatusCode)
	}
	if putResp.ID == "" || putResp.ID != putResp.SHA256 || putResp.SizeBytes != int64(len(data)) {
		t.Fatalf("unexpected PUT response: %+v", putResp)
	}

	// 4. Full GET /blob/{id}.
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/blob/"+putResp.ID+"?name=report.txt", nil)
	req.Header.Set("Authorization", "Bearer tok-alice")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET full: %v", err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(got, data) {
		t.Fatalf("GET full: status=%d len=%d", resp.StatusCode, len(got))
	}
	if resp.Header.Get("ETag") != `"`+putResp.ID+`"` {
		t.Fatalf("ETag = %q", resp.Header.Get("ETag"))
	}
	if !strings.Contains(resp.Header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("Content-Disposition = %q, want attachment", resp.Header.Get("Content-Disposition"))
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", resp.Header.Get("X-Content-Type-Options"))
	}

	// 5. Partial GET with Range: bytes=0-9 -> 206 Partial Content.
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/blob/"+putResp.ID, nil)
	req.Header.Set("Authorization", "Bearer tok-alice")
	req.Header.Set("Range", "bytes=0-9")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET range: %v", err)
	}
	part, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("GET range status = %d, want 206", resp.StatusCode)
	}
	if string(part) != "0123456789" {
		t.Fatalf("GET range body = %q, want 0123456789", string(part))
	}
	if resp.Header.Get("Content-Range") != "bytes 0-9/36" {
		t.Fatalf("Content-Range = %q, want bytes 0-9/36", resp.Header.Get("Content-Range"))
	}

	// 6. Conditional GET If-None-Match -> 304 Not Modified.
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/blob/"+putResp.ID, nil)
	req.Header.Set("Authorization", "Bearer tok-alice")
	req.Header.Set("If-None-Match", `"`+putResp.ID+`"`)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET If-None-Match: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("If-None-Match status = %d, want 304", resp.StatusCode)
	}

	// 7. Access check blocks Bob from reading Alice's private-thread blob.
	privateBlobs[putResp.ID] = "mem_alice"
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/blob/"+putResp.ID, nil)
	req.Header.Set("Authorization", "Bearer tok-bob")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET private as bob: %v", err)
	}
	errBody = struct {
		Code   string `json:"code"`
		Reason string `json:"reason"`
	}{}
	_ = json.NewDecoder(resp.Body).Decode(&errBody)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || errBody.Reason != "private_thread" {
		t.Fatalf("private blob as bob: status=%d body=%+v", resp.StatusCode, errBody)
	}

	// 8. HTML content is neutralized to application/octet-stream (never text/html).
	htmlBytes := []byte("<html><body><script>alert(1)</script></body></html>")
	req, _ = http.NewRequest(http.MethodPut, ts.URL+"/blob", bytes.NewReader(htmlBytes))
	req.Header.Set("Authorization", "Bearer tok-alice")
	resp, _ = http.DefaultClient.Do(req)
	var htmlPut blob.PutResponse
	_ = json.NewDecoder(resp.Body).Decode(&htmlPut)
	_ = resp.Body.Close()

	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/blob/"+htmlPut.ID+"?content_type=text/html", nil)
	req.Header.Set("Authorization", "Bearer tok-alice")
	resp, _ = http.DefaultClient.Do(req)
	_ = resp.Body.Close()
	if resp.Header.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("HTML blob Content-Type = %q, want application/octet-stream", resp.Header.Get("Content-Type"))
	}

	// 9. Oversized streaming PUT (unknown Content-Length) returns 413 body_too_large.
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write(bytes.Repeat([]byte("X"), 100))
		_ = pw.Close()
	}()
	req, _ = http.NewRequest(http.MethodPut, ts.URL+"/blob", pr)
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer tok-alice")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("oversized PUT: %v", err)
	}
	errBody = struct {
		Code   string `json:"code"`
		Reason string `json:"reason"`
	}{}
	_ = json.NewDecoder(resp.Body).Decode(&errBody)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge || errBody.Reason != "body_too_large" {
		t.Fatalf("oversized PUT: status=%d body=%+v", resp.StatusCode, errBody)
	}

	// 10. Privacy gate rejects unacknowledged member with 412 privacy_ack_required.
	privacy.needs["mem_bob"] = true
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/blob/"+htmlPut.ID, nil)
	req.Header.Set("Authorization", "Bearer tok-bob")
	resp, _ = http.DefaultClient.Do(req)
	errBody = struct {
		Code   string `json:"code"`
		Reason string `json:"reason"`
	}{}
	_ = json.NewDecoder(resp.Body).Decode(&errBody)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPreconditionFailed || errBody.Reason != "privacy_ack_required" {
		t.Fatalf("privacy gate: status=%d body=%+v", resp.StatusCode, errBody)
	}

	// 11. Recovering gate returns 503 hub_recovering + Retry-After.
	recovering = true
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/blob/"+htmlPut.ID, nil)
	req.Header.Set("Authorization", "Bearer tok-alice")
	resp, _ = http.DefaultClient.Do(req)
	errBody = struct {
		Code   string `json:"code"`
		Reason string `json:"reason"`
	}{}
	_ = json.NewDecoder(resp.Body).Decode(&errBody)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || errBody.Reason != "hub_recovering" || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("recovering gate: status=%d retry=%q body=%+v", resp.StatusCode, resp.Header.Get("Retry-After"), errBody)
	}
}
