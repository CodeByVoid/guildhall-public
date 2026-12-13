package main

import (
	"encoding/xml"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// CompleteReport summarizes the full WP-230 `l10n-complete` audit across the master catalog,
// glossary, all client surfaces (Apple, Android, Web, Windows), Feishu cards, and privacy notice.
type CompleteReport struct {
	RepoRoot             string               `json:"repo_root"`
	CatalogKeys          int                  `json:"catalog_keys"`
	GlossaryTerms        int                  `json:"glossary_terms"`
	RequiredV6GlossaryOK bool                 `json:"required_v6_glossary_ok"`
	Apple                AppleAuditStats      `json:"apple"`
	Android              AndroidAuditStats    `json:"android"`
	Web                  WebAuditStats        `json:"web"`
	Windows              WindowsAuditStats    `json:"windows"`
	Feishu               FeishuAuditStats     `json:"feishu"`
	PrivacyNotice        PrivacyNoticeSummary `json:"privacy_notice"`
	ErrorCount           int                  `json:"error_count"`
	Errors               []LintError          `json:"errors,omitempty"`
}

// AppleAuditStats reports Apple (macOS / iOS / tvOS / GuildKit) scan metrics.
type AppleAuditStats struct {
	FilesScanned   int `json:"files_scanned"`
	CatalogRefs    int `json:"catalog_refs"`
	SupplementKeys int `json:"supplement_keys"`
}

// AndroidAuditStats reports Android scan metrics.
type AndroidAuditStats struct {
	FilesScanned  int `json:"files_scanned"`
	L10nRRefs     int `json:"l10n_r_refs"`
	AppXMLStrings int `json:"app_xml_strings"`
	AppXMLPlurals int `json:"app_xml_plurals"`
	AppRRefs      int `json:"app_r_refs"`
}

// WebAuditStats reports H5 / Web Wall scan metrics.
type WebAuditStats struct {
	FilesScanned       int `json:"files_scanned"`
	CatalogRefs        int `json:"catalog_refs"`
	CopyModulesChecked int `json:"copy_modules_checked"`
	CopyKeysChecked    int `json:"copy_keys_checked"`
}

// WindowsAuditStats reports Windows WinUI / C# scan metrics.
type WindowsAuditStats struct {
	FilesScanned     int `json:"files_scanned"`
	CatalogRefs      int `json:"catalog_refs"`
	ReswFilesChecked int `json:"resw_files_checked"`
}

// FeishuAuditStats reports Feishu card template scan metrics.
type FeishuAuditStats struct {
	FilesScanned    int `json:"files_scanned"`
	CardKeysEN      int `json:"card_keys_en"`
	CardKeysZhHans  int `json:"card_keys_zh_hans"`
	MsgCallsChecked int `json:"msg_calls_checked"`
}

// PrivacyNoticeSummary reports version-1 bilingual privacy notice checks (WP-230 step 6).
type PrivacyNoticeSummary struct {
	Found        bool     `json:"found"`
	V1ENRunes    int      `json:"v1_en_runes"`
	V1ZHRunes    int      `json:"v1_zh_runes"`
	Placeholders []string `json:"placeholders,omitempty"`
}

var (
	// Required core v6 catalog keys that must always exist in both en.yaml and zh-Hans.yaml.
	requiredV6CatalogKeys = []string{
		// Hub profile chips (R46)
		"hub.profile.chip",
		"hub.profile.lean",
		"hub.profile.standard",
		"hub.profile.plus",
		// Hub status indicator (R48, WP-196)
		"hub.status.unreachable.chip",
		"hub.status.memory.chip",
		"hub.status.battery.chip",
		"hub.status.disk.chip",
		"hub.status.queuePaused.chip",
		"hub.status.window.chip",
		"hub.status.window.manual",
		// Turn & job wait reasons (R13, R37, WP-188, WP-196)
		"turn.wait.agentSlot",
		"turn.wait.heavyWindow",
		"turn.wait.heavyWindowManual",
		"turn.wait.memory",
		"turn.wait.sharedSlot",
		"job.wait.heavyWindow",
		"job.wait.noWindow",
		"job.wait.memoryHold",
		// Window banners & editor (V6-6, WP-188)
		"window.banner.before",
		"window.banner.during",
		"admin.window.title",
		"admin.window.active",
		"admin.window.derived",
		// Wall footer & modes (R51, WP-320)
		"wall.mode.full",
		"wall.mode.summary",
		"wall.mode.ambient",
		"wall.footer.window",
		"wall.footer.heavyWindow",
		"wall.devices.title",
		"wall.pair.onHub",
		// Null budget Unlimited (Q6, R50, WP-199)
		"budget.unlimited",
		// Privacy notice & diagnostics (R38, R39, WP-185, WP-186)
		"privacy.notice.title",
		"privacy.notice.recorded",
		"privacy.notice.never",
		"privacy.notice.ack",
		"privacy.notice.version",
		"privacy.card.title",
		"diagnostics.mine.title",
		// Emergency actions & E level (R36, WP-195)
		"admin.emergency.ack.confirm",
		"admin.emergency.assign.confirm",
		"admin.emergency.drain.confirm",
		"admin.emergency.enable.confirm",
		"admin.emergency.kill.on.confirm",
		"admin.emergency.kill.off.confirm",
		"admin.emergency.levelBadge",
		// P18 & P19 tabs, storage, cloud runner, signing, checklists, setup, Feishu
		"admin.p18.title",
		"admin.p19.title",
		"admin.alerts.title",
		"admin.storage.archive.title",
		"admin.storage.backup.title",
		"admin.cloud.title",
		"route.cloud",
		"signing.windows.unsigned",
		"signing.windows.testSigned",
		"signing.provider.label",
		"devaccounts.checkAccess",
		"devaccounts.confirm",
		"checklist.wizard.addApp",
		"setup.desktopOnly",
		"feishu.card.alert.ack",
		"feishu.card.invite.title",
		"feishu.card.onduty",
	}

	// Window/heavy-job/queue/wall-footer prose indicators for client literal clock-time lint (V6-6).
	windowSurfaceKeywords = []string{
		"heavy-job",
		"heavy job",
		"heavy build",
		"exclusive window",
		"coding turn",
		"window starts",
		"window until",
		"window at ",
		"重型任务",
		"重型构建",
		"独占窗口",
		"编码轮次",
		"窗口将于",
		"窗口至",
		"窗口持续",
	}

	// Client scanning regexes.
	reMacSupplementEntry = regexp.MustCompile(`"([a-z][a-zA-Z0-9_.-]+)"\s*:\s*\(\s*"((?:\\.|[^"\\])*)"\s*,\s*"((?:\\.|[^"\\])*)"\s*\)`)
	reAppleGuildL10nCall = regexp.MustCompile(`\bGuildL10n(?:\.shared)?\.(?:string|plural|icu)\(\s*"([^"\\]+)"`)
	reAppleMacL10nCall   = regexp.MustCompile(`\bMacL10n\.(?:string|plural|icu)\(\s*"([^"\\]+)"`)
	reSwiftFormatSpec    = regexp.MustCompile(`%\d+\$[@dfsiu]|%lld|%[@dfsiu]|\{[a-zA-Z0-9_]+\}`)

	reAndroidL10nRRef = regexp.MustCompile(`\bL10nR\.(?:string|plurals)\.([a-z0-9_]+)\b`)
	reAndroidAppRRef  = regexp.MustCompile(`(?:^|[^A-Za-z0-9_])R\.(?:string|plurals)\.([a-z0-9_]+)\b`)
	reAndroidFmtSpec  = regexp.MustCompile(`%\d+\$[sdfox]|%[sdfox]`)

	reWebTranslateCall = regexp.MustCompile(`\b(?:translate|formatMessage)\(\s*[^,\n]+,\s*['"]([a-z][a-zA-Z0-9_.-]+)['"]`)
	reWebDollarTCall   = regexp.MustCompile(`\$t\(\s*['"]([a-z][a-zA-Z0-9_.-]+)['"]`)

	reWindowsFormatCall = regexp.MustCompile(`\bL10n\.Format\(\s*[^,\n]+,\s*"([a-z][a-zA-Z0-9_.-]+)"`)

	reSimplePlaceholder = regexp.MustCompile(`\{([a-zA-Z][a-zA-Z0-9_]*)\}`)
)

var (
	skipScanDirs = map[string]bool{
		".git":         true,
		"node_modules": true,
		"dist":         true,
		"build":        true,
		".build":       true,
		"obj":          true,
		"bin":          true,
		".gradle":      true,
		"DerivedData":  true,
		"Gen":          true,
		"gen":          true,
		"Tests":        true,
		"test":         true,
		"androidTest":  true,
	}

	forbiddenZhCNDirNames = map[string]bool{
		"values-zh-rcn": true,
		"zh-cn.lproj":   true,
		"zh-cn":         true,
	}
)

// CheckCompleteness runs the complete WP-230 l10n-complete verification suite against repoRoot:
// 1. Master catalog & glossary lint (en <-> zh-Hans parity, ICU syntax, placeholders, 13 v6 glossary terms, budget null/Unlimited, no clock times)
// 2. Mandatory v6 catalog keys presence
// 3. Client key-reference and supplementary bilingual completeness (Apple, Android, Web, Windows)
// 4. Feishu card template completeness & placeholder parity (backend/internal/feishu/)
// 5. Client & Feishu literal clock-time and forbidden zh-CN locale scan (V6-6, R22)
// 6. Privacy notice v1 bilingual verification (WP-185, WP-230 step 6)
func CheckCompleteness(repoRoot string) (*CompleteReport, []LintError) {
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		e := LintError{Rule: "io", File: repoRoot, Message: fmt.Sprintf("resolve root: %v", err)}
		return &CompleteReport{RepoRoot: repoRoot, ErrorCount: 1, Errors: []LintError{e}}, []LintError{e}
	}

	report := &CompleteReport{RepoRoot: absRoot}
	var errs []LintError

	// 1. Load & lint master catalog + glossary.
	bundle, err := LoadBundle(filepath.Join(absRoot, "i18n"))
	if err != nil {
		e := LintError{Rule: "catalog-load", File: "i18n", Message: err.Error()}
		report.Errors = []LintError{e}
		report.ErrorCount = 1
		return report, report.Errors
	}
	report.CatalogKeys = len(bundle.EN.Keys)
	if bundle.Glossary != nil {
		report.GlossaryTerms = len(bundle.Glossary.Terms)
	}
	bundleErrs := LintBundle(bundle)
	errs = append(errs, bundleErrs...)

	reqGlossOK := true
	for _, e := range bundleErrs {
		if e.Rule == "glossary-required-v6" {
			reqGlossOK = false
			break
		}
	}
	report.RequiredV6GlossaryOK = reqGlossOK

	// 2. Mandatory v6 catalog keys check (including budget.unlimited presence).
	for _, key := range requiredV6CatalogKeys {
		if _, ok := bundle.EN.Entries[key]; !ok {
			errs = append(errs, LintError{
				Rule:    "required-v6-key",
				File:    "i18n/messages/en.yaml",
				Key:     key,
				Message: "required v6 catalog key is missing",
			})
		}
		if _, ok := bundle.ZhHans.Entries[key]; !ok {
			errs = append(errs, LintError{
				Rule:    "required-v6-key",
				File:    "i18n/messages/zh-Hans.yaml",
				Key:     key,
				Message: "required v6 catalog key is missing",
			})
		}
	}

	// 3. Audit each client surface if present under absRoot.
	appleStats, appleErrs := auditApple(absRoot, bundle)
	report.Apple = appleStats
	errs = append(errs, appleErrs...)

	androidStats, androidErrs := auditAndroid(absRoot, bundle)
	report.Android = androidStats
	errs = append(errs, androidErrs...)

	webStats, webErrs := auditWeb(absRoot, bundle)
	report.Web = webStats
	errs = append(errs, webErrs...)

	winStats, winErrs := auditWindows(absRoot, bundle)
	report.Windows = winStats
	errs = append(errs, winErrs...)

	// 4. Audit Feishu card templates & msg() call sites.
	feishuStats, feishuErrs := auditFeishu(absRoot)
	report.Feishu = feishuStats
	errs = append(errs, feishuErrs...)

	// 5. Client & Feishu literal clock-time & forbidden zh-CN locale scan (V6-6, R22).
	errs = append(errs, scanClientClockTimesAndLocales(absRoot)...)

	// 6. Privacy notice v1 bilingual verification (WP-230 step 6).
	privSummary, privErrs := auditPrivacyNotice(absRoot)
	report.PrivacyNotice = privSummary
	errs = append(errs, privErrs...)

	sortLintErrors(errs)
	report.Errors = errs
	report.ErrorCount = len(errs)
	return report, errs
}

