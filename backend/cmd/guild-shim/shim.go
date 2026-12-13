package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
)

const (
	shimVersion = "0.2.0-wp113"

	// Canonical exit codes from Dev Plan §4.4 and Master Plan C14.
	exitOK          = 0
	exitUnavailable = 69  // EX_UNAVAILABLE: guildd unreachable (never fall back to local build)
	exitContinue    = 75  // EX_TEMPFAIL: executor command deadline approaching or detached window job
	exitConfig      = 78  // EX_CONFIG: routing refused (no_windows_builder, no_heavy_builder, etc.)
	exitCancelled   = 130 // job cancelled

	defaultDeadlineBuffer = 10 * time.Second // Master Plan C14: exit 75 when < 10 s remains
)

type shimOptions struct {
	tool            string
	toolArgs        []string
	socketPath      string
	hubURL          string
	toolchainsLock  string
	turnToken       string
	shimDir         string
	profile         string
	lightSlotsEnv   string
	lightLockDir    string
	lightSlotWait   time.Duration
	lightTimeout    time.Duration
	deadlineMs      int64
	deadlineBuffer  time.Duration
	showVersion     bool
	listTools       bool
	installSymlinks string
}

func parseShimInvocation(argv []string) (shimOptions, error) {
	opts := shimOptions{
		socketPath:     strings.TrimSpace(os.Getenv("GUILDHALL_BUILD_SOCKET")),
		hubURL:         strings.TrimSpace(os.Getenv("GUILDHALL_SHIM_URL")),
		toolchainsLock: strings.TrimSpace(os.Getenv("GUILDHALL_TOOLCHAINS_LOCK")),
		turnToken:      strings.TrimSpace(os.Getenv("GUILDHALL_TURN_TOKEN")),
		shimDir:        strings.TrimSpace(os.Getenv("GUILDHALL_SHIM_DIR")),
		profile:        strings.TrimSpace(os.Getenv("GUILDHALL_PROFILE")),
		lightSlotsEnv:  strings.TrimSpace(os.Getenv("GUILDHALL_LIGHT_SLOTS")),
		lightLockDir:   strings.TrimSpace(os.Getenv("GUILDHALL_LIGHT_LOCK_DIR")),
		lightSlotWait:  -1, // negative means use defaultLightSlotWait
		deadlineBuffer: defaultDeadlineBuffer,
	}
	if rawDL := strings.TrimSpace(os.Getenv("GUILDHALL_CMD_DEADLINE")); rawDL != "" {
		if v, err := strconv.ParseInt(rawDL, 10, 64); err == nil && v > 0 {
			opts.deadlineMs = v
		}
	}
	if rawBuf := strings.TrimSpace(os.Getenv("GUILDHALL_DEADLINE_BUFFER_MS")); rawBuf != "" {
		if v, err := strconv.ParseInt(rawBuf, 10, 64); err == nil && v >= 0 {
			opts.deadlineBuffer = time.Duration(v) * time.Millisecond
		}
	}
	if rawWait := strings.TrimSpace(os.Getenv("GUILDHALL_LIGHT_SLOT_WAIT_MS")); rawWait != "" {
		if v, err := strconv.ParseInt(rawWait, 10, 64); err == nil && v >= 0 {
			opts.lightSlotWait = time.Duration(v) * time.Millisecond
		}
	}
	if rawCap := strings.TrimSpace(os.Getenv("GUILDHALL_LIGHT_TIMEOUT_MS")); rawCap != "" {
		if v, err := strconv.ParseInt(rawCap, 10, 64); err == nil && v > 0 {
			opts.lightTimeout = time.Duration(v) * time.Millisecond
		}
	}

	if len(argv) == 0 {
		return opts, errors.New("missing argv[0]")
	}

	invokedAs := normalizeInvokedName(argv[0])
	rest := argv[1:]

	// When invoked directly as `guild-shim`, parse leading shim flags before the wrapped tool's args
	// so flags like `--tool go build -o out .` never consume `-o`.
	if invokedAs == "guild-shim" {
		i := 0
		for i < len(rest) {
			a := rest[i]
			switch {
			case a == "--":
				i++
				goto doneFlags
			case a == "--version":
				opts.showVersion = true
				return opts, nil
			case a == "--list-tools":
				opts.listTools = true
				return opts, nil
			case a == "--install-symlinks" && i+1 < len(rest):
				opts.installSymlinks = rest[i+1]
				return opts, nil
			case strings.HasPrefix(a, "--install-symlinks="):
				opts.installSymlinks = strings.TrimPrefix(a, "--install-symlinks=")
				return opts, nil
			case a == "--tool" && i+1 < len(rest):
				opts.tool = normalizeInvokedName(rest[i+1])
				i += 2
			case strings.HasPrefix(a, "--tool="):
				opts.tool = normalizeInvokedName(strings.TrimPrefix(a, "--tool="))
				i++
			case a == "--socket" && i+1 < len(rest):
				opts.socketPath = rest[i+1]
				opts.hubURL = ""
				i += 2
			case strings.HasPrefix(a, "--socket="):
				opts.socketPath = strings.TrimPrefix(a, "--socket=")
				opts.hubURL = ""
				i++
			case a == "--hub-url" && i+1 < len(rest):
				opts.hubURL = rest[i+1]
				opts.socketPath = ""
				i += 2
			case strings.HasPrefix(a, "--hub-url="):
				opts.hubURL = strings.TrimPrefix(a, "--hub-url=")
				opts.socketPath = ""
				i++
			case a == "--toolchains" && i+1 < len(rest):
				opts.toolchainsLock = rest[i+1]
				i += 2
			case strings.HasPrefix(a, "--toolchains="):
				opts.toolchainsLock = strings.TrimPrefix(a, "--toolchains=")
				i++
			case a == "--profile" && i+1 < len(rest):
				opts.profile = rest[i+1]
				i += 2
			case strings.HasPrefix(a, "--profile="):
				opts.profile = strings.TrimPrefix(a, "--profile=")
				i++
			case a == "--light-lock-dir" && i+1 < len(rest):
				opts.lightLockDir = rest[i+1]
				i += 2
			case strings.HasPrefix(a, "--light-lock-dir="):
				opts.lightLockDir = strings.TrimPrefix(a, "--light-lock-dir=")
				i++
			case a == "--light-slot-wait" && i+1 < len(rest):
				if d, err := time.ParseDuration(rest[i+1]); err == nil && d >= 0 {
					opts.lightSlotWait = d
				}
				i += 2
			case strings.HasPrefix(a, "--light-slot-wait="):
				if d, err := time.ParseDuration(strings.TrimPrefix(a, "--light-slot-wait=")); err == nil && d >= 0 {
					opts.lightSlotWait = d
				}
				i++
			case a == "--light-timeout" && i+1 < len(rest):
				if d, err := time.ParseDuration(rest[i+1]); err == nil && d > 0 {
					opts.lightTimeout = d
				}
				i += 2
			case strings.HasPrefix(a, "--light-timeout="):
				if d, err := time.ParseDuration(strings.TrimPrefix(a, "--light-timeout=")); err == nil && d > 0 {
					opts.lightTimeout = d
				}
				i++
			case a == "--deadline-buffer-ms" && i+1 < len(rest):
				if v, err := strconv.ParseInt(rest[i+1], 10, 64); err == nil && v >= 0 {
					opts.deadlineBuffer = time.Duration(v) * time.Millisecond
				}
				i += 2
			case strings.HasPrefix(a, "--deadline-buffer-ms="):
				if v, err := strconv.ParseInt(strings.TrimPrefix(a, "--deadline-buffer-ms="), 10, 64); err == nil && v >= 0 {
					opts.deadlineBuffer = time.Duration(v) * time.Millisecond
				}
				i++
			default:
				goto doneFlags
			}
		}
	doneFlags:
		opts.toolArgs = rest[i:]
		if opts.tool == "" && len(opts.toolArgs) > 0 {
			opts.tool = normalizeInvokedName(opts.toolArgs[0])
			opts.toolArgs = opts.toolArgs[1:]
		}
	} else {
		// Symlink mode (e.g. argv[0] is `go` or `xcodebuild`): pass every argument verbatim.
		opts.tool = invokedAs
		opts.toolArgs = rest
	}

	// Default lockfile and hub connection coordinates from GUILDHALL_ROOT when unset.
	ghRoot := strings.TrimSpace(os.Getenv("GUILDHALL_ROOT"))
	if opts.toolchainsLock == "" && ghRoot != "" {
		cand := filepath.Join(ghRoot, "ops", "toolchains.lock.yaml")
		if _, err := os.Stat(cand); err == nil {
			opts.toolchainsLock = cand
		}
	}
	if opts.socketPath == "" && opts.hubURL == "" {
		if ghRoot != "" {
			opts.socketPath = filepath.Join(ghRoot, "run", "buildd.sock")
		} else {
			opts.hubURL = "http://127.0.0.1:8481"
		}
	}

	if opts.tool == "" {
		return opts, errors.New("tool name required (invoke via symlink such as go/xcodebuild or pass --tool <name>)")
	}
	return opts, nil
}

