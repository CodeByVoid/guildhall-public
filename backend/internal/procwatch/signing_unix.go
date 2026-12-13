//go:build unix

package procwatch

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type unixSigningOpenerScanner struct{}

// SystemSigningOpenerScanner inspects open handles on a signing RAM disk mount path via
// `lsof -Fpn +f -- <mountPath>` (Master Plan Part 20 C14).
func SystemSigningOpenerScanner() SigningOpenerScanner {
	return unixSigningOpenerScanner{}
}

func (unixSigningOpenerScanner) Openers(ctx context.Context, mountPath string) ([]SigningOpener, error) {
	if strings.TrimSpace(mountPath) == "" {
		return nil, nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, "lsof", "-Fpcn", "+f", "--", mountPath)
	out, err := cmd.Output()
	if err != nil {
		// lsof exits with status 1 when zero processes have files open under mountPath.
		var exitErr *exec.ExitError
		if isExitCode(err, &exitErr, 1) && len(out) == 0 {
			return nil, nil
		}
		if len(out) == 0 {
			return nil, nil
		}
	}
	return parseLsofOutput(string(out), func(pid int) int {
		pgid, gerr := syscall.Getpgid(pid)
		if gerr != nil {
			return 0
		}
		return pgid
	}), nil
}

func isExitCode(err error, target **exec.ExitError, code int) bool {
	if err == nil {
		return false
	}
	ee, ok := err.(*exec.ExitError)
	if !ok {
		return false
	}
	*target = ee
	return ee.ExitCode() == code
}

func parseLsofOutput(raw string, pgidLookup func(pid int) int) []SigningOpener {
	var (
		out     []SigningOpener
		curPID  int
		curCmd  string
		curPGID int
	)
	for _, line := range strings.Split(raw, "\n") {
		if len(line) < 2 {
			continue
		}
		prefix := line[0]
		val := strings.TrimSpace(line[1:])
		switch prefix {
		case 'p':
			pid, err := strconv.Atoi(val)
			if err != nil {
				curPID = 0
				continue
			}
			curPID = pid
			curCmd = ""
			if pgidLookup != nil {
				curPGID = pgidLookup(pid)
			} else {
				curPGID = 0
			}
		case 'c':
			curCmd = val
		case 'n':
			if curPID > 0 {
				out = append(out, SigningOpener{
					PID:     curPID,
					PGID:    curPGID,
					Command: curCmd,
					Path:    val,
				})
			}
		}
	}
	return out
}
