package devinfo

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// InitOptions configures InitRepo (Dev Plan §21.3 step 2).
type InitOptions struct {
	OutDir       string
	Org          string
	TeamDomain   string
	TimestampURL string
	OwnerMember  string
	Now          time.Time
}

// InitRepo scaffolds a starter guild-devinfo repository skeleton including all embedded JSON Schemas.
func InitRepo(opts InitOptions) ([]string, error) {
	if opts.OutDir == "" {
		return nil, newCLIError(ExitUsage, "--out directory is required", nil)
	}
	org := strings.TrimSpace(opts.Org)
	if org == "" {
		return nil, newCLIError(ExitUsage, "--org is required", nil)
	}
	domain := strings.TrimSpace(opts.TeamDomain)
	if !ReTeamDomain.MatchString(domain) {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("invalid --team-domain %q", domain), nil)
	}
	tsURL := strings.TrimSpace(opts.TimestampURL)
	if tsURL == "" {
		tsURL = "https://timestamp.digicert.com"
	}
	owner := strings.TrimSpace(opts.OwnerMember)
	if owner == "" {
		owner = "member:owner"
	}
	if !ReMemberRef.MatchString(owner) {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("invalid --owner %q", owner), nil)
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	today := now.UTC().Format("2006-01-02")

	var written []string
	write := func(rel string, data []byte) error {
		dst := filepath.Join(opts.OutDir, filepath.FromSlash(rel))
		if err := writeFileAtomic(dst, data, 0o644); err != nil {
			return err
		}
		written = append(written, rel)
		return nil
	}

	// Write all embedded canonical JSON schemas.
	schemas, err := AllEmbeddedSchemas()
	if err != nil {
		return nil, err
	}
	for _, name := range SchemaNames {
		if err := write("schema/"+name, schemas[name]); err != nil {
			return nil, err
		}
	}

	// Write .gitattributes
	if err := write(".gitattributes", []byte("*.sops binary\n*.sops.yaml diff=sopsdiffer\n*.sops.json diff=sopsdiffer\n")); err != nil {
		return nil, err
	}

	// Write CODEOWNERS (team mode template; release managers can run `devinfo codeowners render`).
	codeowners := RenderCodeownersContent(CodeownersOptions{
		Org:      org,
		TeamMode: true,
	})
	if err := write("CODEOWNERS", []byte(codeowners)); err != nil {
		return nil, err
	}

	// Write README.md and STANDARD.md
	readme := fmt.Sprintf("# %s — guild-devinfo\n\nTeam developer-info and encrypted signing registry for Guild Hall.\n\n- Never commit plaintext private keys, keystores, or age secret keys.\n- Run `devinfo verify --repo . --strict` before opening a pull request.\n", org)
	if err := write("README.md", []byte(readme)); err != nil {
		return nil, err
	}
	standard := "# STANDARD.md — Guild Hall Team Signing & Identity Standard\n\n" +
		"- App keys match `^[a-z][a-z0-9-]{2,30}$` and equal `registry/apps/<key>.yaml`.\n" +
		"- Bundle IDs, Android `applicationId`, and Windows `identity_name` are globally unique across apps.\n" +
		"- All secrets under `apple/`, `android/`, `windows/`, `test-accounts/` are SOPS-encrypted with age recipients.\n" +
		"- Apple certificates and provisioning profiles live on `match/<TEAM_ID>` branches encrypted by fastlane match.\n" +
		"- Windows signing defaults to provider `none` (Unsigned) until a test or production certificate is configured.\n"
	if err := write("STANDARD.md", []byte(standard)); err != nil {
		return nil, err
	}

	// Skeleton registry files
	team := &TeamRegistry{
		OrgName:      org,
		TeamDomain:   domain,
		Apple:        TeamApple{Teams: []AppleTeamEntry{}},
		Contacts:     []TeamContact{{Member: owner, Role: "owner"}},
		TimestampURL: tsURL,
	}
	teamBytes, err := marshalYAML(team)
	if err != nil {
		return nil, err
	}
	if err := write("registry/team.yaml", teamBytes); err != nil {
		return nil, err
	}

	credsBytes, err := marshalYAML(&CredentialsRegistry{Secrets: []CredentialEntry{}})
	if err != nil {
		return nil, err
	}
	if err := write("registry/credentials.yaml", credsBytes); err != nil {
		return nil, err
	}

	devBytes, err := marshalYAML(&DevicesRegistry{MembershipYearStart: today, Devices: []DeviceEntry{}})
	if err != nil {
		return nil, err
	}
	if err := write("registry/devices/apple-devices.yaml", devBytes); err != nil {
		return nil, err
	}

	envs := &EnvironmentsRegistry{
		Environments: map[string]EnvironmentConfig{
			"dev": {
				APIBaseURL:      "https://api-dev." + domain,
				PushEnvironment: "development",
				StoreTrack:      "none",
			},
			"staging": {
				APIBaseURL:      "https://api-staging." + domain,
				PushEnvironment: "production",
				StoreTrack:      map[string]string{"apple": "testflight-internal", "android": "internal"},
			},
			"prod": {
				APIBaseURL:      "https://api." + domain,
				PushEnvironment: "production",
				StoreTrack:      map[string]string{"apple": "app-store", "android": "production"},
			},
		},
	}
	envBytes, err := marshalYAML(envs)
	if err != nil {
		return nil, err
	}
	if err := write("registry/environments.yaml", envBytes); err != nil {
		return nil, err
	}

	// Empty placeholders for apps & keys (release manager fills recipients with `devinfo recipients update`).
	if err := write("registry/apps/.gitkeep", []byte("")); err != nil {
		return nil, err
	}
	if err := write("keys/recipients.yaml", []byte("recipients: []\n")); err != nil {
		return nil, err
	}
	if err := write(".sops.yaml", []byte("creation_rules: []\n")); err != nil {
		return nil, err
	}
	if err := write(".github/workflows/devinfo-verify.yml", []byte(defaultVerifyWorkflowYAML)); err != nil {
		return nil, err
	}

	return written, nil
}

