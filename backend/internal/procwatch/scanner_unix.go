//go:build unix

package procwatch

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type unixProcessScanner struct {
	uid int
}

// SystemProcessScanner returns a ProcessScanner that reads processes owned by uid
// (or os.Getuid() when uid < 0) via `ps -ww -u <uid> -o pid=,ppid=,pgid=,rss=,etime=,args=`.
func SystemProcessScanner(uid int) ProcessScanner {
	if uid < 0 {
		uid = os.Getuid()
	}
	return unixProcessScanner{uid: uid}
}

func (s unixProcessScanner) List(ctx context.Context) ([]ProcessInfo, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	uidStr := strconv.Itoa(s.uid)
	cmd := exec.CommandContext(probeCtx, "ps", "-ww", "-u", uidStr, "-o", "pid=,ppid=,pgid=,rss=,etime=,stat=,args=")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("procwatch: ps list uid=%s: %w", uidStr, err)
	}
	return parsePSOutput(string(out), s.uid), nil
}

func parsePSOutput(raw string, uid int) []ProcessInfo {
	lines := strings.Split(raw, "\n")
	out := make([]ProcessInfo, 0, len(lines))
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		// Extract the 6 fixed whitespace-delimited columns, keeping the remainder verbatim as args.
		cols, rest, ok := splitLeadingFields(line, 6)
		if !ok {
			continue
		}
		// Skip zombie processes waiting to be reaped by their parent.
		if strings.ContainsRune(cols[5], 'Z') {
			continue
		}
		pid, err1 := strconv.Atoi(cols[0])
		ppid, err2 := strconv.Atoi(cols[1])
		pgid, err3 := strconv.Atoi(cols[2])
		rssKiB, err4 := strconv.ParseInt(cols[3], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
			continue
		}
		elapsed := parsePSElapsed(cols[4])
		args := strings.TrimSpace(rest)
		execPath := ""
		comm := ""
		if fields := splitCommandArgs(args); len(fields) > 0 {
			execPath = fields[0]
			comm = filepath.Base(execPath)
		}
		out = append(out, ProcessInfo{
			PID:      pid,
			PPID:     ppid,
			PGID:     pgid,
			UID:      uid,
			Comm:     comm,
			ExecPath: execPath,
			Args:     args,
			RSSBytes: max(rssKiB, 0) * 1024,
			Elapsed:  elapsed,
		})
	}
	return out
}

func splitLeadingFields(s string, n int) ([]string, string, bool) {
	cols := make([]string, 0, n)
	i := 0
	L := len(s)
	for len(cols) < n {
		for i < L && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= L {
			return nil, "", false
		}
		start := i
		for i < L && s[i] != ' ' && s[i] != '\t' {
			i++
		}
		cols = append(cols, s[start:i])
	}
	for i < L && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return cols, s[i:], true
}

// parsePSElapsed parses POSIX ps etime format `[[dd-]hh:]mm:ss`.
func parsePSElapsed(raw string) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	var days int
	if dash := strings.IndexByte(s, '-'); dash >= 0 {
		d, err := strconv.Atoi(s[:dash])
		if err == nil && d > 0 {
			days = d
		}
		s = s[dash+1:]
	}
	parts := strings.Split(s, ":")
	var h, m, sec int
	switch len(parts) {
	case 2:
		m, _ = strconv.Atoi(parts[0])
		sec, _ = strconv.Atoi(parts[1])
	case 3:
		h, _ = strconv.Atoi(parts[0])
		m, _ = strconv.Atoi(parts[1])
		sec, _ = strconv.Atoi(parts[2])
	default:
		return 0
	}
	totalSec := int64(days)*86400 + int64(h)*3600 + int64(m)*60 + int64(sec)
	if totalSec < 0 {
		return 0
	}
	return time.Duration(totalSec) * time.Second
}
