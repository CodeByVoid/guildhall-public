package wall

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Wall footer i18n keys matching i18n/messages/{en,zh-Hans}.yaml.
// ZERO clock literals appear in any template — all times come from live settings.ExclusiveWindow.
const (
	KeyWallFooterWindow       = "wall.footer.window"
	KeyWallFooterHeavyWaiting = "wall.footer.heavyWaiting"
	KeyWallFooterWindowActive = "wall.footer.windowActive"
	KeyWallFooterRunNow       = "wall.footer.runNow"
)

var wallFooterTemplatesEN = map[string]string{
	KeyWallFooterWindow:       "Heavy-job window {start}–{end}",
	KeyWallFooterHeavyWaiting: "Heavy jobs: window at {start} or a build node",
	KeyWallFooterWindowActive: "Heavy-job window until {end} ({countdown})",
	KeyWallFooterRunNow:       "Heavy jobs running now · started by {name} at {time}",
}

var wallFooterTemplatesZhHans = map[string]string{
	KeyWallFooterWindow:       "重型任务窗口 {start}–{end}",
	KeyWallFooterHeavyWaiting: "重型任务：等待 {start} 的窗口或构建节点",
	KeyWallFooterWindowActive: "重型任务窗口持续到 {end}（还有 {countdown}）",
	KeyWallFooterRunNow:       "重型任务正在运行 · 由 {name} 于 {time} 启动",
}

// EffectiveModeAt resolves a wall device's active display mode at time `now` in hub local time.
// ModeAmbient stays ambient all day; ModeFull and ModeSummary switch to ModeAmbient automatically
// during `[ambient_start, ambient_end)` (default 19:00..04:00 hub local time) when ambient_start
// is configured (Master Plan C33, Dev Plan §12.7).
func (s *Service) EffectiveModeAt(dev WallDevice, now time.Time) WallMode {
	if dev.Mode == ModeAmbient {
		return ModeAmbient
	}
	if dev.AmbientStart != nil && strings.TrimSpace(*dev.AmbientStart) != "" {
		if startMin, _, ok := ParseHHMM(*dev.AmbientStart); ok {
			local := now.In(s.loc)
			nowMin := local.Hour()*60 + local.Minute()
			if inMinuteRange(nowMin, startMin, s.ambientEndMin) {
				return ModeAmbient
			}
		}
	}
	if dev.Mode.Valid() {
		return dev.Mode
	}
	return ModeFull
}

func inMinuteRange(cur, start, end int) bool {
	if start == end {
		return false
	}
	if start < end {
		return cur >= start && cur < end
	}
	// Crosses midnight (e.g., 19:00..04:00).
	return cur >= start || cur < end
}

// GetSnapshot returns the current WallSnapshot and rich SnapshotDetail for a paired wall device,
// strictly enforcing D2 private-thread exclusion in SQL and per-device mode projection (WP-304).
func (s *Service) GetSnapshot(ctx context.Context, wallID string) (SnapshotDetail, error) {
	dev, err := s.GetWallDevice(ctx, wallID)
	if err != nil {
		return SnapshotDetail{}, err
	}
	if dev.Status == StatusRevoked {
		return SnapshotDetail{}, ErrDeviceRevoked
	}
	return s.BuildSnapshotForDevice(ctx, dev)
}

// GetWallPreview renders a low-frame-rate (1 fps) preview snapshot for P18 › Walls matching the
// selected device's exact scope and effective mode (or default Full / all shared projects when
// WallID is empty), including the `not_on_hub` indicator on an 8 GB baseline (`lean`) hub (WP-320).
func (s *Service) GetWallPreview(ctx context.Context, actorID string, in PreviewInput) (WallPreview, error) {
	if err := s.requireWallAdmin(ctx, actorID); err != nil {
		return WallPreview{}, err
	}

	now := s.now().UTC()
	nowMs := now.UnixMilli()

	var (
		dev       WallDevice
		devPtr    *WallDevice
		cacheKey  string
		devVer    int64
		hasDevice bool
	)
	wallID := strings.TrimSpace(in.WallID)
	if wallID != "" {
		loaded, err := s.GetWallDevice(ctx, wallID)
		if err != nil {
			return WallPreview{}, err
		}
		dev = loaded
		devCopy := loaded.Clone()
		devPtr = &devCopy
		cacheKey = actorID + "|" + wallID
		devVer = loaded.Version
		hasDevice = true
	} else {
		// C33: with no device selected, preview shows default Full mode for all shared projects.
		dev = WallDevice{
			ID:       "",
			Name:     DefaultWallName,
			Scope:    DefaultWallScope,
			Mode:     ModeFull,
			Language: DefaultLanguage,
		}
		cacheKey = actorID + "|__default__"
		devVer = 0
	}

	effMode := s.EffectiveModeAt(dev, now)
	curRev := s.sourceRev.Load()
	minIntMs := s.cfg.PreviewInterval.Milliseconds()

	s.mu.RLock()
	cached, ok := s.previewCache[cacheKey]
	s.mu.RUnlock()
	if ok &&
		cached.deviceVersion == devVer &&
		cached.sourceRev == curRev &&
		cached.effectiveMode == effMode &&
		nowMs-cached.renderedAt < minIntMs {
		out := cached.preview
		out.Cached = true
		out.RefreshAfterMs = minIntMs - (nowMs - cached.renderedAt)
		if out.RefreshAfterMs < 1 {
			out.RefreshAfterMs = 1
		}
		if out.Snapshot != nil {
			out.Snapshot = proto.Clone(out.Snapshot).(*v1.WallSnapshot)
		}
		return out, nil
	}

	detail, err := s.BuildSnapshotForDevice(ctx, dev)
	if err != nil {
		return WallPreview{}, err
	}

	notOnHub := !s.cfg.Caps.WallOnHub()
	noteKey := ""
	if notOnHub {
		noteKey = GuidanceKeyPreviewNotOnHub
	}

	preview := WallPreview{
		WallID:          wallID,
		Device:          devPtr,
		EffectiveMode:   detail.EffectiveMode,
		Snapshot:        detail.Snapshot,
		Detail:          &detail,
		NotOnHub:        notOnHub,
		NotOnHubNoteKey: noteKey,
		RecommendedFPS:  DefaultPreviewFPS,
		RefreshAfterMs:  minIntMs,
		Cached:          false,
		RenderedAt:      nowMs,
	}
	if !hasDevice {
		preview.WallID = ""
	}

	s.mu.Lock()
	s.previewCache[cacheKey] = previewCacheEntry{
		deviceVersion: devVer,
		sourceRev:     curRev,
		effectiveMode: effMode,
		renderedAt:    nowMs,
		preview:       preview,
	}
	s.mu.Unlock()

	return preview, nil
}

