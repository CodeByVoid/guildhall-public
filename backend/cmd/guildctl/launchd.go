package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"text/template"

	"github.com/CodeByVoid/guildhall/backend/internal/config"
)

const (
	guilddPlistTmpl    = "com.guildhall.guildd.plist.tmpl"
	builddPlistTmpl    = "com.guildhall.buildd.plist.tmpl"
	newsyslogTmpl      = "guildhall.newsyslog.conf.tmpl"
	defaultLaunchdPath = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
)

// plistParams populates ops/launchd/com.guildhall.*.plist.tmpl.
type plistParams struct {
	Label            string
	Binary           string
	ConfigPath       string
	SocketPath       string
	HubRoot          string
	LogDir           string
	StdOutPath       string
	StdErrPath       string
	HomeDir          string
	Path             string
	GoMemLimit       string
	ThrottleInterval int
	ExitTimeOut      int
	NumberOfFiles    int
}

func defaultGuilddPlistParams(hubRoot, cfgPath, goMemLimit string) plistParams {
	if hubRoot == "" {
		hubRoot = config.DefaultRoot
	}
	if cfgPath == "" {
		cfgPath = filepath.Join(hubRoot, "config", "guildd.yaml")
	}
	home := filepath.Dir(hubRoot)
	logDir := filepath.Join(hubRoot, "logs")
	return plistParams{
		Label:            "com.guildhall.guildd",
		Binary:           filepath.Join(hubRoot, "bin", "guildd"),
		ConfigPath:       cfgPath,
		HubRoot:          hubRoot,
		LogDir:           logDir,
		StdOutPath:       filepath.Join(logDir, "guildd.stdout.log"),
		StdErrPath:       filepath.Join(logDir, "guildd.stderr.log"),
		HomeDir:          home,
		Path:             defaultLaunchdPath,
		GoMemLimit:       goMemLimit,
		ThrottleInterval: 10,
		ExitTimeOut:      30,
		NumberOfFiles:    8192,
	}
}

func defaultBuilddPlistParams(hubRoot string) plistParams {
	if hubRoot == "" {
		hubRoot = config.DefaultRoot
	}
	home := filepath.Dir(hubRoot)
	logDir := filepath.Join(hubRoot, "logs")
	return plistParams{
		Label:            "com.guildhall.buildd",
		Binary:           filepath.Join(hubRoot, "bin", "guild-buildd"),
		SocketPath:       filepath.Join(hubRoot, "run", "buildd.sock"),
		HubRoot:          hubRoot,
		LogDir:           logDir,
		StdOutPath:       filepath.Join(logDir, "buildd.stdout.log"),
		StdErrPath:       filepath.Join(logDir, "buildd.stderr.log"),
		HomeDir:          home,
		Path:             defaultLaunchdPath,
		ThrottleInterval: 10,
		ExitTimeOut:      30,
		NumberOfFiles:    8192,
	}
}

func renderTemplate(name string, tmplBytes []byte, data any) ([]byte, error) {
	funcs := template.FuncMap{
		"xml": func(s string) (string, error) {
			var b bytes.Buffer
			if err := xml.EscapeText(&b, []byte(s)); err != nil {
				return "", err
			}
			return b.String(), nil
		},
	}
	t, err := template.New(name).Funcs(funcs).Option("missingkey=error").Parse(string(tmplBytes))
	if err != nil {
		return nil, fmt.Errorf("parse template %s: %w", name, err)
	}
	var out bytes.Buffer
	if err := t.Execute(&out, data); err != nil {
		return nil, fmt.Errorf("execute template %s: %w", name, err)
	}
	return out.Bytes(), nil
}

func renderHubPlists(templatesDir, outDir, hubRoot, cfgPath, goMemLimit string) ([]string, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("create plist output dir %s: %w", outDir, err)
	}
	specs := []struct {
		tmpl   string
		out    string
		params plistParams
	}{
		{guilddPlistTmpl, "com.guildhall.guildd.plist", defaultGuilddPlistParams(hubRoot, cfgPath, goMemLimit)},
		{builddPlistTmpl, "com.guildhall.buildd.plist", defaultBuilddPlistParams(hubRoot)},
	}
	var written []string
	for _, sp := range specs {
		raw, err := os.ReadFile(filepath.Join(templatesDir, sp.tmpl))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", sp.tmpl, err)
		}
		rendered, err := renderTemplate(sp.tmpl, raw, sp.params)
		if err != nil {
			return nil, err
		}
		if err := validatePlistBytes(rendered); err != nil {
			return nil, fmt.Errorf("rendered %s failed validation: %w", sp.out, err)
		}
		dst := filepath.Join(outDir, sp.out)
		if err := os.WriteFile(dst, rendered, 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", dst, err)
		}
		written = append(written, dst)
	}
	return written, nil
}

