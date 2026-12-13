package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

func runCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: i18n-gen <lint|generate|complete> [--root <repo-root>] [--json]")
		return 2
	}

	cmd := args[0]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", "../..", "repository root containing i18n/")
	asJSON := fs.Bool("json", false, "emit JSON report (complete subcommand)")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}

	absRoot, err := filepath.Abs(*root)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "resolve root %q: %v\n", *root, err)
		return 1
	}

	if cmd == "complete" {
		report, errs := CheckCompleteness(absRoot)
		if *asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(report)
		} else if len(errs) > 0 {
			for _, e := range errs {
				_, _ = fmt.Fprintln(stderr, e.Error())
			}
			_, _ = fmt.Fprintf(stderr, "l10n-complete failed with %d error(s)\n", len(errs))
		} else {
			_, _ = fmt.Fprintf(
				stdout,
				"l10n-complete ok: catalog=%d keys (en, zh-Hans), glossary=%d terms (13/13 v6 required), apple=%d refs/%d supp, android=%d L10nR/%d XML, web=%d refs/%d copy keys, windows=%d refs, feishu=%d cards/%d msg calls, privacy v1=%d/%d runes\n",
				report.CatalogKeys,
				report.GlossaryTerms,
				report.Apple.CatalogRefs,
				report.Apple.SupplementKeys,
				report.Android.L10nRRefs,
				report.Android.AppXMLStrings,
				report.Web.CatalogRefs,
				report.Web.CopyKeysChecked,
				report.Windows.CatalogRefs,
				report.Feishu.CardKeysEN,
				report.Feishu.MsgCallsChecked,
				report.PrivacyNotice.V1ENRunes,
				report.PrivacyNotice.V1ZHRunes,
			)
		}
		if len(errs) > 0 {
			return 1
		}
		return 0
	}

	i18nDir := filepath.Join(absRoot, "i18n")
	bundle, err := LoadBundle(i18nDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "load i18n bundle: %v\n", err)
		return 1
	}

	switch cmd {
	case "lint":
		errs := LintBundle(bundle)
		if len(errs) > 0 {
			for _, e := range errs {
				_, _ = fmt.Fprintln(stderr, e.Error())
			}
			_, _ = fmt.Fprintf(stderr, "i18n lint failed with %d error(s)\n", len(errs))
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "i18n lint ok: %d keys (en, zh-Hans), %d glossary terms\n", len(bundle.EN.Keys), len(bundle.Glossary.Terms))
		return 0

	case "generate", "gen":
		errs := LintBundle(bundle)
		if len(errs) > 0 {
			for _, e := range errs {
				_, _ = fmt.Fprintln(stderr, e.Error())
			}
			_, _ = fmt.Fprintf(stderr, "i18n generate aborted: %d lint error(s)\n", len(errs))
			return 1
		}
		written, err := GenerateAll(absRoot, bundle)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "i18n generate failed: %v\n", err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "i18n generate ok: %d keys -> %d files\n", len(bundle.EN.Keys), len(written))
		return 0

	default:
		_, _ = fmt.Fprintf(stderr, "unknown subcommand %q (expected lint, generate, or complete)\n", cmd)
		return 2
	}
}

// GenerateAll emits all four platform localization artifacts deterministically.
func GenerateAll(root string, b *Bundle) ([]string, error) {
	var written []string

	applePath, err := GenerateApple(root, b)
	if err != nil {
		return nil, err
	}
	written = append(written, applePath)

	androidPaths, err := GenerateAndroid(root, b)
	if err != nil {
		return nil, err
	}
	written = append(written, androidPaths...)

	winPaths, err := GenerateWindows(root, b)
	if err != nil {
		return nil, err
	}
	written = append(written, winPaths...)

	webPath, err := GenerateWeb(root, b)
	if err != nil {
		return nil, err
	}
	written = append(written, webPath)

	return written, nil
}