func normalizeInvokedName(arg0 string) string {
	base := filepath.Base(strings.TrimSpace(arg0))
	base = strings.TrimSuffix(base, ".exe")
	base = strings.TrimSuffix(base, ".bat")
	return strings.ToLower(base)
}

func runShim(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) int {
	opts, err := parseShimInvocation(argv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guild-shim: %v\n", err)
		return 2
	}
	if opts.showVersion {
		_, _ = fmt.Fprintf(stdout, "guild-shim %s\n", shimVersion)
		return exitOK
	}
	if opts.listTools {
		for _, t := range ShimTools {
			_, _ = fmt.Fprintln(stdout, t)
		}
		return exitOK
	}
	if opts.installSymlinks != "" {
		selfPath, serr := os.Executable()
		if serr != nil {
			_, _ = fmt.Fprintf(stderr, "guild-shim: locate executable: %v\n", serr)
			return 1
		}
		if ierr := installShimSymlinks(selfPath, opts.installSymlinks); ierr != nil {
			_, _ = fmt.Fprintf(stderr, "guild-shim: install symlinks: %v\n", ierr)
			return 1
		}
		return exitOK
	}

	// Load optional repository `.guildhall/build.yml` and `guild.yaml` for extension rules & overrides.
	var buildCfg *buildrun.BuildConfig
	var guildYAML *buildrun.GuildYAML
	if cwd, cerr := os.Getwd(); cerr == nil {
		repoRoot := buildrun.FindRepoRoot(cwd)
		if cfg, berr := buildrun.LoadBuildConfig(repoRoot); berr != nil {
			_, _ = fmt.Fprintf(stderr, "guild-shim: invalid .guildhall/build.yml: %v\n", berr)
			return exitConfig
		} else {
			buildCfg = cfg
		}
		if gy, gerr := buildrun.LoadGuildYAML(repoRoot); gerr == nil {
			guildYAML = gy
		}
	}

	classified := classifyCommand(opts.tool, opts.toolArgs, buildCfg)
	switch classified.action {
	case actionPassthrough:
		return execPassthrough(ctx, opts, argv[0], buildCfg, stdin, stdout, stderr)
	case actionLight:
		return execLightCheck(ctx, opts, argv[0], buildCfg, guildYAML, stdin, stdout, stderr)
	case actionGuildCLI:
		return runGuildBuildSubcommand(ctx, opts, stdout, stderr)
	case actionJob:
		return submitAndStreamJob(ctx, opts, classified.kind, classified.timeoutS, guildYAML, stdout, stderr)
	default:
		return execPassthrough(ctx, opts, argv[0], buildCfg, stdin, stdout, stderr)
	}
}

