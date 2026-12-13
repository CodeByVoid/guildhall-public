package backup_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/backup"
	"github.com/CodeByVoid/guildhall/backend/internal/cleanup"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// --- SigV4-verifying Fake S3 Server ---

type wp189S3Server struct {
	mu        sync.RWMutex
	bucket    string
	region    string
	accessKey string
	secretKey string
	objects   map[string][]byte
	srv       *httptest.Server
}

func newWP189S3Server(t *testing.T, bucket, region, accessKey, secretKey string) *wp189S3Server {
	t.Helper()
	s := &wp189S3Server{
		bucket:    bucket,
		region:    region,
		accessKey: accessKey,
		secretKey: secretKey,
		objects:   make(map[string][]byte),
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	t.Cleanup(func() { s.srv.Close() })
	return s
}

func (s *wp189S3Server) URL() string { return s.srv.URL }

func (s *wp189S3Server) SetSecret(secretKey string) {
	s.mu.Lock()
	s.secretKey = secretKey
	s.mu.Unlock()
}

func (s *wp189S3Server) Keys() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.objects))
	for k := range s.objects {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (s *wp189S3Server) verifySigV4(r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") {
		return false
	}
	// Parse Credential=<ak>/<date>/<region>/s3/aws4_request, SignedHeaders=..., Signature=<hex>
	var cred, signedHeaders, gotSig string
	for _, part := range strings.Split(strings.TrimPrefix(auth, "AWS4-HMAC-SHA256 "), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch k {
		case "Credential":
			cred = v
		case "SignedHeaders":
			signedHeaders = v
		case "Signature":
			gotSig = v
		}
	}
	credParts := strings.Split(cred, "/")
	if len(credParts) != 5 {
		return false
	}
	s.mu.RLock()
	wantAK := s.accessKey
	wantSK := s.secretKey
	s.mu.RUnlock()
	if credParts[0] != wantAK {
		return false
	}
	dateStamp := credParts[1]
	region := credParts[2]
	amzDate := r.Header.Get("X-Amz-Date")
	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	host := r.Host

	canonicalHeaders := fmt.Sprintf("host:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n",
		strings.ToLower(host), payloadHash, amzDate)

	// Rebuild canonical query sorted identically to S3Driver.
	q := r.URL.Query()
	var qKeys []string
	for k := range q {
		qKeys = append(qKeys, k)
	}
	sort.Strings(qKeys)
	var qParts []string
	for _, k := range qKeys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			qParts = append(qParts, awsEncodeTest(k)+"="+awsEncodeTest(v))
		}
	}
	canonicalQuery := strings.Join(qParts, "&")

	segs := strings.Split(r.URL.Path, "/")
	for i, seg := range segs {
		segs[i] = awsEncodeTest(seg)
	}
	canonicalURI := strings.Join(segs, "/")
	if !strings.HasPrefix(canonicalURI, "/") {
		canonicalURI = "/" + canonicalURI
	}

	canonicalReq := strings.Join([]string{
		r.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")
	crSum := sha256.Sum256([]byte(canonicalReq))
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, region)
	strToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(crSum[:]),
	}, "\n")

	hmacFn := func(key, data []byte) []byte {
		m := hmac.New(sha256.New, key)
		_, _ = m.Write(data)
		return m.Sum(nil)
	}
	kDate := hmacFn([]byte("AWS4"+wantSK), []byte(dateStamp))
	kRegion := hmacFn(kDate, []byte(region))
	kService := hmacFn(kRegion, []byte("s3"))
	kSigning := hmacFn(kService, []byte("aws4_request"))
	wantSig := hex.EncodeToString(hmacFn(kSigning, []byte(strToSign)))
	return hmac.Equal([]byte(wantSig), []byte(gotSig))
}

