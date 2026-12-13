package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/CodeByVoid/guildhall/design/gen/tokens"
)

func main() {
	var (
		rootDir    = flag.String("root", "", "repository root directory (defaults to nearest ancestor containing design/tokens.json)")
		tokensPath = flag.String("tokens", "", "path to design/tokens.json (defaults to <root>/design/tokens.json)")
		rootsCSV   = flag.String("roots", strings.Join(DefaultClientRoots, ","), "comma-separated client directories relative to root")
	)
	flag.Parse()

	var absRoot string
	var err error
	if *rootDir == "" {
		absRoot, err = tokens.FindRepoRoot()
	} else {
		absRoot, err = filepath.Abs(*rootDir)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "tokenlint: resolve root: %v\n", err)
		os.Exit(1)
	}
	tPath := *tokensPath
	if tPath == "" {
		tPath = filepath.Join(absRoot, "design", "tokens.json")
	}

	ts, err := tokens.Load(tPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "tokenlint: %v\n", err)
		os.Exit(1)
	}

	var roots []string
	for _, part := range strings.Split(*rootsCSV, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			roots = append(roots, part)
		}
	}

	linter := NewLinter(ts)
	findings, err := linter.ScanRoots(absRoot, roots)
	if err != nil {
		fmt.Fprintf(os.Stderr, "tokenlint: %v\n", err)
		os.Exit(1)
	}
	if len(findings) > 0 {
		for _, f := range findings {
			fmt.Fprintln(os.Stderr, f.String())
		}
		fmt.Fprintf(os.Stderr, "tokenlint: found %d hardcoded design token violation(s)\n", len(findings))
		os.Exit(1)
	}
}