func collectExcludeDirs(opts shimOptions, arg0 string) []string {
	var excludeDirs []string
	if opts.shimDir != "" {
		excludeDirs = append(excludeDirs, opts.shimDir)
	}
	if arg0Dir := filepath.Dir(arg0); arg0Dir != "" && arg0Dir != "." {
		excludeDirs = append(excludeDirs, arg0Dir)
	}
	return excludeDirs
}

func execPassthrough(ctx context.Context, opts shimOptions, arg0 string, buildCfg *buildrun.BuildConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	tool := opts.tool
	args := append([]string(nil), opts.toolArgs...)
	var overrideEnv map[string]string
	if ov, ok := buildCfg.ToolOverrideFor(tool); ok {
		if strings.TrimSpace(ov.Binary) != "" {
			tool = strings.TrimSpace(ov.Binary)
		}
		if len(ov.Args) > 0 {
			args = append(args, ov.Args...)
		}
		overrideEnv = ov.Env
	}

	selfPath, _ := os.Executable()
	excludeDirs := collectExcludeDirs(opts, arg0)

	realBin, err := buildrun.ResolveRealBinary(tool, buildrun.ResolveOptions{
		LockPath:    opts.toolchainsLock,
		ExcludeDirs: excludeDirs,
		SelfPath:    selfPath,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guild-shim: cannot resolve real binary for %q: %v\n", tool, err)
		return 127
	}

	cmd := exec.CommandContext(ctx, realBin, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = applyOverrideEnv(filterEnvPath(os.Environ(), excludeDirs...), overrideEnv)

	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		_, _ = fmt.Fprintf(stderr, "guild-shim: run %s: %v\n", realBin, err)
		return 1
	}
	return exitOK
}

func filterEnvPath(env []string, excludeDirs ...string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if rawPath, ok := strings.CutPrefix(kv, "PATH="); ok {
			out = append(out, "PATH="+buildrun.FilterShimPATH(rawPath, excludeDirs...))
			continue
		}
		out = append(out, kv)
	}
	return out
}