func awsEncodeTest(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func (s *wp189S3Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.verifySigV4(r) {
		http.Error(w, "SignatureDoesNotMatch", http.StatusForbidden)
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, hasKey := strings.Cut(trimmed, "/")
	if bucket != s.bucket {
		http.Error(w, "NoSuchBucket", http.StatusNotFound)
		return
	}

	if !hasKey || key == "" {
		switch r.Method {
		case http.MethodHead:
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			if r.URL.Query().Has("versioning") {
				w.Header().Set("Content-Type", "application/xml")
				_, _ = io.WriteString(w, `<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`)
				return
			}
			prefix := r.URL.Query().Get("prefix")
			type item struct {
				Key          string `xml:"Key"`
				Size         int    `xml:"Size"`
				LastModified string `xml:"LastModified"`
			}
			type listResp struct {
				XMLName     xml.Name `xml:"ListBucketResult"`
				IsTruncated bool     `xml:"IsTruncated"`
				Contents    []item   `xml:"Contents"`
			}
			s.mu.RLock()
			var items []item
			for k, data := range s.objects {
				if strings.HasPrefix(k, prefix) {
					items = append(items, item{
						Key:          k,
						Size:         len(data),
						LastModified: time.Now().UTC().Format(time.RFC3339),
					})
				}
			}
			s.mu.RUnlock()
			sort.Slice(items, func(i, j int) bool { return items[i].Key < items[j].Key })
			w.Header().Set("Content-Type", "application/xml")
			_ = xml.NewEncoder(w).Encode(listResp{Contents: items})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}

	switch r.Method {
	case http.MethodPut:
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Lock()
		s.objects[key] = data
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		s.mu.RLock()
		data, ok := s.objects[key]
		s.mu.RUnlock()
		if !ok {
			http.Error(w, "NoSuchKey", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	case http.MethodDelete:
		s.mu.Lock()
		delete(s.objects, key)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// --- Full WP-189 Backup Environment ---

type wp189BackupEnv struct {
	t         *testing.T
	ctx       context.Context
	hubRoot   string
	clock     *testkit.FakeClock
	store     *store.Store
	secrets   *secrets.Store
	audit     *audit.Log
	policy    *policy.Engine
	twoperson *twoperson.Manager
	alerts    *alerts.Service
	deleter   *cleanup.Deleter
	logBuf    *bytes.Buffer
	mgr       *backup.Manager
	rpc       *backup.AdminHandler
}

func newWP189BackupEnv(t *testing.T, twoSuperAdmins bool) *wp189BackupEnv {
	t.Helper()
	ctx := context.Background()
	hubRoot := t.TempDir()
	clk := testkit.NewClock(time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC))

	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(hubRoot, "db", "guild.db"),
		CacheSizeBytes: 8 << 20,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	auditDir := filepath.Join(hubRoot, "audit")
	aud, err := audit.Open(st, audit.Options{
		Dir:          auditDir,
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	masterKey := make([]byte, secrets.MasterKeySize)
	for i := range masterKey {
		masterKey[i] = byte(i + 7)
	}
	secStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(hubRoot, "secrets"),
		Keychain: memKeychain{key: masterKey},
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("open secrets: %v", err)
	}
	t.Cleanup(func() { _ = secStore.Close() })

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("new policy: %v", err)
	}

	nowMs := clk.UnixMilli()
	err = st.Tx(ctx, func(w *store.Writer) error {
		for _, stmt := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild Org', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_1', 'org_1', 'alpha', 'active', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_sa1', 'ou_sa1', 'Owner SA1', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_admin', 'ou_admin', 'Plain Admin', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_member', 'ou_member', 'Regular Member', 'en', 'active')`, nil},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_sa1', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_sa1', 'super_admin', 'all', 'seed', ?, 'owner')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_admin', 'admin', 'all', 'mem_sa1', ?, 'admin')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_member', 'member', 'all', 'mem_sa1', ?, 'member')`, []any{nowMs}},
		} {
			if _, err := w.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
				return err
			}
		}
		if twoSuperAdmins {
			if _, err := w.ExecContext(ctx, `INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_sa2', 'ou_sa2', 'Second SA2', 'en', 'active')`); err != nil {
				return err
			}
			if _, err := w.ExecContext(ctx, `INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_sa2', 'super_admin', 'all', 'mem_sa1', ?, 'second sa')`, nowMs); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed db: %v", err)
	}

	// Seed a tiny Hermes memory file so nightly/manual bundles also exercise Hermes snapshot verification.
	hermesDir := filepath.Join(hubRoot, "hermes")
	if err := os.MkdirAll(filepath.Join(hermesDir, "memories"), 0o700); err != nil {
		t.Fatalf("mkdir hermes: %v", err)
	}
	if err := os.WriteFile(filepath.Join(hermesDir, "memories", "team.md"), []byte("team memory\n"), 0o600); err != nil {
		t.Fatalf("write hermes memory: %v", err)
	}

	tpMgr, err := twoperson.New(st, pol, twoperson.Options{
		Audit: backupTPAuditAdapter{log: aud},
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("new twoperson: %v", err)
	}

	odSvc, err := onduty.New(st, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(pol),
		Audit: onduty.NewAuditLogSink(aud),
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("new onduty: %v", err)
	}
	alSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(odSvc),
		Roles:  alerts.NewPolicyRoleDirectory(pol),
		Audit:  alerts.NewAuditLogSink(aud),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("new alerts: %v", err)
	}

	hubKP, err := backup.GenerateAgeIdentity()
	if err != nil {
		t.Fatalf("generate hub age key: %v", err)
	}
	bgKP, err := backup.GenerateAgeIdentity()
	if err != nil {
		t.Fatalf("generate breakglass age key: %v", err)
	}
	hubIDKey, hubRecip, bgRecip := hubKP.Identity, hubKP.Recipient, bgKP.Recipient

	reg := metrics.NewRegistry(metrics.Options{})
	bMet, err := backup.NewRegistryMetrics(reg)
	if err != nil {
		t.Fatalf("new backup metrics: %v", err)
	}

	logBuf := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// Create cleanup.Deleter backed by backup.Manager as BackupGuard (two-step binding via pointer).
	var guardRef *backup.Manager
	del, err := cleanup.NewDeleter(cleanup.DeleterOptions{
		HubRoot: hubRoot,
		BackupGuard: backupGuardFunc(func(ctx context.Context, path string) (bool, string) {
			if guardRef == nil {
				return true, "manager not initialized"
			}
			return guardRef.IsProtectedBackup(ctx, path)
		}),
	})
	if err != nil {
		t.Fatalf("new cleanup deleter: %v", err)
	}

	mgr, err := backup.NewManager(backup.Config{
		HubID:               "hub_wp189",
		HubRoot:             hubRoot,
		Caps:                limits.For(limits.Lean, limits.DiskNormal),
		Store:               st,
		Secrets:             secStore,
		Policy:              pol,
		TwoPerson:           tpMgr,
		HubRecipient:        hubRecip,
		HubIdentity:         hubIDKey,
		BreakGlassRecipient: bgRecip,
		Deleter:             del,
		Alerts:              alerts.NewBackupSink(alSvc),
		Audit:               backup.NewAuditSink(aud),
		Metrics:             bMet,
		TestBackupBytes:     32 * 1024, // 32 KiB fast deterministic test payload
		ProbeBytes:          16 * 1024,
		Now:                 clk.Now,
		Logger:              logger,
	})
	if err != nil {
		t.Fatalf("new backup manager: %v", err)
	}
	guardRef = mgr
	t.Cleanup(func() { _ = mgr.WaitAllAsyncTests(context.Background()) })

	return &wp189BackupEnv{
		t:         t,
		ctx:       ctx,
		hubRoot:   hubRoot,
		clock:     clk,
		store:     st,
		secrets:   secStore,
		audit:     aud,
		policy:    pol,
		twoperson: tpMgr,
		alerts:    alSvc,
		deleter:   del,
		logBuf:    logBuf,
		mgr:       mgr,
		rpc:       backup.NewAdminHandler(mgr),
	}
}

type backupTPAuditAdapter struct{ log *audit.Log }

func (a backupTPAuditAdapter) Record(ctx context.Context, ev twoperson.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{Actor: ev.Actor, Action: ev.Action, Target: ev.Target, Details: ev.Detail})
	return err
}

func (a backupTPAuditAdapter) RecordTx(ctx context.Context, w *store.Writer, ev twoperson.AuditEvent) error {
	_, err := a.log.AppendTx(ctx, w, audit.Entry{Actor: ev.Actor, Action: ev.Action, Target: ev.Target, Details: ev.Detail})
	return err
}

func backupSessionCtx(memberID string, kind identity.ClientKind) context.Context {
	return identity.WithSession(context.Background(), identity.Session{
		MemberID:   memberID,
		DeviceID:   "dev_bkp_" + memberID,
		ClientKind: kind,
	})
}

func assertNoBackupSecretLeak(t *testing.T, env *wp189BackupEnv, needle string, rpcPayloads ...proto.Message) {
	t.Helper()
	for i, msg := range rpcPayloads {
		if msg == nil {
			continue
		}
		raw, _ := protojson.Marshal(msg)
		if strings.Contains(string(raw), needle) {
			t.Fatalf("secret leaked in backup RPC response #%d: %s", i, string(raw))
		}
	}
	if strings.Contains(env.logBuf.String(), needle) {
		t.Fatalf("secret leaked in backup logs:\n%s", env.logBuf.String())
	}
	err := env.store.Read(env.ctx, func(r *store.Reader) error {
		for _, q := range []string{
			`SELECT config_json || ' ' || COALESCE(secret_ref,'') || ' ' || COALESCE(last_test_result,'') || ' ' || COALESCE(last_restore_test_result,'') FROM backup_target`,
			`SELECT COALESCE(details,'') FROM audit`,
			`SELECT payload_json || ' ' || COALESCE(result,'') FROM two_person_request`,
			`SELECT CAST(payload AS TEXT) FROM event`,
		} {
			rows, err := r.QueryContext(env.ctx, q)
			if err != nil {
				return err
			}
			for rows.Next() {
				var text string
				if serr := rows.Scan(&text); serr != nil {
					_ = rows.Close()
					return serr
				}
				if strings.Contains(text, needle) {
					_ = rows.Close()
					t.Fatalf("secret leaked in SQLite query %q: %s", q, text)
				}
			}
			_ = rows.Close()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan sqlite for backup secret leak: %v", err)
	}
	auditDir := filepath.Join(env.hubRoot, "audit")
	_ = filepath.WalkDir(auditDir, func(path string, d os.DirEntry, werr error) error {
		if werr != nil || d.IsDir() {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr == nil && strings.Contains(string(raw), needle) {
			t.Fatalf("secret leaked in audit segment %s", path)
		}
		return nil
	})
}

func assertBackupAuditChainAndActions(t *testing.T, env *wp189BackupEnv, wantActions ...string) {
	t.Helper()
	rep, err := audit.Verify(env.ctx, env.store)
	if err != nil || !rep.OK {
		t.Fatalf("audit.Verify failed: ok=%v err=%v rep=%+v", rep.OK, err, rep)
	}
	seen := map[string]bool{}
	err = env.store.Read(env.ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(env.ctx, `SELECT action FROM audit`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var a string
			if serr := rows.Scan(&a); serr != nil {
				return serr
			}
			seen[a] = true
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("query audit actions: %v", err)
	}
	for _, want := range wantActions {
		if !seen[want] {
			t.Fatalf("expected audit action %q; seen=%v", want, seen)
		}
	}
}

// --- WP-189 Backup Acceptance Tests ---

func TestWP189_BackupTargets_ExternalDiskAndS3_TestsAndRestore(t *testing.T) {
	const (
		s3AK     = "AKIAWP189TESTKEY0001"
		s3Secret = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYWP189SECRET"
		badS3Sec = "wJalrXUtnFEMI/WRONGSECRETKEY9999999999999"
	)
	s3Srv := newWP189S3Server(t, "guild-backups", "us-east-1", s3AK, s3Secret)

	extMount := t.TempDir()
	const volUUID = "VOL-WP189-EXT-001"
	if err := os.WriteFile(filepath.Join(extMount, ".guildhall-volume-uuid"), []byte(volUUID+"\n"), 0o600); err != nil {
		t.Fatalf("write volume uuid marker: %v", err)
	}

	env := newWP189BackupEnv(t, false)
	saCtx := backupSessionCtx("mem_sa1", identity.ClientKindMacOS)

	// 1. Save external_disk target via RPC.
	extResp, err := env.rpc.SaveBackupTarget(saCtx, &v1.SaveBackupTargetRequest{
		Name:    "office-usb",
		Kind:    v1.BackupTargetKind_BACKUP_TARGET_KIND_EXTERNAL_DISK,
		Config:  &v1.SaveBackupTargetRequest_ExternalDisk{ExternalDisk: &v1.ExternalDiskConfig{MountPath: extMount, VolumeUuid: volUUID}},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("SaveBackupTarget external_disk: %v", err)
	}
	extID := extResp.GetTarget().GetId()

	// 2. Save S3 target via RPC (write-only secret stored via internal/secrets).
	s3Resp, err := env.rpc.SaveBackupTarget(saCtx, &v1.SaveBackupTargetRequest{
		Name: "minio-offsite",
		Kind: v1.BackupTargetKind_BACKUP_TARGET_KIND_S3,
		Config: &v1.SaveBackupTargetRequest_S3{S3: &v1.S3Config{
			Endpoint:    s3Srv.URL(),
			Bucket:      "guild-backups",
			Prefix:      "team",
			Region:      "us-east-1",
			AccessKeyId: s3AK,
		}},
		Secret:  proto.String(s3Secret),
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("SaveBackupTarget s3: %v", err)
	}
	s3ID := s3Resp.GetTarget().GetId()
	if !s3Resp.GetTarget().GetSecretSet() {
		t.Fatal("expected secret_set=true on S3 target")
	}

	// ListBackupTargets returns both without secret values.
	listResp, err := env.rpc.ListBackupTargets(saCtx, &v1.ListBackupTargetsRequest{})
	if err != nil || len(listResp.GetTargets()) != 2 {
		t.Fatalf("ListBackupTargets = (%+v, %v), want 2 targets", listResp, err)
	}

	// 3. TestBackupTarget: bad S3 draft secret fails at auth; valid saved external_disk and s3 pass with zero leftover probes!
	badDraftResp, err := env.rpc.TestBackupTarget(saCtx, &v1.TestBackupTargetRequest{
		Draft: &v1.SaveBackupTargetRequest{
			Name: "bad-s3",
			Kind: v1.BackupTargetKind_BACKUP_TARGET_KIND_S3,
			Config: &v1.SaveBackupTargetRequest_S3{S3: &v1.S3Config{
				Endpoint:    s3Srv.URL(),
				Bucket:      "guild-backups",
				Region:      "us-east-1",
				AccessKeyId: s3AK,
			}},
			Secret: proto.String(badS3Sec),
		},
	})
	if err != nil || badDraftResp.GetResult().GetState() != v1.TestState_TEST_STATE_FAILED {
		t.Fatalf("expected FAILED on bad S3 secret draft, got (%+v, %v)", badDraftResp, err)
	}

	extTestResp, err := env.rpc.TestBackupTarget(saCtx, &v1.TestBackupTargetRequest{Id: extID})
	if err != nil || extTestResp.GetResult().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("TestBackupTarget external_disk = (%+v, %v), want PASSED", extTestResp, err)
	}
	s3TestResp, err := env.rpc.TestBackupTarget(saCtx, &v1.TestBackupTargetRequest{Id: s3ID})
	if err != nil || s3TestResp.GetResult().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("TestBackupTarget s3 = (%+v, %v), want PASSED", s3TestResp, err)
	}
	// Assert zero leftover probe objects on S3 and external_disk!
	for _, k := range s3Srv.Keys() {
		if strings.Contains(k, ".probe/") {
			t.Fatalf("leftover S3 probe object: %s", k)
		}
	}
	_ = filepath.WalkDir(extMount, func(p string, d os.DirEntry, werr error) error {
		if werr == nil && !d.IsDir() && strings.Contains(filepath.ToSlash(p), ".probe/") {
			t.Fatalf("leftover external_disk probe file: %s", p)
		}
		return nil
	})

	// 4. (d) RunBackupTest ("Test backup now") via Connect RPC on BOTH external_disk and S3!
	for _, tc := range []struct {
		name string
		id   string
	}{
		{"external_disk", extID},
		{"s3", s3ID},
	} {
		btResp, err := env.rpc.RunBackupTest(saCtx, &v1.RunBackupTestRequest{TargetId: tc.id})
		if err != nil || !strings.HasPrefix(btResp.GetTestId(), "tst_") {
			t.Fatalf("RunBackupTest(%s) = (%+v, %v)", tc.name, btResp, err)
		}
		st, err := env.mgr.WaitAsyncTest(env.ctx, btResp.GetTestId())
		if err != nil || !st.Done || st.Result.GetState() != v1.TestState_TEST_STATE_PASSED {
			t.Fatalf("RunBackupTest(%s) final state = (%+v, %v), want PASSED", tc.name, st, err)
		}
	}
	// Zero leftover guildhall-test objects on S3 or external_disk!
	for _, k := range s3Srv.Keys() {
		if strings.Contains(k, "guildhall-test/") {
			t.Fatalf("leftover S3 test backup object: %s", k)
		}
	}

	// 5. Run a real backup fan-out to BOTH targets, then delete the local set so RunRestoreTest
	// MUST restore directly from each remote target!
	bkpResp, err := env.rpc.RunBackupNow(saCtx, &v1.RunBackupNowRequest{})
	if err != nil || bkpResp.GetJobId() == "" {
		t.Fatalf("RunBackupNow = (%+v, %v)", bkpResp, err)
	}
	localManualDir := filepath.Join(env.mgr.BackupsDir(), "manual", bkpResp.GetJobId())
	if err := os.RemoveAll(localManualDir); err != nil {
		t.Fatalf("remove local manual set: %v", err)
	}

	// 6. (d) RunRestoreTest ("Test restore of the latest set") via Connect RPC on BOTH external_disk and S3!
	for _, tc := range []struct {
		name string
		id   string
	}{
		{"external_disk", extID},
		{"s3", s3ID},
	} {
		rtResp, err := env.rpc.RunRestoreTest(saCtx, &v1.RunRestoreTestRequest{TargetId: tc.id})
		if err != nil || !strings.HasPrefix(rtResp.GetTestId(), "tst_") {
			t.Fatalf("RunRestoreTest(%s) = (%+v, %v)", tc.name, rtResp, err)
		}
		st, err := env.mgr.WaitAsyncTest(env.ctx, rtResp.GetTestId())
		if err != nil || !st.Done || st.Result.GetState() != v1.TestState_TEST_STATE_PASSED {
			t.Fatalf("RunRestoreTest(%s) final state = (%+v, %v), want PASSED", tc.name, st, err)
		}
		if st.DrillReport == nil || !st.DrillReport.ScratchCleaned || st.DrillReport.Result != "ok" {
			t.Fatalf("RunRestoreTest(%s) drill report = %+v, want result=ok scratch_cleaned=true", tc.name, st.DrillReport)
		}
		// Verify sqlite_integrity check passed!
		foundIntegrity := false
		for _, chk := range st.Result.GetChecks() {
			if chk.GetKey() == "sqlite_integrity" && chk.GetState() == v1.CheckState_CHECK_STATE_PASS {
				foundIntegrity = true
			}
		}
		if !foundIntegrity {
			t.Fatalf("RunRestoreTest(%s) missing passing sqlite_integrity check: %+v", tc.name, st.Result.GetChecks())
		}
	}

	// Verify ZERO scratch-* directories remain under $GH/backups/drills/ and durable drill reports exist!
	drillsDir := filepath.Join(env.mgr.BackupsDir(), "drills")
	entries, err := os.ReadDir(drillsDir)
	if err != nil {
		t.Fatalf("read drills dir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "scratch-") {
			t.Fatalf("scratch directory was not deleted after RunRestoreTest: %s", e.Name())
		}
	}
	drills, err := env.mgr.ListRestoreDrills()
	if err != nil || len(drills) < 2 {
		t.Fatalf("expected >= 2 durable restore test drill reports, got %+v err=%v", drills, err)
	}

	// Verify test.progress and test.completed events were published on topic `hub`.
	var progressCount, completedCount int
	_ = env.store.Read(env.ctx, func(r *store.Reader) error {
		_ = r.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM event WHERE topic='hub' AND type='test.progress'`).Scan(&progressCount)
		_ = r.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM event WHERE topic='hub' AND type='test.completed'`).Scan(&completedCount)
		return nil
	})
	if progressCount < 4 || completedCount < 6 {
		t.Fatalf("expected hub test events (progress>=4, completed>=6), got progress=%d completed=%d", progressCount, completedCount)
	}

	// Verify DeleteBackupTarget enforces confirm_name and leaves copies on target intact.
	if _, derr := env.rpc.DeleteBackupTarget(saCtx, &v1.DeleteBackupTargetRequest{
		Id:          extID,
		ConfirmName: "wrong-name",
	}); derr == nil {
		t.Fatal("expected DeleteBackupTarget with mismatched confirm_name to fail")
	}
	if _, derr := env.rpc.DeleteBackupTarget(saCtx, &v1.DeleteBackupTargetRequest{
		Id:          extID,
		ConfirmName: "office-usb",
	}); derr != nil {
		t.Fatalf("DeleteBackupTarget: %v", derr)
	}
	// Existing backup set files on external_disk remain untouched after target deletion!
	extSetMatches, _ := filepath.Glob(filepath.Join(extMount, "guildhall", "hub_wp189", "sets", "manual", "*", "bundle.tar.gz.age"))
	if len(extSetMatches) == 0 {
		t.Fatal("DeleteBackupTarget unexpectedly removed existing backup sets on target")
	}

	// (c) Secret scan & audit hash chain verification.
	afterList, _ := env.rpc.ListBackupTargets(saCtx, &v1.ListBackupTargetsRequest{})
	for _, sec := range []string{s3Secret, badS3Sec} {
		assertNoBackupSecretLeak(t, env, sec, extResp, s3Resp, listResp, badDraftResp, extTestResp, s3TestResp, afterList)
	}
	assertBackupAuditChainAndActions(t, env,
		backup.AuditSettingChanged,
		backup.AuditTargetSaved,
		backup.AuditTargetTested,
		backup.AuditBackupTest,
		backup.AuditRestoreTest,
		backup.AuditTargetDeleted,
	)
}

func TestWP189_BackupTargets_TwoPersonCredentialsSoloAndMultiAdmin(t *testing.T) {
	const (
		s3AK   = "AKIAWP189TWOPERSON01"
		s3Sec1 = "S3SecretInitialValue_11111111111111111111"
		s3Sec2 = "S3SecretSoloRotated_22222222222222222222"
		s3Sec3 = "S3SecretTwoAdminRot_33333333333333333333"
	)
	s3Srv := newWP189S3Server(t, "guild-tp", "us-east-1", s3AK, s3Sec1)
	s3Cfg := &v1.S3Config{
		Endpoint:    s3Srv.URL(),
		Bucket:      "guild-tp",
		Region:      "us-east-1",
		AccessKeyId: s3AK,
	}

	// --- Scenario 1: Lone admin -> 10-minute solo-mode delay ---
	soloEnv := newWP189BackupEnv(t, false)
	sa1Ctx := backupSessionCtx("mem_sa1", identity.ClientKindMacOS)

	created, err := soloEnv.rpc.SaveBackupTarget(sa1Ctx, &v1.SaveBackupTargetRequest{
		Name:    "s3-primary",
		Kind:    v1.BackupTargetKind_BACKUP_TARGET_KIND_S3,
		Config:  &v1.SaveBackupTargetRequest_S3{S3: s3Cfg},
		Secret:  proto.String(s3Sec1),
		Enabled: true,
	})
	if err != nil || created.GetTwoPerson() != nil {
		t.Fatalf("initial create = (%+v, %v)", created, err)
	}
	tid := created.GetTarget().GetId()

	// Replacing credentials on existing target as lone admin -> TWO_PERSON_STATE_SOLO_DELAYED (+10m)!
	rotSolo, err := soloEnv.rpc.SaveBackupTarget(sa1Ctx, &v1.SaveBackupTargetRequest{
		Id:              proto.String(tid),
		Name:            "s3-primary",
		Kind:            v1.BackupTargetKind_BACKUP_TARGET_KIND_S3,
		Config:          &v1.SaveBackupTargetRequest_S3{S3: s3Cfg},
		Secret:          proto.String(s3Sec2),
		Enabled:         true,
		ExpectedVersion: 1,
	})
	if err != nil {
		t.Fatalf("solo credential replace: %v", err)
	}
	tpSolo := rotSolo.GetTwoPerson()
	if tpSolo == nil || tpSolo.GetState() != v1.TwoPersonState_TWO_PERSON_STATE_SOLO_DELAYED || tpSolo.SoloDueAt == nil {
		t.Fatalf("expected TWO_PERSON_STATE_SOLO_DELAYED, got %+v", tpSolo)
	}

	// Self-confirm refused.
	if _, cerr := soloEnv.twoperson.Confirm(soloEnv.ctx, twoperson.ConfirmInput{
		RequestID:  tpSolo.GetTwoPersonRequestId(),
		ActorID:    "mem_sa1",
		ClientKind: identity.ClientKindMacOS,
	}); !errors.Is(cerr, twoperson.ErrSelfConfirm) {
		t.Fatalf("expected ErrSelfConfirm, got %v", cerr)
	}

	// Advance +10m1s -> Sweep applies rotation atomically!
	soloEnv.clock.Advance(10*time.Minute + time.Second)
	sweepRep, err := soloEnv.twoperson.Sweep(soloEnv.ctx)
	if err != nil || len(sweepRep.SoloExecutedIDs) != 1 {
		t.Fatalf("Sweep = (%+v, %v), want 1 solo execution", sweepRep, err)
	}

	// Switch fake S3 server to accept ONLY s3Sec2 -> TestBackupTarget must PASS!
	s3Srv.SetSecret(s3Sec2)
	testAfterSolo, err := soloEnv.rpc.TestBackupTarget(sa1Ctx, &v1.TestBackupTargetRequest{Id: tid})
	if err != nil || testAfterSolo.GetResult().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("TestBackupTarget after solo rotation = (%+v, %v), want PASSED", testAfterSolo, err)
	}

	assertNoBackupSecretLeak(t, soloEnv, s3Sec1, created, rotSolo, testAfterSolo)
	assertNoBackupSecretLeak(t, soloEnv, s3Sec2, created, rotSolo, testAfterSolo)
	assertBackupAuditChainAndActions(t, soloEnv, backup.AuditSettingChanged, backup.AuditCredentialReplaced, backup.AuditTargetSaved)

	// --- Scenario 2: Two super_admins (sa1, sa2) -> requires 2nd super_admin approval ---
	s3Srv.SetSecret(s3Sec1)
	multiEnv := newWP189BackupEnv(t, true)

	createdM, err := multiEnv.rpc.SaveBackupTarget(sa1Ctx, &v1.SaveBackupTargetRequest{
		Name:    "s3-multi",
		Kind:    v1.BackupTargetKind_BACKUP_TARGET_KIND_S3,
		Config:  &v1.SaveBackupTargetRequest_S3{S3: s3Cfg},
		Secret:  proto.String(s3Sec1),
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("multi create: %v", err)
	}
	tidM := createdM.GetTarget().GetId()

	rotMulti, err := multiEnv.rpc.SaveBackupTarget(sa1Ctx, &v1.SaveBackupTargetRequest{
		Id:              proto.String(tidM),
		Name:            "s3-multi",
		Kind:            v1.BackupTargetKind_BACKUP_TARGET_KIND_S3,
		Config:          &v1.SaveBackupTargetRequest_S3{S3: s3Cfg},
		Secret:          proto.String(s3Sec3),
		Enabled:         true,
		ExpectedVersion: 1,
	})
	if err != nil {
		t.Fatalf("multi credential replace: %v", err)
	}
	tpMulti := rotMulti.GetTwoPerson()
	if tpMulti == nil || tpMulti.GetState() != v1.TwoPersonState_TWO_PERSON_STATE_PENDING {
		t.Fatalf("expected TWO_PERSON_STATE_PENDING with 2 super_admins, got %+v", tpMulti)
	}

	// Self-confirm refused.
	if _, cerr := multiEnv.twoperson.Confirm(multiEnv.ctx, twoperson.ConfirmInput{
		RequestID:  tpMulti.GetTwoPersonRequestId(),
		ActorID:    "mem_sa1",
		ClientKind: identity.ClientKindMacOS,
	}); !errors.Is(cerr, twoperson.ErrSelfConfirm) {
		t.Fatalf("expected ErrSelfConfirm, got %v", cerr)
	}

	// Plain admin refused (needs super_admin).
	if _, cerr := multiEnv.twoperson.Confirm(multiEnv.ctx, twoperson.ConfirmInput{
		RequestID:  tpMulti.GetTwoPersonRequestId(),
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
	}); !errors.Is(cerr, twoperson.ErrSuperAdminOnly) {
		t.Fatalf("expected ErrSuperAdminOnly, got %v", cerr)
	}

	// Second super_admin (sa2) confirms -> applies atomically!
	doneReq, err := multiEnv.twoperson.Confirm(multiEnv.ctx, twoperson.ConfirmInput{
		RequestID:  tpMulti.GetTwoPersonRequestId(),
		ActorID:    "mem_sa2",
		ClientKind: identity.ClientKindMacOS,
	})
	if err != nil || doneReq.State != twoperson.StateDone {
		t.Fatalf("sa2 confirm = (%+v, %v), want StateDone", doneReq, err)
	}

	s3Srv.SetSecret(s3Sec3)
	testAfterMulti, err := multiEnv.rpc.TestBackupTarget(sa1Ctx, &v1.TestBackupTargetRequest{Id: tidM})
	if err != nil || testAfterMulti.GetResult().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("TestBackupTarget after sa2 rotation = (%+v, %v), want PASSED", testAfterMulti, err)
	}

	assertNoBackupSecretLeak(t, multiEnv, s3Sec1, createdM, rotMulti, testAfterMulti)
	assertNoBackupSecretLeak(t, multiEnv, s3Sec3, createdM, rotMulti, testAfterMulti)
	assertBackupAuditChainAndActions(t, multiEnv, backup.AuditSettingChanged, backup.AuditCredentialReplaced, backup.AuditTargetSaved)
}

func TestWP189_BackupTargets_AuthDesktopVersionAndGitDeployKey(t *testing.T) {
	env := newWP189BackupEnv(t, false)
	saCtx := backupSessionCtx("mem_sa1", identity.ClientKindMacOS)
	adminCtx := backupSessionCtx("mem_admin", identity.ClientKindMacOS)
	mobileCtx := backupSessionCtx("mem_sa1", identity.ClientKindH5)
	memberCtx := backupSessionCtx("mem_member", identity.ClientKindMacOS)

	mountDir := t.TempDir()

	// Plain member denied on ListBackupTargets.
	if _, err := env.rpc.ListBackupTargets(memberCtx, &v1.ListBackupTargetsRequest{}); err == nil {
		t.Fatal("expected plain member ListBackupTargets denied")
	}

	// Mobile/H5 read succeeds, mutation returns desktop_required.
	if _, err := env.rpc.ListBackupTargets(mobileCtx, &v1.ListBackupTargetsRequest{}); err != nil {
		t.Fatalf("expected H5 ListBackupTargets read to succeed, got %v", err)
	}
	_, mobErr := env.rpc.SaveBackupTarget(mobileCtx, &v1.SaveBackupTargetRequest{
		Name:   "mob-disk",
		Kind:   v1.BackupTargetKind_BACKUP_TARGET_KIND_EXTERNAL_DISK,
		Config: &v1.SaveBackupTargetRequest_ExternalDisk{ExternalDisk: &v1.ExternalDiskConfig{MountPath: mountDir}},
	})
	var ce *connect.Error
	if !errors.As(mobErr, &ce) || ce.Code() != connect.CodePermissionDenied {
		t.Fatalf("expected desktop_required on H5 SaveBackupTarget, got %v", mobErr)
	}

	// Plain admin cannot add extra encryption recipients (super_admin only).
	extraKP, err := backup.GenerateAgeIdentity()
	if err != nil {
		t.Fatalf("generate extra age recipient: %v", err)
	}
	extraRecip := extraKP.Recipient
	if _, err := env.rpc.SaveBackupTarget(adminCtx, &v1.SaveBackupTargetRequest{
		Name:            "disk-extra",
		Kind:            v1.BackupTargetKind_BACKUP_TARGET_KIND_EXTERNAL_DISK,
		Config:          &v1.SaveBackupTargetRequest_ExternalDisk{ExternalDisk: &v1.ExternalDiskConfig{MountPath: mountDir}},
		ExtraRecipients: []string{extraRecip},
	}); err == nil {
		t.Fatal("expected plain admin setting extra_recipients to fail with super_admin_only")
	}

	// super_admin creates external_disk with extra_recipient -> succeeds and audits backup.recipients_changed.
	saved, err := env.rpc.SaveBackupTarget(saCtx, &v1.SaveBackupTargetRequest{
		Name:            "disk-extra",
		Kind:            v1.BackupTargetKind_BACKUP_TARGET_KIND_EXTERNAL_DISK,
		Config:          &v1.SaveBackupTargetRequest_ExternalDisk{ExternalDisk: &v1.ExternalDiskConfig{MountPath: mountDir}},
		ExtraRecipients: []string{extraRecip},
		Enabled:         true,
	})
	if err != nil || saved.GetTarget().GetVersion() != 1 {
		t.Fatalf("super_admin SaveBackupTarget = (%+v, %v)", saved, err)
	}

	// Stale expected_version returns CodeAborted (version_conflict).
	if _, err := env.rpc.SaveBackupTarget(saCtx, &v1.SaveBackupTargetRequest{
		Id:              proto.String(saved.GetTarget().GetId()),
		Name:            "disk-extra-renamed",
		Kind:            v1.BackupTargetKind_BACKUP_TARGET_KIND_EXTERNAL_DISK,
		Config:          &v1.SaveBackupTargetRequest_ExternalDisk{ExternalDisk: &v1.ExternalDiskConfig{MountPath: mountDir}},
		ExtraRecipients: []string{extraRecip},
		Enabled:         true,
		ExpectedVersion: 1,
	}); err != nil {
		t.Fatalf("v1->v2 rename failed: %v", err)
	}
	_, conflictErr := env.rpc.SaveBackupTarget(saCtx, &v1.SaveBackupTargetRequest{
		Id:              proto.String(saved.GetTarget().GetId()),
		Name:            "disk-stale",
		Kind:            v1.BackupTargetKind_BACKUP_TARGET_KIND_EXTERNAL_DISK,
		Config:          &v1.SaveBackupTargetRequest_ExternalDisk{ExternalDisk: &v1.ExternalDiskConfig{MountPath: mountDir}},
		ExtraRecipients: []string{extraRecip},
		Enabled:         true,
		ExpectedVersion: 1,
	})
	if !errors.As(conflictErr, &ce) || ce.Code() != connect.CodeAborted {
		t.Fatalf("expected CodeAborted/version_conflict, got %v", conflictErr)
	}

	// Git target with ssh_deploy_key auto-generates ed25519 key pair in secrets store and never leaks private key.
	gitResp, err := env.rpc.SaveBackupTarget(saCtx, &v1.SaveBackupTargetRequest{
		Name: "git-offsite",
		Kind: v1.BackupTargetKind_BACKUP_TARGET_KIND_GIT,
		Config: &v1.SaveBackupTargetRequest_Git{Git: &v1.GitTargetConfig{
			Url:      "ssh://git@git.example.com/org/backups.git",
			AuthKind: v1.GitAuthKind_GIT_AUTH_KIND_SSH_DEPLOY_KEY,
		}},
		Enabled: false,
	})
	if err != nil {
		t.Fatalf("SaveBackupTarget git ssh_deploy_key: %v", err)
	}
	if !gitResp.GetTarget().GetSecretSet() || !strings.HasPrefix(gitResp.GetTarget().GetGit().GetSshPublicKey(), "ssh-ed25519 ") {
		t.Fatalf("expected generated ssh_public_key and secret_set=true, got %+v", gitResp.GetTarget())
	}

	assertNoBackupSecretLeak(t, env, "BEGIN OPENSSH PRIVATE KEY", saved, gitResp)
	assertBackupAuditChainAndActions(t, env, backup.AuditRecipientsChanged, backup.AuditSettingChanged, backup.AuditTargetSaved)
}
