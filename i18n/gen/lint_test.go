package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadRepoBundle(t *testing.T) *Bundle {
	t.Helper()
	b, err := LoadBundle(filepath.Join(".."))
	if err != nil {
		t.Fatalf("LoadBundle repo i18n/: %v", err)
	}
	return b
}

func cloneBundle(b *Bundle) *Bundle {
	cloneCat := func(c *Catalog) *Catalog {
		out := &Catalog{
			Locale:  c.Locale,
			Path:    c.Path,
			Keys:    append([]string(nil), c.Keys...),
			Entries: make(map[string]string, len(c.Entries)),
			Lines:   make(map[string]int, len(c.Lines)),
		}
		for k, v := range c.Entries {
			out.Entries[k] = v
		}
		for k, v := range c.Lines {
			out.Lines[k] = v
		}
		return out
	}
	return &Bundle{
		I18nDir:  b.I18nDir,
		EN:       cloneCat(b.EN),
		ZhHans:   cloneCat(b.ZhHans),
		Glossary: b.Glossary,
	}
}

func hasLintRule(errs []LintError, rule, keySubstr string) bool {
	for _, e := range errs {
		if e.Rule == rule && (keySubstr == "" || strings.Contains(e.Key, keySubstr) || strings.Contains(e.File, keySubstr)) {
			return true
		}
	}
	return false
}

func TestRepoCatalogPassesLint(t *testing.T) {
	b := loadRepoBundle(t)
	if errs := LintBundle(b); len(errs) > 0 {
		for _, e := range errs {
			t.Errorf("lint error: %s", e.Error())
		}
		t.Fatalf("expected repo i18n catalog to pass lint with 0 errors, got %d", len(errs))
	}
}

func TestRepoCatalogRequiredKeysAndWording(t *testing.T) {
	b := loadRepoBundle(t)

	// Verify WP-012 / R46 / ADR 0030 neutral profile chips & budget Unlimited wording.
	exactChecks := []struct {
		key string
		en  string
		zh  string
	}{
		{"hub.profile.lean", "8 GB baseline", "8 GB 基准"},
		{"hub.profile.standard", "16 GB", "16 GB"},
		{"hub.profile.plus", "24 GB+", "24 GB+"},
		{"hub.profile.chip.lean", "8 GB baseline", "8 GB 基准"},
		{"hub.profile.chip.standard", "16 GB", "16 GB"},
		{"hub.profile.chip.plus", "24 GB+", "24 GB+"},
		{"budget.unlimited", "Unlimited", "不限"},
		{"route.hub", "hub", "中枢"},
		{"route.node", "node: {name}", "节点：{name}"},
		{"route.cloud", "cloud: {runner}", "云端：{runner}"},
		{"signing.windows.unsigned", "Unsigned", "未签名"},
		{"signing.windows.testSigned", "Test-signed, internal only", "测试签名，仅限内部使用"},
		{"thread.signoff.action", "Sign off release", "签署发布"},
		{"setup.desktopOnly", "Setup runs on a Mac or Windows computer", "初始设置需在 Mac 或 Windows 电脑上进行"},
		{"privacy.notice.ack", "I have read this", "我已阅读"},
	}
	for _, tc := range exactChecks {
		if got := b.EN.Entries[tc.key]; got != tc.en {
			t.Errorf("en[%q] = %q, want %q", tc.key, got, tc.en)
		}
		if got := b.ZhHans.Entries[tc.key]; got != tc.zh {
			t.Errorf("zh-Hans[%q] = %q, want %q", tc.key, got, tc.zh)
		}
	}

	// Verify all P01–P30 screen titles exist.
	for i := 1; i <= 30; i++ {
		key := "page.p" + pad2(i) + ".title"
		if _, ok := b.EN.Entries[key]; !ok {
			t.Errorf("missing screen title key %q in en.yaml", key)
		}
		if _, ok := b.ZhHans.Entries[key]; !ok {
			t.Errorf("missing screen title key %q in zh-Hans.yaml", key)
		}
	}

	// Verify all 19 v6 alert kinds exist.
	alertKinds := []string{
		"hub_memory_pressure", "disk_threshold", "cleanup_failed", "backup_failed",
		"archive_push_failed", "archive_lag", "restore_drill_failed", "node_offline",
		"node_unhealthy", "cloud_runner_failed", "signing_expiry", "devinfo_verify_failed",
		"feishu_sync_failed", "provider_login_expired", "ups_on_battery", "ups_shutdown_pending",
		"watchdog_restart", "missed_schedule", "client_error_spike",
	}
	for _, kind := range alertKinds {
		key := "alert.kind." + kind
		if _, ok := b.EN.Entries[key]; !ok {
			t.Errorf("missing alert kind key %q", key)
		}
	}

	// Verify all 13 P28 setup steps exist.
	setupSteps := []string{
		"organization", "hubProfile", "providers", "toolchains", "cleanup", "roles",
		"buildNode", "archive", "backup", "devAccounts", "ups", "privacy", "budgets",
	}
	for _, step := range setupSteps {
		key := "setup.step." + step
		if _, ok := b.EN.Entries[key]; !ok {
			t.Errorf("missing setup step key %q", key)
		}
	}
}

