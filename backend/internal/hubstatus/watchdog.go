package hubstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Default external watchdog timings (Master Plan 11.5, C23).
const (
	DefaultWatchdogPollInterval   = 60 * time.Second
	DefaultWatchdogOfflineAfter   = 5 * time.Minute
	DefaultWatchdogRepeatInterval = 30 * time.Minute
	DefaultWatchdogRosterRefresh  = 1 * time.Hour
	DefaultWatchdogHTTPTimeout    = 10 * time.Second
)

// WatchdogConfig configures the external hub watchdog (`guildctl watchdog`).
type WatchdogConfig struct {
	HubURL                string
	WebhookURL            string
	RosterURL             string // optional; defaults to <HubURL>/rpc/guildhall.v1.AdminService/GetOnDutyNow when Token is set
	Token                 string // optional watchdog bearer token (scope onduty.read); never logged
	RosterCachePath       string
	StateFilePath         string
	AdminsGroupID         string
	PollInterval          time.Duration // default 60 s
	OfflineAfter          time.Duration // default 5 min
	RepeatInterval        time.Duration // default 30 min; < 0 disables repeat alerts while down
	RosterRefreshInterval time.Duration // default 1 h
	HTTPTimeout           time.Duration // default 10 s
	HTTPClient            *http.Client
	Now                   func() time.Time
	Logger                *slog.Logger
}

// WatchdogRosterCache is the on-disk snapshot refreshed while the hub is reachable so offline alerts
// still mention the current on-duty person and admins' group (Master Plan 11.5, C23).
type WatchdogRosterCache struct {
	FetchedAt        int64         `json:"fetched_at"` // ms UTC
	RosterConfigured bool          `json:"roster_configured"`
	Primary          *OnDutyPerson `json:"primary,omitempty"`
	Backup           *OnDutyPerson `json:"backup,omitempty"`
	AdminsGroupID    string        `json:"admins_group_id,omitempty"`
}

// WatchdogState tracks continuous downtime and alert deduplication across ticks and --once invocations.
type WatchdogState struct {
	DownSince          time.Time `json:"down_since,omitempty"`
	OfflineAlertSent   bool      `json:"offline_alert_sent"`
	LastOfflineAlertAt time.Time `json:"last_offline_alert_at,omitempty"`
	BatteryAlertSent   bool      `json:"battery_alert_sent"`
	LastHealthyAt      time.Time `json:"last_healthy_at,omitempty"`
	LastRosterFetchAt  time.Time `json:"last_roster_fetch_at,omitempty"`
}

// HealthPowerPayload is the optional C23 `power` object in GET /healthz.
type HealthPowerPayload struct {
	State       string `json:"state"`
	OnBattery   bool   `json:"on_battery,omitempty"`
	Percent     int32  `json:"percent,omitempty"`
	MinutesLeft int32  `json:"minutes_left,omitempty"`
}

// HealthzPayload is the JSON returned by guildd GET /healthz (backwards-compatible with api.HealthResponse).
type HealthzPayload struct {
	Status     string              `json:"status"`
	BootID     string              `json:"boot_id,omitempty"`
	Version    string              `json:"version,omitempty"`
	Recovering bool                `json:"recovering,omitempty"`
	Draining   bool                `json:"draining,omitempty"`
	Power      *HealthPowerPayload `json:"power,omitempty"`
}

// WatchdogTickResult describes the outcome of a single poll tick.
type WatchdogTickResult struct {
	Reachable       bool
	OfflineAlerted  bool
	RecoveryAlerted bool
	BatteryAlerted  bool
	RosterRefreshed bool
	DownDuration    time.Duration
	ProbeError      string
}

// Watchdog polls a hub's /healthz endpoint, caches on-duty roster snapshots, and posts deduplicated
// bilingual offline / recovery / on-battery notices to a Feishu bot webhook.
type Watchdog struct {
	cfg    WatchdogConfig
	client *http.Client
	now    func() time.Time
	log    *slog.Logger

	mu     sync.Mutex
	state  WatchdogState
	roster WatchdogRosterCache
}

