package hubstatus

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"strings"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
)

// LocalAdminConfig wires the loopback-only /local-admin emergency diagnostics and recovery console
// (Dev Plan §3.6, Master Plan C1, ADR 0235). It NEVER renders secret values or private-thread text.
type LocalAdminConfig struct {
	Aggregator  *Aggregator
	Audit       AuditVerifier
	Diagnostics LocalAdminDiagnosticsSource
	Drain       DrainController
	Emergency   LocalAdminEmergencyController
	Now         func() time.Time
}

// LocalAdminHandler serves /local-admin strictly to direct loopback connections.
type LocalAdminHandler struct {
	cfg  LocalAdminConfig
	tmpl *template.Template
	now  func() time.Time
}

// NewLocalAdminHandler constructs a loopback-enforced /local-admin http.Handler.
func NewLocalAdminHandler(cfg LocalAdminConfig) *LocalAdminHandler {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &LocalAdminHandler{
		cfg:  cfg,
		tmpl: template.Must(template.New("local-admin").Parse(localAdminHTMLTemplate)),
		now:  nowFn,
	}
}

// ServeHTTP enforces strict loopback + no-proxy-header validation before dispatching.
func (h *LocalAdminHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if reason, ok := checkLoopbackOnly(r); !ok {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"code":    "permission_denied",
			"reason":  "local_admin_loopback_only",
			"message": reason,
		})
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	path := strings.TrimSuffix(r.URL.Path, "/")
	switch path {
	case "", "/local-admin":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.serveOverview(w, r)
	case "/local-admin/status.json":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.serveStatusJSON(w, r)
	case "/local-admin/drain":
		h.serveDrain(w, r)
	case "/local-admin/drain/interrupt":
		h.serveDrainInterrupt(w, r)
	case "/local-admin/action":
		h.serveAction(w, r)
	default:
		http.NotFound(w, r)
	}
}

// checkLoopbackOnly enforces defense-in-depth loopback isolation: rejects any proxy / Tailscale Serve
// header and requires RemoteAddr to parse as a loopback IP (127.0.0.0/8 or ::1).
func checkLoopbackOnly(r *http.Request) (string, bool) {
	for k := range r.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "tailscale-user-") ||
			lk == "x-forwarded-for" ||
			lk == "x-forwarded-host" ||
			lk == "x-forwarded-proto" ||
			lk == "x-real-ip" ||
			lk == "forwarded" ||
			lk == "via" {
			if r.Header.Get(k) != "" {
				return fmt.Sprintf("local-admin refused forwarded request header %s", k), false
			}
		}
	}
	raw := strings.TrimSpace(r.RemoteAddr)
	if raw == "" {
		return "local-admin requires loopback peer address", false
	}
	host := raw
	if h, _, err := net.SplitHostPort(raw); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return "local-admin requires loopback peer address", false
	}
	return "", true
}

