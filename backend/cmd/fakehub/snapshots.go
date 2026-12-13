package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

func (f *FakeHub) registerSnapshotProviders() {
	f.streamHub.RegisterSnapshotProvider(reducers.TopicThread, stream.SnapshotFunc(f.buildThreadSnapshot))
	f.streamHub.RegisterSnapshotProvider(reducers.TopicProject, stream.SnapshotFunc(f.buildProjectSnapshot))
	f.streamHub.RegisterSnapshotProvider(reducers.TopicMe, stream.SnapshotFunc(f.buildMeSnapshot))
	f.streamHub.RegisterSnapshotProvider(reducers.TopicBuildq, stream.SnapshotFunc(f.buildQueue.BuildqSnapshot))
	f.streamHub.RegisterSnapshotProvider(reducers.TopicJob, stream.SnapshotFunc(f.buildQueue.JobSnapshot))
	f.streamHub.RegisterSnapshotProvider(reducers.TopicHub, stream.SnapshotFunc(f.buildHubSnapshot))
	f.streamHub.RegisterSnapshotProvider(reducers.TopicTeam, stream.SnapshotFunc(f.buildTeamSnapshot))
	f.streamHub.RegisterSnapshotProvider(reducers.TopicWall, stream.SnapshotFunc(f.buildWallTopicSnapshot))
	f.streamHub.RegisterSnapshotProvider(reducers.TopicSigning, stream.SnapshotFunc(f.buildSigningSnapshot))
}

func (f *FakeHub) topicHeadSeq(ctx context.Context, internalTopic string) int64 {
	var seq int64
	_ = f.store.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx, `SELECT last_seq FROM topic_seq WHERE topic = ?`, internalTopic).Scan(&seq)
		if errors.Is(err, sql.ErrNoRows) {
			seq = 0
			return nil
		}
		return err
	})
	return seq
}

func (f *FakeHub) buildThreadSnapshot(ctx context.Context, req stream.SnapshotRequest) (*v1.Snapshot, error) {
	threadID := strings.TrimPrefix(req.Topic, "thread:")
	headSeq := f.topicHeadSeq(ctx, req.InternalTopic)

	thr, err := f.loadThreadProto(ctx, threadID)
	if err != nil {
		return nil, err
	}
	msgs, err := f.loadThreadMessages(ctx, threadID)
	if err != nil {
		return nil, err
	}
	sfxs, err := f.loadThreadSideEffects(ctx, threadID)
	if err != nil {
		return nil, err
	}

	// Trigger scripted live Hermes turn for `busy-thread` immediately after serving the initial
	// snapshot so connecting WebSocket clients deterministically receive Snapshot + live streaming
	// agent.* and turn.ended events.
	if f.autoStreamThreadID != "" && threadID == f.autoStreamThreadID {
		f.autoStreamOnce.Do(func() {
			f.bgWG.Add(1)
			go func() {
				defer f.bgWG.Done()
				// Small yield so the Snapshot frame flushes onto the socket before live events commit.
				timer := time.NewTimer(25 * time.Millisecond)
				select {
				case <-timer.C:
				case <-f.bgCtx.Done():
					timer.Stop()
					return
				}
				callCtx := identity.WithSession(f.bgCtx, identity.Session{
					MemberID:   SeedOwnerID,
					DeviceID:   "dev_fake_owner",
					ClientKind: identity.ClientKindMacOS,
				})
				_, sendErr := f.threadHandler.SendMessage(callCtx, &v1.SendMessageRequest{
					Thread:      threadID,
					ClientMsgId: "fakehub_busy_auto_" + f.bootID,
					Mode:        v1.MessageMode_MESSAGE_MODE_QUEUE,
					Text:        "Run the Guild Hall v6 release readiness summary.",
				})
				if sendErr != nil {
					f.log.Warn("fakehub auto busy-thread SendMessage failed", "err", sendErr)
				}
			}()
		})
	}

	return &v1.Snapshot{
		Topic:  req.Topic,
		Seq:    headSeq,
		Reason: req.Reason,
		State: &v1.Snapshot_Thread{
			Thread: &v1.ThreadSnapshot{
				Thread:          thr,
				Messages:        msgs,
				OpenSideEffects: sfxs,
			},
		},
	}, nil
}