// NewWatchdog validates cfg and returns a ready-to-poll Watchdog.
func NewWatchdog(cfg WatchdogConfig) (*Watchdog, error) {
	cfg.HubURL = strings.TrimRight(strings.TrimSpace(cfg.HubURL), "/")
	cfg.WebhookURL = strings.TrimSpace(cfg.WebhookURL)
	if cfg.HubURL == "" {
		return nil, errors.New("watchdog: hub URL is required")
	}
	if cfg.WebhookURL == "" {
		return nil, errors.New("watchdog: webhook URL is required")
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultWatchdogPollInterval
	}
	if cfg.OfflineAfter <= 0 {
		cfg.OfflineAfter = DefaultWatchdogOfflineAfter
	}
	if cfg.RepeatInterval == 0 {
		cfg.RepeatInterval = DefaultWatchdogRepeatInterval
	}
	if cfg.RosterRefreshInterval <= 0 {
		cfg.RosterRefreshInterval = DefaultWatchdogRosterRefresh
	}
	if cfg.HTTPTimeout <= 0 {
		cfg.HTTPTimeout = DefaultWatchdogHTTPTimeout
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: cfg.HTTPTimeout}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	w := &Watchdog{
		cfg:    cfg,
		client: client,
		now:    nowFn,
		log:    log,
	}
	// Load any pre-existing state and roster cache from disk (best effort).
	if cfg.StateFilePath != "" {
		if st, err := loadWatchdogState(cfg.StateFilePath); err == nil {
			w.state = st
		}
	}
	if cfg.RosterCachePath != "" {
		if rc, err := loadRosterCache(cfg.RosterCachePath); err == nil {
			w.roster = rc
		}
	}
	if cfg.AdminsGroupID != "" && w.roster.AdminsGroupID == "" {
		w.roster.AdminsGroupID = cfg.AdminsGroupID
	}
	return w, nil
}

// State returns a snapshot of the watchdog's internal state.
func (w *Watchdog) State() WatchdogState {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state
}

// CachedRoster returns the most recently loaded/fetched on-duty roster snapshot.
func (w *Watchdog) CachedRoster() WatchdogRosterCache {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.roster
}

// Run polls immediately and then every PollInterval until ctx is cancelled.
func (w *Watchdog) Run(ctx context.Context) error {
	_, _ = w.Tick(ctx)
	ticker := time.NewTicker(w.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			_, _ = w.Tick(ctx)
		}
	}
}

// Tick performs one /healthz check, updates roster cache when healthy, and dispatches deduplicated
// offline, recovery, or on-battery webhook alerts.
func (w *Watchdog) Tick(ctx context.Context) (WatchdogTickResult, error) {
	now := w.now().UTC()
	health, probeErr := w.probeHealthz(ctx)

	var res WatchdogTickResult
	if probeErr == nil {
		res.Reachable = true
		w.handleHealthy(ctx, now, health, &res)
	} else {
		res.Reachable = false
		res.ProbeError = probeErr.Error()
		w.handleUnreachable(ctx, now, probeErr, &res)
	}

	if w.cfg.StateFilePath != "" {
		w.mu.Lock()
		st := w.state
		w.mu.Unlock()
		if err := saveJSONAtomic(w.cfg.StateFilePath, st); err != nil {
			w.log.Warn("watchdog: persist state file failed", "path", w.cfg.StateFilePath, "err", err)
		}
	}
	return res, probeErr
}