type localAdminSnapshot struct {
	GeneratedAt   string                   `json:"generated_at"`
	BootID        string                   `json:"boot_id"`
	Version       string                   `json:"version"`
	UptimeS       int64                    `json:"uptime_s"`
	Recovering    bool                     `json:"recovering"`
	SafeMode      bool                     `json:"safe_mode"`
	ProfileName   string                   `json:"profile_name"`
	ProfileKey    string                   `json:"profile_key"`
	ProfileForced bool                     `json:"profile_forced"`
	DiskClass     string                   `json:"disk_class"`
	MemPressure   string                   `json:"memory_pressure"`
	MemUsedMiB    uint64                   `json:"memory_used_mib"`
	MemTotalMiB   uint64                   `json:"memory_total_mib"`
	SwapUsedMiB   uint64                   `json:"swap_used_mib"`
	SwapTotalMiB  uint64                   `json:"swap_total_mib"`
	CompressedMiB uint64                   `json:"compressed_mib"`
	SwapTodayMiB  uint64                   `json:"swap_writes_today_mib"`
	SwapWearWarn  bool                     `json:"swap_wear_warning"`
	MemReasons    []string                 `json:"memory_reasons,omitempty"`
	DiskUsedPct   int                      `json:"disk_used_percent"`
	DiskFreeGiB   uint64                   `json:"disk_free_gib"`
	DiskLevel     int                      `json:"disk_level"`
	QueuePaused   bool                     `json:"queue_paused"`
	QueuePausedBy string                   `json:"queue_paused_by,omitempty"`
	QueueRunning  int32                    `json:"queue_running"`
	QueueQueued   int32                    `json:"queue_queued"`
	QueueP50Ms    int64                    `json:"queue_p50_wait_ms"`
	QueueP95Ms    int64                    `json:"queue_p95_wait_ms"`
	NodesOnline   int32                    `json:"nodes_online"`
	NodesTotal    int32                    `json:"nodes_total"`
	WindowState   string                   `json:"window_state"`
	WindowStart   string                   `json:"window_start,omitempty"`
	WindowEnd     string                   `json:"window_end,omitempty"`
	WindowManual  string                   `json:"window_manual_by,omitempty"`
	UPSState      string                   `json:"ups_state"`
	UPSPercent    int32                    `json:"ups_percent"`
	UPSMinLeft    int32                    `json:"ups_minutes_left"`
	KillSwitchOn  bool                     `json:"kill_switch_on"`
	KillScope     string                   `json:"kill_switch_scope,omitempty"`
	Drain         DrainStatus              `json:"drain"`
	AuditOK       bool                     `json:"audit_ok"`
	AuditChecked  int64                    `json:"audit_checked"`
	AuditLastSeq  int64                    `json:"audit_last_seq"`
	AuditHead     string                   `json:"audit_head,omitempty"`
	AuditError    string                   `json:"audit_error,omitempty"`
	Owner         LocalAdminOwnerInfo      `json:"owner"`
	OnDutyState   string                   `json:"on_duty_state"`
	OnDutyPrimary string                   `json:"on_duty_primary,omitempty"`
	OnDutyBackup  string                   `json:"on_duty_backup,omitempty"`
	AlertCounts   AlertCountsSnapshot      `json:"alert_counts"`
	OpenAlerts    []LocalAdminAlertSummary `json:"open_alerts,omitempty"`
	Degraded      []string                 `json:"degraded,omitempty"`
	FlashMessage  string                   `json:"flash_message,omitempty"`
	HasEmergency  bool                     `json:"-"`
	HasDrain      bool                     `json:"-"`
}