func pad2(n int) string {
	if n < 10 {
		return "0" + string(rune('0'+n))
	}
	return string(rune('0'+n/10)) + string(rune('0'+n%10))
}

func TestLintMissingZhHansKeyFails(t *testing.T) {
	b := cloneBundle(loadRepoBundle(t))
	delete(b.ZhHans.Entries, "budget.unlimited")
	errs := LintBundle(b)
	if !hasLintRule(errs, "missing-key", "budget.unlimited") {
		t.Fatalf("expected missing-key error for budget.unlimited, got: %v", errs)
	}
}

func TestLintMissingENKeyFails(t *testing.T) {
	b := cloneBundle(loadRepoBundle(t))
	delete(b.EN.Entries, "budget.unlimited")
	errs := LintBundle(b)
	if !hasLintRule(errs, "missing-key", "budget.unlimited") {
		t.Fatalf("expected missing-key error for budget.unlimited, got: %v", errs)
	}
}

func TestLintPlantedWindowClockTimeFailsAndPlaceholderPasses(t *testing.T) {
	// WP-012 Acceptance: planted turn.wait.heavyWindow containing "01:00" fails;
	// same message written with {start} passes.
	bFail := cloneBundle(loadRepoBundle(t))
	bFail.EN.Entries["turn.wait.heavyWindow"] = "Hub is running heavy jobs · window starts at 01:00"
	bFail.ZhHans.Entries["turn.wait.heavyWindow"] = "中枢正在运行重型任务 · 窗口将于 01:00 开始"

	errs := LintBundle(bFail)
	if !hasLintRule(errs, "no-hardcoded-window-time", "turn.wait.heavyWindow") {
		t.Fatalf("expected no-hardcoded-window-time error for planted 01:00, got: %v", errs)
	}

	// Same message written with {start} passes.
	bPass := cloneBundle(loadRepoBundle(t))
	bPass.EN.Entries["turn.wait.heavyWindow"] = "Hub is running heavy jobs · window starts at {start}"
	bPass.ZhHans.Entries["turn.wait.heavyWindow"] = "中枢正在运行重型任务 · 窗口将于 {start} 开始"
	if errs := LintBundle(bPass); len(errs) > 0 {
		t.Fatalf("expected message with {start} to pass lint, got: %v", errs)
	}

	// Check every mandatory prefix from WP-012 step 2a plus Chinese-adjacent time values.
	cases := []struct {
		key string
		en  string
		zh  string
	}{
		{"job.wait.heavyWindow", "Waiting for window at 05:00", "等待重型任务窗口（{start}）"},
		{"hub.window.banner.before", "Heavy builds start at 23:30", "重型构建将于 {start} 开始"},
		{"hub.status.window.chip", "Heavy jobs until 5:00", "重型任务进行中，至 {end}"},
		{"wall.footer.heavyWindow", "Heavy jobs: window at {start}", "重型任务：01:00 窗口"},
		{"common.okNote", "Default window is 01:00", "默认窗口是 01:00"},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			b := cloneBundle(loadRepoBundle(t))
			if _, exists := b.EN.Entries[tc.key]; !exists {
				b.EN.Keys = append(b.EN.Keys, tc.key)
				b.ZhHans.Keys = append(b.ZhHans.Keys, tc.key)
			}
			b.EN.Entries[tc.key] = tc.en
			b.ZhHans.Entries[tc.key] = tc.zh
			got := LintBundle(b)
			if !hasLintRule(got, "no-hardcoded-window-time", tc.key) {
				t.Fatalf("expected no-hardcoded-window-time for %s, got: %v", tc.key, got)
			}
		})
	}
}

func TestLintKeyFormatRejectsEnglishProse(t *testing.T) {
	b := cloneBundle(loadRepoBundle(t))
	proseKey := "Hub is short of memory"
	b.EN.Keys = append(b.EN.Keys, proseKey)
	b.ZhHans.Keys = append(b.ZhHans.Keys, proseKey)
	b.EN.Entries[proseKey] = "Short of memory"
	b.ZhHans.Entries[proseKey] = "内存紧张"

	errs := LintBundle(b)
	if !hasLintRule(errs, "key-format", proseKey) {
		t.Fatalf("expected key-format error for English prose key, got: %v", errs)
	}
}

