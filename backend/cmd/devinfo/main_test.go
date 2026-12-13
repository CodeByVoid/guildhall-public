package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
)

const (
	cliTestHubKey        = "age1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq100001"
	cliTestRMKey         = "age1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq100002"
	cliTestBreakGlassKey = "age1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq100003"
)

type cliFakeSOPS struct {
	calls [][]string
}

func (f *cliFakeSOPS) Run(_ context.Context, dir string, stdin []byte, name string, args ...string) ([]byte, []byte, error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	rawCfg, err := os.ReadFile(filepath.Join(dir, ".sops.yaml"))
	if err != nil {
		return nil, []byte(err.Error()), err
	}
	var cfg devinfo.SOPSConfig
	if err := yaml.Unmarshal(rawCfg, &cfg); err != nil || len(cfg.CreationRules) == 0 {
		return nil, []byte("invalid .sops.yaml"), fmt.Errorf("invalid .sops.yaml")
	}
	recs := devinfo.ParseAgeRecipientCSV(cfg.CreationRules[0].Age)

	for _, a := range args {
		if a == "--encrypt" {
			var outType string
			for j := 0; j+1 < len(args); j++ {
				if args[j] == "--output-type" {
					outType = args[j+1]
				}
			}
			if outType == "yaml" {
				return makeFakeCLISOPSYAML([]string{"MATCH_PASSWORD"}, recs), nil, nil
			}
			return makeFakeCLISOPSJSON([]string{"data"}, recs), nil, nil
		}
		if a == "updatekeys" {
			target := args[len(args)-1]
			full := filepath.Join(dir, filepath.FromSlash(target))
			var updated []byte
			if strings.HasSuffix(target, ".sops.yaml") {
				updated = makeFakeCLISOPSYAML([]string{"MATCH_PASSWORD"}, recs)
			} else {
				updated = makeFakeCLISOPSJSON([]string{"data"}, recs)
			}
			if err := os.WriteFile(full, updated, 0o644); err != nil {
				return nil, []byte(err.Error()), err
			}
			return []byte("updated\n"), nil, nil
		}
	}
	return nil, []byte("unsupported"), fmt.Errorf("unsupported sops call")
}

func makeFakeCLISOPSYAML(keys, recs []string) []byte {
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s: ENC[AES256_GCM,data:TEST_DATA,iv:TESTIV1234567890,tag:TESTTAG12345678901234,type:str]\n", k)
	}
	b.WriteString("sops:\n  age:\n")
	for _, r := range recs {
		fmt.Fprintf(&b, "    - recipient: %s\n      enc: |\n        -----BEGIN AGE ENCRYPTED FILE-----\n        VEVTVA==\n        -----END AGE ENCRYPTED FILE-----\n", r)
	}
	b.WriteString("  mac: ENC[AES256_GCM,data:TEST_MAC,iv:TESTIV1234567890,tag:TESTTAG12345678901234,type:str]\n  version: \"3.9.4\"\n")
	return []byte(b.String())
}

func makeFakeCLISOPSJSON(keys, recs []string) []byte {
	doc := make(map[string]any, len(keys)+1)
	for _, k := range keys {
		doc[k] = "ENC[AES256_GCM,data:TEST_DATA,iv:TESTIV1234567890,tag:TESTTAG12345678901234,type:str]"
	}
	ageEntries := make([]map[string]string, 0, len(recs))
	for _, r := range recs {
		ageEntries = append(ageEntries, map[string]string{
			"recipient": r,
			"enc":       "-----BEGIN AGE ENCRYPTED FILE-----\nVEVTVA==\n-----END AGE ENCRYPTED FILE-----\n",
		})
	}
	doc["sops"] = map[string]any{
		"age":     ageEntries,
		"mac":     "ENC[AES256_GCM,data:TEST_MAC,iv:TESTIV1234567890,tag:TESTTAG12345678901234,type:str]",
		"version": "3.9.4",
	}
	b, _ := json.MarshalIndent(doc, "", "  ")
	return append(b, '\n')
}