func (f *FakeHub) buildProjectSnapshot(ctx context.Context, req stream.SnapshotRequest) (*v1.Snapshot, error) {
	projectID := strings.TrimPrefix(req.Topic, "project:")
	headSeq := f.topicHeadSeq(ctx, req.InternalTopic)
	proj, err := f.loadProjectProto(ctx, projectID)
	if err != nil {
		return nil, err
	}
	threads, err := f.listProjectThreadsProto(ctx, projectID, req.Subscriber.MemberID)
	if err != nil {
		return nil, err
	}
	items, err := f.listBacklogItemsProto(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return &v1.Snapshot{
		Topic:  req.Topic,
		Seq:    headSeq,
		Reason: req.Reason,
		State: &v1.Snapshot_Project{
			Project: &v1.ProjectSnapshot{
				Project:      proj,
				Threads:      threads,
				Backlog:      items,
				MetadataOnly: req.MetadataOnly,
			},
		},
	}, nil
}

func (f *FakeHub) buildMeSnapshot(ctx context.Context, req stream.SnapshotRequest) (*v1.Snapshot, error) {
	headSeq := f.topicHeadSeq(ctx, req.InternalTopic)
	memID := req.Subscriber.MemberID
	mem, _ := f.loadMemberProto(ctx, memID)
	cur, acked, _ := f.privacyStateFor(ctx, memID)
	jobs, _, _ := f.buildQueue.ListQueue(ctx, buildq.ListOptions{InitiatorID: memID})
	pbJobs := make([]*v1.BuildJob, 0, len(jobs))
	for _, j := range jobs {
		pbJobs = append(pbJobs, j.ToProto())
	}
	return &v1.Snapshot{
		Topic:  req.Topic,
		Seq:    headSeq,
		Reason: req.Reason,
		State: &v1.Snapshot_Me{
			Me: &v1.MeSnapshot{
				Member: mem,
				MyJobs: pbJobs,
				Privacy: &v1.PrivacyState{
					CurrentVersion: cur,
					AckedVersion:   acked,
				},
			},
		},
	}, nil
}

func (f *FakeHub) buildHubSnapshot(ctx context.Context, req stream.SnapshotRequest) (*v1.Snapshot, error) {
	headSeq := f.topicHeadSeq(ctx, req.InternalTopic)
	alerts, _ := f.listAlertsProto(ctx, v1.AlertState_ALERT_STATE_OPEN)
	onDuty := f.loadOnDutyNow(ctx)
	nodes, _ := f.listBuildNodesProto(ctx)
	tps, _ := f.listTwoPersonProto(ctx)
	return &v1.Snapshot{
		Topic:  req.Topic,
		Seq:    headSeq,
		Reason: req.Reason,
		State: &v1.Snapshot_Hub{
			Hub: &v1.HubSnapshot{
				Status:           f.buildHubStatus(),
				OpenAlerts:       alerts,
				OnDuty:           onDuty,
				Nodes:            nodes,
				PendingTwoPerson: tps,
			},
		},
	}, nil
}

func (f *FakeHub) buildTeamSnapshot(ctx context.Context, req stream.SnapshotRequest) (*v1.Snapshot, error) {
	headSeq := f.topicHeadSeq(ctx, req.InternalTopic)
	return &v1.Snapshot{
		Topic:  req.Topic,
		Seq:    headSeq,
		Reason: req.Reason,
		State: &v1.Snapshot_Team{
			Team: &v1.TeamSnapshot{
				Date:       f.clock.Now().Format("2006-01-02"),
				MemberIds:  []string{SeedOwnerID, SeedDevID, SeedMemberID, SeedExecID},
				ActiveNow:  3,
				TurnsToday: 12,
				JobsToday:  5,
			},
		},
	}, nil
}

func (f *FakeHub) buildWallTopicSnapshot(ctx context.Context, req stream.SnapshotRequest) (*v1.Snapshot, error) {
	headSeq := f.topicHeadSeq(ctx, req.InternalTopic)
	mode := v1.WallMode_WALL_MODE_FULL
	scope := "all"
	if req.Subscriber.Wall != nil {
		if req.Subscriber.Wall.GetMode() != v1.WallMode_WALL_MODE_UNSPECIFIED {
			mode = req.Subscriber.Wall.GetMode()
		}
		if req.Subscriber.Wall.GetScope() != "" {
			scope = req.Subscriber.Wall.GetScope()
		}
	}
	ws, err := f.buildWallSnapshot(ctx, mode, scope)
	if err != nil {
		return nil, err
	}
	return &v1.Snapshot{
		Topic:  req.Topic,
		Seq:    headSeq,
		Reason: req.Reason,
		State: &v1.Snapshot_Wall{
			Wall: ws,
		},
	}, nil
}

func (f *FakeHub) buildSigningSnapshot(ctx context.Context, req stream.SnapshotRequest) (*v1.Snapshot, error) {
	headSeq := f.topicHeadSeq(ctx, req.InternalTopic)
	return &v1.Snapshot{
		Topic:  req.Topic,
		Seq:    headSeq,
		Reason: req.Reason,
		State: &v1.Snapshot_Signing{
			Signing: &v1.SigningSnapshot{
				Pin: &v1.DevinfoPin{
					CommitSha: "deadbeef00000000000000000000000000000001",
					PinnedAt:  f.clock.UnixMilli(),
				},
			},
		},
	}, nil
}

// buildWallSnapshot renders a WallSnapshot strictly obeying R51 (mode shaping) and D2 (private
// threads are NEVER included in any mode).
func (f *FakeHub) buildWallSnapshot(ctx context.Context, mode v1.WallMode, scope string) (*v1.WallSnapshot, error) {
	if mode == v1.WallMode_WALL_MODE_UNSPECIFIED {
		mode = v1.WallMode_WALL_MODE_FULL
	}
	winCfg, _ := f.loadWindowSetting(ctx)
	ws := &v1.WallSnapshot{
		Mode:        mode,
		Scope:       scope,
		GeneratedAt: f.clock.UnixMilli(),
		Language:    "en",
		Queue: &v1.WallQueue{
			HeavyWindowStart:  winCfg.Start,
			HeavyWindowEnd:    winCfg.End,
			HeavyWindowActive: f.isWindowActiveNow(winCfg),
		},
	}

	// Strictly query ONLY visibility = 'shared' (D2 invariant).
	var threads []*v1.WallThread
	err := f.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT id, COALESCE(project_id,''), COALESCE(title,''), status, COALESCE(updated_at,0)
			FROM thread
			WHERE visibility = 'shared'
			ORDER BY updated_at DESC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var wt v1.WallThread
			if err := rows.Scan(&wt.ThreadId, &wt.ProjectId, &wt.Title, &wt.Status, &wt.UpdatedAt); err != nil {
				return err
			}
			if strings.HasPrefix(scope, "project:") && wt.ProjectId != strings.TrimPrefix(scope, "project:") {
				continue
			}
			wt.ActiveMemberNames = []string{"Alice Chen", "Bob Wang"}
			threads = append(threads, &wt)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	// Only `full` mode includes recent message text and build log tails (R51, DP §18.7).
	switch mode {
	case v1.WallMode_WALL_MODE_FULL:
		for _, wt := range threads {
			msgs, _ := f.loadThreadMessages(ctx, wt.ThreadId)
			for _, m := range msgs {
				wt.Recent = append(wt.Recent, &v1.WallLine{
					SenderName: f.memberName(ctx, m.GetSenderId()),
					Text:       m.GetText(),
					At:         m.GetCreatedAt(),
					IsAgent:    m.GetKind() == v1.MessageKind_MESSAGE_KIND_AGENT,
				})
			}
		}
		ws.Queue.LogTail = []string{"[build] compiling guildhall", "[build] all unit tests passed"}
	case v1.WallMode_WALL_MODE_SUMMARY, v1.WallMode_WALL_MODE_AMBIENT:
		// Summary and ambient modes carry no thread titles and no recent[] text (DP §18.7 item 2).
		for _, wt := range threads {
			wt.Title = ""
			wt.Recent = nil
		}
	}
	ws.Threads = threads

	// Projects tile summary.
	projs, _ := f.listProjectsProto(ctx)
	for _, p := range projs {
		ws.Projects = append(ws.Projects, &v1.WallProject{
			ProjectId:   p.GetId(),
			Name:        p.GetName(),
			Stage:       p.GetStage(),
			OpenThreads: int32(len(threads)), //nolint:gosec // small count
		})
	}
	if jobs, _, err := f.buildQueue.ListQueue(ctx, buildq.ListOptions{}); err == nil {
		ws.Queue.Length = int32(len(jobs)) //nolint:gosec // small count
		for _, j := range jobs {
			if j.State == buildq.StateRunning {
				ws.Queue.RunningJobId = j.ID
				ws.Queue.RunningTitle = j.Cmd
				ws.Queue.RunningRouteLabel = j.Route
				break
			}
		}
	}
	return ws, nil
}

func (f *FakeHub) computeAffectsMe(_ context.Context, _ string, st *v1.HubStatus) []v1.DegradedKind {
	if st == nil {
		return nil
	}
	out := make([]v1.DegradedKind, 0, len(st.GetDegraded()))
	for _, d := range st.GetDegraded() {
		out = append(out, d.GetKind())
	}
	return out
}

func (f *FakeHub) buildHubStatus() *v1.HubStatus {
	ctx := context.Background()
	nowMs := f.clock.UnixMilli()
	st := &v1.HubStatus{
		SentAt:     nowMs,
		Recovering: f.recoveryRun != nil && f.recoveryRun.Recovering(),
		Ups:        f.ups.HubStatusUPS(),
		KillSwitch: &v1.KillSwitchStatus{On: false},
	}
	if f.profMgr != nil {
		st.Profile = hubProfileToProto(f.profMgr.HubProfile())
	}
	if st.Ups.GetOnBattery() {
		st.Degraded = append(st.Degraded, &v1.DegradedReason{
			Kind:  v1.DegradedKind_DEGRADED_KIND_ON_BATTERY,
			Since: nowMs,
			Params: map[string]string{
				"pct":     fmt.Sprintf("%d", st.Ups.GetPercent()),
				"minutes": fmt.Sprintf("%d", st.Ups.GetMinutesLeft()),
			},
		})
	}
	if f.memGuard != nil {
		ms := f.memGuard.Status()
		mp := v1.MemoryPressure_MEMORY_PRESSURE_NORMAL
		switch ms.Level {
		case mempressure.LevelWarn:
			mp = v1.MemoryPressure_MEMORY_PRESSURE_WARN
		case mempressure.LevelCritical:
			mp = v1.MemoryPressure_MEMORY_PRESSURE_CRITICAL
		}
		st.Memory = &v1.MemoryStatus{
			Pressure:             mp,
			UsedBytes:            int64(ms.Sample.UsedBytes),       //nolint:gosec // fits int64
			TotalBytes:           int64(ms.Sample.TotalBytes),      //nolint:gosec // fits int64
			SwapBytes:            int64(ms.Sample.SwapUsedBytes),   //nolint:gosec // fits int64
			CompressedBytes:      int64(ms.Sample.CompressedBytes), //nolint:gosec // fits int64
			SwapWritesTodayBytes: int64(ms.SwapWritesToday),        //nolint:gosec // fits int64
		}
		if ms.Level >= mempressure.LevelWarn {
			st.Degraded = append(st.Degraded, &v1.DegradedReason{
				Kind:              v1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE,
				Since:             nowMs,
				ExpectedDurationS: proto.Int64(120),
			})
		}
	}
	if f.diskMon != nil {
		ds := f.diskMon.Status()
		st.Disk = &v1.DiskStatus{
			UsedPercent: int32(ds.UsedPercent), //nolint:gosec // 0..100
			Level:       int32(ds.Level),       //nolint:gosec // 0..5
			FreeBytes:   int64(ds.FreeBytes),   //nolint:gosec // fits int64
		}
		if ds.Level >= disk.Level2 {
			st.Degraded = append(st.Degraded, &v1.DegradedReason{
				Kind:  v1.DegradedKind_DEGRADED_KIND_DISK_LOW,
				Since: nowMs,
				Params: map[string]string{
					"pct": fmt.Sprintf("%d", ds.UsedPercent),
				},
			})
		}
	}
	if f.buildQueue != nil {
		jobs, qs, err := f.buildQueue.ListQueue(ctx, buildq.ListOptions{})
		if err == nil {
			hq := &v1.HubQueueStatus{
				Paused:   qs.Paused,
				PausedBy: qs.PausedBy,
				PausedAt: qs.PausedAt,
				Length:   int32(len(jobs)), //nolint:gosec // small queue
			}
			for _, j := range jobs {
				if j.State == buildq.StateRunning {
					hq.RunningJobId = j.ID
					hq.RunningRoute = j.Route
					break
				}
			}
			st.Queue = hq
			if qs.Paused {
				st.Degraded = append(st.Degraded, &v1.DegradedReason{
					Kind:  v1.DegradedKind_DEGRADED_KIND_QUEUE_PAUSED,
					Since: nowMs,
				})
			}
		}
	}

	// Exclusive window status derived strictly from hub_setting `buildq.exclusive_window` (R37).
	if f.store != nil {
		winCfg, winVer := f.loadWindowSetting(ctx)
		active := f.isWindowActiveNow(winCfg)
		effective := winCfg.Enabled && f.caps.Name() == limits.Lean
		winState := v1.WindowState_WINDOW_STATE_SCHEDULED
		if !winCfg.Enabled {
			winState = v1.WindowState_WINDOW_STATE_DISABLED
		} else if !effective {
			winState = v1.WindowState_WINDOW_STATE_NOT_NEEDED
		} else if active {
			winState = v1.WindowState_WINDOW_STATE_ACTIVE
		}
		nextStart, nextEnd := f.nextWindowBoundsMs(winCfg)
		st.Window = &v1.WindowStatus{
			Enabled:       winCfg.Enabled,
			Effective:     effective,
			Active:        active,
			Start:         winCfg.Start,
			End:           winCfg.End,
			Days:          winCfg.Days,
			NextStartAt:   proto.Int64(nextStart),
			NextEndAt:     proto.Int64(nextEnd),
			State:         winState,
			ConfigVersion: winVer,
		}
		if active {
			st.Degraded = append(st.Degraded, &v1.DegradedReason{
				Kind:          v1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE,
				Since:         nowMs,
				ExpectedUntil: proto.Int64(nextEnd),
				Params: map[string]string{
					"start": winCfg.Start,
					"end":   winCfg.End,
				},
			})
		}
		st.Alerts = f.countAlerts(ctx)
		st.OnDuty = f.loadOnDutyNow(ctx)
	}
	return st
}

func (f *FakeHub) refreshHubStatus() {
	if f.streamHub != nil {
		f.streamHub.UpdateHubStatus(f.buildHubStatus())
	}
}

// onClockAdvance runs alert escalation checks (10 min critical -> backup, 30 min warning -> backup,
// +10 min -> all admins, R32) and pushes updated HubStatus whenever FakeClock advances.
func (f *FakeHub) onClockAdvance(now time.Time) {
	ctx := context.Background()
	nowMs := now.UTC().UnixMilli()

	type dueAlert struct {
		id       string
		kind     string
		severity string
		level    int
	}
	var due []dueAlert
	_ = f.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT id, kind, severity, escalation_level
			FROM alert
			WHERE acked_at IS NULL AND resolved_at IS NULL
			  AND next_escalation_at IS NOT NULL AND next_escalation_at <= ?`, nowMs)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var d dueAlert
			if err := rows.Scan(&d.id, &d.kind, &d.severity, &d.level); err != nil {
				return err
			}
			due = append(due, d)
		}
		return rows.Err()
	})

	for _, d := range due {
		nextLevel := d.level + 1
		if nextLevel > 2 {
			continue
		}
		var newRouted string
		var nextEsc any
		if nextLevel == 1 {
			newRouted = SeedMemberID // backup
			nextEsc = nowMs + (10 * time.Minute).Milliseconds()
		} else {
			newRouted = "all_admins"
			nextEsc = nil
		}
		_ = f.store.Tx(ctx, func(w *store.Writer) error {
			if _, err := w.ExecContext(ctx, `
				UPDATE alert
				SET escalation_level = ?, routed_to = ?, next_escalation_at = ?, last_seen_at = ?
				WHERE id = ? AND acked_at IS NULL AND resolved_at IS NULL`,
				nextLevel, newRouted, nextEsc, nowMs, d.id); err != nil {
				return err
			}
			return nil
		})
		if nextLevel == 1 {
			f.sendFakeAlertCard(ctx, "ou_fake_carol", d.id, d.severity, d.kind, 1)
		} else {
			for _, openID := range []string{"ou_fake_alice", "ou_fake_bob", "ou_fake_carol"} {
				f.sendFakeAlertCard(ctx, openID, d.id, d.severity, d.kind, 2)
			}
		}
		if al, err := f.loadAlertProto(ctx, d.id); err == nil && al != nil {
			raw, merr := stream.EncodePayload("alert.raised", &v1.AlertPayload{
				Alert:      al,
				OpenCounts: f.countAlerts(ctx),
			}, "")
			if merr == nil {
				_ = f.store.Tx(ctx, func(w *store.Writer) error {
					_, err := w.AppendEvent(ctx, "hub", "alert.raised", raw)
					return err
				})
			}
		}
	}

	f.refreshHubStatus()
}

// sendFakeAlertCard posts a Feishu interactive alert DM card through FakeFeishu HTTP API so tests
// can inspect FakeFeishu.SentCards() for primary -> backup -> all_admins escalation delivery.
func (f *FakeHub) sendFakeAlertCard(ctx context.Context, receiveOpenID, alertID, severity, kind string, level int) {
	if f.feishu == nil {
		return
	}
	tokPayload, _ := json.Marshal(map[string]string{
		"app_id":     f.feishu.AppID(),
		"app_secret": f.feishu.AppSecret(),
	})
	tokResp, err := http.Post(f.feishu.URL()+"/open-apis/auth/v3/tenant_access_token/internal", "application/json", bytes.NewReader(tokPayload))
	if err != nil {
		return
	}
	var tokOut struct {
		TenantAccessToken string `json:"tenant_access_token"`
	}
	_ = json.NewDecoder(tokResp.Body).Decode(&tokOut)
	_ = tokResp.Body.Close()
	if tokOut.TenantAccessToken == "" {
		return
	}

	cardJSON, _ := json.Marshal(map[string]any{
		"header": map[string]any{
			"title": map[string]any{"tag": "plain_text", "content": fmt.Sprintf("[%s] %s (level %d)", strings.ToUpper(severity), kind, level)},
		},
		"elements": []map[string]any{
			{
				"tag": "action",
				"actions": []map[string]any{
					{"tag": "button", "text": map[string]any{"tag": "plain_text", "content": "Acknowledge"}, "value": map[string]any{"action": "ack_alert", "alert_id": alertID}},
					{"tag": "button", "text": map[string]any{"tag": "plain_text", "content": "Open in Guild Hall"}, "url": "guildhall://admin/p18/health?alert=" + alertID},
				},
			},
		},
	})
	msgBody, _ := json.Marshal(map[string]string{
		"receive_id": receiveOpenID,
		"msg_type":   "interactive",
		"content":    string(cardJSON),
		"uuid":       fmt.Sprintf("alr-%s-lvl-%d-%s", alertID, level, receiveOpenID),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		f.feishu.URL()+"/open-apis/im/v1/messages?receive_id_type=open_id", bytes.NewReader(msgBody))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+tokOut.TenantAccessToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
}

// ---------- SQLite state helpers ----------

type windowSettingJSON struct {
	Enabled bool     `json:"enabled"`
	Start   string   `json:"start"`
	End     string   `json:"end"`
	Days    []string `json:"days"`
	TZ      string   `json:"tz"`
}

func (f *FakeHub) loadWindowSetting(ctx context.Context) (windowSettingJSON, int64) {
	var raw string
	var ver int64 = 1
	_ = f.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT value_json, version FROM hub_setting WHERE key = 'buildq.exclusive_window'`).Scan(&raw, &ver)
	})
	var cfg windowSettingJSON
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		cfg = windowSettingJSON{
			Enabled: true,
			Days:    []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"},
			TZ:      "hub_local",
		}
	}
	return cfg, ver
}