// BuildSnapshotForDevice queries SQLite with the D2 `visibility = 'shared'` hard barrier and
// projects the snapshot according to dev's effective mode (`full`, `summary`, or `ambient`),
// project scope, and language.
func (s *Service) BuildSnapshotForDevice(ctx context.Context, dev WallDevice) (SnapshotDetail, error) {
	now := s.now().UTC()
	nowMs := now.UnixMilli()
	effMode := s.EffectiveModeAt(dev, now)
	lang := NormalizeLanguage(dev.Language)
	scope, scopeIDs, err := NormalizeScope(dev.Scope, dev.ScopeProjectIDs)
	if err != nil {
		scope = DefaultWallScope
		scopeIDs = nil
	}
	return s.buildSnapshot(ctx, dev.Mode, effMode, scope, scopeIDs, lang, now, nowMs)
}

// buildBaseFullSnapshot constructs the shared-only (`visibility = 'shared'`, `scope = "all"`,
// C34-filtered) full snapshot broadcast on topic `wall` before per-subscriber mode/scope shaping.
func (s *Service) buildBaseFullSnapshot(ctx context.Context) (*v1.WallSnapshot, error) {
	now := s.now().UTC()
	detail, err := s.buildSnapshot(ctx, ModeFull, ModeFull, DefaultWallScope, nil, DefaultLanguage, now, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	return detail.Snapshot, nil
}

func (s *Service) buildSnapshot(
	ctx context.Context,
	configuredMode WallMode,
	effectiveMode WallMode,
	scope string,
	scopeIDs []string,
	lang string,
	now time.Time,
	nowMs int64,
) (SnapshotDetail, error) {
	if !configuredMode.Valid() {
		configuredMode = ModeFull
	}
	if !effectiveMode.Valid() {
		effectiveMode = ModeFull
	}

	// 1. Load shared threads strictly filtered by `visibility = 'shared'` in SQL (D2 hard barrier).
	threads, threadActivePeople, runningTurnsByProject, openThreadsByProject, err := s.querySharedThreads(ctx, scopeIDs, effectiveMode == ModeFull)
	if err != nil {
		return SnapshotDetail{}, err
	}

	// 2. Load projects in scope with shared-only counts.
	projects, err := s.queryProjects(ctx, scopeIDs, openThreadsByProject, runningTurnsByProject)
	if err != nil {
		return SnapshotDetail{}, err
	}

	// 3. Build queue & dynamic exclusive-window footer (never hardcoded window times).
	wallQueue, queueFooter, err := s.buildQueueProjection(ctx, effectiveMode, lang, now)
	if err != nil {
		return SnapshotDetail{}, err
	}

	// 4. Compute top-line header counts (C33: shared threads & projects only).
	header := computeWallHeader(threads, projects, threadActivePeople, nowMs)

	// 5. Apply strict mode projection to protobuf threads (defense-in-depth over SQL skip).
	wireThreads := make([]*v1.WallThread, 0, len(threads))
	for _, wt := range threads {
		cp := proto.Clone(wt).(*v1.WallThread)
		switch effectiveMode {
		case ModeFull:
			// Full mode keeps C34-filtered title & recent message lines.
		case ModeSummary, ModeAmbient:
			// Summary & ambient carry ZERO thread titles and ZERO message text (C33, §18.7).
			cp.Title = ""
			cp.Recent = nil
		}
		wireThreads = append(wireThreads, cp)
	}

	snap := &v1.WallSnapshot{
		Mode:        effectiveMode.ToProto(),
		Scope:       scope,
		Threads:     wireThreads,
		Queue:       wallQueue,
		Projects:    projects,
		GeneratedAt: nowMs,
		Language:    lang,
	}

	detail := SnapshotDetail{
		Snapshot:        snap,
		EffectiveMode:   effectiveMode,
		ConfiguredMode:  configuredMode,
		Scope:           scope,
		ScopeProjectIDs: slices.Clone(scopeIDs),
		Language:        lang,
		Header:          header,
		QueueFooter:     queueFooter,
		GeneratedAt:     nowMs,
	}

	// 6. Populate ambient day summary & tomorrow's schedule when in ambient mode.
	if effectiveMode == ModeAmbient {
		amb, aerr := s.buildAmbientSummary(ctx, scopeIDs, queueFooter, now)
		if aerr != nil {
			return SnapshotDetail{}, aerr
		}
		detail.Ambient = &amb
	}

	return detail, nil
}

// querySharedThreads queries ONLY `visibility = 'shared'` threads from SQLite (D2 hard barrier).
// Message text rows are queried ONLY when includeFullText is true AND still re-check
// `t.visibility = 'shared'` inside the SQL JOIN.
func (s *Service) querySharedThreads(
	ctx context.Context,
	scopeIDs []string,
	includeFullText bool,
) (
	threads []*v1.WallThread,
	onlinePeople map[string]struct{},
	runningTurnsByProject map[string]int32,
	openThreadsByProject map[string]int32,
	err error,
) {
	onlinePeople = make(map[string]struct{})
	runningTurnsByProject = make(map[string]int32)
	openThreadsByProject = make(map[string]int32)

	err = s.store.Read(ctx, func(r *store.Reader) error {
		// D2 HARD BARRIER: private threads are excluded directly in SQL before entering memory.
		query := `
			SELECT t.id, COALESCE(t.project_id, ''), COALESCE(t.title, ''), COALESCE(t.status, ''),
			       COALESCE(t.updated_at, COALESCE(t.created_at, 0))
			FROM thread t
			WHERE t.visibility = 'shared'
			  AND t.project_id IS NOT NULL`
		var args []any
		if len(scopeIDs) > 0 {
			query += ` AND t.project_id IN (` + sqlPlaceholders(len(scopeIDs)) + `)`
			for _, id := range scopeIDs {
				args = append(args, id)
			}
		}
		query += ` ORDER BY COALESCE(t.updated_at, t.created_at, 0) DESC, t.id ASC`

		rows, qerr := r.QueryContext(ctx, query, args...)
		if qerr != nil {
			return fmt.Errorf("wall: query shared threads: %w", qerr)
		}
		defer func() { _ = rows.Close() }()

		threadIndex := make(map[string]*v1.WallThread)
		threadIDs := make([]string, 0)
		for rows.Next() {
			var tid, pid, title, status string
			var updatedAt int64
			if serr := rows.Scan(&tid, &pid, &title, &status, &updatedAt); serr != nil {
				return fmt.Errorf("wall: scan shared thread: %w", serr)
			}
			wt := &v1.WallThread{
				ThreadId:  tid,
				ProjectId: pid,
				Status:    status,
				UpdatedAt: updatedAt,
			}
			if includeFullText {
				wt.Title = s.filterText(title)
			}
			threads = append(threads, wt)
			threadIndex[tid] = wt
			threadIDs = append(threadIDs, tid)

			if !isDoneThreadStatus(status) {
				openThreadsByProject[pid]++
			}
		}
		if rerr := rows.Err(); rerr != nil {
			return rerr
		}

		if len(threadIDs) == 0 {
			return nil
		}

		// Load active turns & participant names strictly joined with `t.visibility = 'shared'`.
		turnQuery := `
			SELECT tr.thread_id, COALESCE(t.project_id, ''), COALESCE(tr.state, ''),
			       COALESCE(tr.initiator_id, ''), COALESCE(mem.name, '')
			FROM turn tr
			JOIN thread t ON t.id = tr.thread_id
			LEFT JOIN member mem ON mem.id = tr.initiator_id
			WHERE t.visibility = 'shared'
			  AND tr.thread_id IN (` + sqlPlaceholders(len(threadIDs)) + `)
			ORDER BY COALESCE(tr.started_at, 0) DESC`
		tArgs := make([]any, 0, len(threadIDs))
		for _, id := range threadIDs {
			tArgs = append(tArgs, id)
		}
		tRows, terr := r.QueryContext(ctx, turnQuery, tArgs...)
		if terr != nil {
			return fmt.Errorf("wall: query shared turns: %w", terr)
		}
		defer func() { _ = tRows.Close() }()

		seenMemberPerThread := make(map[string]map[string]struct{}, len(threadIDs))
		for tRows.Next() {
			var tid, pid, state, initID, initName string
			if serr := tRows.Scan(&tid, &pid, &state, &initID, &initName); serr != nil {
				return serr
			}
			if isRunningTurnState(state) {
				runningTurnsByProject[pid]++
			}
			if initName != "" {
				onlinePeople[initID] = struct{}{}
				if wt := threadIndex[tid]; wt != nil {
					if seenMemberPerThread[tid] == nil {
						seenMemberPerThread[tid] = make(map[string]struct{})
					}
					if _, dup := seenMemberPerThread[tid][initName]; !dup {
						seenMemberPerThread[tid][initName] = struct{}{}
						wt.ActiveMemberNames = append(wt.ActiveMemberNames, initName)
					}
				}
			}
		}
		if rerr := tRows.Err(); rerr != nil {
			return rerr
		}

		// Also include recent human senders as active participants (strictly shared threads).
		if !includeFullText {
			return nil
		}

		// Load last N messages/replies/code snippets ONLY in `full` mode, re-enforcing
		// `t.visibility = 'shared'` in the SQL JOIN.
		for _, wt := range threads {
			mRows, merr := r.QueryContext(ctx, `
				SELECT m.sender_id, COALESCE(mem.name, ''), COALESCE(m.kind, ''),
				       COALESCE(m.text, ''), COALESCE(m.created_at, 0)
				FROM message m
				JOIN thread t ON t.id = m.thread_id
				LEFT JOIN member mem ON mem.id = m.sender_id
				WHERE t.visibility = 'shared'
				  AND m.thread_id = ?
				  AND COALESCE(m.state, '') <> 'withdrawn'
				ORDER BY m.seq DESC
				LIMIT ?`, wt.ThreadId, DefaultRecentLinesLimit,
			)
			if merr != nil {
				return fmt.Errorf("wall: query shared messages for %s: %w", wt.ThreadId, merr)
			}
			var revLines []*v1.WallLine
			for mRows.Next() {
				var senderID, senderName, kind, text string
				var createdAt int64
				if serr := mRows.Scan(&senderID, &senderName, &kind, &text, &createdAt); serr != nil {
					_ = mRows.Close()
					return serr
				}
				isAgent := isAgentMessageKind(kind)
				displaySender := senderName
				if displaySender == "" {
					if isAgent {
						displaySender = "Agent"
					} else {
						displaySender = senderID
					}
				}
				formatted := s.formatWallLineText(kind, text)
				revLines = append(revLines, &v1.WallLine{
					SenderName: displaySender,
					Text:       formatted,
					At:         createdAt,
					IsAgent:    isAgent,
				})
				if !isAgent && senderName != "" {
					onlinePeople[senderID] = struct{}{}
					if seenMemberPerThread[wt.ThreadId] == nil {
						seenMemberPerThread[wt.ThreadId] = make(map[string]struct{})
					}
					if _, dup := seenMemberPerThread[wt.ThreadId][senderName]; !dup {
						seenMemberPerThread[wt.ThreadId][senderName] = struct{}{}
						wt.ActiveMemberNames = append(wt.ActiveMemberNames, senderName)
					}
				}
			}
			mErr := mRows.Err()
			_ = mRows.Close()
			if mErr != nil {
				return mErr
			}
			// Reverse to chronological order (oldest -> newest).
			slices.Reverse(revLines)
			wt.Recent = revLines
		}
		return nil
	})
	return threads, onlinePeople, runningTurnsByProject, openThreadsByProject, err
}

func (s *Service) queryProjects(
	ctx context.Context,
	scopeIDs []string,
	openThreads map[string]int32,
	runningTurns map[string]int32,
) ([]*v1.WallProject, error) {
	var projects []*v1.WallProject
	err := s.store.Read(ctx, func(r *store.Reader) error {
		query := `SELECT id, name, stage FROM project`
		var args []any
		if len(scopeIDs) > 0 {
			query += ` WHERE id IN (` + sqlPlaceholders(len(scopeIDs)) + `)`
			for _, id := range scopeIDs {
				args = append(args, id)
			}
		}
		query += ` ORDER BY id ASC`

		rows, qerr := r.QueryContext(ctx, query, args...)
		if qerr != nil {
			return fmt.Errorf("wall: query projects: %w", qerr)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var id, name, stage string
			if serr := rows.Scan(&id, &name, &stage); serr != nil {
				return serr
			}
			projects = append(projects, &v1.WallProject{
				ProjectId:    id,
				Name:         s.filterText(name),
				Stage:        stage,
				OpenThreads:  openThreads[id],
				RunningTurns: runningTurns[id],
			})
		}
		return rows.Err()
	})
	return projects, err
}

func (s *Service) buildQueueProjection(
	ctx context.Context,
	effectiveMode WallMode,
	lang string,
	now time.Time,
) (*v1.WallQueue, BuildQueueFooter, error) {
	// 1. Read live exclusive window setting strictly through internal/settings (never hardcoded).
	winCfg := settings.DefaultExclusiveWindow()
	if s.settings != nil {
		if liveCfg, err := s.settings.ExclusiveWindow(ctx); err == nil {
			winCfg = liveCfg
		} else {
			s.logger.Warn("wall: read exclusive window setting failed", "err", err)
		}
	}

	// 2. Read live window state (active, manual run_now, next end).
	var (
		windowActive bool
		nextEndAt    *int64
		manualWin    *buildq.ManualWindowInfo
	)
	if s.windowStatus != nil {
		ws := s.windowStatus.WindowState()
		if ws.Start != "" {
			winCfg.Start = ws.Start
		}
		if ws.End != "" {
			winCfg.End = ws.End
		}
		winCfg.Enabled = ws.Enabled
		windowActive = ws.Active
		nextEndAt = ws.NextEndAt
		manualWin = ws.Manual
	} else {
		windowActive, nextEndAt = evaluateWindowAt(winCfg, now.In(s.loc))
	}

	// 3. Load active jobs from live buildq.Queue (or SQL fallback when buildq is nil).
	var (
		jobs   []*buildq.Job
		qState buildq.QueueStatus
	)
	if s.buildQueue != nil {
		var err error
		jobs, qState, err = s.buildQueue.ListQueue(ctx, buildq.ListOptions{})
		if err != nil {
			return nil, BuildQueueFooter{}, fmt.Errorf("wall: list build queue: %w", err)
		}
		if manualWin == nil && qState.ManualWindow != nil {
			manualWin = qState.ManualWindow
			windowActive = true
		}
	} else {
		var err error
		jobs, err = s.queryActiveBuildJobsSQL(ctx)
		if err != nil {
			return nil, BuildQueueFooter{}, err
		}
	}

	// 4. Identify any job belonging to a private thread so D2 is NEVER breached by buildq metadata.
	privateJobThreads, err := s.findPrivateThreadIDs(ctx, jobs)
	if err != nil {
		return nil, BuildQueueFooter{}, err
	}

	var (
		runningJob      *buildq.Job
		runningSummary  *QueuedJobSummary
		nextQueued      []QueuedJobSummary
		waitingCount    int32
		hasHeavyWaiting bool
	)

	for _, j := range jobs {
		if j == nil {
			continue
		}
		isPriv := j.ThreadID != "" && privateJobThreads[j.ThreadID]
		routeLabel := formatRouteLabel(j)

		switch j.State {
		case buildq.StateRunning, buildq.StatePreparing:
			if runningJob == nil {
				runningJob = j
				title := jobDisplayTitle(j, effectiveMode, isPriv, s.filter)
				var logTail []string
				if effectiveMode == ModeFull && !isPriv {
					logTail = s.loadRunningLogTail(ctx, j.ID)
				}
				runningSummary = &QueuedJobSummary{
					JobID:      j.ID,
					Kind:       string(j.Kind),
					ProjectID:  j.ProjectID,
					Title:      title,
					Route:      j.Route,
					RouteLabel: routeLabel,
					Position:   0,
					EtaAt:      cloneInt64Ptr(j.EtaAt),
					LogTail:    logTail,
				}
			}
		case buildq.StateQueued, buildq.StateHeld:
			waitingCount++
			if j.Route == buildq.RouteWindow || j.WaitReason == buildq.WaitReasonHeavyWindow {
				hasHeavyWaiting = true
			}
			if len(nextQueued) < 2 {
				nextQueued = append(nextQueued, QueuedJobSummary{
					JobID:      j.ID,
					Kind:       string(j.Kind),
					ProjectID:  j.ProjectID,
					Title:      jobDisplayTitle(j, effectiveMode, isPriv, s.filter),
					Route:      j.Route,
					RouteLabel: routeLabel,
					Position:   j.Position,
					EtaAt:      cloneInt64Ptr(j.EtaAt),
					WaitReason: j.WaitReason,
				})
			}
		}
	}

	// 5. Render dynamic window footer line from configured `{start}` / `{end}` (ZERO hardcoded times!).
	windowLineKey, windowLine := s.renderWindowFooterLine(
		winCfg, windowActive, nextEndAt, manualWin, hasHeavyWaiting, now, lang,
	)

	wq := &v1.WallQueue{
		Length:            int32(len(jobs)), //nolint:gosec // bounded active queue
		HeavyWindowStart:  winCfg.Start,
		HeavyWindowEnd:    winCfg.End,
		HeavyWindowActive: windowActive,
	}
	if runningSummary != nil {
		wq.RunningJobId = runningSummary.JobID
		wq.RunningTitle = runningSummary.Title
		wq.RunningRouteLabel = runningSummary.RouteLabel
		if effectiveMode == ModeFull {
			wq.LogTail = slices.Clone(runningSummary.LogTail)
		}
	}
	if manualWin != nil {
		name := manualWin.ByName
		if name == "" {
			name = manualWin.By
		}
		wq.RunNowByName = name
		wq.RunNowAt = proto.Int64(manualWin.At)
	}

	footer := BuildQueueFooter{
		Length:        wq.Length,
		Running:       runningSummary,
		NextQueued:    nextQueued,
		WaitingCount:  waitingCount,
		WindowStart:   winCfg.Start,
		WindowEnd:     winCfg.End,
		WindowEnabled: winCfg.Enabled,
		WindowActive:  windowActive,
		WindowLine:    windowLine,
		WindowLineKey: windowLineKey,
		RunNowByName:  wq.RunNowByName,
	}
	if manualWin != nil {
		at := manualWin.At
		footer.RunNowAt = &at
	}

	return wq, footer, nil
}

func (s *Service) renderWindowFooterLine(
	cfg settings.ExclusiveWindow,
	active bool,
	nextEndAt *int64,
	manual *buildq.ManualWindowInfo,
	hasHeavyWaiting bool,
	now time.Time,
	lang string,
) (key string, text string) {
	if manual != nil {
		name := manual.ByName
		if name == "" {
			name = manual.By
		}
		startedClock := time.UnixMilli(manual.At).In(s.loc).Format("15:04")
		return KeyWallFooterRunNow, renderWallFooterTemplate(KeyWallFooterRunNow, map[string]string{
			"name":  name,
			"time":  startedClock,
			"start": cfg.Start,
			"end":   cfg.End,
		}, lang)
	}
	if active {
		var rem time.Duration
		if nextEndAt != nil {
			rem = time.UnixMilli(*nextEndAt).Sub(now)
		}
		countdown := buildq.FormatWindowCountdown(rem, lang)
		return KeyWallFooterWindowActive, renderWallFooterTemplate(KeyWallFooterWindowActive, map[string]string{
			"start":     cfg.Start,
			"end":       cfg.End,
			"countdown": countdown,
		}, lang)
	}
	if !cfg.Enabled {
		return "", ""
	}
	if hasHeavyWaiting {
		return KeyWallFooterHeavyWaiting, renderWallFooterTemplate(KeyWallFooterHeavyWaiting, map[string]string{
			"start": cfg.Start,
			"end":   cfg.End,
		}, lang)
	}
	if cfg.Start != "" && cfg.End != "" {
		return KeyWallFooterWindow, renderWallFooterTemplate(KeyWallFooterWindow, map[string]string{
			"start": cfg.Start,
			"end":   cfg.End,
		}, lang)
	}
	return "", ""
}

func renderWallFooterTemplate(key string, params map[string]string, lang string) string {
	table := wallFooterTemplatesEN
	if NormalizeLanguage(lang) == "zh-Hans" {
		table = wallFooterTemplatesZhHans
	}
	tmpl, ok := table[key]
	if !ok {
		return key
	}
	pairs := make([]string, 0, len(params)*2)
	for k, v := range params {
		pairs = append(pairs, "{"+k+"}", v)
	}
	return strings.NewReplacer(pairs...).Replace(tmpl)
}

func (s *Service) loadRunningLogTail(ctx context.Context, jobID string) []string {
	if s.buildQueue == nil || jobID == "" {
		return nil
	}
	// Read up to the last 64 KiB of the running job's live log.
	_, total, _, err := s.buildQueue.GetJobLog(ctx, jobID, 0, 1)
	if err != nil || total <= 0 {
		return nil
	}
	const tailReadBytes int64 = 64 * 1024
	offset := total - tailReadBytes
	if offset < 0 {
		offset = 0
	}
	raw, _, _, err := s.buildQueue.GetJobLog(ctx, jobID, offset, tailReadBytes)
	if err != nil || len(raw) == 0 {
		return nil
	}
	rawLines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	cleaned := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		filtered := s.filterText(t)
		cleaned = append(cleaned, truncateRunes(filtered, DefaultLogTailLineMaxChars))
	}
	if len(cleaned) > DefaultLogTailMaxLines {
		cleaned = cleaned[len(cleaned)-DefaultLogTailMaxLines:]
	}
	return cleaned
}