func writeFile(t *testing.T, root, rel string, data []byte) {
	t.Helper()
	dst := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func buildCLIGoodRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	recs := []string{cliTestHubKey, cliTestRMKey, cliTestBreakGlassKey}

	writeFile(t, dir, "keys/recipients.yaml", []byte(fmt.Sprintf(`recipients:
  - name: hub
    age: %s
    role: hub
    added: "2026-01-10"
  - name: rm-taylor
    age: %s
    role: release_manager
    member: member:taylor
    added: "2026-01-10"
  - name: break-glass
    age: %s
    role: break_glass
    holder: owner
    added: "2026-01-10"
`, cliTestHubKey, cliTestRMKey, cliTestBreakGlassKey)))

	writeFile(t, dir, ".sops.yaml", []byte(fmt.Sprintf(`creation_rules:
  - path_regex: '^(apple|android|windows|test-accounts)/.*\.sops(\.ya?ml|\.json)?$'
    age: "%s,%s,%s"
`, cliTestHubKey, cliTestRMKey, cliTestBreakGlassKey)))

	writeFile(t, dir, "registry/team.yaml", []byte(`org_name: Example Corp
team_domain: example.com
apple:
  teams:
    - team_id: ABCDE12345
      name: Example Corp
      account_holder: member:taylor
      membership_expires: "2027-06-30"
contacts:
  - member: member:taylor
    role: release_manager
timestamp_url: https://timestamp.digicert.com
`))
	writeFile(t, dir, "registry/environments.yaml", []byte(`environments:
  dev:
    api_base_url: https://api-dev.example.com
    push_environment: development
    store_track: none
  staging:
    api_base_url: https://api-staging.example.com
    push_environment: production
    store_track: internal
  prod:
    api_base_url: https://api.example.com
    push_environment: production
    store_track: production
`))
	writeFile(t, dir, "registry/devices/apple-devices.yaml", []byte(`membership_year_start: "2026-07-01"
devices: []
`))
	writeFile(t, dir, "registry/credentials.yaml", []byte(`secrets:
  - id: apple/match-password
    kind: match-password
    path: apple/match-password.sops.yaml
    owner: member:taylor
    created: "2026-01-10"
    expires: "2027-02-01"
    rotate_every: 365d
    used_by: ["*"]
    last_rotated: "2026-01-10"
`))
	writeFile(t, dir, "apple/match-password.sops.yaml", makeFakeCLISOPSYAML([]string{"MATCH_PASSWORD"}, recs))
	return dir
}

func execCLI(args []string, stdin string, runner devinfo.CommandRunner, getenv func(string) string) (int, string, string) {
	var outBuf, errBuf bytes.Buffer
	code := run(context.Background(), args, strings.NewReader(stdin), &outBuf, &errBuf, runner, getenv)
	return code, outBuf.String(), errBuf.String()
}