func (h *LocalAdminHandler) buildSnapshot(ctx context.Context, flash string) localAdminSnapshot {
	snap := localAdminSnapshot{
		GeneratedAt:  h.now().UTC().Format(time.RFC3339),
		OnDutyState:  RosterStateNone,
		UPSState:     "not_configured",
		WindowState:  "unspecified",
		MemPressure:  "normal",
		FlashMessage: flash,
		HasEmergency: h.cfg.Emergency != nil,
		HasDrain:     h.cfg.Drain != nil,
	}

	if h.cfg.Aggregator != nil {
		det := h.cfg.Aggregator.Details(ctx)
		snap.BootID = det.Runtime.BootID
		snap.Version = det.Runtime.GuilddVersion
		if !det.Runtime.StartedAt.IsZero() {
			if up := int64(h.now().Sub(det.Runtime.StartedAt).Seconds()); up > 0 {
				snap.UptimeS = up
			}
		}
		snap.Recovering = det.Recovering
		snap.SafeMode = det.Runtime.SafeMode

		snap.ProfileName = det.Profile.DisplayName
		if snap.ProfileName == "" {
			snap.ProfileName = string(det.Profile.Name)
		}
		snap.ProfileKey = string(det.Profile.Name)
		snap.ProfileForced = det.Profile.Forced
		snap.DiskClass = string(det.Disk.Class)

		snap.MemPressure = det.Memory.Level.String()
		snap.MemUsedMiB = det.Memory.UsedBytes >> 20
		snap.MemTotalMiB = det.Memory.TotalBytes >> 20
		snap.SwapUsedMiB = det.Memory.SwapUsedBytes >> 20
		snap.SwapTotalMiB = det.Memory.SwapTotalBytes >> 20
		snap.CompressedMiB = det.Memory.CompressedBytes >> 20
		snap.SwapTodayMiB = det.Memory.SwapWritesTodayBytes >> 20
		snap.SwapWearWarn = det.Memory.SwapWearWarning
		snap.MemReasons = det.Memory.Reasons

		snap.DiskUsedPct = det.Disk.UsedPercent
		snap.DiskFreeGiB = det.Disk.FreeBytes >> 30
		snap.DiskLevel = int(det.Disk.Level)

		snap.QueuePaused = det.Queue.Paused
		snap.QueuePausedBy = det.Queue.PausedBy
		snap.QueueRunning = det.Queue.RunningCount
		snap.QueueQueued = det.Queue.QueuedCount
		snap.QueueP50Ms = det.Queue.P50WaitMs
		snap.QueueP95Ms = det.Queue.P95WaitMs
		snap.NodesOnline = det.Queue.NodesOnline
		snap.NodesTotal = det.Queue.NodesTotal

		snap.WindowState = windowStateString(det.Window.State)
		snap.WindowStart = det.Window.Start
		snap.WindowEnd = det.Window.End
		if det.Window.Manual {
			snap.WindowManual = det.Window.ManualBy
		}

		snap.UPSState = upsStateString(det.Status.GetUps().GetState())
		snap.UPSPercent = det.UPS.Percent
		snap.UPSMinLeft = det.UPS.MinutesLeft

		snap.KillSwitchOn = det.KillSwitch.On
		snap.KillScope = det.KillSwitch.Scope

		snap.OnDutyState = det.OnDuty.RosterState
		if det.OnDuty.Primary != nil {
			snap.OnDutyPrimary = det.OnDuty.Primary.Name
		}
		if det.OnDuty.Backup != nil {
			snap.OnDutyBackup = det.OnDuty.Backup.Name
		}
		snap.AlertCounts = det.Alerts

		for _, r := range det.Status.GetDegraded() {
			snap.Degraded = append(snap.Degraded, r.GetKind().String())
		}
	}

	if h.cfg.Drain != nil {
		if ds, err := h.cfg.Drain.Status(ctx); err == nil {
			snap.Drain = ds
		}
	}

	if h.cfg.Audit != nil {
		rep, err := h.cfg.Audit.Verify(ctx)
		if err != nil {
			snap.AuditOK = false
			snap.AuditError = err.Error()
		} else {
			snap.AuditOK = rep.OK
			snap.AuditChecked = rep.Checked
			snap.AuditLastSeq = rep.LastSeq
			if len(rep.HeadHashHex) > 16 {
				snap.AuditHead = rep.HeadHashHex[:16]
			} else {
				snap.AuditHead = rep.HeadHashHex
			}
			if !rep.OK && rep.Mismatch != nil {
				snap.AuditError = fmt.Sprintf("seq %d (%s): %s", rep.Mismatch.Seq, rep.Mismatch.Kind, rep.Mismatch.Detail)
			}
		}
	} else {
		snap.AuditOK = true
	}

	if h.cfg.Diagnostics != nil {
		if owner, err := h.cfg.Diagnostics.HubOwner(ctx); err == nil {
			snap.Owner = owner
		}
		if open, err := h.cfg.Diagnostics.OpenAlerts(ctx, 25); err == nil {
			snap.OpenAlerts = open
		}
	}

	return snap
}

func (h *LocalAdminHandler) serveOverview(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		h.serveStatusJSON(w, r)
		return
	}
	snap := h.buildSnapshot(r.Context(), r.URL.Query().Get("msg"))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_ = h.tmpl.Execute(w, snap)
}

func (h *LocalAdminHandler) serveStatusJSON(w http.ResponseWriter, r *http.Request) {
	snap := h.buildSnapshot(r.Context(), "")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(snap)
}

type drainStartRequest struct {
	Reason   string `json:"reason"`
	TimeoutS int    `json:"timeout_s"`
}