// ---------- Shim HTTP / Unix-socket client ----------

type shimClient struct {
	baseURL    string
	turnToken  string
	httpClient *http.Client
	streamHC   *http.Client
}

func newShimClient(opts shimOptions) *shimClient {
	if opts.socketPath != "" {
		dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", opts.socketPath)
		}
		return &shimClient{
			baseURL:    "http://unix",
			turnToken:  opts.turnToken,
			httpClient: &http.Client{Transport: &http.Transport{DialContext: dial}, Timeout: 15 * time.Second},
			streamHC:   &http.Client{Transport: &http.Transport{DialContext: dial}},
		}
	}
	base := strings.TrimRight(opts.hubURL, "/")
	return &shimClient{
		baseURL:    base,
		turnToken:  opts.turnToken,
		httpClient: &http.Client{Timeout: 15 * time.Second},
		streamHC:   &http.Client{},
	}
}

func (c *shimClient) close() {
	c.httpClient.CloseIdleConnections()
	c.streamHC.CloseIdleConnections()
}

func (c *shimClient) addAuth(req *http.Request) {
	if c.turnToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.turnToken)
	}
}

type hubError struct {
	statusCode int
	code       string
	reason     string
	message    string
	transport  bool
	cause      error
}

func (e *hubError) Error() string {
	if e.transport {
		return fmt.Sprintf("hub unreachable: %v", e.cause)
	}
	if e.reason != "" {
		return fmt.Sprintf("%s (%s): %s", e.code, e.reason, e.message)
	}
	return fmt.Sprintf("%s: %s", e.code, e.message)
}

func parseHubError(res *http.Response) *hubError {
	body, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	var payload struct {
		Code    string `json:"code"`
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &payload)
	if payload.Message == "" {
		payload.Message = strings.TrimSpace(string(body))
	}
	if payload.Code == "" {
		payload.Code = http.StatusText(res.StatusCode)
	}
	return &hubError{
		statusCode: res.StatusCode,
		code:       payload.Code,
		reason:     payload.Reason,
		message:    payload.Message,
	}
}