func (s *Service) findPrivateThreadIDs(ctx context.Context, jobs []*buildq.Job) (map[string]bool, error) {
	seen := make(map[string]struct{})
	ids := make([]string, 0)
	for _, j := range jobs {
		if j == nil || j.ThreadID == "" {
			continue
		}
		if _, ok := seen[j.ThreadID]; ok {
			continue
		}
		seen[j.ThreadID] = struct{}{}
		ids = append(ids, j.ThreadID)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	priv := make(map[string]bool)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		q := `SELECT id FROM thread WHERE visibility = 'private' AND id IN (` + sqlPlaceholders(len(ids)) + `)`
		args := make([]any, 0, len(ids))
		for _, id := range ids {
			args = append(args, id)
		}
		rows, qerr := r.QueryContext(ctx, q, args...)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if serr := rows.Scan(&id); serr != nil {
				return serr
			}
			priv[id] = true
		}
		return rows.Err()
	})
	return priv, err
}

func (s *Service) queryActiveBuildJobsSQL(ctx context.Context) ([]*buildq.Job, error) {
	var jobs []*buildq.Job
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `
			SELECT id, kind, COALESCE(project_id,''), COALESCE(thread_id,''), state,
			       COALESCE(cmd,''), COALESCE(route,'hub'), COALESCE(wait_reason,''), eta_at
			FROM build_job
			WHERE state IN ('Running','Preparing','Queued','Held')
			ORDER BY CASE state WHEN 'Running' THEN 0 WHEN 'Preparing' THEN 1 WHEN 'Queued' THEN 2 ELSE 3 END,
			         enqueued_at ASC`)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		var pos int32
		for rows.Next() {
			var j buildq.Job
			var kind, state string
			var eta sql.NullInt64
			if serr := rows.Scan(&j.ID, &kind, &j.ProjectID, &j.ThreadID, &state, &j.Cmd, &j.Route, &j.WaitReason, &eta); serr != nil {
				return serr
			}
			j.Kind = buildq.Kind(kind)
			j.State = buildq.State(state)
			if eta.Valid {
				v := eta.Int64
				j.EtaAt = &v
			}
			if j.State == buildq.StateQueued || j.State == buildq.StateHeld {
				pos++
				j.Position = pos
			}
			jobs = append(jobs, &j)
		}
		return rows.Err()
	})
	return jobs, err
}

