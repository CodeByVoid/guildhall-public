package main

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerateAllValidAndDeterministic(t *testing.T) {
	b := loadRepoBundle(t)

	outA := t.TempDir()
	outB := t.TempDir()

	filesA, err := GenerateAll(outA, b)
	if err != nil {
		t.Fatalf("GenerateAll (run A): %v", err)
	}
	filesB, err := GenerateAll(outB, b)
	if err != nil {
		t.Fatalf("GenerateAll (run B): %v", err)
	}
	if len(filesA) != 7 || len(filesB) != 7 {
		t.Fatalf("expected 7 generated files per run, got %d and %d", len(filesA), len(filesB))
	}

	// Byte-for-byte determinism across runs.
	for i := range filesA {
		relA, _ := filepath.Rel(outA, filesA[i])
		relB, _ := filepath.Rel(outB, filesB[i])
		if relA != relB {
			t.Fatalf("relative output path mismatch: %q vs %q", relA, relB)
		}
		bytesA, err := os.ReadFile(filesA[i])
		if err != nil {
			t.Fatalf("read %s: %v", filesA[i], err)
		}
		bytesB, err := os.ReadFile(filesB[i])
		if err != nil {
			t.Fatalf("read %s: %v", filesB[i], err)
		}
		if !bytes.Equal(bytesA, bytesB) {
			t.Fatalf("non-deterministic output for %s", relA)
		}
	}

	// 1. Validate Apple .xcstrings JSON structure.
	t.Run("apple xcstrings", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join(outA, appleOutRelPath))
		if err != nil {
			t.Fatal(err)
		}
		var parsed xcstringsCatalog
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("invalid .xcstrings JSON: %v", err)
		}
		if parsed.Version != "1.0" || parsed.SourceLanguage != "en" {
			t.Fatalf("unexpected header: version=%q sourceLanguage=%q", parsed.Version, parsed.SourceLanguage)
		}
		if len(parsed.Strings) != len(b.EN.Keys) {
			t.Fatalf("xcstrings has %d strings, want %d", len(parsed.Strings), len(b.EN.Keys))
		}
		// Check positional reordering on admin.policies.ackCount ({n} of {m} -> {m} 位成员中已有 {n} 位阅读).
		ack := parsed.Strings["admin.policies.ackCount"]
		if got := ack.Localizations[LocaleEN].StringUnit.Value; got != "%1$@ of %2$@ members acknowledged" {
			t.Errorf("en ackCount = %q", got)
		}
		if got := ack.Localizations[LocaleZhHans].StringUnit.Value; got != "%2$@ 位成员中已有 %1$@ 位阅读" {
			t.Errorf("zh-Hans ackCount = %q", got)
		}
		// Check plural variation on admin.alerts.count.
		alerts := parsed.Strings["admin.alerts.count"]
		if alerts.Localizations[LocaleEN].Variations == nil || alerts.Localizations[LocaleEN].Variations.Plural["one"].StringUnit == nil {
			t.Fatalf("expected native plural variations on admin.alerts.count (en)")
		}
		if got := alerts.Localizations[LocaleEN].Variations.Plural["one"].StringUnit.Value; got != "%1$lld active alert" {
			t.Errorf("plural one = %q", got)
		}
		// Check literal % escaping in format strings.
		bat := parsed.Strings["admin.strip.ups.battery"]
		if !strings.Contains(bat.Localizations[LocaleEN].StringUnit.Value, "%%") {
			t.Errorf("expected escaped %% in admin.strip.ups.battery, got %q", bat.Localizations[LocaleEN].StringUnit.Value)
		}
	})

	// 2. Validate Android strings.xml (en and zh-Hans BCP-47) XML structure and <plurals>.
	t.Run("android strings.xml", func(t *testing.T) {
		type androidItem struct {
			Quantity string `xml:"quantity,attr"`
			Value    string `xml:",chardata"`
		}
		type androidPlural struct {
			Name  string        `xml:"name,attr"`
			Items []androidItem `xml:"item"`
		}
		type androidString struct {
			Name  string `xml:"name,attr"`
			Value string `xml:",chardata"`
		}
		type androidResources struct {
			Strings []androidString `xml:"string"`
			Plurals []androidPlural `xml:"plurals"`
		}

		for _, rel := range []string{androidOutENRelPath, androidOutZhHansRelPath} {
			raw, err := os.ReadFile(filepath.Join(outA, rel))
			if err != nil {
				t.Fatalf("read %s: %v", rel, err)
			}
			var res androidResources
			if err := xml.Unmarshal(raw, &res); err != nil {
				t.Fatalf("invalid XML in %s: %v", rel, err)
			}
			if len(res.Strings)+len(res.Plurals) != len(b.EN.Keys) {
				t.Fatalf("%s has %d entries (%d strings + %d plurals), want %d", rel, len(res.Strings)+len(res.Plurals), len(res.Strings), len(res.Plurals), len(b.EN.Keys))
			}
			if len(res.Plurals) == 0 {
				t.Fatalf("%s expected <plurals> elements, got 0", rel)
			}
		}

		// Verify zh-Hans positional argument reordering in Android XML.
		zhRaw, _ := os.ReadFile(filepath.Join(outA, androidOutZhHansRelPath))
		if !strings.Contains(string(zhRaw), `%2$s 位成员中已有 %1$s 位阅读`) {
			t.Errorf("expected reordered positional args in Android zh-Hans strings.xml")
		}
	})

	// 3. Validate Windows .resw XML and L10n.g.cs.
	t.Run("windows resw and C#", func(t *testing.T) {
		type reswHeaderElem struct {
			Name  string `xml:"name,attr"`
			Value string `xml:"value"`
		}
		type reswDataElem struct {
			Name    string `xml:"name,attr"`
			Value   string `xml:"value"`
			Comment string `xml:"comment"`
		}
		type reswRoot struct {
			Headers []reswHeaderElem `xml:"resheader"`
			Data    []reswDataElem   `xml:"data"`
		}

		for _, rel := range []string{windowsOutENRelPath, windowsOutZhHansRelPath} {
			raw, err := os.ReadFile(filepath.Join(outA, rel))
			if err != nil {
				t.Fatalf("read %s: %v", rel, err)
			}
			var root reswRoot
			if err := xml.Unmarshal(raw, &root); err != nil {
				t.Fatalf("invalid .resw XML in %s: %v", rel, err)
			}
			if len(root.Headers) != 4 {
				t.Fatalf("%s expected 4 resheaders, got %d", rel, len(root.Headers))
			}
			if len(root.Data) != len(b.EN.Keys) {
				t.Fatalf("%s has %d data entries, want %d", rel, len(root.Data), len(b.EN.Keys))
			}
		}

		csRaw, err := os.ReadFile(filepath.Join(outA, windowsOutCSRelPath))
		if err != nil {
			t.Fatal(err)
		}
		csText := string(csRaw)
		for _, want := range []string{
			`namespace GuildHall.Core.L10n;`,
			`GuildLocale.ZhHans => "zh-Hans"`,
			`"hub.profile.chip" => (Arg(args, "profile") switch`,
			`"admin.alerts.count" => (CountArg(args, "n") switch`,
		} {
			if !strings.Contains(csText, want) {
				t.Errorf("L10n.g.cs missing expected snippet %q", want)
			}
		}
	})

	// 4. Validate Web precompiled TypeScript bundle.
	t.Run("web messages.ts", func(t *testing.T) {
		tsRaw, err := os.ReadFile(filepath.Join(outA, webOutRelPath))
		if err != nil {
			t.Fatal(err)
		}
		tsText := string(tsRaw)
		for _, want := range []string{
			`export type Locale = 'en' | 'zh-Hans';`,
			`export interface MessageParams {`,
			`"hub.profile.lean": () => "8 GB baseline",`,
			`"hub.profile.lean": () => "8 GB 基准",`,
			`"hub.profile.chip": (p) => (p.profile === "lean" ? "8 GB baseline" : p.profile === "standard" ? "16 GB" : "24 GB+"),`,
			`"admin.alerts.count": (p) => (p.n === 0 ? "No active alerts" : p.n === 1 ? ` + "`${p.n} active alert` : `${p.n} active alerts`),",
			`export function t<K extends MessageKey>(`,
		} {
			if !strings.Contains(tsText, want) {
				t.Errorf("messages.ts missing expected snippet %q", want)
			}
		}
		if strings.Contains(tsText, "zh-CN") {
			t.Errorf("messages.ts must never contain zh-CN")
		}
	})
}