func sortLintErrors(errs []LintError) {
	sort.Slice(errs, func(i, j int) bool {
		if errs[i].File != errs[j].File {
			return errs[i].File < errs[j].File
		}
		if errs[i].Line != errs[j].Line {
			return errs[i].Line < errs[j].Line
		}
		if errs[i].Key != errs[j].Key {
			return errs[i].Key < errs[j].Key
		}
		if errs[i].Rule != errs[j].Rule {
			return errs[i].Rule < errs[j].Rule
		}
		return errs[i].Message < errs[j].Message
	})
}

func auditApple(repoRoot string, b *Bundle) (AppleAuditStats, []LintError) {
	var stats AppleAuditStats
	var errs []LintError
	appleDir := filepath.Join(repoRoot, "apple")
	if !dirExists(appleDir) {
		return stats, nil
	}

	// Parse MacL10n.swift supplement if present.
	supplement := make(map[string]struct{})
	macL10nRel := "apple/GuildHallMac/Sources/GuildHallMacCore/L10n/MacL10n.swift"
	macL10nAbs := filepath.Join(repoRoot, macL10nRel)
	if raw, err := os.ReadFile(macL10nAbs); err == nil {
		src := string(raw)
		for _, m := range reMacSupplementEntry.FindAllStringSubmatchIndex(src, -1) {
			key := src[m[2]:m[3]]
			enVal := src[m[4]:m[5]]
			zhVal := src[m[6]:m[7]]
			line := 1 + strings.Count(src[:m[0]], "\n")
			supplement[key] = struct{}{}
			stats.SupplementKeys++

			if strings.TrimSpace(enVal) == "" || strings.TrimSpace(zhVal) == "" {
				errs = append(errs, LintError{
					Rule:    "empty-value",
					File:    macL10nRel,
					Key:     key,
					Line:    line,
					Message: "MacL10n supplement entry must have non-empty en and zh-Hans values",
				})
			}
			enPh := sortedMatches(reSwiftFormatSpec, enVal)
			zhPh := sortedMatches(reSwiftFormatSpec, zhVal)
			if !slices.Equal(enPh, zhPh) {
				errs = append(errs, LintError{
					Rule:    "placeholder-parity",
					File:    macL10nRel,
					Key:     key,
					Line:    line,
					Message: fmt.Sprintf("MacL10n supplement placeholders mismatch: en=%v zh-Hans=%v", enPh, zhPh),
				})
			}
			if strings.Contains(enVal, "zh-CN") || strings.Contains(zhVal, "zh-CN") {
				errs = append(errs, LintError{
					Rule:    "locale-id",
					File:    macL10nRel,
					Key:     key,
					Line:    line,
					Message: "forbidden locale id zh-CN in MacL10n supplement (R22)",
				})
			}
			if isForbiddenNullBudgetKey(key) {
				errs = append(errs, LintError{
					Rule:    "budget-null-unlimited",
					File:    macL10nRel,
					Key:     key,
					Line:    line,
					Message: fmt.Sprintf("forbidden unconditional budget warning/banner/wait/stop key %q", key),
				})
			}
		}
	}

	// Scan all non-test Swift files for direct key references.
	_ = walkNonTestFiles(repoRoot, appleDir, []string{".swift"}, func(absPath, relSlash string) error {
		stats.FilesScanned++
		raw, err := os.ReadFile(absPath)
		if err != nil {
			return err
		}
		src := stripCommentsPreserveNewlines(string(raw), false)
		for _, m := range reAppleGuildL10nCall.FindAllStringSubmatchIndex(src, -1) {
			key := src[m[2]:m[3]]
			if strings.Contains(key, `\(`) {
				continue
			}
			stats.CatalogRefs++
			if _, ok := b.EN.Entries[key]; !ok {
				line := 1 + strings.Count(src[:m[0]], "\n")
				errs = append(errs, LintError{
					Rule:    "missing-client-key",
					File:    relSlash,
					Key:     key,
					Line:    line,
					Message: "GuildL10n key does not exist in i18n/messages/{en,zh-Hans}.yaml",
				})
			}
		}
		for _, m := range reAppleMacL10nCall.FindAllStringSubmatchIndex(src, -1) {
			key := src[m[2]:m[3]]
			if strings.Contains(key, `\(`) {
				continue
			}
			stats.CatalogRefs++
			_, inCat := b.EN.Entries[key]
			_, inSupp := supplement[key]
			if !inCat && !inSupp {
				line := 1 + strings.Count(src[:m[0]], "\n")
				errs = append(errs, LintError{
					Rule:    "missing-client-key",
					File:    relSlash,
					Key:     key,
					Line:    line,
					Message: "MacL10n key does not exist in i18n/messages/{en,zh-Hans}.yaml or MacL10n supplement",
				})
			}
		}
		return nil
	})

	return stats, errs
}