func submitAndStreamJob(ctx context.Context, opts shimOptions, kind buildq.Kind, timeoutS int32, guildYAML *buildrun.GuildYAML, stdout, stderr io.Writer) int {
	cwd, err := os.Getwd()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Guild Hall: failed to determine working directory: %v\n", err)
		return 1
	}

	sc := captureSource(ctx, cwd)
	if len(sc.Skipped) > 0 {
		_, _ = fmt.Fprintf(stderr, "Guild Hall: skipped %d untracked file(s) exceeding 20 MiB cap: %s\n",
			len(sc.Skipped), strings.Join(sc.Skipped, ", "))
	}

	client := newShimClient(opts)
	defer client.close()

	submitReq := buildq.ShimSubmitRequest{
		Kind:       kind,
		Tool:       opts.tool,
		Args:       opts.toolArgs,
		Cmd:        buildq.MarshalCommand(opts.tool, opts.toolArgs),
		CwdRel:     sc.CwdRel,
		Branch:     sc.Branch,
		RepoPath:   sc.RepoPath,
		WorkDir:    sc.WorkDir,
		SrcCommit:  sc.SrcCommit,
		Patch:      sc.Patch,
		Untracked:  sc.Untracked,
		TimeoutS:   timeoutS,
		PinnedNode: guildYAML.PinnedNodeFor(kind),
		ProjectID:  strings.TrimSpace(os.Getenv("GUILDHALL_PROJECT")),
		ThreadID:   strings.TrimSpace(os.Getenv("GUILDHALL_THREAD")),
	}

	var submitResp buildq.ShimSubmitResponse
	if herr := client.doJSON(ctx, http.MethodPost, "/internal/shim/v1/SubmitJob", submitReq, &submitResp); herr != nil {
		return handleHubError(herr, stderr)
	}

	// Print queued status line to stderr (Dev Plan §4.4 step 4, Master Plan C14, WP-022/WP-113).
	routeLabel := submitResp.RouteLabel
	if routeLabel == "" {
		routeLabel = submitResp.Route
	}
	if routeLabel == "" {
		routeLabel = buildq.RouteHub
	}
	if submitResp.EtaAt != nil && *submitResp.EtaAt > 0 {
		mins := max(int64(1), (*submitResp.EtaAt-time.Now().UnixMilli()+59_999)/60_000)
		_, _ = fmt.Fprintf(stderr, "Guild Hall: queued %s job %s (position %d, about %d min, on %s)\n",
			submitResp.Kind, submitResp.JobID, submitResp.Position, mins, routeLabel)
	} else {
		_, _ = fmt.Fprintf(stderr, "Guild Hall: queued %s job %s (position %d, no estimate yet, on %s)\n",
			submitResp.Kind, submitResp.JobID, submitResp.Position, routeLabel)
	}

	// Detached jobs (e.g. heavy jobs routed to the exclusive window) exit 75 immediately with a
	// dynamic window hint filled from guildd's response — never hardcoding clock times (C14, R37).
	if submitResp.Detached {
		if submitResp.EtaAt != nil && *submitResp.EtaAt > 0 {
			startStr := time.UnixMilli(*submitResp.EtaAt).Local().Format("15:04")
			_, _ = fmt.Fprintf(stderr,
				"Guild Hall build job %s is queued at position %d for the heavy-job window (starts after %s); continue with: guild build wait %s\n",
				submitResp.JobID, submitResp.Position, startStr, submitResp.JobID)
		} else {
			printContinueHint(stderr, submitResp.JobID, submitResp.Position)
		}
		return exitContinue
	}

	return streamUntilDone(ctx, client, submitResp.JobID, submitResp.Position, 0, opts.deadlineMs, opts.deadlineBuffer, stdout, stderr)
}