func renderNewsyslog(templatesDir, outPath, hubRoot string) error {
	raw, err := os.ReadFile(filepath.Join(templatesDir, newsyslogTmpl))
	if err != nil {
		return fmt.Errorf("read %s: %w", newsyslogTmpl, err)
	}
	rendered, err := renderTemplate(newsyslogTmpl, raw, struct{ LogDir string }{LogDir: filepath.Join(hubRoot, "logs")})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(outPath, rendered, 0o644)
}

// validatePlistBytes parses the XML plist structure and checks required launchd keys on every OS.
// On macOS (darwin), it also runs Apple's `plutil -lint -`.
func validatePlistBytes(data []byte) error {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var (
		inPlist bool
		inDict  bool
		depth   int
		keys    = map[string]bool{}
	)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("invalid XML: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "plist":
				inPlist = true
			case "dict":
				if inPlist && depth == 0 {
					inDict = true
				}
				depth++
			case "key":
				if inDict && depth == 1 {
					var k string
					if err := dec.DecodeElement(&k, &t); err != nil {
						return fmt.Errorf("decode key: %w", err)
					}
					keys[k] = true
				}
			}
		case xml.EndElement:
			if t.Name.Local == "dict" {
				depth--
			}
		}
	}
	if !inPlist || !inDict {
		return errors.New("missing <plist><dict> root structure")
	}
	for _, req := range []string{"Label", "ProgramArguments", "RunAtLoad", "KeepAlive", "ProcessType"} {
		if !keys[req] {
			return fmt.Errorf("plist missing required key %q", req)
		}
	}
	if runtime.GOOS == "darwin" {
		if plutilPath, err := exec.LookPath("plutil"); err == nil {
			cmd := exec.Command(plutilPath, "-lint", "-")
			cmd.Stdin = bytes.NewReader(data)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("plutil -lint failed: %v (%s)", err, strings.TrimSpace(string(out)))
			}
		}
	}
	return nil
}

func runPlist(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "Usage: guildctl plist <render|lint> [flags]")
		return exitUsage
	}
	switch args[0] {
	case "render":
		fs := flag.NewFlagSet("guildctl plist render", flag.ContinueOnError)
		fs.SetOutput(stderr)
		templatesDir := fs.String("templates", "", "directory containing *.plist.tmpl (required)")
		outDir := fs.String("out", "", "output directory for rendered *.plist files (required)")
		rootDir := fs.String("root", "", "hub root directory ($GH)")
		cfgPath := fs.String("config", "", "path to guildd.yaml")
		goMemLimit := fs.String("gomemlimit", "", "optional GOMEMLIMIT value (e.g. 140MiB)")
		if err := fs.Parse(args[1:]); err != nil {
			return exitUsage
		}
		if *templatesDir == "" || *outDir == "" {
			_, _ = fmt.Fprintln(stderr, "guildctl plist render: --templates and --out are required")
			return exitUsage
		}
		hubRoot, resolvedCfg, err := resolveRootAndConfig(*rootDir, *cfgPath)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "guildctl plist render: %v\n", err)
			return exitFailure
		}
		written, err := renderHubPlists(*templatesDir, *outDir, hubRoot, resolvedCfg, *goMemLimit)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "guildctl plist render: %v\n", err)
			return exitFailure
		}
		for _, p := range written {
			_, _ = fmt.Fprintln(stdout, p)
		}
		return exitOK

	case "lint":
		fs := flag.NewFlagSet("guildctl plist lint", flag.ContinueOnError)
		fs.SetOutput(stderr)
		if err := fs.Parse(args[1:]); err != nil {
			return exitUsage
		}
		if fs.NArg() == 0 {
			_, _ = fmt.Fprintln(stderr, "guildctl plist lint: provide at least one plist file path")
			return exitUsage
		}
		for _, p := range fs.Args() {
			data, err := os.ReadFile(p)
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "guildctl plist lint: %s: %v\n", p, err)
				return exitFailure
			}
			if err := validatePlistBytes(data); err != nil {
				_, _ = fmt.Fprintf(stderr, "guildctl plist lint: %s: %v\n", p, err)
				return exitFailure
			}
			_, _ = fmt.Fprintf(stdout, "%s: OK\n", p)
		}
		return exitOK

	default:
		_, _ = fmt.Fprintf(stderr, "guildctl plist: unknown subcommand %q (want render or lint)\n", args[0])
		return exitUsage
	}
}