func TestLintPlaceholderParity(t *testing.T) {
	t.Run("missing placeholder in zh-Hans", func(t *testing.T) {
		b := cloneBundle(loadRepoBundle(t))
		b.ZhHans.Entries["admin.alerts.ackedBy"] = "{name} 已确认收到" // missing {time}
		errs := LintBundle(b)
		if !hasLintRule(errs, "placeholder-parity", "admin.alerts.ackedBy") {
			t.Fatalf("expected placeholder-parity error, got: %v", errs)
		}
	})

	t.Run("mismatched select cases", func(t *testing.T) {
		b := cloneBundle(loadRepoBundle(t))
		b.ZhHans.Entries["hub.profile.chip"] = "{profile, select, lean {8 GB 基准} other {24 GB+}}" // missing standard
		errs := LintBundle(b)
		if !hasLintRule(errs, "placeholder-parity", "hub.profile.chip") {
			t.Fatalf("expected placeholder-parity error for select case mismatch, got: %v", errs)
		}
	})
}

func TestLintGlossaryConsistencyAndForbiddenTerms(t *testing.T) {
	t.Run("missing canonical zh-Hans glossary term", func(t *testing.T) {
		b := cloneBundle(loadRepoBundle(t))
		b.EN.Keys = append(b.EN.Keys, "test.node.hint")
		b.ZhHans.Keys = append(b.ZhHans.Keys, "test.node.hint")
		b.EN.Entries["test.node.hint"] = "Add a build node"
		b.ZhHans.Entries["test.node.hint"] = "添加一台编译机器" // missing 构建节点

		errs := LintBundle(b)
		if !hasLintRule(errs, "glossary-consistency", "test.node.hint") {
			t.Fatalf("expected glossary-consistency error, got: %v", errs)
		}
	})

	t.Run("forbidden legacy English Lean hub term", func(t *testing.T) {
		b := cloneBundle(loadRepoBundle(t))
		b.EN.Entries["hub.profile.lean"] = "Lean hub"
		errs := LintBundle(b)
		if !hasLintRule(errs, "glossary-forbidden", "hub.profile.lean") {
			t.Fatalf("expected glossary-forbidden error for Lean hub, got: %v", errs)
		}
	})

	t.Run("forbidden Chinese synonym", func(t *testing.T) {
		b := cloneBundle(loadRepoBundle(t))
		b.ZhHans.Entries["hub.profile.lean"] = "精简档"
		errs := LintBundle(b)
		if !hasLintRule(errs, "glossary-forbidden", "hub.profile.lean") {
			t.Fatalf("expected glossary-forbidden error for 精简档, got: %v", errs)
		}
	})

	t.Run("forbidden zh-CN locale file", func(t *testing.T) {
		b := cloneBundle(loadRepoBundle(t))
		b.UnexpectedMsg = []string{"zh-CN.yaml"}
		errs := LintBundle(b)
		if !hasLintRule(errs, "locale-id", "messages/zh-CN.yaml") {
			t.Fatalf("expected locale-id error for zh-CN.yaml, got: %v", errs)
		}
	})
}

func TestParseCatalogRejectsDuplicateKeys(t *testing.T) {
	raw := []byte("a.b: \"first\"\na.b: \"second\"\n")
	if _, err := ParseCatalogBytes(LocaleEN, "en.yaml", raw); err == nil {
		t.Fatal("expected duplicate key error, got nil")
	}
}

func TestLoadBundleDetectsZhCNFile(t *testing.T) {
	dir := t.TempDir()
	msgDir := filepath.Join(dir, "messages")
	if err := os.MkdirAll(msgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(msgDir, "en.yaml"), []byte("a.b: \"hi\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(msgDir, "zh-Hans.yaml"), []byte("a.b: \"你好\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(msgDir, "zh-CN.yaml"), []byte("a.b: \"你好\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "glossary.yaml"), []byte("version: 1\nlocales: [en, zh-Hans]\nterms: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	b, err := LoadBundle(dir)
	if err != nil {
		t.Fatalf("LoadBundle: %v", err)
	}
	errs := LintBundle(b)
	if !hasLintRule(errs, "locale-id", "zh-CN.yaml") {
		t.Fatalf("expected locale-id failure for zh-CN.yaml, got %v", errs)
	}
}