func streamUntilDone(
	ctx context.Context,
	client *shimClient,
	jobID string,
	pos int32,
	initialOffset int64,
	deadlineMs int64,
	deadlineBuffer time.Duration,
	stdout, stderr io.Writer,
) int {
	streamCtx := ctx
	var cancel context.CancelFunc
	var deadlineHit bool
	if deadlineMs > 0 {
		if deadlineBuffer < 0 {
			deadlineBuffer = defaultDeadlineBuffer
		}
		waitUntil := time.UnixMilli(deadlineMs).Add(-deadlineBuffer)
		if !time.Now().Before(waitUntil) {
			pos = ensurePosition(ctx, client, jobID, pos)
			printContinueHint(stderr, jobID, pos)
			return exitContinue
		}
		streamCtx, cancel = context.WithDeadline(ctx, waitUntil)
		defer cancel()
	}

	currentJobID := jobID
	nextOffset := max(int64(0), initialOffset)

	for {
		u := fmt.Sprintf("%s/internal/shim/v1/StreamJob?job_id=%s&offset=%d",
			client.baseURL, url.QueryEscape(currentJobID), nextOffset)
		req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, u, nil)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "Guild Hall: stream request error: %v\n", err)
			return 1
		}
		client.addAuth(req)

		res, err := client.streamHC.Do(req)
		if err != nil {
			if deadlineMs > 0 && errors.Is(streamCtx.Err(), context.DeadlineExceeded) {
				deadlineHit = true
				break
			}
			_, _ = fmt.Fprintf(stderr, "Guild Hall: hub unreachable while streaming job %s: %v\n", currentJobID, err)
			return exitUnavailable
		}
		if res.StatusCode != http.StatusOK {
			herr := parseHubError(res)
			_ = res.Body.Close()
			return handleHubError(herr, stderr)
		}

		scanner := bufio.NewScanner(res.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		replaced := false
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			var upd buildq.JobUpdate
			if err := json.Unmarshal(line, &upd); err != nil {
				continue
			}
			switch upd.Type {
			case "position", "state":
				if upd.Position > 0 {
					pos = upd.Position
				}
			case "log":
				if len(upd.Data) > 0 {
					if upd.Stream == "stderr" {
						_, _ = stderr.Write(upd.Data)
					} else {
						_, _ = stdout.Write(upd.Data)
					}
					if endOff := upd.Offset + int64(len(upd.Data)); endOff > nextOffset {
						nextOffset = endOff
					}
				}
			case "replaced":
				if upd.ReplacedBy != "" {
					currentJobID = upd.ReplacedBy
					nextOffset = 0
					replaced = true
				}
			case "ended":
				_ = res.Body.Close()
				if upd.State == buildq.StateCancelled {
					return exitCancelled
				}
				if upd.ExitCode != nil {
					return int(*upd.ExitCode)
				}
				if upd.State == buildq.StateSucceeded {
					return exitOK
				}
				return 1
			}
			if replaced {
				break
			}
		}
		scanErr := scanner.Err()
		_ = res.Body.Close()

		if replaced {
			continue
		}
		if deadlineMs > 0 && errors.Is(streamCtx.Err(), context.DeadlineExceeded) {
			deadlineHit = true
			break
		}
		if scanErr != nil && ctx.Err() == nil {
			_, _ = fmt.Fprintf(stderr, "Guild Hall: hub connection lost while streaming job %s: %v\n", currentJobID, scanErr)
			return exitUnavailable
		}

		// Stream closed cleanly without an ended frame: query final status once.
		var st buildq.ShimStatusResponse
		if herr := client.doJSON(ctx, http.MethodGet, "/internal/shim/v1/JobStatus?job_id="+url.QueryEscape(currentJobID), nil, &st); herr != nil {
			return handleHubError(herr, stderr)
		}
		if st.State == buildq.StateCancelled {
			return exitCancelled
		}
		if st.State.IsTerminal() {
			if st.ExitCode != nil {
				return int(*st.ExitCode)
			}
			if st.State == buildq.StateSucceeded {
				return exitOK
			}
			return 1
		}
		return exitUnavailable
	}

	if deadlineHit {
		pos = ensurePosition(ctx, client, currentJobID, pos)
		printContinueHint(stderr, currentJobID, pos)
		return exitContinue
	}
	return exitUnavailable
}

func ensurePosition(ctx context.Context, client *shimClient, jobID string, pos int32) int32 {
	if pos > 0 || client == nil {
		return pos
	}
	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var st buildq.ShimStatusResponse
	if herr := client.doJSON(qCtx, http.MethodGet, "/internal/shim/v1/JobStatus?job_id="+url.QueryEscape(jobID), nil, &st); herr == nil && st.Position > 0 {
		return st.Position
	}
	return pos
}