func TestCLI_EndToEndSubcommandsAndExitCodes(t *testing.T) {
	runner := &cliFakeSOPS{}
	cleanEnv := func(string) string { return "" }

	// 1. version
	code, out, errOut := execCLI([]string{"version", "--json"}, "", runner, cleanEnv)
	if code != devinfo.ExitOK || !strings.Contains(out, `"version"`) {
		t.Fatalf("version failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// 2. unknown command -> ExitUsage (2)
	code, _, _ = execCLI([]string{"bogus"}, "", runner, cleanEnv)
	if code != devinfo.ExitUsage {
		t.Fatalf("unknown command code = %d, want %d", code, devinfo.ExitUsage)
	}

	// 3. verify on good repo -> ExitOK (0), valid JSON report
	repoDir := buildCLIGoodRepo(t)
	code, out, errOut = execCLI([]string{"verify", "--repo", repoDir, "--now", "2026-12-13", "--json"}, "", runner, cleanEnv)
	if code != devinfo.ExitOK {
		t.Fatalf("verify good repo failed: code=%d out=%s err=%s", code, out, errOut)
	}
	var rep devinfo.VerifyReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil || !rep.OK {
		t.Fatalf("verify JSON parse/OK failed: err=%v rep=%+v", err, rep)
	}

	// 4. app new <key> -> ExitOK (0)
	code, out, errOut = execCLI([]string{
		"app", "new", "demo-app",
		"--repo", repoDir,
		"--display-en", "Demo App",
		"--display-zh", "演示应用",
		"--platforms", "ios,windows",
		"--owner", "member:taylor",
		"--json",
	}, "", runner, cleanEnv)
	if code != devinfo.ExitOK {
		t.Fatalf("app new failed: code=%d out=%s err=%s", code, out, errOut)
	}

	// 5. device add & remove -> ExitOK (0)
	const udid = "00008130-1122334455667788"
	code, out, errOut = execCLI([]string{
		"device", "add",
		"--repo", repoDir,
		"--udid", udid,
		"--model", "iPhone17,1",
		"--type", "iphone",
		"--name", "QA iPhone",
		"--owner", "member:taylor",
		"--now", "2026-12-13",
	}, "", runner, cleanEnv)
	if code != devinfo.ExitOK {
		t.Fatalf("device add failed: code=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = execCLI([]string{
		"device", "remove", udid,
		"--repo", repoDir,
		"--now", "2026-12-13",
	}, "", runner, cleanEnv)
	if code != devinfo.ExitOK {
		t.Fatalf("device remove failed: code=%d out=%s err=%s", code, out, errOut)
	}

	// 6. secret add refuses --value on argv with ExitPolicyRefused (7)!
	code, _, errOut = execCLI([]string{
		"secret", "add", "test-accounts/demo-app.sops.yaml",
		"--repo", repoDir,
		"--kind", "test-accounts",
		"--value", "DO_NOT_ALLOW_ARGV_SECRET",
		"--owner", "member:taylor",
		"--used-by", "demo-app",
	}, "", runner, cleanEnv)
	if code != devinfo.ExitPolicyRefused {
		t.Fatalf("expected ExitPolicyRefused (7) for --value on argv, got code=%d err=%s", code, errOut)
	}

	// 7. secret add & rotate via --from-stdin -> ExitOK (0)
	code, out, errOut = execCLI([]string{
		"secret", "add", "test-accounts/demo-app.sops.yaml",
		"--repo", repoDir,
		"--kind", "test-accounts",
		"--from-stdin",
		"--yaml-key", "review_password",
		"--owner", "member:taylor",
		"--expires", "2027-09-01",
		"--rotate-every", "180d",
		"--used-by", "demo-app",
		"--now", "2026-12-13",
	}, "DUMMY_TEST_STDIN_VALUE\n", runner, cleanEnv)
	if code != devinfo.ExitOK {
		t.Fatalf("secret add failed: code=%d out=%s err=%s", code, out, errOut)
	}

	code, out, errOut = execCLI([]string{
		"secret", "rotate", "test-accounts/demo-app.sops.yaml",
		"--repo", repoDir,
		"--from-stdin",
		"--yaml-key", "review_password",
		"--expires", "2027-12-01",
		"--now", "2026-12-14",
	}, "DUMMY_ROTATED_STDIN_VALUE\n", runner, cleanEnv)
	if code != devinfo.ExitOK {
		t.Fatalf("secret rotate failed: code=%d out=%s err=%s", code, out, errOut)
	}

	// 8. secret show-to-env refused when GUILDHALL_TURN_TOKEN is set -> ExitPolicyRefused (7)
	code, _, errOut = execCLI([]string{
		"secret", "show-to-env", "apple/match-password.sops.yaml", "MATCH_PASSWORD",
		"--repo", repoDir,
	}, "", runner, func(k string) string {
		if k == "GUILDHALL_TURN_TOKEN" {
			return "trn_secret_blocked"
		}
		return ""
	})
	if code != devinfo.ExitPolicyRefused {
		t.Fatalf("expected ExitPolicyRefused (7) for show-to-env in hub turn, got code=%d err=%s", code, errOut)
	}

	// 9. recipients updatekeys -> ExitOK (0)
	code, out, errOut = execCLI([]string{
		"recipients", "updatekeys",
		"--repo", repoDir,
		"--json",
	}, "", runner, cleanEnv)
	if code != devinfo.ExitOK || !strings.Contains(out, "apple/match-password.sops.yaml") {
		t.Fatalf("recipients updatekeys failed: code=%d out=%s err=%s", code, out, errOut)
	}

	// 10. expiries table and JSON + --fail-within exit code 10
	code, out, errOut = execCLI([]string{
		"expiries",
		"--repo", repoDir,
		"--now", "2026-12-13",
		"--json",
	}, "", runner, cleanEnv)
	if code != devinfo.ExitOK {
		t.Fatalf("expiries failed: code=%d out=%s err=%s", code, out, errOut)
	}
	var expRep devinfo.ExpiriesReport
	if err := json.Unmarshal([]byte(out), &expRep); err != nil || len(expRep.Items) == 0 {
		t.Fatalf("expiries JSON invalid: err=%v out=%s", err, out)
	}

	code, _, _ = execCLI([]string{
		"expiry", "list",
		"--repo", repoDir,
		"--now", "2026-12-13",
		"--fail-within", "60d",
	}, "", runner, cleanEnv)
	if code != devinfo.ExitExpiringWithin {
		t.Fatalf("expected ExitExpiringWithin (10), got %d", code)
	}

	// 11. init, recipients list --files, recipients render, app sync --check, verify --app-repo, codeowners render
	initDir := filepath.Join(t.TempDir(), "scaffold")
	code, out, errOut = execCLI([]string{"init", "--org", "TestOrg", "--team-domain", "testorg.dev", "--out", initDir, "--json"}, "", runner, cleanEnv)
	if code != devinfo.ExitOK || !strings.Contains(out, "schema/app.schema.json") {
		t.Fatalf("init failed: code=%d out=%s err=%s", code, out, errOut)
	}

	code, out, errOut = execCLI([]string{"--repo", repoDir, "--json", "recipients", "list", "--files"}, "", runner, cleanEnv)
	if code != devinfo.ExitOK || !strings.Contains(out, "apple/match-password.sops.yaml") {
		t.Fatalf("recipients list --files failed: code=%d out=%s err=%s", code, out, errOut)
	}

	code, _, errOut = execCLI([]string{"recipients", "render", "--repo", repoDir}, "", runner, cleanEnv)
	if code != devinfo.ExitOK {
		t.Fatalf("recipients render failed: code=%d err=%s", code, errOut)
	}

	appRepoDir := t.TempDir()
	writeFile(t, appRepoDir, "guild.yaml", []byte("schema: 1\ndevinfo:\n  app: demo-app\n"))
	code, _, errOut = execCLI([]string{"app", "sync", "--repo", repoDir, "--app-repo", appRepoDir}, "", runner, cleanEnv)
	if code != devinfo.ExitOK {
		t.Fatalf("app sync failed: code=%d err=%s", code, errOut)
	}
	code, _, errOut = execCLI([]string{"app", "sync", "--repo", repoDir, "--app-repo", appRepoDir, "--check"}, "", runner, cleanEnv)
	if code != devinfo.ExitOK {
		t.Fatalf("app sync --check failed: code=%d err=%s", code, errOut)
	}
	code, out, errOut = execCLI([]string{"verify", "--repo", repoDir, "--app-repo", appRepoDir, "--now", "2026-12-13"}, "", runner, cleanEnv)
	if code != devinfo.ExitOK {
		t.Fatalf("verify --app-repo failed: code=%d out=%s err=%s", code, out, errOut)
	}

	code, _, errOut = execCLI([]string{"codeowners", "render", "--repo", repoDir, "--release-managers", "@alice,@bob", "--owners", "@taylor"}, "", runner, cleanEnv)
	if code != devinfo.ExitOK {
		t.Fatalf("codeowners render failed: code=%d err=%s", code, errOut)
	}
	code, _, errOut = execCLI([]string{"codeowners", "render", "--repo", repoDir, "--release-managers", "@alice,@bob", "--owners", "@taylor", "--check"}, "", runner, cleanEnv)
	if code != devinfo.ExitOK {
		t.Fatalf("codeowners render --check failed: code=%d err=%s", code, errOut)
	}

	// 12. verify fails with ExitFindings (1) after planting a synthetic plaintext PEM leak
	writeFile(t, repoDir, "apple/leaked.p8", []byte("-----BEGIN PRIVATE KEY-----\nTEST_NOT_REAL\n-----END PRIVATE KEY-----\n"))
	code, out, _ = execCLI([]string{"verify", "--repo", repoDir, "--now", "2026-12-13"}, "", runner, cleanEnv)
	if code != devinfo.ExitFindings || !strings.Contains(out, "DV012") {
		t.Fatalf("expected ExitFindings (1) with DV012, got code=%d out=%s", code, out)
	}
}
