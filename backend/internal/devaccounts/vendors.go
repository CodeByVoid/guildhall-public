package devaccounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// HTTPASCCheckerConfig configures the read-only App Store Connect HTTP checker.
type HTTPASCCheckerConfig struct {
	// BaseURL overrides Apple's API base (defaults to "https://api.appstoreconnect.apple.com").
	BaseURL string
	// HTTPClient overrides the HTTP client used for read-only GET calls.
	HTTPClient *http.Client
	// RAMDisk runs the check inside an isolated guild-signer RAM-disk session when wired.
	RAMDisk SignerRAMDiskRunner
	// TokenSource mints a short-lived ES256 Bearer JWT from decrypted RAM-disk key material.
	// The returned secrets.Secret is zeroed immediately after the check finishes.
	TokenSource func(ctx context.Context, in AppleCheckInput, material []byte) (secrets.Secret, error)
}

// HTTPASCChecker executes strictly read-only App Store Connect API calls
// (`GET /v1/certificates` and `GET /v1/bundleIds`) without ever exposing key material (WP-192, R44).
type HTTPASCChecker struct {
	baseURL     string
	httpClient  *http.Client
	ramDisk     SignerRAMDiskRunner
	tokenSource func(ctx context.Context, in AppleCheckInput, material []byte) (secrets.Secret, error)
}

// NewHTTPASCChecker constructs a read-only HTTPASCChecker.
func NewHTTPASCChecker(cfg HTTPASCCheckerConfig) *HTTPASCChecker {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = "https://api.appstoreconnect.apple.com"
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	tokSrc := cfg.TokenSource
	if tokSrc == nil {
		tokSrc = func(_ context.Context, in AppleCheckInput, _ []byte) (secrets.Secret, error) {
			// Ephemeral placeholder token when talking to a local test fake with no custom signer key.
			return secrets.NewSecret("asc-ephemeral-" + in.TeamID), nil
		}
	}
	return &HTTPASCChecker{
		baseURL:     base,
		httpClient:  hc,
		ramDisk:     cfg.RAMDisk,
		tokenSource: tokSrc,
	}
}

// CheckApple executes read-only ASC API calls (`GET /v1/certificates` and `GET /v1/bundleIds`),
// routing through the signer RAM-disk port when configured and scrubbing all key material.
func (c *HTTPASCChecker) CheckApple(ctx context.Context, in AppleCheckInput) (AppleCheckOutput, error) {
	var out AppleCheckOutput
	run := func(runCtx context.Context, material []byte) error {
		tMat := time.Now()
		tok, err := c.tokenSource(runCtx, in, material)
		if err != nil {
			out.Checks = append(out.Checks,
				TestCheck{
					Key:        "material",
					State:      CheckFail,
					ErrorText:  err.Error(),
					DurationMs: time.Since(tMat).Milliseconds(),
				},
				TestCheck{Key: "certificates", State: CheckSkipped},
				TestCheck{Key: "bundle_ids", State: CheckSkipped},
			)
			out.Summary = "Apple API key material check failed: " + err.Error()
			return nil
		}
		defer tok.Zero()

		out.Checks = append(out.Checks, TestCheck{
			Key:        "material",
			State:      CheckPass,
			DurationMs: time.Since(tMat).Milliseconds(),
			Facts: map[string]string{
				"key_path": in.ASCAPIKeyPath,
			},
		})

		// 1. Read-only GET /v1/certificates
		tCert := time.Now()
		certs, certErr := c.listCertificates(runCtx, tok)
		if certErr != nil {
			errText := secrets.ScrubString(certErr.Error(), tok)
			out.Checks = append(out.Checks,
				TestCheck{
					Key:        "certificates",
					State:      CheckFail,
					ErrorText:  errText,
					DurationMs: time.Since(tCert).Milliseconds(),
				},
				TestCheck{Key: "bundle_ids", State: CheckSkipped},
			)
			out.Summary = "App Store Connect certificates check failed: " + errText
			return nil
		}
		out.Certificates = certs
		out.Checks = append(out.Checks, TestCheck{
			Key:        "certificates",
			State:      CheckPass,
			DurationMs: time.Since(tCert).Milliseconds(),
			Facts: map[string]string{
				"count": strconv.Itoa(len(certs)),
			},
		})

		// 2. Read-only GET /v1/bundleIds
		tBid := time.Now()
		bids, bidErr := c.listBundleIDs(runCtx, tok)
		if bidErr != nil {
			errText := secrets.ScrubString(bidErr.Error(), tok)
			out.Checks = append(out.Checks, TestCheck{
				Key:        "bundle_ids",
				State:      CheckFail,
				ErrorText:  errText,
				DurationMs: time.Since(tBid).Milliseconds(),
			})
			out.Summary = "App Store Connect bundle IDs check failed: " + errText
			return nil
		}
		slices.Sort(bids)
		out.BundleIDs = bids
		out.Checks = append(out.Checks, TestCheck{
			Key:        "bundle_ids",
			State:      CheckPass,
			DurationMs: time.Since(tBid).Milliseconds(),
			Facts: map[string]string{
				"count":      strconv.Itoa(len(bids)),
				"bundle_ids": strings.Join(bids, ","),
			},
		})

		out.Passed = true
		out.Summary = fmt.Sprintf("App Store Connect access verified (%d certificates, %d bundle IDs)", len(certs), len(bids))
		return nil
	}

	if c.ramDisk != nil {
		if err := c.ramDisk.WithDecryptedCredential(ctx, in.ASCAPIKeyPath, run); err != nil {
			out.Checks = []TestCheck{
				{Key: "material", State: CheckFail, ErrorText: err.Error()},
				{Key: "certificates", State: CheckSkipped},
				{Key: "bundle_ids", State: CheckSkipped},
			}
			out.Summary = "Signer RAM-disk decryption failed: " + err.Error()
			return out, nil
		}
		return out, nil
	}
	if err := run(ctx, nil); err != nil {
		return AppleCheckOutput{}, err
	}
	return out, nil
}

