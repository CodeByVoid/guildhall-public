package winbuild

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

// VMHypervisor abstracts VMware Fusion (`vmrun`) or Parallels (`prlctl`) VM resume/suspend
// operations on 16 GB standard and 24 GB+ plus hubs (Dev Plan §4.6, WP-117).
type VMHypervisor interface {
	// Resume configures the VM guest memory to ramBytes (4 GiB standard, 6 GiB plus from limits.Caps)
	// and starts/resumes the VM headless.
	Resume(ctx context.Context, vmPath string, ramBytes uint64) error
	// Suspend suspends the VM cleanly after the job finishes or fails.
	Suspend(ctx context.Context, vmPath string) error
}

// VMAlert carries operational alert data emitted by VMController strictly through alerts.Service /
// AlertRaiser (Dev Plan §1 boundary: never writes to SQLite table `alert` directly).
type VMAlert struct {
	Kind       string
	Severity   string
	Source     string
	SubjectRef string
	TitleKey   string
	DedupeKey  string
	Params     map[string]any
}

// VMAlertRaiser routes Windows VM health alerts to the on-duty person via internal/alerts (WP-182).
type VMAlertRaiser interface {
	Raise(ctx context.Context, alert VMAlert) error
}

// VMAlertClearer is optionally implemented by alert adapters that auto-resolve recovered VM alerts.
type VMAlertClearer interface {
	Clear(ctx context.Context, dedupeKey string) error
}

// VMControllerConfig configures the hub-side WP-117 Windows VM job controller.
type VMControllerConfig struct {
	// Caps is the immutable hub profile limits (Master Plan Part 21.5).
	// Windows VM RAM is strictly read from Caps.WindowsVMRAMBytes():
	//   - lean:     disabled (0) -> fails fast with `no_windows_builder`
	//   - standard: 4096 MiB (4 GiB)
	//   - plus:     6144 MiB (6 GiB)
	//   - disk-small on any profile: disabled (0)
	Caps limits.Caps

	VMPath             string
	AgentBaseURL       string
	AgentToken         string
	HealthTimeout      time.Duration
	HealthPollInterval time.Duration
	SuspendTimeout     time.Duration
	Hypervisor         VMHypervisor
	Client             *AgentClient
	Alerts             VMAlertRaiser
	Logger             *slog.Logger
}

// VMController orchestrates one WP-117 Windows VM job end-to-end:
//  1. Validates profile caps (`standard` 4 GiB / `plus` 6 GiB; `lean` fails fast with `no_windows_builder`).
//  2. Resumes the VM with the exact profile RAM budget from `limits.Caps`.
//  3. Waits for `guild-winagent` `/healthz` (<= 90 s).
//  4. Streams source tarball & job spec, collects logs & verified artifacts, cleans up agent storage.
//  5. ALWAYS suspends the VM afterwards via defer — even on job failure, timeout, or cancellation.
//  6. When VM resume or `/healthz` fails, returns `windows_vm_unavailable` AND raises a
//     `node_unhealthy` alert (`subject = "windows-vm"`) routed via AlertRaiser to the on-duty person.
type VMController struct {
	cfg    VMControllerConfig
	client *AgentClient
	logger *slog.Logger
}

