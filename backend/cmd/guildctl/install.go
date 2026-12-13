package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/config"
)

// defaultHubBinaries are the hub binaries installed into $GH/bin (Master Plan 20.B, R2).
// guild-signer is intentionally excluded: R2 requires it root-owned at /opt/guildhall/bin/guild-signer.
var defaultHubBinaries = []string{"guildd", "guild-buildd", "guildctl", "guild-shim"}

const manifestFileName = ".manifest.json"

type installManifest struct {
	InstalledAt string            `json:"installed_at"`
	Version     string            `json:"version"`
	Binaries    map[string]string `json:"binaries"` // name -> sha256 hex
}

func runInstall(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("guildctl install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fromDir := fs.String("from", "", "directory containing built binaries (required)")
	rootDir := fs.String("root", "", "hub root directory ($GH; default from --config or "+config.DefaultRoot+")")
	cfgPath := fs.String("config", "", "optional guildd.yaml path to infer hub.root and config path")
	binariesFlag := fs.String("binaries", "", "comma-separated binary names (default: all present from guildd,guild-buildd,guildctl,guild-shim)")
	renderPlists := fs.Bool("render-plists", false, "also render launchd plist templates into --plists-dir")
	templatesDir := fs.String("templates", "", "directory containing ops/launchd/*.plist.tmpl")
	plistsDir := fs.String("plists-dir", "", "destination directory for rendered launchd plists (required with --render-plists)")
	newsyslogOut := fs.String("newsyslog-out", "", "optional output path for rendered newsyslog.conf")
	ver := fs.String("version", version, "version label recorded in bin/.manifest.json")

	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *fromDir == "" {
		_, _ = fmt.Fprintln(stderr, "guildctl install: --from <dir> is required")
		return exitUsage
	}

	hubRoot, resolvedCfgPath, err := resolveRootAndConfig(*rootDir, *cfgPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl install: %v\n", err)
		return exitFailure
	}

	bins, err := selectBinaries(*fromDir, *binariesFlag)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl install: %v\n", err)
		return exitFailure
	}

	manifest, prevSaved, err := installBinaries(*fromDir, hubRoot, bins, *ver)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl install: %v\n", err)
		return exitFailure
	}

	_, _ = fmt.Fprintf(stdout, "installed %d binaries into %s (version=%s, bin.prev updated=%v)\n",
		len(manifest.Binaries), filepath.Join(hubRoot, "bin"), manifest.Version, prevSaved)
	for _, name := range bins {
		_, _ = fmt.Fprintf(stdout, "  %s  sha256=%s\n", name, manifest.Binaries[name][:16])
	}

	if *renderPlists {
		if *templatesDir == "" || *plistsDir == "" {
			_, _ = fmt.Fprintln(stderr, "guildctl install: --render-plists requires both --templates and --plists-dir")
			return exitUsage
		}
		written, err := renderHubPlists(*templatesDir, *plistsDir, hubRoot, resolvedCfgPath, "")
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "guildctl install: render plists: %v\n", err)
			return exitFailure
		}
		for _, p := range written {
			_, _ = fmt.Fprintf(stdout, "  plist %s\n", p)
		}
	}

	if *newsyslogOut != "" {
		if *templatesDir == "" {
			_, _ = fmt.Fprintln(stderr, "guildctl install: --newsyslog-out requires --templates")
			return exitUsage
		}
		if err := renderNewsyslog(*templatesDir, *newsyslogOut, hubRoot); err != nil {
			_, _ = fmt.Fprintf(stderr, "guildctl install: render newsyslog: %v\n", err)
			return exitFailure
		}
		_, _ = fmt.Fprintf(stdout, "  newsyslog %s\n", *newsyslogOut)
	}

	return exitOK
}

func resolveRootAndConfig(rootFlag, cfgFlag string) (hubRoot, cfgPath string, err error) {
	cfgPath = cfgFlag
	if cfgFlag != "" {
		c, err := config.Load(cfgFlag)
		if err != nil {
			return "", "", err
		}
		hubRoot = c.Hub.Root
	}
	if rootFlag != "" {
		abs, err := filepath.Abs(rootFlag)
		if err != nil {
			return "", "", fmt.Errorf("resolve --root: %w", err)
		}
		hubRoot = abs
	}
	if hubRoot == "" {
		hubRoot = config.DefaultRoot
	}
	if cfgPath == "" {
		cfgPath = filepath.Join(hubRoot, "config", "guildd.yaml")
	}
	return hubRoot, cfgPath, nil
}