type androidXMLDoc struct {
	Strings []struct {
		Name  string `xml:"name,attr"`
		Value string `xml:",chardata"`
	} `xml:"string"`
	Plurals []struct {
		Name  string `xml:"name,attr"`
		Items []struct {
			Quantity string `xml:"quantity,attr"`
			Value    string `xml:",chardata"`
		} `xml:"item"`
	} `xml:"plurals"`
}

func auditAndroid(repoRoot string, b *Bundle) (AndroidAuditStats, []LintError) {
	var stats AndroidAuditStats
	var errs []LintError
	androidDir := filepath.Join(repoRoot, "android")
	if !dirExists(androidDir) {
		return stats, nil
	}

	// Build expected Android generated L10nR resource name set from master catalog.
	l10nResSet := make(map[string]string, len(b.EN.Keys))
	for _, key := range b.EN.Keys {
		l10nResSet[androidResourceName(key)] = key
	}

	// Check Android app-local strings.xml (en vs zh-Hans) parity when present.
	appResKeys := make(map[string]struct{})
	enXMLRel := "android/app/src/main/res/values/strings.xml"
	zhXMLRel := "android/app/src/main/res/values-b+zh+Hans/strings.xml"
	enXMLAbs := filepath.Join(repoRoot, enXMLRel)
	zhXMLAbs := filepath.Join(repoRoot, zhXMLRel)
	enExists := fileExists(enXMLAbs)
	zhExists := fileExists(zhXMLAbs)

	if enExists || zhExists {
		if !enExists {
			errs = append(errs, LintError{Rule: "missing-catalog", File: enXMLRel, Message: "missing English Android strings.xml"})
		} else if !zhExists {
			errs = append(errs, LintError{Rule: "missing-catalog", File: zhXMLRel, Message: "missing zh-Hans Android strings.xml (values-b+zh+Hans/strings.xml)"})
		} else {
			enDoc, enErr := parseAndroidXML(enXMLAbs)
			zhDoc, zhErr := parseAndroidXML(zhXMLAbs)
			if enErr != nil {
				errs = append(errs, LintError{Rule: "xml-syntax", File: enXMLRel, Message: enErr.Error()})
			}
			if zhErr != nil {
				errs = append(errs, LintError{Rule: "xml-syntax", File: zhXMLRel, Message: zhErr.Error()})
			}
			if enErr == nil && zhErr == nil {
				enStrings := make(map[string]string, len(enDoc.Strings))
				zhStrings := make(map[string]string, len(zhDoc.Strings))
				for _, s := range enDoc.Strings {
					enStrings[s.Name] = s.Value
					appResKeys[s.Name] = struct{}{}
				}
				for _, s := range zhDoc.Strings {
					zhStrings[s.Name] = s.Value
				}
				stats.AppXMLStrings = len(enStrings)

				allStrKeys := unionKeys(enStrings, zhStrings)
				for _, k := range allStrKeys {
					ev, okE := enStrings[k]
					zv, okZ := zhStrings[k]
					if okE && !okZ {
						errs = append(errs, LintError{Rule: "missing-key", File: zhXMLRel, Key: k, Message: "Android string present in values/strings.xml is missing in values-b+zh+Hans/strings.xml"})
						continue
					}
					if okZ && !okE {
						errs = append(errs, LintError{Rule: "missing-key", File: enXMLRel, Key: k, Message: "Android string present in values-b+zh+Hans/strings.xml is missing in values/strings.xml"})
						continue
					}
					if strings.TrimSpace(ev) == "" {
						errs = append(errs, LintError{Rule: "empty-value", File: enXMLRel, Key: k, Message: "Android string must not be empty"})
					}
					if strings.TrimSpace(zv) == "" {
						errs = append(errs, LintError{Rule: "empty-value", File: zhXMLRel, Key: k, Message: "Android string must not be empty"})
					}
					enPh := sortedMatches(reAndroidFmtSpec, ev)
					zhPh := sortedMatches(reAndroidFmtSpec, zv)
					if !slices.Equal(enPh, zhPh) {
						errs = append(errs, LintError{
							Rule:    "placeholder-parity",
							File:    zhXMLRel,
							Key:     k,
							Message: fmt.Sprintf("Android format specifiers mismatch: en=%v zh-Hans=%v", enPh, zhPh),
						})
					}
					if isForbiddenNullBudgetKey(k) {
						errs = append(errs, LintError{
							Rule:    "budget-null-unlimited",
							File:    enXMLRel,
							Key:     k,
							Message: fmt.Sprintf("forbidden unconditional budget warning/banner/wait/stop Android key %q", k),
						})
					}
				}

				enPlurals := make(map[string]struct{}, len(enDoc.Plurals))
				zhPlurals := make(map[string]struct{}, len(zhDoc.Plurals))
				for _, p := range enDoc.Plurals {
					enPlurals[p.Name] = struct{}{}
					appResKeys[p.Name] = struct{}{}
				}
				for _, p := range zhDoc.Plurals {
					zhPlurals[p.Name] = struct{}{}
				}
				stats.AppXMLPlurals = len(enPlurals)
				for k := range enPlurals {
					if _, ok := zhPlurals[k]; !ok {
						errs = append(errs, LintError{Rule: "missing-key", File: zhXMLRel, Key: k, Message: "Android plurals resource missing in values-b+zh+Hans/strings.xml"})
					}
				}
				for k := range zhPlurals {
					if _, ok := enPlurals[k]; !ok {
						errs = append(errs, LintError{Rule: "missing-key", File: enXMLRel, Key: k, Message: "Android plurals resource missing in values/strings.xml"})
					}
				}
			}
		}
	}

	// Scan non-test Kotlin files for L10nR.* and app R.string/plurals references.
	_ = walkNonTestFiles(repoRoot, androidDir, []string{".kt"}, func(absPath, relSlash string) error {
		stats.FilesScanned++
		raw, err := os.ReadFile(absPath)
		if err != nil {
			return err
		}
		src := stripCommentsPreserveNewlines(string(raw), false)
		for _, m := range reAndroidL10nRRef.FindAllStringSubmatchIndex(src, -1) {
			name := src[m[2]:m[3]]
			stats.L10nRRefs++
			if _, ok := l10nResSet[name]; !ok {
				line := 1 + strings.Count(src[:m[0]], "\n")
				errs = append(errs, LintError{
					Rule:    "missing-client-key",
					File:    relSlash,
					Key:     name,
					Line:    line,
					Message: "Android L10nR resource name does not correspond to any key in i18n/messages/{en,zh-Hans}.yaml",
				})
			}
		}
		if len(appResKeys) > 0 && strings.HasPrefix(relSlash, "android/app/") {
			for _, m := range reAndroidAppRRef.FindAllStringSubmatchIndex(src, -1) {
				name := src[m[2]:m[3]]
				stats.AppRRefs++
				if _, ok := appResKeys[name]; !ok {
					line := 1 + strings.Count(src[:m[0]], "\n")
					errs = append(errs, LintError{
						Rule:    "missing-client-key",
						File:    relSlash,
						Key:     name,
						Line:    line,
						Message: "Android app R.string/R.plurals resource not found in android/app/src/main/res/values/strings.xml",
					})
				}
			}
		}
		return nil
	})

	return stats, errs
}

