package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	masterKeyService = "guildhall.master_key"
	masterKeyAccount = "guildhall"
)

// MasterKeyEnsurer ensures the hub master key exists in the login keychain (Dev Plan §6.4 step 11).
// Returns status ("created", "existing", or "skipped") and never returns or logs the secret value.
type MasterKeyEnsurer interface {
	EnsureMasterKey(ctx context.Context) (string, error)
}

type initDeps struct {
	keychain MasterKeyEnsurer
	feishu   identity.FeishuClient
	probe    profile.Probe
	now      func() time.Time
	onOAuth  func(authorizeURL string) // test hook for interactive loopback OAuth mode
}

type initSummary struct {
	OrganizationID string   `json:"organization_id,omitempty"`
	Organization   string   `json:"organization,omitempty"`
	MemberID       string   `json:"member_id"`
	FeishuOpenID   string   `json:"feishu_open_id"`
	Name           string   `json:"name"`
	IsOwner        bool     `json:"is_owner"`
	Roles          []string `json:"roles"`
	KeychainStatus string   `json:"keychain_status"`
}

func runInit(args []string, stdout, stderr io.Writer) int {
	return runInitWithDeps(context.Background(), args, stdout, stderr, initDeps{})
}

func runInitWithDeps(ctx context.Context, args []string, stdout, stderr io.Writer, deps initDeps) int {
	fs := flag.NewFlagSet("guildctl init", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		cfgPath         string
		orgName         string
		orgKind         string
		openID          string
		unionID         string
		name            string
		email           string
		deptID          string
		language        string
		feishuCode      string
		feishuVerifier  string
		feishuRedirect  string
		feishuAppID     string
		feishuSecretEnv string
		oauthFlow       bool
		skipKeychain    bool
		asJSON          bool
	)
	fs.StringVar(&cfgPath, "config", config.DefaultPath, "path to guildd.yaml")
	fs.StringVar(&orgName, "org-name", "Guild Hall", "name of the first organization")
	fs.StringVar(&orgKind, "org-kind", "company", "organization kind: company or personal")
	fs.StringVar(&openID, "feishu-open-id", "", "Feishu open_id of the first owner account (direct mode)")
	fs.StringVar(&unionID, "feishu-union-id", "", "optional Feishu union_id (direct mode)")
	fs.StringVar(&name, "name", "", "display name of the first owner account")
	fs.StringVar(&email, "email", "", "optional email of the first owner account")
	fs.StringVar(&deptID, "department-id", "", "optional Feishu open_department_id")
	fs.StringVar(&language, "language", "zh-Hans", "locale id: zh-Hans or en")
	fs.StringVar(&feishuCode, "feishu-code", "", "Feishu OAuth authorization code to exchange for owner identity")
	fs.StringVar(&feishuVerifier, "feishu-verifier", "", "PKCE code_verifier paired with --feishu-code")
	fs.StringVar(&feishuRedirect, "feishu-redirect-uri", "", "redirect_uri paired with --feishu-code")
	fs.StringVar(&feishuAppID, "feishu-app-id", "", "override feishu.app_id from config")
	fs.StringVar(&feishuSecretEnv, "feishu-app-secret-env", "GUILDHALL_FEISHU_APP_SECRET", "env var holding the Feishu app secret")
	fs.BoolVar(&oauthFlow, "oauth", false, "run interactive loopback Feishu OAuth flow to resolve the first owner")
	fs.BoolVar(&skipKeychain, "skip-keychain", false, "skip storing the master key in the macOS login keychain")
	fs.BoolVar(&asJSON, "json", false, "output result as JSON")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl init: load config: %v\n", err)
		return 1
	}

	probe := deps.probe
	if probe == nil {
		probe = profile.SystemProbe()
	}
	resolved, err := profile.Resolve(profile.Config{
		Profile: cfg.Hub.Profile, DiskClass: cfg.Hub.DiskClass, DataRoot: cfg.Hub.Root,
	}, probe)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl init: resolve hub profile: %v\n", err)
		return 1
	}
	sizes, err := store.SizesForProfile(string(resolved.Name))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl init: store sizes: %v\n", err)
		return 1
	}

	st, err := store.Open(ctx, store.Options{
		Path:      cfg.Store.Path,
		BackupDir: cfg.Store.BackupDir,
		Now:       deps.now,
	}.WithSizes(sizes))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl init: open store: %v\n", err)
		return 1
	}
	defer func() { _ = st.Close() }()

	feishuClient := deps.feishu
	if feishuClient == nil && (oauthFlow || feishuCode != "") {
		appID := strings.TrimSpace(feishuAppID)
		if appID == "" {
			appID = cfg.Feishu.AppID
		}
		appSecret := os.Getenv(feishuSecretEnv)
		feishuClient, err = identity.NewHTTPFeishuClient(identity.FeishuHTTPConfig{
			APIBase:   cfg.Feishu.APIBase,
			AppID:     appID,
			AppSecret: appSecret,
			Now:       deps.now,
		})
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "guildctl init: configure Feishu client: %v\n", err)
			return 1
		}
	}

	if oauthFlow || feishuCode != "" {
		userInfo, err := resolveOwnerFromFeishu(ctx, feishuClient, cfg.Feishu.CallbackURL, feishuCode, feishuVerifier, feishuRedirect, stdout, deps.onOAuth)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "guildctl init: feishu sign-in: %v\n", err)
			return 1
		}
		openID = userInfo.OpenID
		if unionID == "" {
			unionID = userInfo.UnionID
		}
		if name == "" {
			name = userInfo.Name
		}
		if email == "" {
			email = userInfo.Email
		}
		if deptID == "" {
			deptID = userInfo.DepartmentID
		}
		if language == "zh-Hans" && userInfo.Locale != "" {
			language = userInfo.Locale
		}
	}

	if strings.TrimSpace(openID) == "" || strings.TrimSpace(name) == "" {
		_, _ = fmt.Fprintln(stderr, "guildctl init: provide --oauth, --feishu-code, or both --feishu-open-id and --name")
		return 2
	}

	keychainStatus := "skipped"
	if !skipKeychain {
		ensurer := deps.keychain
		if ensurer == nil {
			ensurer = macOSKeychainEnsurer{}
		}
		keychainStatus, err = ensurer.EnsureMasterKey(ctx)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "guildctl init: master key: %v\n", err)
			return 1
		}
	}

	ephemeralKey := make([]byte, 32)
	if _, err := rand.Read(ephemeralKey); err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl init: random key: %v\n", err)
		return 1
	}
	svc, err := identity.New(ctx, st, identity.ServiceConfig{
		SessionKey:      ephemeralKey,
		CallbackURL:     cfg.Feishu.CallbackURL,
		LoginStateTTL:   cfg.Identity.LoginTTL(),
		OrgSyncInterval: cfg.Identity.OrgSyncInterval(),
	}, identity.Deps{
		Feishu: feishuClient,
		Now:    deps.now,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl init: identity service: %v\n", err)
		return 1
	}

	res, err := svc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName:       orgName,
		OrgKind:       orgKind,
		FeishuOpenID:  openID,
		FeishuUnionID: unionID,
		Name:          name,
		Email:         email,
		DepartmentID:  deptID,
		Language:      language,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl init: %v\n", err)
		return 1
	}

	roleNames := make([]string, 0, len(res.Member.Roles))
	for _, g := range res.Member.Roles {
		roleNames = append(roleNames, string(g.Role))
	}
	summary := initSummary{
		OrganizationID: res.OrganizationID,
		Organization:   res.Organization,
		MemberID:       res.Member.ID,
		FeishuOpenID:   res.Member.FeishuOpenID,
		Name:           res.Member.Name,
		IsOwner:        res.Member.IsOwner,
		Roles:          roleNames,
		KeychainStatus: keychainStatus,
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(summary); err != nil {
			_, _ = fmt.Fprintf(stderr, "guildctl init: encode output: %v\n", err)
			return 1
		}
		return 0
	}
	_, _ = fmt.Fprintf(stdout, "Initialized Guild Hall hub\n  organization: %s (%s)\n  owner:        %s (%s)\n  roles:        %s\n  master key:   %s\n",
		summary.Organization, summary.OrganizationID, summary.Name, summary.MemberID,
		strings.Join(summary.Roles, ", "), summary.KeychainStatus)
	return 0
}