func (h *LocalAdminHandler) serveDrain(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.cfg.Drain == nil {
		w.WriteHeader(http.StatusNotImplemented)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "drain controller not configured"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		ds, err := h.cfg.Drain.Status(r.Context())
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(ds)
	case http.MethodPost:
		var req drainStartRequest
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req)
		if req.Reason == "" {
			req.Reason = "upgrade"
		}
		var timeout time.Duration
		if req.TimeoutS > 0 {
			timeout = time.Duration(req.TimeoutS) * time.Second
		}
		ds, err := h.cfg.Drain.StartDrain(r.Context(), req.Reason, timeout)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(ds)
	case http.MethodDelete:
		ds, err := h.cfg.Drain.CancelDrain(r.Context())
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(ds)
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

type drainInterruptRequest struct {
	Reason string `json:"reason"`
}

func (h *LocalAdminHandler) serveDrainInterrupt(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h.cfg.Drain == nil {
		w.WriteHeader(http.StatusNotImplemented)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "drain controller not configured"})
		return
	}
	var req drainInterruptRequest
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req)
	if req.Reason == "" {
		req.Reason = "upgrade"
	}
	res, err := h.cfg.Drain.InterruptLiveTurns(r.Context(), req.Reason)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(res)
}

func (h *LocalAdminHandler) serveAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	act := r.FormValue("action")
	var flash string
	switch act {
	case "verify_audit":
		if h.cfg.Audit != nil {
			rep, err := h.cfg.Audit.Verify(r.Context())
			if err != nil {
				flash = "Audit check failed: " + err.Error()
			} else if rep.OK {
				flash = fmt.Sprintf("Audit chain OK (%d records)", rep.Checked)
			} else {
				flash = "Audit chain integrity mismatch detected"
			}
		} else {
			flash = "Audit verifier unavailable"
		}
	case "start_drain":
		if h.cfg.Drain != nil {
			if _, err := h.cfg.Drain.StartDrain(r.Context(), "local_admin", 10*time.Minute); err != nil {
				flash = "Drain start failed: " + err.Error()
			} else {
				flash = "Hub drain started"
			}
		}
	case "cancel_drain":
		if h.cfg.Drain != nil {
			if _, err := h.cfg.Drain.CancelDrain(r.Context()); err != nil {
				flash = "Drain cancel failed: " + err.Error()
			} else {
				flash = "Hub drain cancelled"
			}
		}
	case "toggle_kill_switch":
		if h.cfg.Emergency != nil {
			ks, err := h.cfg.Emergency.ToggleKillSwitch(r.Context(), "local-admin", "all")
			if err != nil {
				flash = "Kill switch toggle failed: " + err.Error()
			} else if ks.On {
				flash = "Kill switch ENABLED (scope=" + ks.Scope + ")"
			} else {
				flash = "Kill switch RELEASED"
			}
		}
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}

	snap := h.buildSnapshot(r.Context(), flash)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	w.WriteHeader(http.StatusOK)
	_ = h.tmpl.Execute(w, snap)
}

func windowStateString(s v1.WindowState) string {
	switch s {
	case v1.WindowState_WINDOW_STATE_NOT_NEEDED:
		return "not_needed"
	case v1.WindowState_WINDOW_STATE_DISABLED:
		return "disabled"
	case v1.WindowState_WINDOW_STATE_IDLE:
		return "idle"
	case v1.WindowState_WINDOW_STATE_SCHEDULED:
		return "scheduled"
	case v1.WindowState_WINDOW_STATE_DRAINING:
		return "draining"
	case v1.WindowState_WINDOW_STATE_ACTIVE:
		return "active"
	default:
		return "unspecified"
	}
}

// Ensure compile-time check that audit.VerifyReport stays referenced for AuditVerifier.
var _ audit.VerifyReport