func (w *Watchdog) handleHealthy(ctx context.Context, now time.Time, health HealthzPayload, res *WatchdogTickResult) {
	w.mu.Lock()
	wasAlerted := w.state.OfflineAlertSent
	downSince := w.state.DownSince
	needRoster := w.shouldRefreshRosterLocked(now)
	batterySent := w.state.BatteryAlertSent
	w.state.LastHealthyAt = now
	w.mu.Unlock()

	if needRoster {
		if refreshed, err := w.refreshRoster(ctx, now); err != nil {
			w.log.Warn("watchdog: roster refresh failed", "err", err)
		} else if refreshed {
			res.RosterRefreshed = true
		}
	}

	if wasAlerted {
		downtime := now.Sub(downSince)
		if downtime < 0 {
			downtime = 0
		}
		roster := w.loadLatestRoster()
		payload := buildRecoveryWebhookPayload(w.cfg.HubURL, now, downtime, roster)
		if err := w.postWebhook(ctx, payload); err != nil {
			w.log.Error("watchdog: post recovery webhook failed", "err", err)
		} else {
			res.RecoveryAlerted = true
			w.mu.Lock()
			w.state.OfflineAlertSent = false
			w.state.DownSince = time.Time{}
			w.state.LastOfflineAlertAt = time.Time{}
			w.mu.Unlock()
		}
	} else {
		w.mu.Lock()
		w.state.DownSince = time.Time{}
		w.mu.Unlock()
	}

	// Master Plan C23: post "Guild Hall is on battery" once per battery episode when /healthz reports it.
	onBattery := health.Power != nil && (health.Power.OnBattery ||
		health.Power.State == "on_battery" ||
		health.Power.State == "draining" ||
		health.Power.State == "flushing")
	if onBattery && !batterySent {
		roster := w.loadLatestRoster()
		payload := buildOnBatteryWebhookPayload(w.cfg.HubURL, now, *health.Power, roster)
		if err := w.postWebhook(ctx, payload); err != nil {
			w.log.Error("watchdog: post on-battery webhook failed", "err", err)
		} else {
			res.BatteryAlerted = true
			w.mu.Lock()
			w.state.BatteryAlertSent = true
			w.mu.Unlock()
		}
	} else if !onBattery && batterySent {
		w.mu.Lock()
		w.state.BatteryAlertSent = false
		w.mu.Unlock()
	}
}

func (w *Watchdog) handleUnreachable(ctx context.Context, now time.Time, probeErr error, res *WatchdogTickResult) {
	w.mu.Lock()
	if w.state.DownSince.IsZero() {
		w.state.DownSince = now
	}
	downSince := w.state.DownSince
	elapsed := now.Sub(downSince)
	res.DownDuration = elapsed

	shouldSend := false
	if elapsed >= w.cfg.OfflineAfter {
		if !w.state.OfflineAlertSent {
			shouldSend = true
		} else if w.cfg.RepeatInterval > 0 && now.Sub(w.state.LastOfflineAlertAt) >= w.cfg.RepeatInterval {
			shouldSend = true
		}
	}
	w.mu.Unlock()

	if !shouldSend {
		return
	}

	roster := w.loadLatestRoster()
	payload := buildOfflineWebhookPayload(w.cfg.HubURL, downSince, elapsed, probeErr.Error(), roster)
	if err := w.postWebhook(ctx, payload); err != nil {
		w.log.Error("watchdog: post offline webhook failed", "err", err)
		return
	}

	res.OfflineAlerted = true
	w.mu.Lock()
	w.state.OfflineAlertSent = true
	w.state.LastOfflineAlertAt = now
	w.mu.Unlock()
}

func (w *Watchdog) shouldRefreshRosterLocked(now time.Time) bool {
	if w.cfg.RosterURL == "" && w.cfg.Token == "" {
		return false
	}
	if w.state.LastRosterFetchAt.IsZero() {
		return true
	}
	return now.Sub(w.state.LastRosterFetchAt) >= w.cfg.RosterRefreshInterval
}