func parseAndroidXML(path string) (*androidXMLDoc, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc androidXMLDoc
	if err := xml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

func auditWeb(repoRoot string, b *Bundle) (WebAuditStats, []LintError) {
	var stats WebAuditStats
	var errs []LintError
	webSrcDir := filepath.Join(repoRoot, "web", "src")
	if !dirExists(webSrcDir) {
		return stats, nil
	}

	// Scan non-test .ts/.svelte files for direct catalog calls.
	_ = walkNonTestFiles(repoRoot, webSrcDir, []string{".ts", ".tsx", ".svelte"}, func(absPath, relSlash string) error {
		stats.FilesScanned++
		raw, err := os.ReadFile(absPath)
		if err != nil {
			return err
		}
		src := stripCommentsPreserveNewlines(string(raw), strings.HasSuffix(relSlash, ".svelte"))
		for _, re := range []*regexp.Regexp{reWebTranslateCall, reWebDollarTCall} {
			for _, m := range re.FindAllStringSubmatchIndex(src, -1) {
				key := src[m[2]:m[3]]
				stats.CatalogRefs++
				if _, ok := b.EN.Entries[key]; !ok {
					line := 1 + strings.Count(src[:m[0]], "\n")
					errs = append(errs, LintError{
						Rule:    "missing-client-key",
						File:    relSlash,
						Key:     key,
						Line:    line,
						Message: "Web l10n key does not exist in i18n/messages/{en,zh-Hans}.yaml",
					})
				}
			}
		}
		return nil
	})

	// Check bilingual supplementary copy modules (en <-> 'zh-Hans').
	copyFiles := []string{
		"web/src/lib/pages/copy.ts",
		"web/src/lib/pages/copyP2P3.ts",
		"web/src/lib/wall/copy.ts",
	}
	for _, rel := range copyFiles {
		abs := filepath.Join(repoRoot, rel)
		if !fileExists(abs) {
			continue
		}
		stats.CopyModulesChecked++
		nKeys, cErrs := auditWebCopyFile(abs, rel)
		stats.CopyKeysChecked += nKeys
		errs = append(errs, cErrs...)
	}

	return stats, errs
}

var (
	reWebCopyENBlock = regexp.MustCompile(`(?s)\ben:\s*\{(.*?)\n  \},`)
	reWebCopyZHBlock = regexp.MustCompile(`(?s)'zh-Hans':\s*\{(.*?)\n  \}`)
	reWebCopyZhCN    = regexp.MustCompile(`['"]zh-CN['"]\s*:\s*\{`)
	reWebCopyEntry   = regexp.MustCompile(`(?m)^\s+([a-zA-Z_][a-zA-Z0-9_]*)\s*:\s*(?:'((?:\\.|[^'\\])*)'|"((?:\\.|[^"\\])*)")`)
)

func auditWebCopyFile(absPath, relPath string) (int, []LintError) {
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return 0, []LintError{{Rule: "io", File: relPath, Message: err.Error()}}
	}
	src := string(raw)
	var errs []LintError

	if reWebCopyZhCN.MatchString(src) {
		errs = append(errs, LintError{
			Rule:    "locale-id",
			File:    relPath,
			Message: "forbidden locale key 'zh-CN' in web copy file; use 'zh-Hans' (R22)",
		})
	}

	enMatch := reWebCopyENBlock.FindStringSubmatch(src)
	zhMatch := reWebCopyZHBlock.FindStringSubmatch(src)
	if enMatch == nil || zhMatch == nil {
		return 0, errs
	}

	parseBlock := func(block string) map[string]string {
		out := make(map[string]string)
		for _, m := range reWebCopyEntry.FindAllStringSubmatch(block, -1) {
			val := m[2]
			if val == "" {
				val = m[3]
			}
			out[m[1]] = val
		}
		return out
	}

	enMap := parseBlock(enMatch[1])
	zhMap := parseBlock(zhMatch[1])
	allKeys := unionKeys(enMap, zhMap)

	for _, k := range allKeys {
		ev, okE := enMap[k]
		zv, okZ := zhMap[k]
		if okE && !okZ {
			errs = append(errs, LintError{Rule: "missing-key", File: relPath, Key: k, Message: "web copy key present in en is missing in zh-Hans"})
			continue
		}
		if okZ && !okE {
			errs = append(errs, LintError{Rule: "missing-key", File: relPath, Key: k, Message: "web copy key present in zh-Hans is missing in en"})
			continue
		}
		if strings.TrimSpace(ev) == "" || strings.TrimSpace(zv) == "" {
			errs = append(errs, LintError{Rule: "empty-value", File: relPath, Key: k, Message: "web copy value must not be empty"})
		}
		enPh := sortedSimplePlaceholders(ev)
		zhPh := sortedSimplePlaceholders(zv)
		if !slices.Equal(enPh, zhPh) {
			errs = append(errs, LintError{
				Rule:    "placeholder-parity",
				File:    relPath,
				Key:     k,
				Message: fmt.Sprintf("web copy placeholders mismatch: en=%v zh-Hans=%v", enPh, zhPh),
			})
		}
		if isForbiddenNullBudgetKey(k) {
			errs = append(errs, LintError{
				Rule:    "budget-null-unlimited",
				File:    relPath,
				Key:     k,
				Message: fmt.Sprintf("forbidden unconditional budget warning/banner/wait/stop web copy key %q", k),
			})
		}
	}
	return len(allKeys), errs
}

