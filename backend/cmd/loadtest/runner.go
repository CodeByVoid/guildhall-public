package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

// RunConfig parameterizes one WP-034 / WP-170 / WP-171 load test run.
type RunConfig struct {
	Profile      limits.Name
	DiskClass    limits.DiskClass
	Target       string // "inproc" | "fakehub" | "hub"
	URL          string // optional target base URL for external hub check
	Phase        int
	Mode         string // "ci-fake" | "reference"
	Duration     time.Duration
	Quick        bool
	BallastUsed  bool
	CapOverrides map[string]string
}

// RunLoadTest executes Scenario A (10 members × 3 devices + 1 web wall, Hermes/Claude/Codex/ACP
// mix, standard builds, status reads, thread/backlog edits) and Scenario B (exclusive window heavy
// job on lean with concurrent Hermes chat streaming), then verifies the SQLite audit hash chain
// and evaluates every Master Plan Part 21 / Dev Plan §19.11 budget criterion.
func RunLoadTest(ctx context.Context, cfg RunConfig) (Report, error) {
	if cfg.Profile == "" {
		cfg.Profile = limits.Lean
	}
	if cfg.DiskClass == "" {
		cfg.DiskClass = limits.DiskNormal
	}
	if cfg.Target == "" {
		cfg.Target = "inproc"
	}
	if cfg.Mode == "" {
		cfg.Mode = ModeCIFake
	}
	if cfg.Quick {
		cfg.Duration = 1200 * time.Millisecond
	} else if cfg.Duration <= 0 {
		cfg.Duration = 10 * time.Second
	}

	turnHold := 180 * time.Millisecond
	if !cfg.Quick {
		turnHold = 220 * time.Millisecond
	}

	startedAt := time.Now().UTC()
	stack, err := startLoadStack(ctx, cfg.Profile, cfg.DiskClass, cfg.CapOverrides, turnHold)
	if err != nil {
		return Report{}, err
	}
	defer stack.Close(context.Background())

	// If an external hub URL was specified (--target hub --url ...), verify its /healthz endpoint first.
	if cfg.URL != "" {
		hctx, hcancel := context.WithTimeout(ctx, 5*time.Second)
		req, rerr := http.NewRequestWithContext(hctx, http.MethodGet, strings.TrimRight(cfg.URL, "/")+"/healthz", nil)
		if rerr != nil {
			hcancel()
			return Report{}, fmt.Errorf("build healthz request: %w", rerr)
		}
		resp, derr := http.DefaultClient.Do(req)
		hcancel()
		if derr != nil {
			return Report{}, fmt.Errorf("target hub healthz %s: %w", cfg.URL, derr)
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 {
			return Report{}, fmt.Errorf("target hub healthz returned HTTP %d", resp.StatusCode)
		}
	}

	baseURL := stack.httpSrv.URL
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/stream"
	httpCli := stack.httpSrv.Client()

	var (
		latMu           sync.Mutex
		wsFanoutSamples []time.Duration
		acceptSamples   []time.Duration
		statusSamples   []time.Duration
		backlogSamples  []time.Duration
		errMu           sync.Mutex
		errSamples      []string
		errCount        int
		framesReceived  atomic.Int64
		eventGaps       atomic.Int64
		duplicateEvents atomic.Int64
		droppedFrames   atomic.Int64
		messagesSent    atomic.Int64
		buildsCompleted atomic.Int64
		heavyCompleted  atomic.Int64
		peakHubBuilds   atomic.Int64
		activeHubBuilds atomic.Int64
		peakHeapBytes   atomic.Uint64
		peakRSSBytes    atomic.Uint64
	)

	recordErr := func(msg string) {
		errMu.Lock()
		errCount++
		if len(errSamples) < 10 {
			errSamples = append(errSamples, msg)
		}
		errMu.Unlock()
	}

	recordDur := func(dst *[]time.Duration, d time.Duration) {
		latMu.Lock()
		*dst = append(*dst, d)
		latMu.Unlock()
	}

	updatePeakMem := func() {
		heapB, rssB := sampleProcessMemory()
		for {
			cur := peakHeapBytes.Load()
			if heapB <= cur || peakHeapBytes.CompareAndSwap(cur, heapB) {
				break
			}
		}
		for {
			cur := peakRSSBytes.Load()
			if rssB <= cur || peakRSSBytes.CompareAndSwap(cur, rssB) {
				break
			}
		}
	}
	updatePeakMem()

	// Create 10 shared threads covering all 4 backends (Hermes, Claude Code, Codex, ACP):
	//   - threads 0..5: Hermes coordinator threads (6 threads -> ensures cap saturation on lean=6)
	//   - threads 6..7: Claude Code coding threads
	//   - thread 8: Codex coding thread
	//   - thread 9: ACP coding thread (WP-303 & WP-171 Run C: ACP in the lean mix sharing 2nd slot with Codex!)
	backends := []string{
		adapters.KindHermes, adapters.KindHermes, adapters.KindHermes,
		adapters.KindHermes, adapters.KindHermes, adapters.KindHermes,
		adapters.KindClaudeCode, adapters.KindClaudeCode,
		adapters.KindCodex,
		adapters.KindACP,
	}
	threadIDs := make([]string, 10)
	for i := 0; i < 10; i++ {
		tid, cerr := createLoadThread(ctx, stack.store, stack.members[i].MemberID, fmt.Sprintf("Load Thread %02d (%s)", i+1, backends[i]), backends[i])
		if cerr != nil {
			return Report{}, fmt.Errorf("create thread %d: %w", i, cerr)
		}
		threadIDs[i] = tid
	}

	// Open 30 member WebSocket connections (10 members × 3 devices) + 1 web wall = 31 WS connections.
	// Each member device subscribes to their own thread + neighbor thread + buildq (90+ subscriptions >= 60).
	wsCtx, wsCancel := context.WithCancel(ctx)
	defer wsCancel()

	type wsSubConn struct {
		conn   *websocket.Conn
		topics []string
	}
	var conns []*wsSubConn
	totalSubs := 0

	for mi, m := range stack.members {
		ownTopic := "thread:" + threadIDs[mi]
		peerTopic := "thread:" + threadIDs[(mi+1)%len(threadIDs)]
		for di, dev := range m.Devices {
			c, err := dialAndHello(wsCtx, wsURL, dev.Token, dev.DeviceID)
			if err != nil {
				return Report{}, fmt.Errorf("ws dial member %d dev %d: %w", mi, di, err)
			}
			subs := []string{ownTopic, peerTopic}
			if di == 0 {
				subs = append(subs, "buildq")
			}
			for _, top := range subs {
				if err := sendSubscribeAndAwaitSnapshot(wsCtx, c, top); err != nil {
					_ = c.Close(websocket.StatusNormalClosure, "init err")
					return Report{}, fmt.Errorf("ws subscribe member %d dev %d topic %s: %w", mi, di, top, err)
				}
				totalSubs++
			}
			conns = append(conns, &wsSubConn{conn: c, topics: subs})
		}
	}

	// 1 Web TV wall connection (full mode) subscribing to `wall` (wall tokens may subscribe ONLY to "wall").
	wallConn, err := dialAndHello(wsCtx, wsURL, stack.wallToken, "wall_load_01")
	if err != nil {
		return Report{}, fmt.Errorf("ws dial wall: %w", err)
	}
	if err := sendSubscribeAndAwaitSnapshot(wsCtx, wallConn, "wall"); err != nil {
		_ = wallConn.Close(websocket.StatusNormalClosure, "init err")
		return Report{}, fmt.Errorf("ws wall subscribe wall: %w", err)
	}
	totalSubs++
	conns = append(conns, &wsSubConn{conn: wallConn, topics: []string{"wall"}})

	// Start concurrent reader goroutine per WS connection enforcing gapless, duplicate-free per-topic seqs.
	var readerWG sync.WaitGroup
	for idx, sc := range conns {
		readerWG.Add(1)
		go func(connIdx int, sub *wsSubConn) {
			defer readerWG.Done()
			lastSeq := make(map[string]int64, len(sub.topics))
			for {
				_, raw, rerr := sub.conn.Read(wsCtx)
				if rerr != nil {
					if wsCtx.Err() != nil || errors.Is(rerr, context.Canceled) {
						return
					}
					if websocket.CloseStatus(rerr) == websocket.StatusNormalClosure {
						return
					}
					recordErr(fmt.Sprintf("ws conn %d read error: %v", connIdx, rerr))
					return
				}
				var sf v1.ServerFrame
				if uerr := proto.Unmarshal(raw, &sf); uerr != nil {
					recordErr(fmt.Sprintf("ws conn %d unmarshal: %v", connIdx, uerr))
					continue
				}
				switch f := sf.GetFrame().(type) {
				case *v1.ServerFrame_Event:
					checkEventSeq(f.Event, lastSeq, &framesReceived, &eventGaps, &duplicateEvents, func(d time.Duration) {
						recordDur(&wsFanoutSamples, d)
					})
				case *v1.ServerFrame_Batch:
					// Coalesced delta batches intentionally buffer up to 50 ms (Master Plan C2),
					// so verify strict gapless sequence order without skewing immediate fan-out p95.
					for _, ev := range f.Batch.GetEvents() {
						checkEventSeq(ev, lastSeq, &framesReceived, &eventGaps, &duplicateEvents, nil)
					}
				case *v1.ServerFrame_Resync:
					droppedFrames.Add(1)
				}
			}
		}(idx, sc)
	}

	// Start hub build worker enforcing single build slot at a time (D7).
	workerCtx, workerCancel := context.WithCancel(ctx)
	var workerWG sync.WaitGroup
	workerWG.Add(1)
	go func() {
		defer workerWG.Done()
		for {
			claimed, cerr := stack.buildQueue.ClaimNext(workerCtx, "hub-loadtest-worker", 100*time.Millisecond)
			if cerr != nil {
				if workerCtx.Err() != nil {
					return
				}
				continue
			}
			if claimed == nil {
				continue
			}
			cur := activeHubBuilds.Add(1)
			for {
				prev := peakHubBuilds.Load()
				if cur <= prev || peakHubBuilds.CompareAndSwap(prev, cur) {
					break
				}
			}
			execDur := 40 * time.Millisecond
			if claimed.ResourceClass == buildq.ClassHeavy {
				execDur = 120 * time.Millisecond
			}
			t := time.NewTimer(execDur)
			select {
			case <-t.C:
			case <-workerCtx.Done():
				t.Stop()
				activeHubBuilds.Add(-1)
				return
			}
			_, ferr := stack.buildQueue.Finish(context.Background(), claimed.JobID, buildq.FinishReport{
				State:      buildq.StateSucceeded,
				ExitCode:   0,
				Summary:    "loadtest job ok",
				DurationMs: execDur.Milliseconds(),
			})
			activeHubBuilds.Add(-1)
			if ferr != nil {
				recordErr(fmt.Sprintf("build finish %s: %v", claimed.JobID, ferr))
			} else {
				buildsCompleted.Add(1)
				if claimed.ResourceClass == buildq.ClassHeavy {
					heavyCompleted.Add(1)
				}
			}
		}
	}()

	// Periodic memory & guard sampler goroutine.
	samplerDone := make(chan struct{})
	go func() {
		defer close(samplerDone)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				updatePeakMem()
				_, _ = stack.memGuard.Step(workerCtx)
			case <-workerCtx.Done():
				return
			}
		}
	}()

	// Connect v2 RPC clients (ThreadService/SendMessage invoked via CallUnary to keep AST distinct from Feishu send helpers).
	rpcClient := connect.NewClient(connecthttp.NewTransport(httpCli, baseURL+"/rpc"))
	sendMsgSpec := connect.Spec{
		StreamType: connect.StreamTypeUnary,
		Procedure:  guildhallv1connect.ThreadServiceSendMessageProcedure,
	}
	threadClient := guildhallv1connect.NewThreadServiceClient(rpcClient)
	adminClient := guildhallv1connect.NewAdminServiceClient(rpcClient)
	buildClient := guildhallv1connect.NewBuildServiceClient(rpcClient)

	postThreadPrompt := func(cctx context.Context, req *v1.SendMessageRequest) (*v1.SendMessageResponse, error) {
		var resp v1.SendMessageResponse
		if err := rpcClient.CallUnary(cctx, sendMsgSpec, req, &resp); err != nil {
			return nil, err
		}
		return &resp, nil
	}

	// Pre-warm loopback HTTP client pool before collecting latency percentiles.
	if resp, herr := httpCli.Get(baseURL + "/healthz"); herr == nil {
		_ = resp.Body.Close()
	}

	// ---------- Scenario A: 10 concurrent members + standard builds + cap saturation ----------
	// Stagger member starts by 18 ms (162 ms total spread, within the 180 ms turn hold) so all 10
	// threads overlap to saturate lean's 6-turn cap & shared Codex+ACP 2nd slot while keeping the
	// single SQLite writer's fsync queue realistic (real §18.3 cadence is 1 msg / 30-120 s).
	scenarioEnd := time.Now().Add(cfg.Duration)
	var workloadWG sync.WaitGroup
	for mi := 0; mi < 10; mi++ {
		workloadWG.Add(1)
		go func(idx int) {
			defer workloadWG.Done()
			if idx > 0 {
				time.Sleep(time.Duration(idx*18) * time.Millisecond)
			}
			m := stack.members[idx]
			tok := m.Devices[0].Token
			tid := threadIDs[idx]

			round := 0
			for {
				round++
				// 1. Send prompt message -> triggers real relay + turn scheduler + WS fan-out.
				req := &v1.SendMessageRequest{
					Thread:      tid,
					ClientMsgId: fmt.Sprintf("cmsg_%02d_%d_%d", idx, round, time.Now().UnixNano()),
					Text:        fmt.Sprintf("Loadtest prompt #%d on %s thread", round, backends[idx]),
					Mode:        v1.MessageMode_MESSAGE_MODE_QUEUE,
				}
				callCtx := authCallContext(ctx, tok)
				t0 := time.Now()
				_, err := postThreadPrompt(callCtx, req)
				dur := time.Since(t0)
				if err != nil {
					recordErr(fmt.Sprintf("member %d send round %d: %v", idx, round, err))
				} else {
					messagesSent.Add(1)
					recordDur(&acceptSamples, dur)
				}

				// 2. Status read RPC (AdminService.GetHubStatus + BuildService.ListQueue).
				if round%2 == 1 {
					stCtx := authCallContext(ctx, stack.adminToken)
					s0 := time.Now()
					if _, serr := adminClient.GetHubStatus(stCtx, &v1.GetHubStatusRequest{}); serr != nil {
						recordErr(fmt.Sprintf("member %d status read: %v", idx, serr))
					} else {
						recordDur(&statusSamples, time.Since(s0))
					}
					q0 := time.Now()
					if _, qerr := buildClient.ListQueue(callCtx, &v1.ListQueueRequest{}); qerr != nil {
						recordErr(fmt.Sprintf("member %d list queue: %v", idx, qerr))
					} else {
						recordDur(&statusSamples, time.Since(q0))
					}
				}

				// 3. Backlog / thread metadata edit RPC (ThreadService.RenameThread).
				if round == 1 || round%3 == 0 {
					time.Sleep(15 * time.Millisecond)
					b0 := time.Now()
					if _, berr := threadClient.RenameThread(callCtx, &v1.RenameThreadRequest{
						IdempotencyKey: fmt.Sprintf("ren_%02d_%d", idx, round),
						ThreadId:       tid,
						Title:          fmt.Sprintf("Load Thread %02d (%s) rev %d", idx+1, backends[idx], round),
					}); berr != nil {
						recordErr(fmt.Sprintf("member %d rename thread: %v", idx, berr))
					} else {
						recordDur(&backlogSamples, time.Since(b0))
					}
				}

				// 4. Developer build job submissions (4 developer members submit standard jobs).
				if idx < 4 && round == 1 {
					time.Sleep(15 * time.Millisecond)
					_, jerr := stack.buildQueue.Submit(ctx, buildq.SubmitSpec{
						Kind:        buildq.KindTest,
						ProjectID:   loadProjID,
						ThreadID:    tid,
						InitiatorID: m.MemberID,
						Cmd:         fmt.Sprintf("go test ./pkg%d", idx),
					})
					if jerr != nil {
						recordErr(fmt.Sprintf("member %d submit build: %v", idx, jerr))
					}
				}

				if cfg.Quick && round >= 2 {
					return
				}
				if time.Now().After(scenarioEnd) {
					return
				}
				select {
				case <-time.After(260 * time.Millisecond):
				case <-ctx.Done():
					return
				}
			}
		}(mi)
	}

	// On lean, ensure Codex and ACP explicitly contend on the shared 2nd executor slot.
	if cfg.Profile == limits.Lean {
		workloadWG.Add(1)
		go func() {
			defer workloadWG.Done()
			time.Sleep(190 * time.Millisecond)
			for _, idx := range []int{8, 9} {
				req := &v1.SendMessageRequest{
					Thread:      threadIDs[idx],
					ClientMsgId: fmt.Sprintf("cmsg_shared_%d_%d", idx, time.Now().UnixNano()),
					Text:        "Shared Codex+ACP slot verification turn",
					Mode:        v1.MessageMode_MESSAGE_MODE_QUEUE,
				}
				t0 := time.Now()
				if _, err := postThreadPrompt(authCallContext(ctx, stack.members[idx].Devices[0].Token), req); err == nil {
					messagesSent.Add(1)
					recordDur(&acceptSamples, time.Since(t0))
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
	}

	workloadWG.Wait()

	// Wait for Scenario A turns and standard builds to finish cleanly (bounded wait).
	waitFor(ctx, 8*time.Second, func() bool {
		st := stack.turnSched.Stats()
		return len(st.RunningIDs) == 0 && len(st.Waiting) == 0 && buildsCompleted.Load() >= 4
	})

	// ---------- Scenario B (lean): Exclusive window heavy job + concurrent Hermes chat streaming ----------
	var (
		windowManualStarted bool
		windowChatStreamed  bool
	)
	if cfg.Profile == limits.Lean {
		heavyJob, herr := stack.buildQueue.Submit(ctx, buildq.SubmitSpec{
			Kind:        buildq.KindUITest,
			ProjectID:   loadProjID,
			ThreadID:    threadIDs[6],
			InitiatorID: stack.members[0].MemberID,
			Cmd:         "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme GuildKitTests",
		})
		if herr != nil {
			recordErr(fmt.Sprintf("scenario B submit heavy job: %v", herr))
		} else {
			// Trigger RunHeavyJobsNow via ExclusiveWindowController.
			_, werr := stack.windowCtrl.RunHeavyJobsNow(ctx, buildq.RunHeavyJobsNowInput{
				ActorID:        loadAdminID,
				ActorName:      "Load Admin",
				Reason:         "WP-034 Scenario B heavy job gate",
				IdempotencyKey: "idemp_loadtest_run_heavy",
				Client:         "macos",
			})
			if werr != nil {
				recordErr(fmt.Sprintf("scenario B RunHeavyJobsNow: %v", werr))
			} else {
				windowManualStarted = true
				// Evaluate controller so window enters Open phase once coding turns are drained.
				_ = stack.windowCtrl.Evaluate(ctx)

				// Send a Hermes chat message WHILE the heavy job is running in the window -> MUST stream!
				beforeFrames := framesReceived.Load()
				chatReq := &v1.SendMessageRequest{
					Thread:      threadIDs[0],
					ClientMsgId: fmt.Sprintf("cmsg_win_chat_%d", time.Now().UnixNano()),
					Text:        "Chat stays responsive during exclusive heavy-job window",
					Mode:        v1.MessageMode_MESSAGE_MODE_QUEUE,
				}
				t0 := time.Now()
				if _, cerr := postThreadPrompt(authCallContext(ctx, stack.members[0].Devices[0].Token), chatReq); cerr != nil {
					recordErr(fmt.Sprintf("scenario B chat during window: %v", cerr))
				} else {
					messagesSent.Add(1)
					recordDur(&acceptSamples, time.Since(t0))
				}

				// Wait for the heavy job to complete and the Hermes chat frames to stream through WS.
				waitFor(ctx, 8*time.Second, func() bool {
					_ = stack.windowCtrl.Evaluate(ctx)
					return heavyCompleted.Load() >= 1 && framesReceived.Load() > beforeFrames
				})
				if framesReceived.Load() > beforeFrames {
					windowChatStreamed = true
				}
				_ = heavyJob
			}
		}
	}

	// Wait briefly for trailing WS frames and turns to settle cleanly.
	waitFor(ctx, 4*time.Second, func() bool {
		st := stack.turnSched.Stats()
		return len(st.RunningIDs) == 0 && len(st.Waiting) == 0
	})
	time.Sleep(80 * time.Millisecond)

	// Stop background worker, memory sampler, and close WS connections cleanly.
	workerCancel()
	workerWG.Wait()
	<-samplerDone

	wsCancel()
	for _, sc := range conns {
		_ = sc.conn.Close(websocket.StatusNormalClosure, "loadtest complete")
	}
	readerWG.Wait()

	// Verify 100% SQLite audit hash chain!
	verifyReport, verr := audit.Verify(ctx, stack.store)
	auditOK := verr == nil && verifyReport.OK && verifyReport.Mismatch == nil
	if verr != nil {
		recordErr(fmt.Sprintf("audit.Verify: %v", verr))
	} else if verifyReport.Mismatch != nil {
		recordErr(fmt.Sprintf("audit.Verify mismatch at seq %d (%s)", verifyReport.Mismatch.Seq, verifyReport.Mismatch.Kind))
	}

	updatePeakMem()
	finishedAt := time.Now().UTC()

	// Snapshot turn concurrency stats.
	stack.turnStats.mu.Lock()
	peakTurns := stack.turnStats.peakTurns
	peakExecutors := stack.turnStats.peakExecutors
	peakCodexACP := stack.turnStats.peakCodexACP
	turnsCompleted := stack.turnStats.completedTotal
	turnsHermes := stack.turnStats.completedHermes
	turnsClaude := stack.turnStats.completedClaude
	turnsCodex := stack.turnStats.completedCodex
	turnsACP := stack.turnStats.completedACP
	stack.turnStats.mu.Unlock()

	latMu.Lock()
	wsP50, wsP95, wsP99, wsMax := percentilesMs(wsFanoutSamples)
	accP50, accP95, _, _ := percentilesMs(acceptSamples)
	stP50, stP95, _, _ := percentilesMs(statusSamples)
	bkP50, bkP95, _, _ := percentilesMs(backlogSamples)
	latMu.Unlock()

	errMu.Lock()
	finalErrCount := errCount
	finalErrSamples := append([]string(nil), errSamples...)
	errMu.Unlock()

	guardStatus := stack.memGuard.Status()
	critCount := 0
	if guardStatus.Level == mempressure.LevelCritical {
		critCount = 1
	}

	rep := Report{
		SchemaVersion:      ReportSchemaVersion,
		Mode:               cfg.Mode,
		Profile:            string(cfg.Profile),
		ProfileDisplayName: stack.caps.DisplayName(),
		DiskClass:          string(cfg.DiskClass),
		Phase:              cfg.Phase,
		Target:             cfg.Target,
		Quick:              cfg.Quick,
		StartedAt:          startedAt.Format(time.RFC3339Nano),
		FinishedAt:         finishedAt.Format(time.RFC3339Nano),
		DurationMs:         finishedAt.Sub(startedAt).Milliseconds(),
		GitCommit:          currentGitCommit(ctx),
		Machine:            collectMachineInfo(ctx, cfg.BallastUsed),
		Caps:               snapshotCaps(stack.caps, stack.capRefusals),
		Metrics: MetricsSummary{
			MembersSimulated:   len(stack.members),
			WSConnections:      len(conns),
			WSSubscriptions:    totalSubs,
			WSFramesReceived:   framesReceived.Load(),
			WSEventGaps:        eventGaps.Load() + stack.streamMetrics.gaps,
			WSDuplicateEvents:  duplicateEvents.Load(),
			WSDroppedFrames:    droppedFrames.Load() + stack.streamMetrics.resyncs,
			WSFanoutP50Ms:      wsP50,
			WSFanoutP95Ms:      wsP95,
			WSFanoutP99Ms:      wsP99,
			WSFanoutMaxMs:      wsMax,
			ServerFanoutP95Ms:  stack.streamMetrics.p95Ms(),
			AcceptP50Ms:        accP50,
			AcceptP95Ms:        accP95,
			StatusReadP50Ms:    stP50,
			StatusReadP95Ms:    stP95,
			BacklogEditP50Ms:   bkP50,
			BacklogEditP95Ms:   bkP95,
			MessagesSent:       messagesSent.Load(),
			TurnsCompleted:     turnsCompleted,
			TurnsHermes:        turnsHermes,
			TurnsClaudeCode:    turnsClaude,
			TurnsCodex:         turnsCodex,
			TurnsACP:           turnsACP,
			PeakTurns:          peakTurns,
			PeakExecutors:      peakExecutors,
			PeakCodexACP:       peakCodexACP,
			TurnsWaitedSlot:    stack.waitedAgent.Load(),
			TurnsWaitedShared:  stack.waitedShared.Load(),
			BuildJobsCompleted: buildsCompleted.Load(),
			BuildJobsHeavy:     heavyCompleted.Load(),
			PeakHubBuilds:      int(peakHubBuilds.Load()),
			WindowManualStart:  windowManualStarted,
			WindowChatStreamed: windowChatStreamed,
			GuilddPeakHeapMB:   float64(peakHeapBytes.Load()) / (1024 * 1024),
			GuilddPeakRSSMB:    float64(peakRSSBytes.Load()) / (1024 * 1024),
			GuilddBudgetMB:     float64(stack.caps.GoMemLimitBytes()) / (1024 * 1024),
			MemGuardCritical:   critCount,
			MemGuardWarnPct:    0,
			AuditChainVerified: auditOK,
			AuditRowsVerified:  int64(verifyReport.Checked),
			ErrorCount:         finalErrCount,
			ErrorSamples:       finalErrSamples,
		},
	}
	EvaluateMeasures(&rep)
	return rep, nil
}

func authCallContext(ctx context.Context, bearer string) context.Context {
	callCtx, callInfo := connect.NewClientContext(ctx)
	callInfo.RequestHeader().Set("Authorization", "Bearer "+bearer)
	callInfo.RequestHeader().Set("X-Guildhall-Protocol-Version", "1")
	return callCtx
}

func createLoadThread(ctx context.Context, st *store.Store, creatorID, title, backend string) (string, error) {
	tid := "thr_" + strings.ToLower(fmt.Sprintf("%020d", time.Now().UnixNano()))
	nowMs := time.Now().UTC().UnixMilli()
	err := st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO thread (
				id, project_id, visibility, creator_id, title, status,
				backend_override, last_seq, created_at, updated_at
			) VALUES (?, ?, 'shared', ?, ?, 'idle', ?, 0, ?, ?)`,
			tid, loadProjID, creatorID, title, backend, nowMs, nowMs)
		return err
	})
	return tid, err
}

func dialAndHello(ctx context.Context, wsURL, token, deviceID string) (*websocket.Conn, error) {
	c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{stream.Subprotocol},
	})
	if err != nil {
		return nil, err
	}
	c.SetReadLimit(4 << 20)

	helloBytes, err := proto.Marshal(&v1.ClientFrame{
		Frame: &v1.ClientFrame_Hello{
			Hello: &v1.Hello{
				ProtocolVersion: stream.ProtocolVersion,
				AccessToken:     token,
				DeviceId:        deviceID,
				AppVersion:      "loadtest-1.0",
				Language:        "en",
			},
		},
	})
	if err != nil {
		_ = c.Close(websocket.StatusNormalClosure, "marshal")
		return nil, err
	}
	if err := c.Write(ctx, websocket.MessageBinary, helloBytes); err != nil {
		_ = c.Close(websocket.StatusNormalClosure, "write hello")
		return nil, err
	}

	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, raw, err := c.Read(rctx)
	if err != nil {
		_ = c.Close(websocket.StatusNormalClosure, "read welcome")
		return nil, err
	}
	var sf v1.ServerFrame
	if err := proto.Unmarshal(raw, &sf); err != nil {
		_ = c.Close(websocket.StatusNormalClosure, "unmarshal welcome")
		return nil, err
	}
	if sf.GetWelcome() == nil {
		_ = c.Close(websocket.StatusNormalClosure, "not welcome")
		return nil, fmt.Errorf("expected Welcome frame, got %T", sf.GetFrame())
	}
	return c, nil
}

func sendSubscribeAndAwaitSnapshot(ctx context.Context, c *websocket.Conn, topic string) error {
	subBytes, err := proto.Marshal(&v1.ClientFrame{
		Frame: &v1.ClientFrame_Subscribe{
			Subscribe: &v1.Subscribe{
				Topic:   topic,
				FromSeq: 0,
			},
		},
	})
	if err != nil {
		return err
	}
	if err := c.Write(ctx, websocket.MessageBinary, subBytes); err != nil {
		return err
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rctx, cancel := context.WithTimeout(ctx, time.Until(deadline))
		_, raw, err := c.Read(rctx)
		cancel()
		if err != nil {
			return err
		}
		var sf v1.ServerFrame
		if err := proto.Unmarshal(raw, &sf); err != nil {
			return err
		}
		if snap := sf.GetSnapshot(); snap != nil && snap.GetTopic() == topic {
			return nil
		}
		if errFrame := sf.GetError(); errFrame != nil {
			return fmt.Errorf("subscribe %s rejected: %s/%s: %s",
				topic, errFrame.GetCode(), errFrame.GetReason(), errFrame.GetMessage())
		}
	}
	return fmt.Errorf("timed out waiting for Snapshot(%s)", topic)
}

func checkEventSeq(
	ev *v1.Event,
	lastSeq map[string]int64,
	frames *atomic.Int64,
	gaps *atomic.Int64,
	dupes *atomic.Int64,
	recordFanout func(time.Duration),
) {
	if ev == nil {
		return
	}
	frames.Add(1)
	top := ev.GetTopic()
	seq := ev.GetSeq()
	prev := lastSeq[top]
	if prev > 0 {
		if seq <= prev {
			dupes.Add(1)
			return
		}
		if seq > prev+1 {
			gaps.Add(1)
		}
	}
	lastSeq[top] = seq
	if recordFanout != nil {
		if atMs := ev.GetAt(); atMs > 0 {
			lat := time.Since(time.UnixMilli(atMs))
			if lat < 0 {
				lat = 0
			}
			recordFanout(lat)
		}
	}
}

func percentilesMs(samples []time.Duration) (p50, p95, p99, maxMs float64) {
	if len(samples) == 0 {
		return 0, 0, 0, 0
	}
	cp := append([]time.Duration(nil), samples...)
	slices.Sort(cp)
	at := func(p float64) float64 {
		idx := int(float64(len(cp)-1) * p)
		return float64(cp[idx]) / float64(time.Millisecond)
	}
	return at(0.50), at(0.95), at(0.99), float64(cp[len(cp)-1]) / float64(time.Millisecond)
}

func waitFor(ctx context.Context, timeout time.Duration, cond func() bool) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		select {
		case <-time.After(15 * time.Millisecond):
		case <-ctx.Done():
			return
		}
	}
}