func parseHHMM(s string) (int, int, bool) {
	var h, m int
	if _, err := fmt.Sscanf(s, "%d:%d", &h, &m); err != nil {
		return 0, 0, false
	}
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, false
	}
	return h, m, true
}

func (f *FakeHub) isWindowActiveNow(cfg windowSettingJSON) bool {
	if !cfg.Enabled {
		return false
	}
	sh, sm, ok1 := parseHHMM(cfg.Start)
	eh, em, ok2 := parseHHMM(cfg.End)
	if !ok1 || !ok2 {
		return false
	}
	now := f.clock.Now().UTC()
	curMin := now.Hour()*60 + now.Minute()
	startMin := sh*60 + sm
	endMin := eh*60 + em
	if startMin < endMin {
		return curMin >= startMin && curMin < endMin
	}
	// Crosses midnight (e.g. 22:00-02:00).
	return curMin >= startMin || curMin < endMin
}

func (f *FakeHub) nextWindowBoundsMs(cfg windowSettingJSON) (int64, int64) {
	now := f.clock.Now().UTC()
	sh, sm, ok1 := parseHHMM(cfg.Start)
	eh, em, ok2 := parseHHMM(cfg.End)
	if !ok1 || !ok2 {
		return now.Add(time.Hour).UnixMilli(), now.Add(5 * time.Hour).UnixMilli()
	}
	start := time.Date(now.Year(), now.Month(), now.Day(), sh, sm, 0, 0, time.UTC)
	end := time.Date(now.Year(), now.Month(), now.Day(), eh, em, 0, 0, time.UTC)
	if !end.After(start) {
		end = end.Add(24 * time.Hour)
	}
	if now.After(end) {
		start = start.Add(24 * time.Hour)
		end = end.Add(24 * time.Hour)
	}
	return start.UnixMilli(), end.UnixMilli()
}