type reswXMLDoc struct {
	Data []struct {
		Name  string `xml:"name,attr"`
		Value string `xml:"value"`
	} `xml:"data"`
}

func auditWindows(repoRoot string, b *Bundle) (WindowsAuditStats, []LintError) {
	var stats WindowsAuditStats
	var errs []LintError
	winDir := filepath.Join(repoRoot, "windows")
	if !dirExists(winDir) {
		return stats, nil
	}

	// Scan non-test C# files for L10n.Format(..., "key") calls.
	_ = walkNonTestFiles(repoRoot, winDir, []string{".cs"}, func(absPath, relSlash string) error {
		stats.FilesScanned++
		raw, err := os.ReadFile(absPath)
		if err != nil {
			return err
		}
		src := stripCommentsPreserveNewlines(string(raw), false)
		for _, m := range reWindowsFormatCall.FindAllStringSubmatchIndex(src, -1) {
			key := src[m[2]:m[3]]
			stats.CatalogRefs++
			if _, ok := b.EN.Entries[key]; !ok {
				line := 1 + strings.Count(src[:m[0]], "\n")
				errs = append(errs, LintError{
					Rule:    "missing-client-key",
					File:    relSlash,
					Key:     key,
					Line:    line,
					Message: "Windows L10n.Format key does not exist in i18n/messages/{en,zh-Hans}.yaml",
				})
			}
		}
		return nil
	})

	// Check any hand-authored Strings/en/Resources.resw <-> Strings/zh-Hans/Resources.resw pairs outside Gen/.
	_ = walkNonTestFiles(repoRoot, winDir, []string{".resw"}, func(absPath, relSlash string) error {
		if !strings.Contains(relSlash, "/en/") {
			return nil
		}
		stats.ReswFilesChecked++
		zhRel := strings.Replace(relSlash, "/en/", "/zh-Hans/", 1)
		zhAbs := filepath.Join(repoRoot, filepath.FromSlash(zhRel))
		if !fileExists(zhAbs) {
			errs = append(errs, LintError{
				Rule:    "missing-catalog",
				File:    zhRel,
				Message: fmt.Sprintf("missing zh-Hans counterpart for %s", relSlash),
			})
			return nil
		}
		stats.ReswFilesChecked++
		enDoc, err := parseReswXML(absPath)
		if err != nil {
			errs = append(errs, LintError{Rule: "xml-syntax", File: relSlash, Message: err.Error()})
			return nil
		}
		zhDoc, err := parseReswXML(zhAbs)
		if err != nil {
			errs = append(errs, LintError{Rule: "xml-syntax", File: zhRel, Message: err.Error()})
			return nil
		}
		enMap := make(map[string]string, len(enDoc.Data))
		zhMap := make(map[string]string, len(zhDoc.Data))
		for _, d := range enDoc.Data {
			enMap[d.Name] = d.Value
		}
		for _, d := range zhDoc.Data {
			zhMap[d.Name] = d.Value
		}
		for _, k := range unionKeys(enMap, zhMap) {
			ev, okE := enMap[k]
			zv, okZ := zhMap[k]
			if okE && !okZ {
				errs = append(errs, LintError{Rule: "missing-key", File: zhRel, Key: k, Message: "Windows .resw key missing in zh-Hans"})
				continue
			}
			if okZ && !okE {
				errs = append(errs, LintError{Rule: "missing-key", File: relSlash, Key: k, Message: "Windows .resw key missing in en"})
				continue
			}
			if strings.TrimSpace(ev) == "" || strings.TrimSpace(zv) == "" {
				errs = append(errs, LintError{Rule: "empty-value", File: zhRel, Key: k, Message: "Windows .resw value must not be empty"})
			}
			enPh := sortedSimplePlaceholders(ev)
			zhPh := sortedSimplePlaceholders(zv)
			if !slices.Equal(enPh, zhPh) {
				errs = append(errs, LintError{
					Rule:    "placeholder-parity",
					File:    zhRel,
					Key:     k,
					Message: fmt.Sprintf("Windows .resw placeholders mismatch: en=%v zh-Hans=%v", enPh, zhPh),
				})
			}
		}
		return nil
	})

	return stats, errs
}