func (c *HTTPASCChecker) listCertificates(ctx context.Context, tok secrets.Secret) ([]ASCCertificateSummary, error) {
	body, err := c.doASCGet(ctx, "/v1/certificates", tok)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Name            string `json:"name"`
				CertificateType string `json:"certificateType"`
				ExpirationDate  string `json:"expirationDate"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode ASC certificates response: %w", err)
	}
	certs := make([]ASCCertificateSummary, 0, len(payload.Data))
	for _, item := range payload.Data {
		certs = append(certs, ASCCertificateSummary{
			ID:              item.ID,
			Name:            item.Attributes.Name,
			CertificateType: item.Attributes.CertificateType,
			ExpirationDate:  item.Attributes.ExpirationDate,
		})
	}
	return certs, nil
}

func (c *HTTPASCChecker) listBundleIDs(ctx context.Context, tok secrets.Secret) ([]string, error) {
	body, err := c.doASCGet(ctx, "/v1/bundleIds", tok)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Identifier string `json:"identifier"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode ASC bundleIds response: %w", err)
	}
	out := make([]string, 0, len(payload.Data))
	for _, item := range payload.Data {
		if id := strings.TrimSpace(item.Attributes.Identifier); id != "" {
			out = append(out, id)
		}
	}
	return out, nil
}

func (c *HTTPASCChecker) doASCGet(ctx context.Context, path string, tok secrets.Secret) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	if !tok.IsEmpty() {
		req.Header.Set("Authorization", "Bearer "+tok.Value())
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ASC GET %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read ASC response %s: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ASC API HTTP %d: %s", resp.StatusCode, extractASCError(raw))
	}
	return raw, nil
}