func resolveOwnerFromFeishu(
	ctx context.Context,
	client identity.FeishuClient,
	defaultCallback, code, verifier, redirectURI string,
	stdout io.Writer,
	onOAuth func(authorizeURL string),
) (identity.FeishuUserInfo, error) {
	if client == nil {
		return identity.FeishuUserInfo{}, errors.New("feishu client not configured")
	}
	if code != "" {
		if redirectURI == "" {
			redirectURI = defaultCallback
		}
		if verifier == "" {
			return identity.FeishuUserInfo{}, errors.New("--feishu-verifier is required with --feishu-code")
		}
		tok, err := client.ExchangeCode(ctx, code, verifier, redirectURI)
		if err != nil {
			return identity.FeishuUserInfo{}, err
		}
		return client.GetUserInfo(ctx, tok.AccessToken)
	}

	// Interactive loopback OAuth flow with PKCE S256.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return identity.FeishuUserInfo{}, fmt.Errorf("listen loopback callback: %w", err)
	}
	defer func() { _ = ln.Close() }()

	callbackURL := fmt.Sprintf("http://%s/cb", ln.Addr().String())
	stateBuf := make([]byte, 24)
	if _, err := rand.Read(stateBuf); err != nil {
		return identity.FeishuUserInfo{}, err
	}
	state := base64.RawURLEncoding.EncodeToString(stateBuf)
	pkceVerifier, pkceChallenge, err := identity.GeneratePKCE()
	if err != nil {
		return identity.FeishuUserInfo{}, err
	}
	authURL, err := client.AuthorizeURL(identity.FeishuAuthorizeParams{
		State:         state,
		CodeChallenge: pkceChallenge,
		RedirectURI:   callbackURL,
	})
	if err != nil {
		return identity.FeishuUserInfo{}, err
	}

	type cbResult struct {
		code string
		err  error
	}
	ch := make(chan cbResult, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /cb", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("state") != state {
			http.Error(w, "state mismatch", http.StatusBadRequest)
			return
		}
		if e := q.Get("error"); e != "" {
			http.Error(w, "feishu sign-in failed", http.StatusBadRequest)
			select {
			case ch <- cbResult{err: fmt.Errorf("feishu error: %s", e)}:
			default:
			}
			return
		}
		c := q.Get("code")
		if c == "" {
			http.Error(w, "missing code", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "Guild Hall init sign-in received. You may close this window.\n")
		select {
		case ch <- cbResult{code: c}:
		default:
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	if onOAuth != nil {
		onOAuth(authURL)
	} else {
		_, _ = fmt.Fprintf(stdout, "Open this URL to sign in with Feishu as the hub owner:\n  %s\n", authURL)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	select {
	case <-waitCtx.Done():
		return identity.FeishuUserInfo{}, fmt.Errorf("waiting for Feishu callback: %w", waitCtx.Err())
	case res := <-ch:
		if res.err != nil {
			return identity.FeishuUserInfo{}, res.err
		}
		tok, err := client.ExchangeCode(ctx, res.code, pkceVerifier, callbackURL)
		if err != nil {
			return identity.FeishuUserInfo{}, err
		}
		return client.GetUserInfo(ctx, tok.AccessToken)
	}
}

type macOSKeychainEnsurer struct{}

func (macOSKeychainEnsurer) EnsureMasterKey(ctx context.Context) (string, error) {
	if runtime.GOOS != "darwin" {
		return "", errors.New("login keychain is only available on macOS (pass --skip-keychain on non-macOS hosts)")
	}
	check := exec.CommandContext(ctx, "security", "find-generic-password", "-s", masterKeyService, "-a", masterKeyAccount)
	if err := check.Run(); err == nil {
		return "existing", nil
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate master key: %w", err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	// Pass the secret via `security -i` stdin rather than argv so it never appears in process listings.
	cmd := exec.CommandContext(ctx, "security", "-i")
	cmd.Stdin = bytes.NewBufferString(fmt.Sprintf("add-generic-password -s %s -a %s -w %s\n",
		masterKeyService, masterKeyAccount, encoded))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("store master key in login keychain: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return "created", nil
}