func parseReswXML(path string) (*reswXMLDoc, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc reswXMLDoc
	if err := xml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

type goStringEntry struct {
	Value string
	Line  int
}

func auditFeishu(repoRoot string) (FeishuAuditStats, []LintError) {
	var stats FeishuAuditStats
	var errs []LintError
	feishuDir := filepath.Join(repoRoot, "backend", "internal", "feishu")
	if !dirExists(feishuDir) {
		return stats, nil
	}

	i18nRel := "backend/internal/feishu/i18n.go"
	i18nAbs := filepath.Join(repoRoot, i18nRel)
	if !fileExists(i18nAbs) {
		return stats, nil
	}

	fset := token.NewFileSet()
	fileAST, err := parser.ParseFile(fset, i18nAbs, nil, 0)
	if err != nil {
		return stats, []LintError{{Rule: "go-parse", File: i18nRel, Message: err.Error()}}
	}

	enMap := make(map[string]goStringEntry)
	zhMap := make(map[string]goStringEntry)

	for _, decl := range fileAST.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if i >= len(vs.Values) {
					continue
				}
				cl, ok := vs.Values[i].(*ast.CompositeLit)
				if !ok {
					continue
				}
				var target map[string]goStringEntry
				switch name.Name {
				case "cardStringsEN":
					target = enMap
				case "cardStringsZhHans":
					target = zhMap
				default:
					continue
				}
				for _, elt := range cl.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					kLit, okK := kv.Key.(*ast.BasicLit)
					vLit, okV := kv.Value.(*ast.BasicLit)
					if !okK || !okV || kLit.Kind != token.STRING || vLit.Kind != token.STRING {
						continue
					}
					kStr, errK := strconv.Unquote(kLit.Value)
					vStr, errV := strconv.Unquote(vLit.Value)
					if errK != nil || errV != nil {
						continue
					}
					target[kStr] = goStringEntry{
						Value: vStr,
						Line:  fset.Position(kv.Pos()).Line,
					}
				}
			}
		}
	}

	stats.CardKeysEN = len(enMap)
	stats.CardKeysZhHans = len(zhMap)

	allKeys := make([]string, 0, len(enMap)+len(zhMap))
	seen := make(map[string]struct{}, len(enMap)+len(zhMap))
	for k := range enMap {
		seen[k] = struct{}{}
		allKeys = append(allKeys, k)
	}
	for k := range zhMap {
		if _, ok := seen[k]; !ok {
			allKeys = append(allKeys, k)
		}
	}
	sort.Strings(allKeys)

	for _, k := range allKeys {
		ev, okE := enMap[k]
		zv, okZ := zhMap[k]
		if okE && !okZ {
			errs = append(errs, LintError{
				Rule:    "missing-key",
				File:    i18nRel,
				Key:     k,
				Line:    ev.Line,
				Message: "Feishu card template key present in cardStringsEN is missing in cardStringsZhHans",
			})
			continue
		}
		if okZ && !okE {
			errs = append(errs, LintError{
				Rule:    "missing-key",
				File:    i18nRel,
				Key:     k,
				Line:    zv.Line,
				Message: "Feishu card template key present in cardStringsZhHans is missing in cardStringsEN",
			})
			continue
		}
		if strings.TrimSpace(ev.Value) == "" {
			errs = append(errs, LintError{Rule: "empty-value", File: i18nRel, Key: k, Line: ev.Line, Message: "Feishu EN card template must not be empty"})
		}
		if strings.TrimSpace(zv.Value) == "" {
			errs = append(errs, LintError{Rule: "empty-value", File: i18nRel, Key: k, Line: zv.Line, Message: "Feishu zh-Hans card template must not be empty"})
		}
		enPh := sortedSimplePlaceholders(ev.Value)
		zhPh := sortedSimplePlaceholders(zv.Value)
		if !slices.Equal(enPh, zhPh) {
			errs = append(errs, LintError{
				Rule:    "placeholder-parity",
				File:    i18nRel,
				Key:     k,
				Line:    zv.Line,
				Message: fmt.Sprintf("Feishu card template placeholders mismatch: en=%v zh-Hans=%v", enPh, zhPh),
			})
		}
		if strings.Contains(ev.Value, "zh-CN") || strings.Contains(zv.Value, "zh-CN") {
			errs = append(errs, LintError{Rule: "locale-id", File: i18nRel, Key: k, Line: zv.Line, Message: "Feishu card template references forbidden zh-CN (R22)"})
		}
		// Check window/wait/route templates for any clock time, and all templates for 01:00 / 05:00.
		if isFeishuWindowKey(k) {
			if m := clockTimeRE.FindString(ev.Value); m != "" {
				errs = append(errs, LintError{
					Rule:    "no-hardcoded-window-time",
					File:    i18nRel,
					Key:     k,
					Line:    ev.Line,
					Message: fmt.Sprintf("Feishu window/wait card template contains hardcoded clock time %q; use {start}, {end}, or {countdown}", m),
				})
			}
			if m := clockTimeRE.FindString(zv.Value); m != "" {
				errs = append(errs, LintError{
					Rule:    "no-hardcoded-window-time",
					File:    i18nRel,
					Key:     k,
					Line:    zv.Line,
					Message: fmt.Sprintf("Feishu window/wait card template contains hardcoded clock time %q; use {start}, {end}, or {countdown}", m),
				})
			}
		} else {
			if m := defaultWindowLiteralRE.FindString(ev.Value); m != "" {
				errs = append(errs, LintError{Rule: "no-hardcoded-window-time", File: i18nRel, Key: k, Line: ev.Line, Message: fmt.Sprintf("Feishu card template contains forbidden default window time %q", m)})
			}
			if m := defaultWindowLiteralRE.FindString(zv.Value); m != "" {
				errs = append(errs, LintError{Rule: "no-hardcoded-window-time", File: i18nRel, Key: k, Line: zv.Line, Message: fmt.Sprintf("Feishu card template contains forbidden default window time %q", m)})
			}
		}
	}

	// Scan all non-test Go files in backend/internal/feishu/ for msg(locale, "key", ...) calls.
	_ = walkNonTestFiles(repoRoot, feishuDir, []string{".go"}, func(absPath, relSlash string) error {
		stats.FilesScanned++
		fs2 := token.NewFileSet()
		f, err := parser.ParseFile(fs2, absPath, nil, 0)
		if err != nil {
			errs = append(errs, LintError{Rule: "go-parse", File: relSlash, Message: err.Error()})
			return nil
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) < 2 {
				return true
			}
			ident, ok := call.Fun.(*ast.Ident)
			if !ok || ident.Name != "msg" {
				return true
			}
			lit, ok := call.Args[1].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			key, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			stats.MsgCallsChecked++
			if _, ok := enMap[key]; !ok {
				errs = append(errs, LintError{
					Rule:    "missing-feishu-key",
					File:    relSlash,
					Key:     key,
					Line:    fs2.Position(lit.Pos()).Line,
					Message: "Feishu msg() references key missing from cardStringsEN / cardStringsZhHans",
				})
			}
			return true
		})
		return nil
	})

	return stats, errs
}

func isFeishuWindowKey(key string) bool {
	return strings.HasPrefix(key, "thread.wait.") ||
		strings.HasPrefix(key, "build.route.window") ||
		hasNoClockTimePrefix(key)
}

