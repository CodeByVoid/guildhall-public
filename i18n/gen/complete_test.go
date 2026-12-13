package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// copyBaseI18nFixture creates a temporary repository root containing a clean copy of the
// live i18n/messages/{en,zh-Hans}.yaml and i18n/glossary.yaml so planted-failure tests
// start from a passing baseline.
func copyBaseI18nFixture(t *testing.T) string {
	t.Helper()
	tmpRoot := t.TempDir()
	dstMsg := filepath.Join(tmpRoot, "i18n", "messages")
	if err := os.MkdirAll(dstMsg, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{
		filepath.Join("i18n", "messages", "en.yaml"),
		filepath.Join("i18n", "messages", "zh-Hans.yaml"),
		filepath.Join("i18n", "glossary.yaml"),
	} {
		src := filepath.Join("..", "..", rel)
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatalf("read %s: %v", src, err)
		}
		dst := filepath.Join(tmpRoot, rel)
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			t.Fatalf("write %s: %v", dst, err)
		}
	}
	return tmpRoot
}

func writeFixtureFile(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", abs, err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", abs, err)
	}
}

// WP-230 Acceptance (a) & (f): clean repo passes l10n-complete with 0 errors and 0 glossary findings.
func TestWP230RepoPassesL10nCompleteAndGlossaryClean(t *testing.T) {
	report, errs := CheckCompleteness(filepath.Join("..", ".."))
	if len(errs) > 0 {
		for _, e := range errs {
			t.Errorf("l10n-complete finding: %s", e.Error())
		}
		t.Fatalf("expected clean repo to pass l10n-complete with 0 errors, got %d", len(errs))
	}
	if !report.RequiredV6GlossaryOK {
		t.Fatal("expected RequiredV6GlossaryOK=true")
	}
	if report.CatalogKeys < 1100 {
		t.Errorf("expected expanded v6 catalog (>=1100 keys), got %d", report.CatalogKeys)
	}
	if report.Apple.CatalogRefs == 0 || report.Android.L10nRRefs == 0 || report.Web.CatalogRefs == 0 || report.Feishu.CardKeysEN == 0 {
		t.Errorf("expected non-zero cross-surface scan counts, got %+v", report)
	}
	if !report.PrivacyNotice.Found || report.PrivacyNotice.V1ENRunes < 200 || report.PrivacyNotice.V1ZHRunes < 200 {
		t.Errorf("unexpected privacy notice summary: %+v", report.PrivacyNotice)
	}

	// Verify CLI subcommand `complete` exits 0 with clean JSON output.
	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"complete", "--root", "../..", "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("complete --json exited %d: stderr=%s", code, stderr.String())
	}
	var decoded CompleteReport
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatalf("decode complete --json: %v", err)
	}
	if decoded.ErrorCount != 0 {
		t.Fatalf("expected JSON error_count=0, got %d", decoded.ErrorCount)
	}
}

