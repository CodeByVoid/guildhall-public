package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/CodeByVoid/guildhall/design/gen/tokens"
)

func main() {
	var (
		rootDir    = flag.String("root", "", "repository root directory (defaults to nearest ancestor containing design/tokens.json)")
		tokensPath = flag.String("tokens", "", "path to design/tokens.json (defaults to <root>/design/tokens.json)")
		iconsDir   = flag.String("icons", "", "path to design/icons directory (defaults to <root>/design/icons)")
		quiet      = flag.Bool("q", false, "suppress summary output")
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
		fmt.Fprintf(os.Stderr, "design-gen: resolve root: %v\n", err)
		os.Exit(1)
	}
	tPath := *tokensPath
	if tPath == "" {
		tPath = filepath.Join(absRoot, "design", "tokens.json")
	}
	iDir := *iconsDir
	if iDir == "" {
		iDir = filepath.Join(absRoot, "design", "icons")
	}

	written, err := tokens.GenerateAll(absRoot, tPath, iDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "design-gen: %v\n", err)
		os.Exit(1)
	}
	if !*quiet {
		fmt.Printf("design-gen: wrote %d files (Swift, Kotlin, XAML, Web)\n", len(written))
	}
}