func runGuildBuildSubcommand(ctx context.Context, opts shimOptions, stdout, stderr io.Writer) int {
	// guild build <wait|status|cancel|logs> <job_id> [flags]
	if len(opts.toolArgs) < 3 {
		_, _ = fmt.Fprintln(stderr, "Usage: guild build <wait|status|cancel|logs> <job_id> [flags]")
		return 2
	}
	sub := opts.toolArgs[1]
	subArgs := opts.toolArgs[2:]
	client := newShimClient(opts)
	defer client.close()

	switch sub {
	case "wait":
		jobID, offset, err := parseWaitArgs(subArgs)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "guild build wait: %v\n", err)
			return 2
		}
		return streamUntilDone(ctx, client, jobID, 0, offset, opts.deadlineMs, opts.deadlineBuffer, stdout, stderr)

	case "status":
		jobID, asJSON, err := parseStatusArgs(subArgs)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "guild build status: %v\n", err)
			return 2
		}
		var st buildq.ShimStatusResponse
		if herr := client.doJSON(ctx, http.MethodGet, "/internal/shim/v1/JobStatus?job_id="+url.QueryEscape(jobID), nil, &st); herr != nil {
			return handleHubError(herr, stderr)
		}
		if asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(st)
			return exitOK
		}
		var extra []string
		if st.WaitReason != "" {
			extra = append(extra, "wait_reason="+st.WaitReason)
		}
		if st.ExitCode != nil {
			extra = append(extra, fmt.Sprintf("exit_code=%d", *st.ExitCode))
		}
		if st.EndReason != "" {
			extra = append(extra, "end_reason="+st.EndReason)
		}
		if st.Summary != "" {
			extra = append(extra, fmt.Sprintf("summary=%q", st.Summary))
		}
		line := fmt.Sprintf("job=%s kind=%s class=%s state=%s position=%d route=%s",
			st.JobID, st.Kind, st.ResourceClass, st.State, st.Position, st.RouteLabel)
		if len(extra) > 0 {
			line += " " + strings.Join(extra, " ")
		}
		_, _ = fmt.Fprintln(stdout, line)
		return exitOK

	case "cancel":
		jobID, reason, err := parseCancelArgs(subArgs)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "guild build cancel: %v\n", err)
			return 2
		}
		if reason == "" {
			reason = "cancelled via guild build cancel"
		}
		var st buildq.ShimStatusResponse
		if herr := client.doJSON(ctx, http.MethodPost, "/internal/shim/v1/CancelJob", buildq.ShimCancelRequest{
			JobID:  jobID,
			Reason: reason,
		}, &st); herr != nil {
			return handleHubError(herr, stderr)
		}
		_, _ = fmt.Fprintf(stdout, "cancelled job %s (state=%s)\n", st.JobID, st.State)
		return exitOK

	case "logs":
		jobID, tailLines, follow, offset, err := parseLogsArgs(subArgs)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "guild build logs: %v\n", err)
			return 2
		}
		var logs buildq.ShimLogsResponse
		path := fmt.Sprintf("/internal/shim/v1/JobLogs?job_id=%s&offset=%d", url.QueryEscape(jobID), offset)
		if herr := client.doJSON(ctx, http.MethodGet, path, nil, &logs); herr != nil {
			return handleHubError(herr, stderr)
		}
		data := logs.Data
		if tailLines > 0 {
			data = tailBytesByLines(data, tailLines)
		}
		if len(data) > 0 {
			_, _ = stdout.Write(data)
		}
		if follow && !logs.Complete {
			nextOff := max(logs.TotalBytes, offset+int64(len(logs.Data)))
			return streamUntilDone(ctx, client, jobID, 0, nextOff, opts.deadlineMs, opts.deadlineBuffer, stdout, stderr)
		}
		return exitOK

	default:
		_, _ = fmt.Fprintf(stderr, "guild build: unknown subcommand %q (want wait|status|cancel|logs)\n", sub)
		return 2
	}
}

func parseWaitArgs(args []string) (jobID string, offset int64, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--offset" && i+1 < len(args):
			v, perr := strconv.ParseInt(args[i+1], 10, 64)
			if perr != nil || v < 0 {
				return "", 0, fmt.Errorf("invalid --offset %q", args[i+1])
			}
			offset = v
			i++
		case strings.HasPrefix(a, "--offset="):
			raw := strings.TrimPrefix(a, "--offset=")
			v, perr := strconv.ParseInt(raw, 10, 64)
			if perr != nil || v < 0 {
				return "", 0, fmt.Errorf("invalid --offset %q", raw)
			}
			offset = v
		case a == "--follow" || a == "-f":
			// accepted as no-op alias for wait
		case strings.HasPrefix(a, "-"):
			return "", 0, fmt.Errorf("unknown flag %q", a)
		case jobID == "":
			jobID = a
		default:
			return "", 0, fmt.Errorf("unexpected argument %q", a)
		}
	}
	if jobID == "" {
		return "", 0, errors.New("job_id is required")
	}
	return jobID, offset, nil
}

func parseStatusArgs(args []string) (jobID string, asJSON bool, err error) {
	for _, a := range args {
		switch {
		case a == "--json":
			asJSON = true
		case strings.HasPrefix(a, "-"):
			return "", false, fmt.Errorf("unknown flag %q", a)
		case jobID == "":
			jobID = a
		default:
			return "", false, fmt.Errorf("unexpected argument %q", a)
		}
	}
	if jobID == "" {
		return "", false, errors.New("job_id is required")
	}
	return jobID, asJSON, nil
}

func parseCancelArgs(args []string) (jobID, reason string, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case (a == "--reason" || a == "-r") && i+1 < len(args):
			reason = args[i+1]
			i++
		case strings.HasPrefix(a, "--reason="):
			reason = strings.TrimPrefix(a, "--reason=")
		case strings.HasPrefix(a, "-"):
			return "", "", fmt.Errorf("unknown flag %q", a)
		case jobID == "":
			jobID = a
		default:
			return "", "", fmt.Errorf("unexpected argument %q", a)
		}
	}
	if jobID == "" {
		return "", "", errors.New("job_id is required")
	}
	return jobID, reason, nil
}