func (s *Service) buildAmbientSummary(
	ctx context.Context,
	scopeIDs []string,
	footer BuildQueueFooter,
	now time.Time,
) (AmbientSummary, error) {
	locNow := now.In(s.loc)
	dayStart := time.Date(locNow.Year(), locNow.Month(), locNow.Day(), 0, 0, 0, 0, s.loc)
	dayStartMs := dayStart.UTC().UnixMilli()
	tomorrow := dayStart.AddDate(0, 0, 1)
	tomorrowStr := tomorrow.Format("2006-01-02")

	sum := DaySummary{
		Date: locNow.Format("2006-01-02"),
	}
	var schedule []ScheduleEntry

	err := s.store.Read(ctx, func(r *store.Reader) error {
		// Shared threads updated today (D2 hard barrier in SQL).
		thrQuery := `SELECT COUNT(*), COUNT(DISTINCT project_id) FROM thread WHERE visibility = 'shared' AND project_id IS NOT NULL AND COALESCE(updated_at, created_at, 0) >= ?`
		thrArgs := []any{dayStartMs}
		if len(scopeIDs) > 0 {
			thrQuery += ` AND project_id IN (` + sqlPlaceholders(len(scopeIDs)) + `)`
			for _, id := range scopeIDs {
				thrArgs = append(thrArgs, id)
			}
		}
		if qerr := r.QueryRowContext(ctx, thrQuery, thrArgs...).Scan(&sum.SharedThreadsLive, &sum.ActiveProjects); qerr != nil {
			return qerr
		}

		// Completed shared turns today (joined strictly with visibility = 'shared').
		turnQuery := `
			SELECT COUNT(*)
			FROM turn tr
			JOIN thread t ON t.id = tr.thread_id
			WHERE t.visibility = 'shared'
			  AND COALESCE(tr.ended_at, tr.started_at, 0) >= ?`
		turnArgs := []any{dayStartMs}
		if len(scopeIDs) > 0 {
			turnQuery += ` AND t.project_id IN (` + sqlPlaceholders(len(scopeIDs)) + `)`
			for _, id := range scopeIDs {
				turnArgs = append(turnArgs, id)
			}
		}
		if qerr := r.QueryRowContext(ctx, turnQuery, turnArgs...).Scan(&sum.TurnsCompleted); qerr != nil {
			return qerr
		}

		// Builds finished today (excluding private-thread builds).
		buildQuery := `
			SELECT bj.state, COUNT(*)
			FROM build_job bj
			LEFT JOIN thread t ON t.id = bj.thread_id
			WHERE (bj.thread_id IS NULL OR bj.thread_id = '' OR t.visibility = 'shared')
			  AND COALESCE(bj.ended_at, bj.enqueued_at, 0) >= ?`
		buildArgs := []any{dayStartMs}
		if len(scopeIDs) > 0 {
			buildQuery += ` AND bj.project_id IN (` + sqlPlaceholders(len(scopeIDs)) + `)`
			for _, id := range scopeIDs {
				buildArgs = append(buildArgs, id)
			}
		}
		buildQuery += ` GROUP BY bj.state`
		bRows, berr := r.QueryContext(ctx, buildQuery, buildArgs...)
		if berr != nil {
			return berr
		}
		defer func() { _ = bRows.Close() }()
		for bRows.Next() {
			var st string
			var cnt int32
			if serr := bRows.Scan(&st, &cnt); serr != nil {
				return serr
			}
			switch st {
			case string(buildq.StateSucceeded):
				sum.BuildsSucceeded += cnt
			case string(buildq.StateFailed), string(buildq.StateTimedOut):
				sum.BuildsFailed += cnt
			}
		}
		if rerr := bRows.Err(); rerr != nil {
			return rerr
		}

		// Tomorrow's scheduled runs from `schedule_run`.
		tomStartMs := tomorrow.UTC().UnixMilli()
		tomEndMs := tomorrow.AddDate(0, 0, 1).UTC().UnixMilli()
		sRows, serr := r.QueryContext(ctx, `
			SELECT job, due_at
			FROM schedule_run
			WHERE due_at >= ? AND due_at < ?
			ORDER BY due_at ASC
			LIMIT 12`, tomStartMs, tomEndMs,
		)
		if serr != nil {
			return serr
		}
		defer func() { _ = sRows.Close() }()
		for sRows.Next() {
			var jobName string
			var dueAt int64
			if scerr := sRows.Scan(&jobName, &dueAt); scerr != nil {
				return scerr
			}
			dueLoc := time.UnixMilli(dueAt).In(s.loc)
			schedule = append(schedule, ScheduleEntry{
				Kind:        "schedule",
				Label:       jobName,
				ScheduledAt: dueLoc.Format("15:04"),
				Date:        dueLoc.Format("2006-01-02"),
			})
		}
		return sRows.Err()
	})
	if err != nil {
		return AmbientSummary{}, fmt.Errorf("wall: build ambient summary: %w", err)
	}

	// Include tomorrow's exclusive window from live configured settings (never hardcoded).
	if footer.WindowEnabled && footer.WindowStart != "" && footer.WindowEnd != "" {
		schedule = append(schedule, ScheduleEntry{
			Kind:        "exclusive_window",
			Label:       fmt.Sprintf("Heavy-job window %s–%s", footer.WindowStart, footer.WindowEnd),
			ScheduledAt: footer.WindowStart,
			Date:        tomorrowStr,
		})
	}
	// Nightly wall reload (04:00 fixed clock time per Dev Plan §12.7).
	schedule = append(schedule, ScheduleEntry{
		Kind:        "wall_reload",
		Label:       "Nightly wall reload",
		ScheduledAt: s.cfg.AmbientEnd,
		Date:        tomorrowStr,
	})

	return AmbientSummary{
		DaySummary:       sum,
		TomorrowSchedule: schedule,
	}, nil
}