func (w *Watchdog) loadLatestRoster() WatchdogRosterCache {
	if w.cfg.RosterCachePath != "" {
		if diskCache, err := loadRosterCache(w.cfg.RosterCachePath); err == nil {
			w.mu.Lock()
			if w.cfg.AdminsGroupID != "" && diskCache.AdminsGroupID == "" {
				diskCache.AdminsGroupID = w.cfg.AdminsGroupID
			}
			w.roster = diskCache
			w.mu.Unlock()
			return diskCache
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.roster
	if w.cfg.AdminsGroupID != "" && out.AdminsGroupID == "" {
		out.AdminsGroupID = w.cfg.AdminsGroupID
	}
	return out
}

func (w *Watchdog) probeHealthz(ctx context.Context) (HealthzPayload, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.cfg.HubURL+"/healthz", nil)
	if err != nil {
		return HealthzPayload{}, fmt.Errorf("build healthz request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := w.client.Do(req)
	if err != nil {
		return HealthzPayload{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusOK {
		return HealthzPayload{}, fmt.Errorf("healthz HTTP %d", resp.StatusCode)
	}
	var payload HealthzPayload
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &payload); err != nil {
			return HealthzPayload{}, fmt.Errorf("decode healthz JSON: %w", err)
		}
	}
	if strings.EqualFold(payload.Status, "unavailable") {
		return payload, errors.New("hub reported status unavailable")
	}
	return payload, nil
}

func (w *Watchdog) refreshRoster(ctx context.Context, now time.Time) (bool, error) {
	targetURL := strings.TrimSpace(w.cfg.RosterURL)
	useConnectRPC := false
	if targetURL == "" {
		if w.cfg.Token == "" {
			return false, nil
		}
		targetURL = w.cfg.HubURL + "/rpc/guildhall.v1.AdminService/GetOnDutyNow"
		useConnectRPC = true
	}

	var (
		req *http.Request
		err error
	)
	if useConnectRPC {
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, targetURL, strings.NewReader("{}"))
		if err != nil {
			return false, err
		}
		req.Header.Set("Content-Type", "application/json")
	} else {
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return false, err
		}
	}
	req.Header.Set("Accept", "application/json")
	if w.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+w.cfg.Token)
	}

	resp, err := w.client.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return false, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("roster fetch HTTP %d", resp.StatusCode)
	}

	parsed, err := parseRosterResponse(raw)
	if err != nil {
		return false, err
	}
	parsed.FetchedAt = now.UnixMilli()

	w.mu.Lock()
	if parsed.AdminsGroupID == "" {
		if w.cfg.AdminsGroupID != "" {
			parsed.AdminsGroupID = w.cfg.AdminsGroupID
		} else {
			parsed.AdminsGroupID = w.roster.AdminsGroupID
		}
	}
	w.roster = parsed
	w.state.LastRosterFetchAt = now
	w.mu.Unlock()

	if w.cfg.RosterCachePath != "" {
		if err := saveJSONAtomic(w.cfg.RosterCachePath, parsed); err != nil {
			return false, fmt.Errorf("save roster cache: %w", err)
		}
	}
	return true, nil
}

// parseRosterResponse accepts either Connect JSON GetOnDutyNowResponse (camelCase or snake_case)
// or a flat WatchdogRosterCache JSON payload.
func parseRosterResponse(raw []byte) (WatchdogRosterCache, error) {
	type wirePerson struct {
		MemberID     string `json:"member_id"`
		MemberIDCam  string `json:"memberId"`
		Name         string `json:"name"`
		FeishuOpenID string `json:"feishu_open_id"`
		OpenIDCam    string `json:"feishuOpenId"`
		Until        int64  `json:"until"`
	}
	toPerson := func(p *wirePerson) *OnDutyPerson {
		if p == nil {
			return nil
		}
		mid := p.MemberID
		if mid == "" {
			mid = p.MemberIDCam
		}
		oid := p.FeishuOpenID
		if oid == "" {
			oid = p.OpenIDCam
		}
		if mid == "" && p.Name == "" && oid == "" {
			return nil
		}
		return &OnDutyPerson{
			MemberID:     mid,
			Name:         p.Name,
			FeishuOpenID: oid,
			Until:        p.Until,
		}
	}
	type wireOnDuty struct {
		Primary           *wirePerson `json:"primary"`
		Backup            *wirePerson `json:"backup"`
		RosterConfigured  bool        `json:"roster_configured"`
		RosterConfCam     bool        `json:"rosterConfigured"`
		AdminsGroupID     string      `json:"admins_group_id"`
		AdminsGroupIDCam  string      `json:"adminsGroupId"`
		PrimaryOpenIDHint string      `json:"primary_feishu_open_id"`
		BackupOpenIDHint  string      `json:"backup_feishu_open_id"`
	}
	var env struct {
		OnDuty    *wireOnDuty `json:"on_duty"`
		OnDutyCam *wireOnDuty `json:"onDuty"`
		wireOnDuty
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return WatchdogRosterCache{}, fmt.Errorf("decode roster response: %w", err)
	}
	src := &env.wireOnDuty
	if env.OnDuty != nil {
		src = env.OnDuty
	} else if env.OnDutyCam != nil {
		src = env.OnDutyCam
	}
	out := WatchdogRosterCache{
		RosterConfigured: src.RosterConfigured || src.RosterConfCam,
		Primary:          toPerson(src.Primary),
		Backup:           toPerson(src.Backup),
		AdminsGroupID:    src.AdminsGroupID,
	}
	if out.AdminsGroupID == "" {
		out.AdminsGroupID = src.AdminsGroupIDCam
	}
	if out.Primary != nil && out.Primary.FeishuOpenID == "" && src.PrimaryOpenIDHint != "" {
		out.Primary.FeishuOpenID = src.PrimaryOpenIDHint
	}
	if out.Backup != nil && out.Backup.FeishuOpenID == "" && src.BackupOpenIDHint != "" {
		out.Backup.FeishuOpenID = src.BackupOpenIDHint
	}
	return out, nil
}