func (f *FakeHub) privacyStateFor(ctx context.Context, memberID string) (currentVer, ackedVer int32, err error) {
	err = f.store.Read(ctx, func(r *store.Reader) error {
		var cur sql.NullInt64
		if err := r.QueryRowContext(ctx, `SELECT MAX(version) FROM privacy_notice`).Scan(&cur); err != nil {
			return err
		}
		if cur.Valid {
			currentVer = int32(cur.Int64) //nolint:gosec // small version number
		}
		var ack sql.NullInt64
		if err := r.QueryRowContext(ctx, `SELECT MAX(version) FROM privacy_ack WHERE member_id = ?`, memberID).Scan(&ack); err != nil {
			return err
		}
		if ack.Valid {
			ackedVer = int32(ack.Int64) //nolint:gosec // small version number
		}
		return nil
	})
	return currentVer, ackedVer, err
}

func (f *FakeHub) crashReportsAdminEnabled(ctx context.Context) bool {
	var raw string
	_ = f.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT value_json FROM hub_setting WHERE key = 'diagnostics.crash_reports.enabled'`).Scan(&raw)
	})
	return strings.TrimSpace(raw) != "false"
}

func (f *FakeHub) memberName(ctx context.Context, memberID string) string {
	if strings.HasPrefix(memberID, "agent:") {
		return "Hermes"
	}
	var name string
	_ = f.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT name FROM member WHERE id = ?`, memberID).Scan(&name)
	})
	if name == "" {
		return memberID
	}
	return name
}