func selectBinaries(fromDir, flagCSV string) ([]string, error) {
	if flagCSV != "" {
		var out []string
		for _, raw := range strings.Split(flagCSV, ",") {
			name := strings.TrimSpace(raw)
			if name == "" {
				continue
			}
			if name == "guild-signer" {
				return nil, errors.New("guild-signer must be installed root-owned at /opt/guildhall/bin/guild-signer (R2), never into $GH/bin")
			}
			if strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
				return nil, fmt.Errorf("invalid binary name %q", name)
			}
			p := filepath.Join(fromDir, name)
			info, err := os.Stat(p)
			if err != nil {
				return nil, fmt.Errorf("binary %s not found in %s: %w", name, fromDir, err)
			}
			if info.IsDir() {
				return nil, fmt.Errorf("%s is a directory, want executable file", p)
			}
			out = append(out, name)
		}
		if len(out) == 0 {
			return nil, errors.New("no binaries specified")
		}
		return out, nil
	}

	var present []string
	hasGuildd := false
	for _, name := range defaultHubBinaries {
		p := filepath.Join(fromDir, name)
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			present = append(present, name)
			if name == "guildd" {
				hasGuildd = true
			}
		}
	}
	if !hasGuildd {
		return nil, fmt.Errorf("required binary guildd not found in %s", fromDir)
	}
	return present, nil
}

func installBinaries(fromDir, hubRoot string, names []string, ver string) (installManifest, bool, error) {
	if err := os.MkdirAll(hubRoot, 0o750); err != nil {
		return installManifest{}, false, fmt.Errorf("create hub root %s: %w", hubRoot, err)
	}

	stageDir := filepath.Join(hubRoot, "bin.new."+ulid.Make().String())
	if err := os.Mkdir(stageDir, 0o755); err != nil {
		return installManifest{}, false, fmt.Errorf("create staging dir: %w", err)
	}
	cleanupStage := func() { _ = removeFlatDir(stageDir) }

	manifest := installManifest{
		InstalledAt: time.Now().UTC().Format(time.RFC3339),
		Version:     ver,
		Binaries:    make(map[string]string, len(names)),
	}
	for _, name := range names {
		sum, err := copyExecutable(filepath.Join(fromDir, name), filepath.Join(stageDir, name))
		if err != nil {
			cleanupStage()
			return installManifest{}, false, err
		}
		manifest.Binaries[name] = sum
	}
	if err := writeManifest(filepath.Join(stageDir, manifestFileName), manifest); err != nil {
		cleanupStage()
		return installManifest{}, false, err
	}

	binDir := filepath.Join(hubRoot, "bin")
	prevDir := filepath.Join(hubRoot, "bin.prev")
	hadBin := false

	if _, err := os.Stat(binDir); err == nil {
		hadBin = true
		if _, prevErr := os.Stat(prevDir); prevErr == nil {
			if err := removeFlatDir(prevDir); err != nil {
				cleanupStage()
				return installManifest{}, false, fmt.Errorf("clear previous bin.prev: %w", err)
			}
		}
		if err := os.Rename(binDir, prevDir); err != nil {
			cleanupStage()
			return installManifest{}, false, fmt.Errorf("rotate bin to bin.prev: %w", err)
		}
	}

	if err := os.Rename(stageDir, binDir); err != nil {
		// Best-effort restore of bin/ if the final rename fails.
		if hadBin {
			_ = os.Rename(prevDir, binDir)
		}
		cleanupStage()
		return installManifest{}, false, fmt.Errorf("activate new bin: %w", err)
	}
	return manifest, hadBin, nil
}

// removeFlatDir deletes regular files and symlinks inside dir and then removes dir itself,
// without using os.RemoveAll (lint-forbidden outside internal/cleanup per Dev Plan §22.1 rule 4).
func removeFlatDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			return fmt.Errorf("refusing to remove unexpected subdirectory %s inside %s", e.Name(), dir)
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return os.Remove(dir)
}

func copyExecutable(srcPath, dstPath string) (string, error) {
	in, err := os.Open(srcPath)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", srcPath, err)
	}
	defer func() { _ = in.Close() }()

	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return "", fmt.Errorf("create %s: %w", dstPath, err)
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), in); err != nil {
		_ = out.Close()
		_ = os.Remove(dstPath)
		return "", fmt.Errorf("copy %s: %w", srcPath, err)
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(dstPath)
		return "", fmt.Errorf("sync %s: %w", dstPath, err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dstPath)
		return "", fmt.Errorf("close %s: %w", dstPath, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeManifest(path string, m installManifest) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func readManifest(dir string) (installManifest, bool) {
	data, err := os.ReadFile(filepath.Join(dir, manifestFileName))
	if err != nil {
		return installManifest{}, false
	}
	var m installManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return installManifest{}, false
	}
	return m, true
}