func TestCLILintAndGenerate(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"lint", "--root", "../.."}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("cli lint exited %d: stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "i18n lint ok") {
		t.Fatalf("unexpected stdout: %s", stdout.String())
	}

	// Copy repo i18n/ to temp dir and test failing CLI when 01:00 is planted.
	tmpRoot := t.TempDir()
	tmpMsg := filepath.Join(tmpRoot, "i18n", "messages")
	if err := os.MkdirAll(tmpMsg, 0o755); err != nil {
		t.Fatal(err)
	}
	enSrc := "turn.wait.heavyWindow: \"Waiting until 01:00\"\n"
	zhSrc := "turn.wait.heavyWindow: \"等待至 01:00\"\n"
	glossSrc := "version: 1\nlocales: [en, zh-Hans]\nterms: []\n"
	if err := os.WriteFile(filepath.Join(tmpMsg, "en.yaml"), []byte(enSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpMsg, "zh-Hans.yaml"), []byte(zhSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpRoot, "i18n", "glossary.yaml"), []byte(glossSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"lint", "--root", tmpRoot}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("expected non-zero exit code for planted 01:00, got 0")
	}
	if !strings.Contains(stderr.String(), "no-hardcoded-window-time") {
		t.Fatalf("expected no-hardcoded-window-time in stderr, got: %s", stderr.String())
	}
}
