package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type fakeMasterKeyEnsurer struct {
	calls  int
	status string
}

func (f *fakeMasterKeyEnsurer) EnsureMasterKey(context.Context) (string, error) {
	f.calls++
	if f.status == "" {
		return "created", nil
	}
	return f.status, nil
}

type fakeProbe struct{}

func (fakeProbe) MemBytes() (uint64, error)          { return 8 << 30, nil }
func (fakeProbe) VolumeBytes(string) (uint64, error) { return 512_000_000_000, nil }

func writeTestHubConfig(t *testing.T, root, feishuAPIBase string) string {
	t.Helper()
	p := filepath.Join(root, "guildd.yaml")
	body := "hub:\n  root: " + root + "\n  profile: lean\nhttp:\n  addr: 127.0.0.1:8480\n"
	if feishuAPIBase != "" {
		body += "feishu:\n  api_base: " + feishuAPIBase + "\n  app_id: cli_init_test\n"
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// WP-015 Acceptance: after `guildctl init` the first account has super_admin, a hub_owner row, and
// no release_manager or executive grant.
func TestGuildctlInitDirectMode(t *testing.T) {
	root := t.TempDir()
	cfgPath := writeTestHubConfig(t, root, "")
	kc := &fakeMasterKeyEnsurer{status: "created"}

	var stdout, stderr bytes.Buffer
	code := runInitWithDeps(context.Background(), []string{
		"--config", cfgPath,
		"--org-name", "Example Studio",
		"--org-kind", "company",
		"--feishu-open-id", "ou_first_owner",
		"--feishu-union-id", "on_first_owner",
		"--name", "Taylor",
		"--email", "taylor@example.com",
		"--language", "zh-CN", // must normalize to zh-Hans (R22)
		"--json",
	}, &stdout, &stderr, initDeps{keychain: kc, probe: fakeProbe{}})
	if code != 0 {
		t.Fatalf("guildctl init exit %d; stderr: %s", code, stderr.String())
	}
	if kc.calls != 1 {
		t.Fatalf("keychain EnsureMasterKey calls = %d, want 1", kc.calls)
	}

	var summary initSummary
	if err := json.Unmarshal(stdout.Bytes(), &summary); err != nil {
		t.Fatalf("unmarshal json output: %v\nraw:\n%s", err, stdout.String())
	}
	if !summary.IsOwner || summary.Organization != "Example Studio" || summary.OrganizationID == "" {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if summary.KeychainStatus != "created" {
		t.Fatalf("keychain_status = %q, want created", summary.KeychainStatus)
	}

	// Inspect SQLite directly to verify hub_owner, role_grant, organization, and member rows.
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), store.Options{
		Path:      filepath.Join(root, "db", "guild.db"),
		BackupDir: filepath.Join(root, "backups"),
	}.WithSizes(sizes))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	var (
		ownerMemberID, memStatus, provBy, lang string
		orgCount                               int
		roles                                  []string
	)
	if err := st.Read(context.Background(), func(r *store.Reader) error {
		if err := r.QueryRowContext(context.Background(), `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&ownerMemberID); err != nil {
			return err
		}
		if err := r.QueryRowContext(context.Background(), `SELECT status, provisioned_by, language FROM member WHERE id = ?`, ownerMemberID).Scan(&memStatus, &provBy, &lang); err != nil {
			return err
		}
		if err := r.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM organization WHERE id = ?`, summary.OrganizationID).Scan(&orgCount); err != nil {
			return err
		}
		rows, err := r.QueryContext(context.Background(), `SELECT role FROM role_grant WHERE member_id = ? ORDER BY role`, ownerMemberID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var role string
			if err := rows.Scan(&role); err != nil {
				return err
			}
			roles = append(roles, role)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("verify sqlite state: %v", err)
	}

	if ownerMemberID != summary.MemberID {
		t.Fatalf("hub_owner.member_id = %q, want %q", ownerMemberID, summary.MemberID)
	}
	if memStatus != "active" || provBy != "guildctl-init" || lang != "zh-Hans" || orgCount != 1 {
		t.Fatalf("member/org state: status=%q provBy=%q lang=%q orgCount=%d", memStatus, provBy, lang, orgCount)
	}
	roleSet := map[string]bool{}
	for _, r := range roles {
		roleSet[r] = true
	}
	if !roleSet["super_admin"] {
		t.Fatalf("expected super_admin grant, got %v", roles)
	}
	for _, forbidden := range []string{"release_manager", "executive", "admin", "lead", "dept_lead", "developer", "builder"} {
		if roleSet[forbidden] {
			t.Fatalf("guildctl init must NOT grant %q; got %v", forbidden, roles)
		}
	}

	// Re-running guildctl init on an already initialized hub MUST fail cleanly.
	stdout.Reset()
	stderr.Reset()
	code2 := runInitWithDeps(context.Background(), []string{
		"--config", cfgPath,
		"--feishu-open-id", "ou_second",
		"--name", "Second",
		"--skip-keychain",
	}, &stdout, &stderr, initDeps{probe: fakeProbe{}})
	if code2 == 0 {
		t.Fatalf("expected second guildctl init to fail")
	}
	if !strings.Contains(stderr.String(), "already initialized") {
		t.Fatalf("unexpected second init stderr: %s", stderr.String())
	}
}

func TestGuildctlInitOAuthAgainstFakeFeishu(t *testing.T) {
	const (
		appID     = "cli_init_test"
		appSecret = "init_feishu_secret_never_print"
	)
	var (
		mu              sync.Mutex
		storedChallenge string
		storedRedirect  string
	)
	feishu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/authen/v1/authorize":
			q := r.URL.Query()
			if q.Get("client_id") != appID || q.Get("code_challenge_method") != "S256" {
				http.Error(w, "bad authorize params", http.StatusBadRequest)
				return
			}
			mu.Lock()
			storedChallenge = q.Get("code_challenge")
			storedRedirect = q.Get("redirect_uri")
			redir := storedRedirect
			mu.Unlock()
			u, _ := url.Parse(redir)
			rq := u.Query()
			rq.Set("code", "init_code_1")
			rq.Set("state", q.Get("state"))
			u.RawQuery = rq.Encode()
			http.Redirect(w, r, u.String(), http.StatusFound)
		case "/open-apis/authen/v2/oauth/token":
			var req struct {
				ClientID     string `json:"client_id"`
				ClientSecret string `json:"client_secret"`
				Code         string `json:"code"`
				RedirectURI  string `json:"redirect_uri"`
				CodeVerifier string `json:"code_verifier"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			mu.Lock()
			chal, redir := storedChallenge, storedRedirect
			mu.Unlock()
			if req.ClientID != appID || req.ClientSecret != appSecret || req.Code != "init_code_1" ||
				req.RedirectURI != redir || !identity.VerifyS256(req.CodeVerifier, chal) {
				http.Error(w, "token validation failed", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "access_token": "u_init_tok_secret", "expires_in": 7200, "refresh_token": "u_init_ref_secret",
			})
		case "/open-apis/authen/v1/user_info":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"open_id": "ou_oauth_owner", "union_id": "on_oauth_owner",
					"name": "OAuth Owner", "enterprise_email": "owner@example.com", "locale": "zh-Hans",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer feishu.Close()

	t.Setenv("GUILDHALL_FEISHU_APP_SECRET", appSecret)
	root := t.TempDir()
	cfgPath := writeTestHubConfig(t, root, feishu.URL)

	var stdout, stderr bytes.Buffer
	code := runInitWithDeps(context.Background(), []string{
		"--config", cfgPath,
		"--org-name", "Sample Studio",
		"--oauth",
		"--skip-keychain",
		"--json",
	}, &stdout, &stderr, initDeps{
		probe: fakeProbe{},
		onOAuth: func(authorizeURL string) {
			go func() {
				resp, err := http.Get(authorizeURL)
				if err == nil {
					_ = resp.Body.Close()
				}
			}()
		},
	})
	if code != 0 {
		t.Fatalf("guildctl init --oauth exit %d; stderr: %s", code, stderr.String())
	}
	if strings.Contains(stdout.String()+stderr.String(), appSecret) ||
		strings.Contains(stdout.String()+stderr.String(), "u_init_tok_secret") {
		t.Fatalf("secret leaked in guildctl init output")
	}
	var summary initSummary
	if err := json.Unmarshal(stdout.Bytes(), &summary); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, stdout.String())
	}
	if !summary.IsOwner || summary.FeishuOpenID != "ou_oauth_owner" || summary.Name != "OAuth Owner" {
		t.Fatalf("unexpected oauth init summary: %+v", summary)
	}
}

func TestMainDispatch(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(nil, &out, &errOut); code != 2 {
		t.Fatalf("empty args exit = %d, want 2", code)
	}
	errOut.Reset()
	if code := run([]string{"unknown"}, &out, &errOut); code != 2 {
		t.Fatalf("unknown subcommand exit = %d, want 2", code)
	}
}

var _ profile.Probe = fakeProbe{}
