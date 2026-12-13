package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/config"
)

func runAudit(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "Usage: guildctl audit <verify|rebuild-segment> [flags]")
		return exitUsage
	}
	switch args[0] {
	case "verify":
		return runAuditVerify(args[1:], stdout, stderr)
	case "rebuild-segment":
		return runAuditRebuildSegment(args[1:], stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "guildctl audit: unknown subcommand %q (want verify or rebuild-segment)\n", args[0])
		return exitUsage
	}
}

func runAuditVerify(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("guildctl audit verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to guildd.yaml (default "+config.DefaultPath+" if --db is omitted)")
	dbPath := fs.String("db", "", "path to SQLite database (overrides --config)")
	auditDir := fs.String("audit-dir", "", "path to daily segment directory (overrides --config)")
	fromDay := fs.String("from", "", "verify starting from UTC day YYYY-MM-DD (optional)")
	requireSegs := fs.Bool("require-segments", false, "fail if a daily segment file is missing for any checked day")
	asJSON := fs.Bool("json", false, "output JSON report")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}

	resolvedDB, resolvedDir, err := resolveAuditPaths(*cfgPath, *dbPath, *auditDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl audit verify: %v\n", err)
		return exitFailure
	}

	opts := audit.VerifyOptions{
		AuditDir:        resolvedDir,
		RequireSegments: *requireSegs,
	}
	rep, err := audit.VerifyDBPath(context.Background(), resolvedDB, *fromDay, opts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl audit verify: %v\n", err)
		return exitFailure
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		if !rep.OK {
			return exitFailure
		}
		return exitOK
	}

	if !rep.OK {
		m := rep.Mismatch
		if m.Day != "" {
			_, _ = fmt.Fprintf(stderr, "audit verify: FAILED at seq %d (%s, day %s): %s\n",
				m.Seq, m.Kind, m.Day, m.Detail)
		} else {
			_, _ = fmt.Fprintf(stderr, "audit verify: FAILED at seq %d (%s): %s\n",
				m.Seq, m.Kind, m.Detail)
		}
		return exitFailure
	}

	if rep.Checked == 0 {
		_, _ = fmt.Fprintln(stdout, "audit verify: OK (0 records)")
		return exitOK
	}
	_, _ = fmt.Fprintf(stdout, "audit verify: OK (checked=%d first_seq=%d last_seq=%d head=%s segments=%d)\n",
		rep.Checked, rep.FirstSeq, rep.LastSeq, rep.HeadHashHex, rep.SegmentsChecked)
	return exitOK
}

func runAuditRebuildSegment(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("guildctl audit rebuild-segment", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to guildd.yaml")
	dbPath := fs.String("db", "", "path to SQLite database (overrides --config)")
	auditDir := fs.String("audit-dir", "", "path to daily segment directory (overrides --config)")
	closeSeg := fs.Bool("close", true, "append closing segment_end trailer line")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintln(stderr, "Usage: guildctl audit rebuild-segment [flags] <YYYY-MM-DD>")
		return exitUsage
	}
	day := fs.Arg(0)

	resolvedDB, resolvedDir, err := resolveAuditPaths(*cfgPath, *dbPath, *auditDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl audit rebuild-segment: %v\n", err)
		return exitFailure
	}
	if resolvedDir == "" {
		_, _ = fmt.Fprintln(stderr, "guildctl audit rebuild-segment: --audit-dir or --config is required")
		return exitUsage
	}
	n, err := audit.RebuildSegmentFromDBPath(context.Background(), resolvedDB, resolvedDir, day, *closeSeg)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl audit rebuild-segment: %v\n", err)
		return exitFailure
	}
	p, _ := audit.SegmentPath(resolvedDir, day)
	_, _ = fmt.Fprintf(stdout, "rebuilt %s (%d records)\n", p, n)
	return exitOK
}

func resolveAuditPaths(cfgPath, dbFlag, auditDirFlag string) (dbPath, auditDir string, err error) {
	if dbFlag != "" {
		dbPath = dbFlag
		auditDir = auditDirFlag
		return dbPath, auditDir, nil
	}
	if cfgPath == "" {
		cfgPath = config.DefaultPath
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return "", "", err
	}
	dbPath = cfg.Store.Path
	auditDir = cfg.Audit.Dir
	if auditDirFlag != "" {
		auditDir = auditDirFlag
	} else if _, statErr := os.Stat(auditDir); os.IsNotExist(statErr) {
		// If the segment directory has not been created yet, still allow DB-only verify
		// unless --require-segments was explicitly requested.
		auditDir = cfg.Audit.Dir
	}
	return dbPath, auditDir, nil
}