func (w *Watchdog) postWebhook(ctx context.Context, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal webhook payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.cfg.WebhookURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build webhook request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8192))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// Feishu custom bot webhook payload (`msg_type: "post"`, bilingual `en_us` + `zh_cn`).
type feishuWebhookPost struct {
	MsgType string                   `json:"msg_type"`
	Content feishuWebhookPostContent `json:"content"`
}

type feishuWebhookPostContent struct {
	Post map[string]feishuPostLocale `json:"post"`
}

type feishuPostLocale struct {
	Title   string              `json:"title"`
	Content [][]feishuPostBlock `json:"content"`
}

type feishuPostBlock struct {
	Tag      string `json:"tag"`
	Text     string `json:"text,omitempty"`
	UserID   string `json:"user_id,omitempty"`
	UserName string `json:"user_name,omitempty"`
}

func buildMentionLine(roster WatchdogRosterCache, zh bool) []feishuPostBlock {
	var line []feishuPostBlock
	if roster.Primary != nil && roster.Primary.FeishuOpenID != "" {
		line = append(line, feishuPostBlock{
			Tag:      "at",
			UserID:   roster.Primary.FeishuOpenID,
			UserName: roster.Primary.Name,
		})
		line = append(line, feishuPostBlock{Tag: "text", Text: " "})
	}
	if roster.Backup != nil && roster.Backup.FeishuOpenID != "" {
		line = append(line, feishuPostBlock{
			Tag:      "at",
			UserID:   roster.Backup.FeishuOpenID,
			UserName: roster.Backup.Name,
		})
		line = append(line, feishuPostBlock{Tag: "text", Text: " "})
	}

	primaryName := "none"
	if roster.Primary != nil && roster.Primary.Name != "" {
		primaryName = roster.Primary.Name
	}
	backupName := "none"
	if roster.Backup != nil && roster.Backup.Name != "" {
		backupName = roster.Backup.Name
	}
	group := roster.AdminsGroupID
	if group == "" {
		group = "admins"
	}

	if zh {
		line = append(line, feishuPostBlock{
			Tag:  "text",
			Text: fmt.Sprintf("当前值班主负责人：%s（备班：%s）· 管理员群：%s", primaryName, backupName, group),
		})
	} else {
		line = append(line, feishuPostBlock{
			Tag:  "text",
			Text: fmt.Sprintf("On-duty primary: %s (backup: %s) · Admins group: %s", primaryName, backupName, group),
		})
	}
	return line
}