// ProjectSnapshotForDevice projects a shared-only base *v1.WallSnapshot onto one wall device's
// live scope, effective mode, and language, ensuring summary/ambient devices NEVER receive
// thread titles, recent message text, or build log tails on the wire (C33, WP-304, WP-320).
func (s *Service) ProjectSnapshotForDevice(base *v1.WallSnapshot, dev WallDevice, now time.Time) *v1.WallSnapshot {
	if base == nil {
		return nil
	}
	effMode := s.EffectiveModeAt(dev, now)
	lang := NormalizeLanguage(dev.Language)

	out := &v1.WallSnapshot{
		Mode:        effMode.ToProto(),
		Scope:       dev.Scope,
		GeneratedAt: base.GetGeneratedAt(),
		Language:    lang,
	}

	for _, t := range base.GetThreads() {
		if !dev.MatchesProject(t.GetProjectId()) {
			continue
		}
		cp := &v1.WallThread{
			ThreadId:          t.GetThreadId(),
			ProjectId:         t.GetProjectId(),
			Status:            t.GetStatus(),
			ActiveMemberNames: slices.Clone(t.GetActiveMemberNames()),
			UpdatedAt:         t.GetUpdatedAt(),
		}
		if effMode == ModeFull {
			cp.Title = t.GetTitle()
			if len(t.GetRecent()) > 0 {
				cp.Recent = make([]*v1.WallLine, 0, len(t.GetRecent()))
				for _, l := range t.GetRecent() {
					cp.Recent = append(cp.Recent, proto.Clone(l).(*v1.WallLine))
				}
			}
		}
		out.Threads = append(out.Threads, cp)
	}

	for _, p := range base.GetProjects() {
		if !dev.MatchesProject(p.GetProjectId()) {
			continue
		}
		out.Projects = append(out.Projects, proto.Clone(p).(*v1.WallProject))
	}

	if q := base.GetQueue(); q != nil {
		qcp := proto.Clone(q).(*v1.WallQueue)
		if effMode != ModeFull {
			qcp.LogTail = nil
			// Strip free-text running title in non-full modes while keeping job ID and route label.
			if qcp.RunningJobId != "" {
				qcp.RunningTitle = ""
			}
		}
		out.Queue = qcp
	}

	return out
}