func (f *FakeHub) countAlerts(ctx context.Context) *v1.AlertCounts {
	c := &v1.AlertCounts{}
	_ = f.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT severity, acked_at FROM alert WHERE resolved_at IS NULL`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var sev string
			var acked sql.NullInt64
			if err := rows.Scan(&sev, &acked); err != nil {
				return err
			}
			c.Open++
			switch sev {
			case "critical":
				c.Critical++
			case "warning":
				c.Warning++
			case "info":
				c.Info++
			}
			if !acked.Valid {
				c.Unacknowledged++
			}
		}
		return rows.Err()
	})
	return c
}

func (f *FakeHub) loadOnDutyNow(ctx context.Context) *v1.OnDutyNow {
	nowMs := f.clock.UnixMilli()
	od := &v1.OnDutyNow{}
	_ = f.store.Read(ctx, func(r *store.Reader) error {
		var rosterID string
		err := r.QueryRowContext(ctx, `SELECT id FROM on_duty_roster WHERE enabled = 1 LIMIT 1`).Scan(&rosterID)
		if errors.Is(err, sql.ErrNoRows) {
			od.RosterConfigured = false
			return nil
		}
		if err != nil {
			return err
		}
		od.RosterConfigured = true
		rows, err := r.QueryContext(ctx, `
			SELECT s.kind, s.member_id, m.name, s.ends_at
			FROM on_duty_slot s
			JOIN member m ON m.id = s.member_id
			WHERE s.roster_id = ? AND s.starts_at <= ? AND s.ends_at > ?`,
			rosterID, nowMs, nowMs)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var kind, mid, name string
			var until int64
			if err := rows.Scan(&kind, &mid, &name, &until); err != nil {
				return err
			}
			person := &v1.OnDutyPerson{MemberId: mid, Name: name, Until: until}
			switch kind {
			case "primary":
				od.Primary = person
			case "backup":
				od.Backup = person
			}
		}
		return rows.Err()
	})
	return od
}

func hubProfileToProto(hp profile.HubProfile) *v1.HubProfile {
	return &v1.HubProfile{
		Name:          profileNameToProto(hp.Name),
		MemoryBytes:   int64(hp.MemoryBytes), //nolint:gosec // physical RAM fits int64
		DiskClass:     string(hp.DiskClass),
		Forced:        hp.Forced,
		RestartNeeded: hp.RestartNeeded,
		DisplayName:   hp.DisplayName,
		DisplayKey:    hp.DisplayKey,
		Detected:      profileNameToProto(hp.AutoName),
	}
}

func profileNameToProto(n limits.Name) v1.ProfileName {
	switch n {
	case limits.Lean:
		return v1.ProfileName_PROFILE_NAME_LEAN
	case limits.Standard:
		return v1.ProfileName_PROFILE_NAME_STANDARD
	case limits.Plus:
		return v1.ProfileName_PROFILE_NAME_PLUS
	default:
		return v1.ProfileName_PROFILE_NAME_UNSPECIFIED
	}
}

func wallModeFromString(s string) v1.WallMode {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "summary":
		return v1.WallMode_WALL_MODE_SUMMARY
	case "ambient":
		return v1.WallMode_WALL_MODE_AMBIENT
	default:
		return v1.WallMode_WALL_MODE_FULL
	}
}

func wallModeToString(m v1.WallMode) string {
	switch m {
	case v1.WallMode_WALL_MODE_SUMMARY:
		return "summary"
	case v1.WallMode_WALL_MODE_AMBIENT:
		return "ambient"
	default:
		return "full"
	}
}