// WP-230 Acceptance (a) via executable tools/l10n/l10n-complete wrapper.
func TestWP230WrapperExecutablePassesRepoAndFailsOnPlantedMissingKey(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(repoRoot, "tools", "l10n", "l10n-complete")
	info, err := os.Stat(wrapper)
	if err != nil {
		t.Fatalf("stat %s: %v", wrapper, err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatalf("%s must be executable (mode %v)", wrapper, info.Mode())
	}

	// 1. Clean repo passes.
	cmdPass := exec.Command(wrapper, "--root", repoRoot)
	outPass, err := cmdPass.CombinedOutput()
	if err != nil {
		t.Fatalf("expected tools/l10n/l10n-complete to pass on repo root, got err=%v output=%s", err, string(outPass))
	}
	if !strings.Contains(string(outPass), "l10n-complete ok:") {
		t.Fatalf("unexpected wrapper output: %s", string(outPass))
	}

	// 2. Planted missing zh-Hans key fails non-zero (WP-230 Acceptance (b)).
	tmpRoot := copyBaseI18nFixture(t)
	enPath := filepath.Join(tmpRoot, "i18n", "messages", "en.yaml")
	enBytes, err := os.ReadFile(enPath)
	if err != nil {
		t.Fatal(err)
	}
	enBytes = append(enBytes, []byte("\nwp230.planted.missingZh: \"Only in English\"\n")...)
	if err := os.WriteFile(enPath, enBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	cmdFail := exec.Command(wrapper, "--root", tmpRoot)
	outFail, err := cmdFail.CombinedOutput()
	if err == nil {
		t.Fatalf("expected non-zero exit for planted missing zh-Hans key, got 0 (output=%s)", string(outFail))
	}
	if !strings.Contains(string(outFail), "missing-key") || !strings.Contains(string(outFail), "wp230.planted.missingZh") {
		t.Fatalf("expected missing-key diagnostic for wp230.planted.missingZh, got:\n%s", string(outFail))
	}
}

// WP-230 Acceptance (b) & (c): planted missing key and placeholder mismatch fail l10n-complete.
func TestWP230PlantedMissingKeyAndPlaceholderMismatchFail(t *testing.T) {
	t.Run("missing zh-Hans key", func(t *testing.T) {
		tmpRoot := copyBaseI18nFixture(t)
		enPath := filepath.Join(tmpRoot, "i18n", "messages", "en.yaml")
		b, _ := os.ReadFile(enPath)
		_ = os.WriteFile(enPath, append(b, []byte("\nwp230.test.onlyEn: \"Test value\"\n")...), 0o644)

		_, errs := CheckCompleteness(tmpRoot)
		if !hasLintRule(errs, "missing-key", "wp230.test.onlyEn") {
			t.Fatalf("expected missing-key error, got: %v", errs)
		}
	})

	t.Run("placeholder mismatch in catalog", func(t *testing.T) {
		tmpRoot := copyBaseI18nFixture(t)
		enPath := filepath.Join(tmpRoot, "i18n", "messages", "en.yaml")
		zhPath := filepath.Join(tmpRoot, "i18n", "messages", "zh-Hans.yaml")
		enB, _ := os.ReadFile(enPath)
		zhB, _ := os.ReadFile(zhPath)
		_ = os.WriteFile(enPath, append(enB, []byte("\nwp230.test.ph: \"Starts at {start} until {end}\"\n")...), 0o644)
		_ = os.WriteFile(zhPath, append(zhB, []byte("\nwp230.test.ph: \"将于 {start} 开始\"\n")...), 0o644)

		_, errs := CheckCompleteness(tmpRoot)
		if !hasLintRule(errs, "placeholder-parity", "wp230.test.ph") {
			t.Fatalf("expected placeholder-parity error, got: %v", errs)
		}
	})

	t.Run("placeholder mismatch in Feishu card", func(t *testing.T) {
		tmpRoot := copyBaseI18nFixture(t)
		writeFixtureFile(t, tmpRoot, "backend/internal/feishu/i18n.go", `package feishu
var cardStringsEN = map[string]string{
	"alert.status.acked": "Acknowledged by {name} at {time}",
}
var cardStringsZhHans = map[string]string{
	"alert.status.acked": "{name} 已确认收到",
}
`)
		_, errs := CheckCompleteness(tmpRoot)
		if !hasLintRule(errs, "placeholder-parity", "alert.status.acked") {
			t.Fatalf("expected placeholder-parity error for Feishu card, got: %v", errs)
		}
	})
}

// WP-230 Acceptance (d): planted literal "01:00" in window string fails both catalog and client lint.
func TestWP230PlantedLiteralClockTimeFailsCatalogAndClients(t *testing.T) {
	t.Run("catalog window key with 01:00", func(t *testing.T) {
		tmpRoot := copyBaseI18nFixture(t)
		enPath := filepath.Join(tmpRoot, "i18n", "messages", "en.yaml")
		zhPath := filepath.Join(tmpRoot, "i18n", "messages", "zh-Hans.yaml")
		enB, _ := os.ReadFile(enPath)
		zhB, _ := os.ReadFile(zhPath)
		_ = os.WriteFile(enPath, append(enB, []byte("\nwall.footer.planted: \"Heavy-job window 01:00–{end}\"\n")...), 0o644)
		_ = os.WriteFile(zhPath, append(zhB, []byte("\nwall.footer.planted: \"重型任务窗口 01:00–{end}\"\n")...), 0o644)

		_, errs := CheckCompleteness(tmpRoot)
		if !hasLintRule(errs, "no-hardcoded-window-time", "wall.footer.planted") {
			t.Fatalf("expected no-hardcoded-window-time error, got: %v", errs)
		}
	})

	t.Run("Apple Swift literal 01:00", func(t *testing.T) {
		tmpRoot := copyBaseI18nFixture(t)
		writeFixtureFile(t, tmpRoot, "apple/GuildHallMac/Sources/WindowBanner.swift", `
let banner = "Heavy builds start at 01:00"
`)
		_, errs := CheckCompleteness(tmpRoot)
		if !hasLintRule(errs, "client-hardcoded-window-time", "WindowBanner.swift") {
			t.Fatalf("expected client-hardcoded-window-time error in Swift, got: %v", errs)
		}
	})

	t.Run("Web Svelte literal clock time on heavy-job window surface", func(t *testing.T) {
		tmpRoot := copyBaseI18nFixture(t)
		writeFixtureFile(t, tmpRoot, "web/src/lib/pages/PlantedBanner.svelte", `
<script>
  const text = 'Heavy jobs until 22:30';
</script>
`)
		_, errs := CheckCompleteness(tmpRoot)
		if !hasLintRule(errs, "client-hardcoded-window-time", "PlantedBanner.svelte") {
			t.Fatalf("expected client-hardcoded-window-time error in Svelte, got: %v", errs)
		}
	})

	t.Run("Android strings.xml literal 05:00", func(t *testing.T) {
		tmpRoot := copyBaseI18nFixture(t)
		writeFixtureFile(t, tmpRoot, "android/app/src/main/res/values/strings.xml",
			`<?xml version="1.0" encoding="utf-8"?><resources><string name="bad_win">Resumes at 05:00</string></resources>`)
		writeFixtureFile(t, tmpRoot, "android/app/src/main/res/values-b+zh+Hans/strings.xml",
			`<?xml version="1.0" encoding="utf-8"?><resources><string name="bad_win">将于 05:00 恢复</string></resources>`)
		_, errs := CheckCompleteness(tmpRoot)
		if !hasLintRule(errs, "client-hardcoded-window-time", "strings.xml") {
			t.Fatalf("expected client-hardcoded-window-time error in Android XML, got: %v", errs)
		}
	})

	t.Run("Feishu card window template with literal 01:00", func(t *testing.T) {
		tmpRoot := copyBaseI18nFixture(t)
		writeFixtureFile(t, tmpRoot, "backend/internal/feishu/i18n.go", `package feishu
var cardStringsEN = map[string]string{
	"thread.wait.heavyWindow": "Waiting for heavy-job window at 01:00",
}
var cardStringsZhHans = map[string]string{
	"thread.wait.heavyWindow": "等待重型任务窗口（01:00）",
}
`)
		_, errs := CheckCompleteness(tmpRoot)
		if !hasLintRule(errs, "no-hardcoded-window-time", "thread.wait.heavyWindow") {
			t.Fatalf("expected no-hardcoded-window-time in Feishu card, got: %v", errs)
		}
	})
}

// WP-230 Acceptance (e) & (f): all 13 mandatory v6 glossary terms verified + planted non-glossary synonyms fail.
func TestWP230All13V6GlossaryTermsAndPlantedSynonymsFail(t *testing.T) {
	b := loadRepoBundle(t)

	// Verify all 13 required v6 glossary terms are present with non-empty zh_forbidden.
	if errs := lintRequiredV6Glossary(b.Glossary); len(errs) > 0 {
		t.Fatalf("expected all 13 required v6 glossary terms present with zh_forbidden, got: %v", errs)
	}

	// Planted non-glossary zh-Hans synonyms for v6 terms MUST fail lint.
	plantedSynonyms := []struct {
		name string
		en   string
		zh   string
	}{
		{"super_admin", "Only a super_admin can approve", "只有超管可以批准"},
		{"owner", "Transfer owner designation", "转移拥有者身份"},
		{"on_duty", "Who is on-duty now", "当前谁在当班"},
		{"handover", "Start a handover checklist", "发起工作转交清单"},
		{"alert_inbox", "Open the alert inbox", "打开警报收件箱"},
		{"emergency_action", "Confirm this emergency action", "确认此应急操作"},
		{"archive_remote", "Configure archive remote", "配置归档远端"},
		{"backup_target", "Add a backup target", "添加备份目的地"},
		{"cloud_runner", "Add a cloud runner", "添加云端运行器"},
		{"developer_account", "Confirm developer account", "确认开发者账户"},
		{"windows_signing_provider", "Select Windows signing provider", "选择 Windows 签名服务商"},
		{"baseline_8gb", "Runs on 8 GB baseline", "在精简档上运行"},
		{"e_level", "P18 uses E level on mobile", "P18 在移动端使用 E 等级"},
	}

	for _, tc := range plantedSynonyms {
		t.Run(tc.name, func(t *testing.T) {
			cloned := cloneBundle(b)
			key := "wp230.planted.gloss_" + tc.name
			cloned.EN.Keys = append(cloned.EN.Keys, key)
			cloned.ZhHans.Keys = append(cloned.ZhHans.Keys, key)
			cloned.EN.Entries[key] = tc.en
			cloned.ZhHans.Entries[key] = tc.zh

			errs := LintBundle(cloned)
			if !hasLintRule(errs, "glossary-forbidden", key) {
				t.Fatalf("expected glossary-forbidden error for planted synonym %q (%s), got: %v", tc.zh, tc.name, errs)
			}
		})
	}

	// Removing one of the 13 required v6 glossary terms fails glossary-required-v6.
	t.Run("missing mandatory v6 glossary term fails", func(t *testing.T) {
		cloned := cloneBundle(b)
		filtered := make([]GlossaryTerm, 0, len(b.Glossary.Terms))
		for _, term := range b.Glossary.Terms {
			if term.ID == "windows_signing_provider" {
				continue
			}
			filtered = append(filtered, term)
		}
		cloned.Glossary = &Glossary{
			Version: b.Glossary.Version,
			Locales: append([]string(nil), b.Glossary.Locales...),
			Terms:   filtered,
		}
		errs := LintBundle(cloned)
		if !hasLintRule(errs, "glossary-required-v6", "Windows signing provider") {
			t.Fatalf("expected glossary-required-v6 failure when Windows signing provider removed, got: %v", errs)
		}
	})
}

// WP-230 Step 5 (Q6, WP-199): budget null / Unlimited invariant enforcement.
func TestWP230BudgetNullUnlimitedRules(t *testing.T) {
	t.Run("wrong budget.unlimited wording fails", func(t *testing.T) {
		cloned := cloneBundle(loadRepoBundle(t))
		cloned.ZhHans.Entries["budget.unlimited"] = "无限制"
		errs := LintBundle(cloned)
		if !hasLintRule(errs, "budget-null-unlimited", "budget.unlimited") {
			t.Fatalf("expected budget-null-unlimited failure for wrong budget.unlimited, got: %v", errs)
		}
	})

	t.Run("planted unconditional budget warning/banner/wait/stop key fails", func(t *testing.T) {
		for _, badKey := range []string{
			"budget.warn.default",
			"budget.banner.cap",
			"budget.wait.limit",
			"budget.stop.exceeded",
		} {
			cloned := cloneBundle(loadRepoBundle(t))
			cloned.EN.Keys = append(cloned.EN.Keys, badKey)
			cloned.ZhHans.Keys = append(cloned.ZhHans.Keys, badKey)
			cloned.EN.Entries[badKey] = "Budget limit reached"
			cloned.ZhHans.Entries[badKey] = "已达预算限制"

			errs := LintBundle(cloned)
			if !hasLintRule(errs, "budget-null-unlimited", badKey) {
				t.Fatalf("expected budget-null-unlimited failure for %q, got: %v", badKey, errs)
			}
		}
	})
}

// WP-230 Step 2 & 6: missing client/card references, forbidden zh-CN dirs, and privacy notice mismatch fail.
func TestWP230CrossClientFeishuAndPrivacyChecks(t *testing.T) {
	t.Run("missing Apple GuildL10n key fails", func(t *testing.T) {
		tmpRoot := copyBaseI18nFixture(t)
		writeFixtureFile(t, tmpRoot, "apple/GuildHallMac/Sources/PlantedView.swift", `
let s = GuildL10n.shared.string("wp230.nonexistent.appleKey", locale: .en)
`)
		_, errs := CheckCompleteness(tmpRoot)
		if !hasLintRule(errs, "missing-client-key", "wp230.nonexistent.appleKey") {
			t.Fatalf("expected missing-client-key for Apple, got: %v", errs)
		}
	})

	t.Run("missing Android L10nR key and forbidden values-zh-rCN dir fail", func(t *testing.T) {
		tmpRoot := copyBaseI18nFixture(t)
		writeFixtureFile(t, tmpRoot, "android/app/src/main/kotlin/Planted.kt", `
val x = guildString(L10nR.string.wp230__nonexistent__key)
`)
		writeFixtureFile(t, tmpRoot, "android/app/src/main/res/values-zh-rCN/strings.xml",
			`<resources><string name="app_name">百工坊</string></resources>`)
		_, errs := CheckCompleteness(tmpRoot)
		if !hasLintRule(errs, "missing-client-key", "wp230__nonexistent__key") {
			t.Fatalf("expected missing-client-key for Android L10nR, got: %v", errs)
		}
		if !hasLintRule(errs, "locale-id", "values-zh-rCN") {
			t.Fatalf("expected locale-id error for values-zh-rCN, got: %v", errs)
		}
	})

	t.Run("missing Web translate key fails", func(t *testing.T) {
		tmpRoot := copyBaseI18nFixture(t)
		writeFixtureFile(t, tmpRoot, "web/src/lib/pages/Planted.svelte", `
<script>const x = translate(locale, 'wp230.nonexistent.webKey');</script>
`)
		_, errs := CheckCompleteness(tmpRoot)
		if !hasLintRule(errs, "missing-client-key", "wp230.nonexistent.webKey") {
			t.Fatalf("expected missing-client-key for Web, got: %v", errs)
		}
	})

	t.Run("missing Windows L10n.Format key fails", func(t *testing.T) {
		tmpRoot := copyBaseI18nFixture(t)
		writeFixtureFile(t, tmpRoot, "windows/src/GuildHall.App/Planted.cs", `
var label = L10n.Format(GuildLocale.En, "wp230.nonexistent.winKey");
`)
		_, errs := CheckCompleteness(tmpRoot)
		if !hasLintRule(errs, "missing-client-key", "wp230.nonexistent.winKey") {
			t.Fatalf("expected missing-client-key for Windows, got: %v", errs)
		}
	})

	t.Run("missing Feishu msg() key fails", func(t *testing.T) {
		tmpRoot := copyBaseI18nFixture(t)
		writeFixtureFile(t, tmpRoot, "backend/internal/feishu/i18n.go", `package feishu
var cardStringsEN = map[string]string{"common.none": "None"}
var cardStringsZhHans = map[string]string{"common.none": "无"}
`)
		writeFixtureFile(t, tmpRoot, "backend/internal/feishu/cards.go", `package feishu
func f() string { return msg("en", "wp230.nonexistent.feishuKey") }
`)
		_, errs := CheckCompleteness(tmpRoot)
		if !hasLintRule(errs, "missing-feishu-key", "wp230.nonexistent.feishuKey") {
			t.Fatalf("expected missing-feishu-key for Feishu msg(), got: %v", errs)
		}
	})

	t.Run("privacy notice v1 missing {days} in zh-Hans fails", func(t *testing.T) {
		tmpRoot := copyBaseI18nFixture(t)
		longEN := strings.Repeat("Guild Hall records active time and prompts kept for {days} days. ", 5)
		longZH := strings.Repeat("百工坊记录活跃时间和提示词并保留一段时间，绝不记录按键或屏幕内容。", 8)
		writeFixtureFile(t, tmpRoot, "backend/internal/privacy/types.go", "package privacy\nconst (\n\tMinNoticeTextRunes = 200\n\tDefaultNoticeV1TextEN = \""+longEN+"\"\n\tDefaultNoticeV1TextZH = \""+longZH+"\"\n)\n")
		_, errs := CheckCompleteness(tmpRoot)
		if !hasLintRule(errs, "privacy-notice-bilingual", "DefaultNoticeV1TextZH") {
			t.Fatalf("expected privacy-notice-bilingual placeholder mismatch error, got: %v", errs)
		}
	})
}
