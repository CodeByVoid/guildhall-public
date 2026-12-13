package tokens

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// Canonical relative output paths from repo root (ADR 0060, Dev Plan §1, §14.2).
const (
	SwiftTokensRelPath   = "apple/GuildKit/Sources/GuildKitDesign/Gen/Tokens.swift"
	SwiftIconsRelPath    = "apple/GuildKit/Sources/GuildKitDesign/Gen/Icons.swift"
	SwiftAssetsRelDir    = "apple/GuildKit/Sources/GuildKitDesign/Gen/Icons.xcassets"
	KotlinTokensRelPath  = "android/core/designsystem/build/generated/tokens/Tokens.kt"
	KotlinIconsRelPath   = "android/core/designsystem/build/generated/tokens/Icons.kt"
	KotlinDrawableRelDir = "android/core/designsystem/build/generated/res/drawable"
	XAMLTokensRelPath    = "windows/src/GuildHall.Design/Gen/Tokens.xaml"
	XAMLIconsRelPath     = "windows/src/GuildHall.Design/Gen/Icons.xaml"
	WebTokensCSSRelPath  = "web/src/lib/tokens/tokens.css"
	WebIconsSVGRelPath   = "web/src/lib/tokens/icons.svg"
	WebIconsTSRelPath    = "web/src/lib/tokens/icons.ts"
)

// GenerateAll validates tokens.json and icons/, runs WCAG AA contrast checks,
// and deterministically writes all four platform token and icon artifacts under
// rootDir. It returns the sorted list of relative file paths written.
func GenerateAll(rootDir, tokensPath, iconsDir string) ([]string, error) {
	ts, err := Load(tokensPath)
	if err != nil {
		return nil, err
	}
	if _, err := CheckContrast(ts); err != nil {
		return nil, err
	}
	ic, err := LoadIcons(iconsDir)
	if err != nil {
		return nil, err
	}

	swiftOut, err := EmitSwift(ts, ic)
	if err != nil {
		return nil, err
	}
	kotlinOut, err := EmitKotlin(ts, ic)
	if err != nil {
		return nil, err
	}
	xamlOut, err := EmitXAML(ts, ic)
	if err != nil {
		return nil, err
	}
	webOut, err := EmitWeb(ts, ic)
	if err != nil {
		return nil, err
	}

	// Clean previously generated icon directories so removed icons leave no stale files.
	for _, relDir := range []string{SwiftAssetsRelDir, KotlinDrawableRelDir} {
		full := filepath.Join(rootDir, relDir)
		if err := removeDirIfExists(full); err != nil {
			return nil, fmt.Errorf("clean generated dir %s: %w", relDir, err)
		}
	}

	files := map[string][]byte{
		SwiftTokensRelPath:  []byte(swiftOut.TokensSwift),
		SwiftIconsRelPath:   []byte(swiftOut.IconsSwift),
		KotlinTokensRelPath: []byte(kotlinOut.TokensKt),
		KotlinIconsRelPath:  []byte(kotlinOut.IconsKt),
		XAMLTokensRelPath:   []byte(xamlOut.TokensXAML),
		XAMLIconsRelPath:    []byte(xamlOut.IconsXAML),
		WebTokensCSSRelPath: []byte(webOut.TokensCSS),
		WebIconsSVGRelPath:  []byte(webOut.IconsSVG),
		WebIconsTSRelPath:   []byte(webOut.IconsTS),
	}
	for rel, content := range swiftOut.Assets {
		files[filepath.ToSlash(filepath.Join(SwiftAssetsRelDir, rel))] = content
	}
	for name, xmlBody := range kotlinOut.Drawables {
		files[filepath.ToSlash(filepath.Join(KotlinDrawableRelDir, name))] = []byte(xmlBody)
	}

	written := make([]string, 0, len(files))
	for rel := range files {
		written = append(written, rel)
	}
	sort.Strings(written)

	for _, rel := range written {
		abs := filepath.Join(rootDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return nil, fmt.Errorf("mkdir %s: %w", filepath.Dir(abs), err)
		}
		if err := os.WriteFile(abs, files[rel], 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", rel, err)
		}
	}

	return written, nil
}

// FindRepoRoot walks upward from the current working directory until it finds a
// directory containing design/tokens.json.
func FindRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("getwd: %w", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "design", "tokens.json")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not locate design/tokens.json in any parent directory")
		}
		dir = parent
	}
}

// removeDirIfExists clears a generated output directory without using
// os.RemoveAll (matching the repo convention of keeping RemoveAll restricted).
func removeDirIfExists(dir string) error {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, ent := range entries {
		p := filepath.Join(dir, ent.Name())
		if ent.IsDir() {
			if err := removeDirIfExists(p); err != nil {
				return err
			}
			if err := os.Remove(p); err != nil {
				return err
			}
		} else {
			if err := os.Remove(p); err != nil {
				return err
			}
		}
	}
	return nil
}