// CodeownersOptions configures CodeownersRender (Dev Plan §21.4 V6).
type CodeownersOptions struct {
	Org             string
	TeamMode        bool
	ReleaseManagers []string
	Owners          []string
	CheckOnly       bool
}

// RenderCodeownersContent generates canonical CODEOWNERS text (Dev Plan §21.3 step 3).
func RenderCodeownersContent(opts CodeownersOptions) string {
	var rmTarget, ownerTarget string
	if opts.TeamMode {
		org := strings.TrimSpace(opts.Org)
		if org == "" {
			org = "org"
		}
		rmTarget = fmt.Sprintf("@%s/release-managers", org)
		ownerTarget = fmt.Sprintf("@%s/owners", org)
	} else {
		rms := normalizeHandles(opts.ReleaseManagers)
		owns := normalizeHandles(opts.Owners)
		rmTarget = strings.Join(rms, " ")
		ownerTarget = strings.Join(owns, " ")
	}
	return fmt.Sprintf("# Generated by `devinfo codeowners render`\n*                     %s\n/keys/                %s\n/.sops.yaml           %s\n/.github/             %s\n",
		rmTarget, ownerTarget, ownerTarget, ownerTarget)
}

// CodeownersRender writes or checks CODEOWNERS in repoDir.
func CodeownersRender(repoDir string, opts CodeownersOptions) (bool, error) {
	if !opts.TeamMode && (len(opts.ReleaseManagers) == 0 || len(opts.Owners) == 0) {
		return false, newCLIError(ExitUsage, "specify --team-mode --org <org> or both --release-managers and --owners", nil)
	}
	want := RenderCodeownersContent(opts)
	dst := filepath.Join(repoDir, "CODEOWNERS")
	existing, err := os.ReadFile(dst)
	same := err == nil && string(existing) == want
	if opts.CheckOnly {
		if !same {
			return false, newCLIError(ExitFindings, "CODEOWNERS differs from rendered output", nil)
		}
		return false, nil
	}
	if same {
		return false, nil
	}
	if err := writeFileAtomic(dst, []byte(want), 0o644); err != nil {
		return false, err
	}
	return true, nil
}

func normalizeHandles(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		h := strings.TrimSpace(raw)
		if h == "" {
			continue
		}
		if !strings.HasPrefix(h, "@") {
			h = "@" + h
		}
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	return out
}

const defaultVerifyWorkflowYAML = `name: devinfo-verify
on:
  pull_request:
  push:
    branches: [main, "match/**"]
permissions:
  contents: read
concurrency:
  group: devinfo-verify-${{ github.ref }}
  cancel-in-progress: true
jobs:
  devinfo-verify:
    runs-on: ubuntu-24.04
    timeout-minutes: 10
    steps:
      - name: Check out guild-devinfo
        uses: actions/checkout@v5
        with:
          fetch-depth: 0
      - name: Check out the Guild Hall CLI source at the pinned tag
        uses: actions/checkout@v5
        with:
          repository: ${{ github.repository_owner }}/guildhall
          ref: ${{ vars.GUILDHALL_DEVINFO_TAG }}
          token: ${{ secrets.GUILDHALL_RO_TOKEN }}
          path: _guildhall
          sparse-checkout: backend
      - uses: actions/setup-go@v6
        with:
          go-version-file: _guildhall/backend/go.mod
          cache: false
      - name: Build devinfo
        working-directory: _guildhall/backend
        run: CGO_ENABLED=0 go build -trimpath -o "$RUNNER_TEMP/devinfo" ./cmd/devinfo
      - name: Verify (main, PR head)
        if: ${{ !startsWith(github.ref_name, 'match/') }}
        run: |
          "$RUNNER_TEMP/devinfo" verify --repo . --strict --json > verify.json || rc=$?
          cat verify.json
          exit ${rc:-0}
      - name: Verify match branch
        if: ${{ startsWith(github.ref_name, 'match/') }}
        run: '"$RUNNER_TEMP/devinfo" verify --repo . --match-branch "$GITHUB_REF_NAME" --strict'
      - name: Plaintext scan of the whole history added by this change
        run: '"$RUNNER_TEMP/devinfo" verify --repo . --scan-range "${{ github.event.pull_request.base.sha || github.event.before }}..HEAD"'
`