// ---------- formatting & classification helpers ----------

func (s *Service) filterText(raw string) string {
	if raw == "" {
		return ""
	}
	if s.filter == nil {
		return raw
	}
	return s.filter.FilterText(raw)
}

func (s *Service) formatWallLineText(kind, raw string) string {
	filtered := s.filterText(strings.TrimSpace(raw))
	if filtered == "" {
		return ""
	}
	isCode := strings.EqualFold(kind, "code") || strings.Contains(filtered, "```")
	if isCode {
		lines := strings.Split(strings.ReplaceAll(filtered, "\r\n", "\n"), "\n")
		if len(lines) > DefaultCodeSnippetMaxLines {
			lines = append(lines[:DefaultCodeSnippetMaxLines], "…")
		}
		return truncateRunes(strings.Join(lines, "\n"), DefaultCodeSnippetMaxChars)
	}
	return truncateRunes(filtered, DefaultRecentMaxChars)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	n := 0
	for _, r := range s {
		if n >= maxRunes-1 {
			b.WriteRune('…')
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// formatRouteLabel normalizes a build job's route into the canonical display label:
// "hub", "window", "node: <name>", or "cloud: <runner name>" (Master Plan C33, WP-304).
func formatRouteLabel(j *buildq.Job) string {
	if j == nil {
		return ""
	}
	if lbl := strings.TrimSpace(j.RouteLabel); lbl != "" {
		if after, ok := strings.CutPrefix(lbl, "cloud:"); ok {
			return "cloud: " + strings.TrimSpace(after)
		}
		if after, ok := strings.CutPrefix(lbl, "node:"); ok {
			return "node: " + strings.TrimSpace(after)
		}
		return lbl
	}
	if j.CloudRunner != "" {
		return "cloud: " + strings.TrimSpace(j.CloudRunner)
	}
	if after, ok := strings.CutPrefix(j.Route, buildq.RouteCloudPrefix); ok {
		return "cloud: " + strings.TrimSpace(after)
	}
	if j.NodeName != "" {
		return "node: " + strings.TrimSpace(j.NodeName)
	}
	if after, ok := strings.CutPrefix(j.Route, buildq.RouteNodePrefix); ok {
		return "node: " + strings.TrimSpace(after)
	}
	if j.Route != "" {
		return j.Route
	}
	return buildq.RouteHub
}

func jobDisplayTitle(j *buildq.Job, mode WallMode, isPrivateThread bool, filter TextFilter) string {
	if j == nil {
		return ""
	}
	// Never leak free text in summary/ambient modes OR for jobs spawned by a private thread (D2).
	if mode != ModeFull || isPrivateThread {
		return string(j.Kind)
	}
	title := strings.TrimSpace(j.Title)
	if title == "" {
		title = strings.TrimSpace(j.Cmd)
	}
	if title == "" {
		title = string(j.Kind)
	}
	if filter != nil {
		title = filter.FilterText(title)
	}
	return truncateRunes(title, DefaultLogTailLineMaxChars)
}

func computeWallHeader(
	threads []*v1.WallThread,
	projects []*v1.WallProject,
	onlinePeople map[string]struct{},
	nowMs int64,
) WallHeader {
	const recentWindowMs = int64(10 * time.Minute / time.Millisecond)
	runningProjects := make(map[string]struct{})
	var liveThreads, agentsWorking int32

	for _, t := range threads {
		st := strings.ToLower(strings.TrimSpace(t.GetStatus()))
		isRecent := nowMs-t.GetUpdatedAt() <= recentWindowMs
		if !isDoneThreadStatus(st) {
			liveThreads++
			if st == "running" || st == "waiting" || st == "needs_input" || isRecent {
				runningProjects[t.GetProjectId()] = struct{}{}
			}
			if st == "running" {
				agentsWorking++
			}
		}
	}
	for _, p := range projects {
		if p.GetRunningTurns() > 0 {
			runningProjects[p.GetProjectId()] = struct{}{}
		}
	}

	return WallHeader{
		ProjectsRunning: int32(len(runningProjects)), //nolint:gosec // small count
		AgentsWorking:   agentsWorking,
		ThreadsLive:     liveThreads,
		PeopleOnline:    int32(len(onlinePeople)), //nolint:gosec // small count
	}
}

func evaluateWindowAt(cfg settings.ExclusiveWindow, locNow time.Time) (active bool, nextEndAt *int64) {
	if !cfg.Enabled {
		return false, nil
	}
	startMin, _, okS := ParseHHMM(cfg.Start)
	endMin, _, okE := ParseHHMM(cfg.End)
	if !okS || !okE {
		return false, nil
	}
	nowMin := locNow.Hour()*60 + locNow.Minute()
	dayAllowed := func(wd time.Weekday) bool {
		if len(cfg.Days) == 0 {
			return true
		}
		code := weekdayCode(wd)
		for _, d := range cfg.Days {
			if strings.EqualFold(strings.TrimSpace(d), code) {
				return true
			}
		}
		return false
	}

	// Determine whether now falls in today's or yesterday's (midnight-crossing) window.
	if startMin < endMin {
		if dayAllowed(locNow.Weekday()) && nowMin >= startMin && nowMin < endMin {
			endTime := time.Date(locNow.Year(), locNow.Month(), locNow.Day(), endMin/60, endMin%60, 0, 0, locNow.Location())
			ms := endTime.UTC().UnixMilli()
			return true, &ms
		}
		return false, nil
	}
	// Crosses midnight (e.g., 22:00–02:00).
	if nowMin >= startMin && dayAllowed(locNow.Weekday()) {
		nextDay := locNow.AddDate(0, 0, 1)
		endTime := time.Date(nextDay.Year(), nextDay.Month(), nextDay.Day(), endMin/60, endMin%60, 0, 0, locNow.Location())
		ms := endTime.UTC().UnixMilli()
		return true, &ms
	}
	if nowMin < endMin && dayAllowed(locNow.AddDate(0, 0, -1).Weekday()) {
		endTime := time.Date(locNow.Year(), locNow.Month(), locNow.Day(), endMin/60, endMin%60, 0, 0, locNow.Location())
		ms := endTime.UTC().UnixMilli()
		return true, &ms
	}
	return false, nil
}

func weekdayCode(wd time.Weekday) string {
	switch wd {
	case time.Monday:
		return "mon"
	case time.Tuesday:
		return "tue"
	case time.Wednesday:
		return "wed"
	case time.Thursday:
		return "thu"
	case time.Friday:
		return "fri"
	case time.Saturday:
		return "sat"
	default:
		return "sun"
	}
}

func isDoneThreadStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "done", "closed", "archived":
		return true
	default:
		return false
	}
}

func isRunningTurnState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "running", "streaming", "waiting", "preparing":
		return true
	default:
		return false
	}
}

func isAgentMessageKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "agent", "assistant", "coder", "coordinator", "reporter", "system":
		return true
	default:
		return false
	}
}

func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