func auditPrivacyNotice(repoRoot string) (PrivacyNoticeSummary, []LintError) {
	var summary PrivacyNoticeSummary
	var errs []LintError

	rel := "backend/internal/privacy/types.go"
	abs := filepath.Join(repoRoot, rel)
	if !fileExists(abs) {
		return summary, nil
	}

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, abs, nil, 0)
	if err != nil {
		return summary, []LintError{{Rule: "go-parse", File: rel, Message: err.Error()}}
	}

	var enVal, zhVal string
	var enLine, zhLine int
	minRunes := 200

	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok {
					continue
				}
				switch name.Name {
				case "DefaultNoticeV1TextEN":
					if s, err := strconv.Unquote(lit.Value); err == nil {
						enVal = s
						enLine = fset.Position(lit.Pos()).Line
					}
				case "DefaultNoticeV1TextZH":
					if s, err := strconv.Unquote(lit.Value); err == nil {
						zhVal = s
						zhLine = fset.Position(lit.Pos()).Line
					}
				case "MinNoticeTextRunes":
					if n, err := strconv.Atoi(strings.ReplaceAll(lit.Value, "_", "")); err == nil && n > 0 {
						minRunes = n
					}
				}
			}
		}
	}

	if enVal == "" && zhVal == "" {
		return summary, nil
	}
	summary.Found = true
	summary.V1ENRunes = utf8.RuneCountInString(enVal)
	summary.V1ZHRunes = utf8.RuneCountInString(zhVal)

	if summary.V1ENRunes < minRunes {
		errs = append(errs, LintError{
			Rule:    "privacy-notice-bilingual",
			File:    rel,
			Key:     "DefaultNoticeV1TextEN",
			Line:    enLine,
			Message: fmt.Sprintf("DefaultNoticeV1TextEN has %d runes (< %d minimum)", summary.V1ENRunes, minRunes),
		})
	}
	if summary.V1ZHRunes < minRunes {
		errs = append(errs, LintError{
			Rule:    "privacy-notice-bilingual",
			File:    rel,
			Key:     "DefaultNoticeV1TextZH",
			Line:    zhLine,
			Message: fmt.Sprintf("DefaultNoticeV1TextZH has %d runes (< %d minimum)", summary.V1ZHRunes, minRunes),
		})
	}

	enPh := sortedSimplePlaceholders(enVal)
	zhPh := sortedSimplePlaceholders(zhVal)
	summary.Placeholders = enPh
	if !slices.Equal(enPh, zhPh) {
		errs = append(errs, LintError{
			Rule:    "privacy-notice-bilingual",
			File:    rel,
			Key:     "DefaultNoticeV1TextZH",
			Line:    zhLine,
			Message: fmt.Sprintf("privacy notice v1 placeholder mismatch: en=%v zh-Hans=%v", enPh, zhPh),
		})
	}
	if !slices.Contains(enPh, "days") {
		errs = append(errs, LintError{
			Rule:    "privacy-notice-bilingual",
			File:    rel,
			Key:     "DefaultNoticeV1TextEN",
			Line:    enLine,
			Message: "privacy notice v1 must include {days} placeholder for live prompt retention",
		})
	}
	if strings.Contains(enVal, "zh-CN") || strings.Contains(zhVal, "zh-CN") {
		errs = append(errs, LintError{Rule: "locale-id", File: rel, Key: "DefaultNoticeV1TextZH", Line: zhLine, Message: "privacy notice references forbidden zh-CN (R22)"})
	}
	if defaultWindowLiteralRE.MatchString(enVal) || defaultWindowLiteralRE.MatchString(zhVal) {
		errs = append(errs, LintError{Rule: "no-hardcoded-window-time", File: rel, Key: "DefaultNoticeV1", Line: enLine, Message: "privacy notice must not contain hardcoded window times 01:00 or 05:00"})
	}

	return summary, errs
}

// scanClientClockTimesAndLocales enforces WP-230 step 3 (V6-6) and R22 across all client
// and Feishu non-test source files.
func scanClientClockTimesAndLocales(repoRoot string) []LintError {
	var errs []LintError
	roots := []string{
		"apple",
		"android",
		"web/src",
		"windows",
		"backend/internal/feishu",
	}
	codeExts := map[string]bool{
		".swift":  true,
		".kt":     true,
		".ts":     true,
		".tsx":    true,
		".svelte": true,
		".cs":     true,
		".go":     true,
	}
	xmlExts := map[string]bool{
		".xml":  true,
		".resw": true,
	}

	for _, r := range roots {
		absDir := filepath.Join(repoRoot, filepath.FromSlash(r))
		if !dirExists(absDir) {
			continue
		}
		_ = filepath.WalkDir(absDir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, err := filepath.Rel(repoRoot, path)
			if err != nil {
				return err
			}
			relSlash := filepath.ToSlash(rel)
			if d.IsDir() {
				lowerName := strings.ToLower(d.Name())
				if forbiddenZhCNDirNames[lowerName] {
					errs = append(errs, LintError{
						Rule:    "locale-id",
						File:    relSlash,
						Message: fmt.Sprintf("forbidden zh-CN locale directory %q; use zh-Hans / values-b+zh+Hans (R22)", d.Name()),
					})
					return filepath.SkipDir
				}
				if skipScanDirs[d.Name()] {
					return filepath.SkipDir
				}
				return nil
			}

			if isTestSourceFile(d.Name()) {
				return nil
			}
			lowerFile := strings.ToLower(d.Name())
			if strings.Contains(lowerFile, "zh-cn") || strings.Contains(lowerFile, "zh_cn") {
				errs = append(errs, LintError{
					Rule:    "locale-id",
					File:    relSlash,
					Message: "forbidden zh-CN localization file; use zh-Hans (R22)",
				})
				return nil
			}

			ext := strings.ToLower(filepath.Ext(d.Name()))
			if !codeExts[ext] && !xmlExts[ext] {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			content := string(raw)
			// Skip generated files.
			if isGeneratedHeader(content) {
				return nil
			}

			if xmlExts[ext] {
				errs = append(errs, scanXMLClockTimes(relSlash, content)...)
				return nil
			}
			lits := extractCodeStringLiterals(content, ext)
			for _, lit := range lits {
				if m := defaultWindowLiteralRE.FindString(lit.Value); m != "" {
					errs = append(errs, LintError{
						Rule:    "client-hardcoded-window-time",
						File:    relSlash,
						Line:    lit.Line,
						Message: fmt.Sprintf("non-test client/card string literal contains hardcoded default window time %q; use {start}, {end}, or {countdown} (V6-6, R37)", m),
					})
					continue
				}
				if isWindowSurfaceString(lit.Value) {
					if m := clockTimeRE.FindString(lit.Value); m != "" {
						errs = append(errs, LintError{
							Rule:    "client-hardcoded-window-time",
							File:    relSlash,
							Line:    lit.Line,
							Message: fmt.Sprintf("window/heavy-job/wall-footer string literal contains hardcoded clock time %q; use {start}, {end}, or {countdown} (V6-6, R37)", m),
						})
					}
				}
			}
			return nil
		})
	}
	return errs
}