func parseLogsArgs(args []string) (jobID string, tailLines int, follow bool, offset int64, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case (a == "--tail" || a == "-n") && i+1 < len(args):
			v, perr := strconv.Atoi(args[i+1])
			if perr != nil || v < 0 {
				return "", 0, false, 0, fmt.Errorf("invalid --tail %q", args[i+1])
			}
			tailLines = v
			i++
		case strings.HasPrefix(a, "--tail="):
			raw := strings.TrimPrefix(a, "--tail=")
			v, perr := strconv.Atoi(raw)
			if perr != nil || v < 0 {
				return "", 0, false, 0, fmt.Errorf("invalid --tail %q", raw)
			}
			tailLines = v
		case a == "--follow" || a == "-f":
			follow = true
		case a == "--offset" && i+1 < len(args):
			v, perr := strconv.ParseInt(args[i+1], 10, 64)
			if perr != nil || v < 0 {
				return "", 0, false, 0, fmt.Errorf("invalid --offset %q", args[i+1])
			}
			offset = v
			i++
		case strings.HasPrefix(a, "--offset="):
			raw := strings.TrimPrefix(a, "--offset=")
			v, perr := strconv.ParseInt(raw, 10, 64)
			if perr != nil || v < 0 {
				return "", 0, false, 0, fmt.Errorf("invalid --offset %q", raw)
			}
			offset = v
		case strings.HasPrefix(a, "-"):
			return "", 0, false, 0, fmt.Errorf("unknown flag %q", a)
		case jobID == "":
			jobID = a
		default:
			return "", 0, false, 0, fmt.Errorf("unexpected argument %q", a)
		}
	}
	if jobID == "" {
		return "", 0, false, 0, errors.New("job_id is required")
	}
	return jobID, tailLines, follow, offset, nil
}

func tailBytesByLines(data []byte, n int) []byte {
	if n <= 0 || len(data) == 0 {
		return data
	}
	// Strip a single trailing newline when counting lines, then preserve it in the slice.
	scan := data
	if scan[len(scan)-1] == '\n' {
		scan = scan[:len(scan)-1]
	}
	found := 0
	for i := len(scan) - 1; i >= 0; i-- {
		if scan[i] == '\n' {
			found++
			if found == n {
				return data[i+1:]
			}
		}
	}
	return data
}

func (c *shimClient) doJSON(ctx context.Context, method, path string, in any, out any) *hubError {
	var bodyReader io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return &hubError{code: "internal", message: err.Error(), cause: err}
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return &hubError{transport: true, cause: err}
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c.addAuth(req)

	res, err := c.httpClient.Do(req)
	if err != nil {
		return &hubError{transport: true, cause: err}
	}
	defer func() { _ = res.Body.Close() }()

	if res.StatusCode != http.StatusOK {
		return parseHubError(res)
	}
	if out != nil {
		if err := json.NewDecoder(res.Body).Decode(out); err != nil && !errors.Is(err, io.EOF) {
			return &hubError{code: "internal", message: "decode response: " + err.Error(), cause: err}
		}
	}
	return nil
}

func handleHubError(herr *hubError, stderr io.Writer) int {
	if herr.transport || herr.statusCode == http.StatusServiceUnavailable {
		_, _ = fmt.Fprintf(stderr, "Guild Hall: hub unreachable (%v); builds must run through the Guild Hall queue\n", herr)
		return exitUnavailable
	}
	switch herr.reason {
	case "no_windows_builder", "no_heavy_builder", "signing_not_allowed", "developer_account_unconfirmed":
		_, _ = fmt.Fprintf(stderr, "Guild Hall: job refused (%s): %s\n", herr.reason, herr.message)
		return exitConfig
	default:
		_, _ = fmt.Fprintf(stderr, "Guild Hall: %v\n", herr)
		return 1
	}
}

func printContinueHint(stderr io.Writer, jobID string, pos int32) {
	_, _ = fmt.Fprintf(stderr, "Guild Hall build job %s is queued at position %d (or running); continue with: guild build wait %s\n",
		jobID, pos, jobID)
}