func buildOfflineWebhookPayload(hubURL string, downSince time.Time, elapsed time.Duration, lastErr string, roster WatchdogRosterCache) feishuWebhookPost {
	mins := int(elapsed.Minutes())
	if mins < 1 {
		mins = 1
	}
	sinceStr := downSince.UTC().Format(time.RFC3339)
	return feishuWebhookPost{
		MsgType: "post",
		Content: feishuWebhookPostContent{
			Post: map[string]feishuPostLocale{
				"en_us": {
					Title: "Guild Hall is offline",
					Content: [][]feishuPostBlock{
						{{Tag: "text", Text: fmt.Sprintf("Guild Hall is offline (%s) for %d min (since %s). Last check: %s.", hubURL, mins, sinceStr, lastErr)}},
						buildMentionLine(roster, false),
					},
				},
				"zh_cn": {
					Title: "Guild Hall 已离线",
					Content: [][]feishuPostBlock{
						{{Tag: "text", Text: fmt.Sprintf("Guild Hall 已离线（%s），已连续 %d 分钟无法访问（自 %s 起）。最近检查：%s。", hubURL, mins, sinceStr, lastErr)}},
						buildMentionLine(roster, true),
					},
				},
			},
		},
	}
}

func buildRecoveryWebhookPayload(hubURL string, recoveredAt time.Time, downtime time.Duration, roster WatchdogRosterCache) feishuWebhookPost {
	mins := int(downtime.Minutes())
	atStr := recoveredAt.UTC().Format(time.RFC3339)
	return feishuWebhookPost{
		MsgType: "post",
		Content: feishuWebhookPostContent{
			Post: map[string]feishuPostLocale{
				"en_us": {
					Title: "Guild Hall is back online",
					Content: [][]feishuPostBlock{
						{{Tag: "text", Text: fmt.Sprintf("Guild Hall is back online (%s) at %s after %d min downtime.", hubURL, atStr, mins)}},
						buildMentionLine(roster, false),
					},
				},
				"zh_cn": {
					Title: "Guild Hall 已恢复在线",
					Content: [][]feishuPostBlock{
						{{Tag: "text", Text: fmt.Sprintf("Guild Hall 已恢复在线（%s），恢复时间 %s，中断约 %d 分钟。", hubURL, atStr, mins)}},
						buildMentionLine(roster, true),
					},
				},
			},
		},
	}
}

func buildOnBatteryWebhookPayload(hubURL string, at time.Time, power HealthPowerPayload, roster WatchdogRosterCache) feishuWebhookPost {
	atStr := at.UTC().Format(time.RFC3339)
	return feishuWebhookPost{
		MsgType: "post",
		Content: feishuWebhookPostContent{
			Post: map[string]feishuPostLocale{
				"en_us": {
					Title: "Guild Hall is on battery",
					Content: [][]feishuPostBlock{
						{{Tag: "text", Text: fmt.Sprintf("Guild Hall is on battery (%s) at %s: state=%s battery=%d%% (%d min left).", hubURL, atStr, power.State, power.Percent, power.MinutesLeft)}},
						buildMentionLine(roster, false),
					},
				},
				"zh_cn": {
					Title: "Guild Hall 正在使用电池供电",
					Content: [][]feishuPostBlock{
						{{Tag: "text", Text: fmt.Sprintf("Guild Hall 正在使用电池供电（%s），时间 %s：状态=%s，电量=%d%%（约剩 %d 分钟）。", hubURL, atStr, power.State, power.Percent, power.MinutesLeft)}},
						buildMentionLine(roster, true),
					},
				},
			},
		},
	}
}

func loadRosterCache(path string) (WatchdogRosterCache, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return WatchdogRosterCache{}, err
	}
	var out WatchdogRosterCache
	if err := json.Unmarshal(raw, &out); err != nil {
		return WatchdogRosterCache{}, err
	}
	return out, nil
}

func loadWatchdogState(path string) (WatchdogState, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return WatchdogState{}, err
	}
	var out WatchdogState
	if err := json.Unmarshal(raw, &out); err != nil {
		return WatchdogState{}, err
	}
	return out, nil
}

func saveJSONAtomic(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".watchdog-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	keep = true
	return nil
}