func scanXMLClockTimes(relSlash, content string) []LintError {
	var errs []LintError
	dec := xml.NewDecoder(strings.NewReader(content))
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		cd, ok := tok.(xml.CharData)
		if !ok {
			continue
		}
		text := strings.TrimSpace(string(cd))
		if text == "" {
			continue
		}
		if m := defaultWindowLiteralRE.FindString(text); m != "" {
			errs = append(errs, LintError{
				Rule:    "client-hardcoded-window-time",
				File:    relSlash,
				Message: fmt.Sprintf("XML resource text contains hardcoded default window time %q; use placeholders (V6-6, R37)", m),
			})
			continue
		}
		if isWindowSurfaceString(text) {
			if m := clockTimeRE.FindString(text); m != "" {
				errs = append(errs, LintError{
					Rule:    "client-hardcoded-window-time",
					File:    relSlash,
					Message: fmt.Sprintf("window/heavy-job XML resource contains hardcoded clock time %q; use placeholders (V6-6, R37)", m),
				})
			}
		}
	}
	return errs
}

func isWindowSurfaceString(s string) bool {
	lower := strings.ToLower(s)
	for _, kw := range windowSurfaceKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

type stringLiteral struct {
	Line  int
	Value string
}

// extractCodeStringLiterals walks source code, skipping line/block/HTML comments, and returns
// every string literal with its starting 1-based line number.
func extractCodeStringLiterals(src, ext string) []stringLiteral {
	allowSingleQuote := ext == ".ts" || ext == ".tsx" || ext == ".svelte"
	allowBacktick := ext == ".ts" || ext == ".tsx" || ext == ".svelte" || ext == ".go"
	allowHTMLComment := ext == ".svelte"

	var out []stringLiteral
	n := len(src)
	line := 1
	for i := 0; i < n; {
		c := src[i]
		if c == '\n' {
			line++
			i++
			continue
		}
		// Line comment //
		if c == '/' && i+1 < n && src[i+1] == '/' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment /* ... */
		if c == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					line++
				}
				i++
			}
			if i+1 < n {
				i += 2
			}
			continue
		}
		// HTML comment <!-- ... --> in Svelte
		if allowHTMLComment && c == '<' && i+3 < n && src[i:i+4] == "<!--" {
			i += 4
			for i+2 < n && src[i:i+3] != "-->" {
				if src[i] == '\n' {
					line++
				}
				i++
			}
			if i+2 < n {
				i += 3
			}
			continue
		}

		if c == '"' || (allowSingleQuote && c == '\'') || (allowBacktick && c == '`') {
			quote := c
			startLine := line
			i++
			var sb strings.Builder
			for i < n {
				ch := src[i]
				if ch == '\n' {
					line++
					if quote != '`' {
						// Unterminated single-line string literal (e.g. apostrophe in Svelte HTML text).
						i++
						break
					}
				}
				if ch == '\\' && quote != '`' && i+1 < n {
					sb.WriteByte(ch)
					sb.WriteByte(src[i+1])
					if src[i+1] == '\n' {
						line++
					}
					i += 2
					continue
				}
				if ch == quote {
					i++
					out = append(out, stringLiteral{Line: startLine, Value: sb.String()})
					break
				}
				sb.WriteByte(ch)
				i++
			}
			continue
		}
		i++
	}
	return out
}

// stripCommentsPreserveNewlines replaces // and /* ... */ (and <!-- ... --> for Svelte)
// comments with spaces while preserving newlines so line offsets remain accurate.
func stripCommentsPreserveNewlines(src string, htmlComments bool) string {
	n := len(src)
	out := make([]byte, 0, n)
	for i := 0; i < n; {
		c := src[i]
		// Preserve string literals intact so "https://..." isn't mistaken for a comment.
		if c == '"' || c == '\'' || c == '`' {
			quote := c
			out = append(out, c)
			i++
			for i < n {
				ch := src[i]
				out = append(out, ch)
				if ch == '\\' && quote != '`' && i+1 < n {
					i++
					out = append(out, src[i])
					i++
					continue
				}
				i++
				if ch == quote || (ch == '\n' && quote != '`') {
					break
				}
			}
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '/' {
			for i < n && src[i] != '\n' {
				out = append(out, ' ')
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '*' {
			out = append(out, ' ', ' ')
			i += 2
			for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					out = append(out, '\n')
				} else {
					out = append(out, ' ')
				}
				i++
			}
			if i+1 < n {
				out = append(out, ' ', ' ')
				i += 2
			}
			continue
		}
		if htmlComments && c == '<' && i+3 < n && src[i:i+4] == "<!--" {
			out = append(out, ' ', ' ', ' ', ' ')
			i += 4
			for i+2 < n && src[i:i+3] != "-->" {
				if src[i] == '\n' {
					out = append(out, '\n')
				} else {
					out = append(out, ' ')
				}
				i++
			}
			if i+2 < n {
				out = append(out, ' ', ' ', ' ')
				i += 3
			}
			continue
		}
		out = append(out, c)
		i++
	}
	return string(out)
}

func walkNonTestFiles(repoRoot, absDir string, exts []string, fn func(absPath, relSlash string) error) error {
	extSet := make(map[string]bool, len(exts))
	for _, e := range exts {
		extSet[strings.ToLower(e)] = true
	}
	return filepath.WalkDir(absDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if skipScanDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if isTestSourceFile(d.Name()) {
			return nil
		}
		if !extSet[strings.ToLower(filepath.Ext(d.Name()))] {
			return nil
		}
		rel, err := filepath.Rel(repoRoot, path)
		if err != nil {
			return err
		}
		return fn(path, filepath.ToSlash(rel))
	})
}

func isTestSourceFile(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, "_test.go") ||
		strings.HasSuffix(lower, ".test.ts") ||
		strings.HasSuffix(lower, ".test.tsx") ||
		strings.HasSuffix(lower, ".spec.ts") ||
		strings.HasSuffix(lower, ".spec.mjs") ||
		strings.HasSuffix(lower, "tests.swift") ||
		strings.HasSuffix(lower, "test.kt") ||
		strings.HasSuffix(lower, "tests.cs")
}

func isGeneratedHeader(content string) bool {
	lines := strings.SplitN(content, "\n", 4)
	for i := 0; i < len(lines) && i < 3; i++ {
		if (strings.Contains(lines[i], "Code generated") && strings.Contains(lines[i], "DO NOT EDIT")) ||
			strings.Contains(lines[i], "<auto-generated") {
			return true
		}
	}
	return false
}

func isForbiddenNullBudgetKey(key string) bool {
	lower := strings.ToLower(key)
	for _, p := range forbiddenNullBudgetKeyPrefixes {
		if lower == p || strings.HasPrefix(lower, p+".") || strings.HasPrefix(lower, p+"_") {
			return true
		}
		// Match camelCase web copy keys (budgetWarn*, budgetBanner*, budgetWait*, budgetStop*).
		camel := strings.ReplaceAll(p, ".", "")
		if strings.HasPrefix(lower, camel) {
			return true
		}
	}
	return false
}

func sortedMatches(re *regexp.Regexp, s string) []string {
	m := re.FindAllString(s, -1)
	sort.Strings(m)
	return m
}

func sortedSimplePlaceholders(s string) []string {
	matches := reSimplePlaceholder.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(matches))
	for _, m := range matches {
		set[m[1]] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func unionKeys(a, b map[string]string) []string {
	set := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		set[k] = struct{}{}
	}
	for k := range b {
		set[k] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