const localAdminHTMLTemplate = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Guild Hall — Local Admin Console</title>
<style>
  body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; margin: 24px; color: #1c1917; background: #fafaf9; max-width: 960px; }
  h1 { font-size: 20px; margin: 0 0 8px 0; }
  h2 { font-size: 15px; margin: 20px 0 8px 0; border-bottom: 1px solid #d6d3d1; padding-bottom: 4px; }
  .meta { font-size: 12px; color: #57534e; margin-bottom: 16px; }
  .grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(260px, 1fr)); gap: 12px; }
  .card { background: #fff; border: 1px solid #e7e5e4; border-radius: 6px; padding: 12px; }
  .kv { display: flex; justify-content: space-between; font-size: 13px; padding: 3px 0; gap: 12px; }
  .kv span:first-child { color: #57534e; }
  .badge { display: inline-block; padding: 2px 6px; border-radius: 4px; font-size: 12px; font-weight: 600; background: #e7e5e4; }
  .ok { background: #dcfce7; color: #166534; }
  .warn { background: #fef3c7; color: #92400e; }
  .crit { background: #fee2e2; color: #991b1b; }
  .flash { background: #eff6ff; border: 1px solid #bfdbfe; padding: 8px 12px; border-radius: 6px; margin-bottom: 14px; font-size: 13px; }
  table { width: 100%; border-collapse: collapse; font-size: 13px; background: #fff; }
  th, td { text-align: left; padding: 6px 8px; border-bottom: 1px solid #e7e5e4; }
  form.inline { display: inline-block; margin-right: 8px; }
  button { padding: 6px 10px; border: 1px solid #a8a29e; border-radius: 4px; background: #fff; cursor: pointer; font-size: 13px; }
</style>
</head>
<body>
<h1>Guild Hall — Local Admin Console (Loopback Only)</h1>
<div class="meta">Generated {{.GeneratedAt}} · Boot {{.BootID}} · Version {{.Version}} · Uptime {{.UptimeS}}s</div>
{{if .FlashMessage}}<div class="flash">{{.FlashMessage}}</div>{{end}}

<div class="grid">
  <div class="card">
    <h2>Hub Health &amp; Profile</h2>
    <div class="kv"><span>Profile</span><span>{{.ProfileName}} ({{.ProfileKey}}){{if .ProfileForced}} [forced]{{end}}</span></div>
    <div class="kv"><span>Disk class</span><span>{{.DiskClass}}</span></div>
    <div class="kv"><span>Recovering</span><span>{{.Recovering}}</span></div>
    <div class="kv"><span>Safe mode</span><span>{{.SafeMode}}</span></div>
    <div class="kv"><span>Draining</span><span>{{.Drain.Draining}}{{if .Drain.Reason}} ({{.Drain.Reason}}){{end}}</span></div>
    <div class="kv"><span>Kill switch</span><span>{{if .KillSwitchOn}}<span class="badge crit">ON ({{.KillScope}})</span>{{else}}<span class="badge ok">OFF</span>{{end}}</span></div>
    {{if .Degraded}}<div class="kv"><span>Degraded</span><span>{{range .Degraded}}<span class="badge warn">{{.}}</span> {{end}}</span></div>{{end}}
  </div>

  <div class="card">
    <h2>Memory &amp; Disk</h2>
    <div class="kv"><span>Memory pressure</span><span class="badge {{if eq .MemPressure "critical"}}crit{{else if eq .MemPressure "warn"}}warn{{else}}ok{{end}}">{{.MemPressure}}</span></div>
    <div class="kv"><span>Memory used / total</span><span>{{.MemUsedMiB}} / {{.MemTotalMiB}} MiB</span></div>
    <div class="kv"><span>Swap used / total</span><span>{{.SwapUsedMiB}} / {{.SwapTotalMiB}} MiB</span></div>
    <div class="kv"><span>Compressed</span><span>{{.CompressedMiB}} MiB</span></div>
    <div class="kv"><span>Swap writes today</span><span>{{.SwapTodayMiB}} MiB{{if .SwapWearWarn}} <span class="badge warn">swap wear</span>{{end}}</span></div>
    <div class="kv"><span>Disk used / free</span><span>{{.DiskUsedPct}}% ({{.DiskFreeGiB}} GiB free, L{{.DiskLevel}})</span></div>
  </div>

  <div class="card">
    <h2>Queue, Window &amp; UPS</h2>
    <div class="kv"><span>Queue paused</span><span>{{.QueuePaused}}{{if .QueuePausedBy}} by {{.QueuePausedBy}}{{end}}</span></div>
    <div class="kv"><span>Jobs running / queued</span><span>{{.QueueRunning}} / {{.QueueQueued}}</span></div>
    <div class="kv"><span>Wait p50 / p95</span><span>{{.QueueP50Ms}} ms / {{.QueueP95Ms}} ms</span></div>
    <div class="kv"><span>Build nodes online</span><span>{{.NodesOnline}} / {{.NodesTotal}}</span></div>
    <div class="kv"><span>Window</span><span>{{.WindowState}}{{if .WindowStart}} ({{.WindowStart}}–{{.WindowEnd}}){{end}}{{if .WindowManual}} · manual by {{.WindowManual}}{{end}}</span></div>
    <div class="kv"><span>UPS</span><span>{{.UPSState}}{{if gt .UPSPercent 0}} ({{.UPSPercent}}%, {{.UPSMinLeft}} min){{end}}</span></div>
  </div>

  <div class="card">
    <h2>Audit Chain &amp; Contacts</h2>
    <div class="kv"><span>Audit chain</span><span>{{if .AuditOK}}<span class="badge ok">OK</span>{{else}}<span class="badge crit">FAILED</span>{{end}} ({{.AuditChecked}} rows, seq {{.AuditLastSeq}})</span></div>
    {{if .AuditHead}}<div class="kv"><span>Head hash</span><span><code>{{.AuditHead}}</code></span></div>{{end}}
    {{if .AuditError}}<div class="kv"><span>Audit error</span><span>{{.AuditError}}</span></div>{{end}}
    <div class="kv"><span>Hub owner</span><span>{{if .Owner.Name}}{{.Owner.Name}}{{else}}not initialized{{end}}</span></div>
    <div class="kv"><span>On-duty primary</span><span>{{if .OnDutyPrimary}}{{.OnDutyPrimary}}{{else}}none ({{.OnDutyState}}){{end}}</span></div>
    <div class="kv"><span>On-duty backup</span><span>{{if .OnDutyBackup}}{{.OnDutyBackup}}{{else}}none{{end}}</span></div>
    <div class="kv"><span>Active alerts</span><span>open={{.AlertCounts.Open}} crit={{.AlertCounts.Critical}} warn={{.AlertCounts.Warning}} unacked={{.AlertCounts.Unacknowledged}}</span></div>
  </div>
</div>

<h2>Open Alerts (Read-Only)</h2>
{{if .OpenAlerts}}
<table>
  <thead><tr><th>Severity</th><th>Kind</th><th>Source</th><th>Subject</th><th>Count</th><th>Acked</th></tr></thead>
  <tbody>
  {{range .OpenAlerts}}
    <tr><td>{{.Severity}}</td><td>{{.Kind}}</td><td>{{.Source}}</td><td>{{.SubjectRef}}</td><td>{{.Count}}</td><td>{{.Acked}}</td></tr>
  {{end}}
  </tbody>
</table>
{{else}}
<p class="meta">No open alerts.</p>
{{end}}

<h2>Local Emergency Controls</h2>
<div>
  <form class="inline" method="post" action="/local-admin/action">
    <input type="hidden" name="action" value="verify_audit">
    <button type="submit">Verify Audit Chain</button>
  </form>
  {{if .HasDrain}}
  {{if .Drain.Draining}}
  <form class="inline" method="post" action="/local-admin/action">
    <input type="hidden" name="action" value="cancel_drain">
    <button type="submit">Cancel Drain</button>
  </form>
  {{else}}
  <form class="inline" method="post" action="/local-admin/action">
    <input type="hidden" name="action" value="start_drain">
    <button type="submit">Start Hub Drain</button>
  </form>
  {{end}}
  {{end}}
  {{if .HasEmergency}}
  <form class="inline" method="post" action="/local-admin/action">
    <input type="hidden" name="action" value="toggle_kill_switch">
    <button type="submit">{{if .KillSwitchOn}}Release Kill Switch{{else}}Activate Kill Switch{{end}}</button>
  </form>
  {{end}}
</div>
</body>
</html>
`