// NewVMController constructs a WP-117 VMController.
func NewVMController(cfg VMControllerConfig) (*VMController, error) {
	if cfg.HealthTimeout <= 0 {
		cfg.HealthTimeout = DefaultHealthTimeout
	}
	if cfg.HealthPollInterval <= 0 {
		cfg.HealthPollInterval = DefaultHealthPollInterval
	}
	if cfg.SuspendTimeout <= 0 {
		cfg.SuspendTimeout = DefaultSuspendTimeout
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	client := cfg.Client
	if client == nil {
		client = &AgentClient{
			BaseURL:   cfg.AgentBaseURL,
			AuthToken: cfg.AgentToken,
		}
	}
	return &VMController{
		cfg:    cfg,
		client: client,
		logger: logger,
	}, nil
}

// VMRAMBytes returns the profile-governed VM guest RAM bytes from limits.Caps (0 when VM disallowed).
func (c *VMController) VMRAMBytes() uint64 {
	if !c.cfg.Caps.WindowsVMOnHub() {
		return 0
	}
	return c.cfg.Caps.WindowsVMRAMBytes()
}

// RunVMJob executes a Windows job inside the hub's Windows VM and guarantees VM suspension afterwards.
func (c *VMController) RunVMJob(ctx context.Context, req JobRequest, srcTarGz io.Reader, hooks RunHooks) (*JobResult, error) {
	// 1. Enforce hub profile caps strictly from limits.Caps (Master Plan Part 21.5, R46).
	if !c.cfg.Caps.WindowsVMOnHub() || c.cfg.Caps.WindowsVMRAMBytes() == 0 {
		return nil, &ReasonError{
			Reason:  ReasonNoWindowsBuilder,
			Message: fmt.Sprintf("Windows VM is not available on profile %q (%s)", c.cfg.Caps.Name(), c.cfg.Caps.DiskClass()),
			Hint:    "Add a Windows build node or a cloud runner in Admin > Hub and operations > Queue and nodes.",
			Cause:   ErrNoWindowsBuilder,
		}
	}
	if c.cfg.Hypervisor == nil {
		return nil, c.failVMUnavailable(ctx, req.JobID, "resume", errors.New("VM hypervisor is not configured"))
	}

	ramBytes := c.cfg.Caps.WindowsVMRAMBytes()
	c.logger.Info("winbuild: resuming Windows VM",
		"job_id", req.JobID,
		"profile", c.cfg.Caps.Name(),
		"ram_mib", ramBytes>>20,
		"vm_path", c.cfg.VMPath,
	)

	// 2. Resume VM with exact profile RAM cap (4 GiB standard, 6 GiB plus).
	if err := c.cfg.Hypervisor.Resume(ctx, c.cfg.VMPath, ramBytes); err != nil {
		return nil, c.failVMUnavailable(ctx, req.JobID, "resume", err)
	}

	// 3. Guarantee VM suspension AFTER every attempt (success, failure, health timeout, or cancel).
	var suspendErr error
	defer func() {
		suspCtx, cancel := context.WithTimeout(context.Background(), c.cfg.SuspendTimeout)
		defer cancel()
		if serr := c.cfg.Hypervisor.Suspend(suspCtx, c.cfg.VMPath); serr != nil {
			suspendErr = serr
			c.logger.Error("winbuild: suspend Windows VM failed",
				"job_id", req.JobID, "vm_path", c.cfg.VMPath, "err", serr)
		} else {
			c.logger.Info("winbuild: suspended Windows VM", "job_id", req.JobID, "vm_path", c.cfg.VMPath)
		}
	}()

	// 4. Wait for guild-winagent `/healthz` (<= 90 s).
	if _, err := c.client.WaitHealthy(ctx, c.cfg.HealthTimeout, c.cfg.HealthPollInterval); err != nil {
		return nil, c.failVMUnavailable(ctx, req.JobID, "healthz", err)
	}

	// Auto-clear any prior `node_unhealthy` alert on `windows-vm` once healthy again.
	if c.cfg.Alerts != nil {
		if clearer, ok := c.cfg.Alerts.(VMAlertClearer); ok {
			_ = clearer.Clear(ctx, AlertKindNodeUnhealthy+":"+AlertSubjectWindowsVM)
		}
	}

	// 5. Run the job via winagent HTTP/TLS client, streaming logs & fetching verified artifacts.
	res, err := c.client.RunJob(ctx, req, srcTarGz, hooks)
	if res != nil {
		// Best-effort cleanup of retained artifact copy inside VM after hub downloaded artifacts.
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = c.client.CleanupJob(cleanCtx, res.JobID)
		cancel()
	}
	if err != nil {
		return res, err
	}
	if suspendErr != nil {
		return res, suspendErr
	}
	return res, nil
}

func (c *VMController) failVMUnavailable(ctx context.Context, jobID, stage string, cause error) error {
	c.logger.Error("winbuild: Windows VM unavailable",
		"job_id", jobID,
		"stage", stage,
		"profile", c.cfg.Caps.Name(),
		"err", cause,
	)

	if c.cfg.Alerts != nil {
		alert := VMAlert{
			Kind:       AlertKindNodeUnhealthy,
			Severity:   "warning",
			Source:     "guild-buildd",
			SubjectRef: AlertSubjectWindowsVM,
			TitleKey:   "alert.kind.node_unhealthy",
			DedupeKey:  AlertKindNodeUnhealthy + ":" + AlertSubjectWindowsVM,
			Params: map[string]any{
				"subject":  AlertSubjectWindowsVM,
				"reason":   ReasonWindowsVMUnavailable,
				"stage":    stage,
				"job_id":   jobID,
				"profile":  string(c.cfg.Caps.Name()),
				"ram_mib":  c.cfg.Caps.WindowsVMRAMBytes() >> 20,
				"vm_path":  c.cfg.VMPath,
				"error":    cause.Error(),
				"node_os":  "windows",
				"node_tag": "hub-vm",
			},
		}
		if aerr := c.cfg.Alerts.Raise(ctx, alert); aerr != nil {
			c.logger.Warn("winbuild: raise node_unhealthy alert for windows-vm failed", "err", aerr)
		}
	}

	return &ReasonError{
		Reason:  ReasonWindowsVMUnavailable,
		Message: fmt.Sprintf("Windows VM %s failed: %v", stage, cause),
		Cause:   errors.Join(ErrWindowsVMUnavailable, cause),
	}
}

// FusionHypervisor controls a VMware Fusion Windows 11 VM via `vmrun` (Dev Plan §4.6).
type FusionHypervisor struct {
	VMRunBin string
	RunCmd   CmdRunner
}

var reVMXMemsize = regexp.MustCompile(`(?m)^memsize\s*=\s*"[^"]*"\s*$`)

// Resume updates `memsize` in the `.vmx` file (when it exists) to ramBytes MiB and starts headless.
func (h *FusionHypervisor) Resume(ctx context.Context, vmPath string, ramBytes uint64) error {
	if strings.TrimSpace(vmPath) == "" {
		return errors.New("winbuild: vmrun requires a non-empty .vmx path")
	}
	if ramBytes > 0 {
		if err := setVMXMemsize(vmPath, ramBytes>>20); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("winbuild: configure VM RAM in %q: %w", vmPath, err)
		}
	}
	bin := strings.TrimSpace(h.VMRunBin)
	if bin == "" {
		bin = "vmrun"
	}
	runner := h.RunCmd
	if runner == nil {
		runner = defaultProbeCmdRunner
	}
	out, err := runner(ctx, bin, "-T", "fusion", "start", vmPath, "nogui")
	if err != nil {
		return fmt.Errorf("vmrun start failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Suspend suspends the VMware Fusion VM cleanly.
func (h *FusionHypervisor) Suspend(ctx context.Context, vmPath string) error {
	bin := strings.TrimSpace(h.VMRunBin)
	if bin == "" {
		bin = "vmrun"
	}
	runner := h.RunCmd
	if runner == nil {
		runner = defaultProbeCmdRunner
	}
	out, err := runner(ctx, bin, "-T", "fusion", "suspend", vmPath)
	if err != nil {
		return fmt.Errorf("vmrun suspend failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func setVMXMemsize(vmxPath string, ramMiB uint64) error {
	raw, err := os.ReadFile(vmxPath)
	if err != nil {
		return err
	}
	line := fmt.Sprintf(`memsize = "%s"`, strconv.FormatUint(ramMiB, 10))
	text := string(raw)
	if reVMXMemsize.MatchString(text) {
		text = reVMXMemsize.ReplaceAllString(text, line)
	} else {
		if !strings.HasSuffix(text, "\n") && len(text) > 0 {
			text += "\n"
		}
		text += line + "\n"
	}
	return os.WriteFile(vmxPath, []byte(text), 0o600)
}

// ParallelsHypervisor controls a Parallels Desktop Windows 11 VM via `prlctl` (Dev Plan §4.6).
type ParallelsHypervisor struct {
	PrlctlBin string
	RunCmd    CmdRunner
}

// Resume sets the VM guest RAM to ramBytes MiB and resumes the Parallels VM.
func (h *ParallelsHypervisor) Resume(ctx context.Context, vmName string, ramBytes uint64) error {
	if strings.TrimSpace(vmName) == "" {
		return errors.New("winbuild: prlctl requires a non-empty VM name")
	}
	bin := strings.TrimSpace(h.PrlctlBin)
	if bin == "" {
		bin = "prlctl"
	}
	runner := h.RunCmd
	if runner == nil {
		runner = defaultProbeCmdRunner
	}
	if ramBytes > 0 {
		ramMiB := strconv.FormatUint(ramBytes>>20, 10)
		// Best-effort memsize adjustment (ignored if VM is currently suspended rather than stopped).
		_, _ = runner(ctx, bin, "set", vmName, "--memsize", ramMiB)
	}
	out, err := runner(ctx, bin, "resume", vmName)
	if err != nil {
		// Fall back to `prlctl start` when VM is stopped rather than suspended.
		if out2, err2 := runner(ctx, bin, "start", vmName); err2 != nil {
			return fmt.Errorf("prlctl resume/start failed: %w (%s / %s)", err2, strings.TrimSpace(string(out)), strings.TrimSpace(string(out2)))
		}
	}
	return nil
}

// Suspend suspends the Parallels Desktop VM cleanly.
func (h *ParallelsHypervisor) Suspend(ctx context.Context, vmName string) error {
	bin := strings.TrimSpace(h.PrlctlBin)
	if bin == "" {
		bin = "prlctl"
	}
	runner := h.RunCmd
	if runner == nil {
		runner = defaultProbeCmdRunner
	}
	out, err := runner(ctx, bin, "suspend", vmName)
	if err != nil {
		return fmt.Errorf("prlctl suspend failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Ensure exec import stays used cleanly across build configurations.
var _ = exec.ErrNotFound