func extractASCError(raw []byte) string {
	var parsed struct {
		Errors []struct {
			Code   string `json:"code"`
			Title  string `json:"title"`
			Detail string `json:"detail"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &parsed); err == nil && len(parsed.Errors) > 0 {
		e := parsed.Errors[0]
		parts := make([]string, 0, 3)
		if e.Code != "" {
			parts = append(parts, e.Code)
		}
		if e.Title != "" {
			parts = append(parts, e.Title)
		}
		if e.Detail != "" {
			parts = append(parts, e.Detail)
		}
		if len(parts) > 0 {
			return strings.Join(parts, ": ")
		}
	}
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return "unknown error"
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// HTTPPlayCheckerConfig configures the read-only Google Play Android Publisher HTTP checker.
type HTTPPlayCheckerConfig struct {
	// BaseURL overrides Google's API base (defaults to "https://androidpublisher.googleapis.com").
	BaseURL string
	// HTTPClient overrides the HTTP client used for read-only GET calls.
	HTTPClient *http.Client
	// RAMDisk runs the check inside an isolated guild-signer RAM-disk session when wired.
	RAMDisk SignerRAMDiskRunner
	// TokenSource mints an OAuth Bearer token from decrypted service account JSON inside RAM disk.
	TokenSource func(ctx context.Context, in PlayCheckInput, material []byte) (secrets.Secret, error)
}

// HTTPPlayChecker executes strictly read-only Android Publisher API calls without ever creating
// permanent edits, uploading APKs/AABs, or exposing service account JSON (WP-192, R44).
type HTTPPlayChecker struct {
	baseURL     string
	httpClient  *http.Client
	ramDisk     SignerRAMDiskRunner
	tokenSource func(ctx context.Context, in PlayCheckInput, material []byte) (secrets.Secret, error)
}

// NewHTTPPlayChecker constructs a read-only HTTPPlayChecker.
func NewHTTPPlayChecker(cfg HTTPPlayCheckerConfig) *HTTPPlayChecker {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = "https://androidpublisher.googleapis.com"
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	tokSrc := cfg.TokenSource
	if tokSrc == nil {
		tokSrc = func(_ context.Context, in PlayCheckInput, _ []byte) (secrets.Secret, error) {
			return secrets.NewSecret("play-ephemeral-" + in.DeveloperAccountID), nil
		}
	}
	return &HTTPPlayChecker{
		baseURL:     base,
		httpClient:  hc,
		ramDisk:     cfg.RAMDisk,
		tokenSource: tokSrc,
	}
}

// CheckGooglePlay executes read-only Android Publisher API calls (`GET /androidpublisher/v3/applications`).
func (c *HTTPPlayChecker) CheckGooglePlay(ctx context.Context, in PlayCheckInput) (PlayCheckOutput, error) {
	var out PlayCheckOutput
	run := func(runCtx context.Context, material []byte) error {
		tMat := time.Now()
		tok, err := c.tokenSource(runCtx, in, material)
		if err != nil {
			out.Checks = append(out.Checks,
				TestCheck{
					Key:        "material",
					State:      CheckFail,
					ErrorText:  err.Error(),
					DurationMs: time.Since(tMat).Milliseconds(),
				},
				TestCheck{Key: "apps", State: CheckSkipped},
				TestCheck{Key: "package", State: CheckSkipped},
			)
			out.Summary = "Play service account material check failed: " + err.Error()
			return nil
		}
		defer tok.Zero()

		out.Checks = append(out.Checks, TestCheck{
			Key:        "material",
			State:      CheckPass,
			DurationMs: time.Since(tMat).Milliseconds(),
			Facts: map[string]string{
				"service_account_path": in.ServiceAccountPath,
			},
		})

		tApps := time.Now()
		pkgs, err := c.listApplications(runCtx, tok)
		if err != nil {
			errText := secrets.ScrubString(err.Error(), tok)
			out.Checks = append(out.Checks,
				TestCheck{
					Key:        "apps",
					State:      CheckFail,
					ErrorText:  errText,
					DurationMs: time.Since(tApps).Milliseconds(),
				},
				TestCheck{Key: "package", State: CheckSkipped},
			)
			out.Summary = "Google Play Android Publisher check failed: " + errText
			return nil
		}
		slices.Sort(pkgs)
		out.Packages = pkgs
		out.Checks = append(out.Checks, TestCheck{
			Key:        "apps",
			State:      CheckPass,
			DurationMs: time.Since(tApps).Milliseconds(),
			Facts: map[string]string{
				"count":    strconv.Itoa(len(pkgs)),
				"packages": strings.Join(pkgs, ","),
			},
		})

		pkg := strings.TrimSpace(in.CheckPackage)
		if pkg == "" {
			out.Checks = append(out.Checks, TestCheck{
				Key:   "package",
				State: CheckSkipped,
				Facts: map[string]string{"reason": "no check_package configured"},
			})
		} else {
			tPkg := time.Now()
			if !slices.Contains(pkgs, pkg) {
				msg := fmt.Sprintf("package %q not visible to Google Play service account", pkg)
				out.Checks = append(out.Checks, TestCheck{
					Key:        "package",
					State:      CheckFail,
					ErrorText:  msg,
					DurationMs: time.Since(tPkg).Milliseconds(),
				})
				out.Summary = msg
				return nil
			}
			out.Checks = append(out.Checks, TestCheck{
				Key:        "package",
				State:      CheckPass,
				DurationMs: time.Since(tPkg).Milliseconds(),
				Facts:      map[string]string{"package": pkg},
			})
		}

		out.Passed = true
		out.Summary = fmt.Sprintf("Google Play access verified (%d applications visible)", len(pkgs))
		return nil
	}

	if c.ramDisk != nil {
		if err := c.ramDisk.WithDecryptedCredential(ctx, in.ServiceAccountPath, run); err != nil {
			out.Checks = []TestCheck{
				{Key: "material", State: CheckFail, ErrorText: err.Error()},
				{Key: "apps", State: CheckSkipped},
				{Key: "package", State: CheckSkipped},
			}
			out.Summary = "Signer RAM-disk decryption failed: " + err.Error()
			return out, nil
		}
		return out, nil
	}
	if err := run(ctx, nil); err != nil {
		return PlayCheckOutput{}, err
	}
	return out, nil
}

func (c *HTTPPlayChecker) listApplications(ctx context.Context, tok secrets.Secret) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/androidpublisher/v3/applications", nil)
	if err != nil {
		return nil, err
	}
	if !tok.IsEmpty() {
		req.Header.Set("Authorization", "Bearer "+tok.Value())
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("google play GET applications: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read Play response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("google play API HTTP %d: %s", resp.StatusCode, extractPlayError(raw))
	}
	var payload struct {
		Applications []struct {
			PackageName string `json:"packageName"`
		} `json:"applications"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("decode Play applications response: %w", err)
	}
	pkgs := make([]string, 0, len(payload.Applications))
	for _, a := range payload.Applications {
		if p := strings.TrimSpace(a.PackageName); p != "" {
			pkgs = append(pkgs, p)
		}
	}
	return pkgs, nil
}

func extractPlayError(raw []byte) string {
	var parsed struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &parsed); err == nil && parsed.Error.Message != "" {
		return parsed.Error.Message
	}
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return "unknown error"
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// HTTPGitHubTeamReader reads GitHub organization team members via read-only GET
// `/orgs/{org}/teams/{slug}/members` (WP-192, Dev Plan §21.17). It has zero write methods.
type HTTPGitHubTeamReader struct {
	baseURL    string
	httpClient *http.Client
	token      func(ctx context.Context) (secrets.Secret, error)
}

// NewHTTPGitHubTeamReader constructs a read-only GitHubTeamReader targeting baseURL.
func NewHTTPGitHubTeamReader(baseURL string, httpClient *http.Client, tokenFn func(ctx context.Context) (secrets.Secret, error)) *HTTPGitHubTeamReader {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if b == "" {
		b = "https://api.github.com"
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &HTTPGitHubTeamReader{
		baseURL:    b,
		httpClient: httpClient,
		token:      tokenFn,
	}
}

// ListTeamMembers calls GET /orgs/{org}/teams/{teamSlug}/members and returns sorted GitHub logins.
func (r *HTTPGitHubTeamReader) ListTeamMembers(ctx context.Context, org, teamSlug string) ([]string, error) {
	org = strings.TrimSpace(org)
	teamSlug = strings.TrimSpace(teamSlug)
	if org == "" || teamSlug == "" {
		return nil, errors.New("devaccounts: github org and team slug are required")
	}
	endpoint := fmt.Sprintf("%s/orgs/%s/teams/%s/members", r.baseURL, url.PathEscape(org), url.PathEscape(teamSlug))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if r.token != nil {
		tok, terr := r.token(ctx)
		if terr != nil {
			return nil, terr
		}
		defer tok.Zero()
		if !tok.IsEmpty() {
			req.Header.Set("Authorization", "Bearer "+tok.Value())
		}
	}

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("devaccounts: list github team members: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("devaccounts: read github team members response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("devaccounts: github team read failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var members []struct {
		Login string `json:"login"`
	}
	if err := json.Unmarshal(raw, &members); err != nil {
		return nil, fmt.Errorf("devaccounts: decode github team members: %w", err)
	}
	logins := make([]string, 0, len(members))
	for _, m := range members {
		if l := strings.TrimSpace(m.Login); l != "" {
			logins = append(logins, l)
		}
	}
	slices.Sort(logins)
	return logins, nil
}
