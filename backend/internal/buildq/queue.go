package buildq

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

type execMeta struct {
	Tool      string
	Args      []string
	Branch    string
	RepoPath  string
	WorkDir   string
	Patch     []byte
	Untracked []UntrackedFile
}

type jobSub struct {
	ch   chan JobUpdate
	done chan struct{}
	once sync.Once
}

func (s *jobSub) close() {
	s.once.Do(func() {
		close(s.done)
	})
}

type clusterSnapshot struct {
	nodes          []NodeInfo
	runners        []CloudRunnerInfo
	window         WindowState
	nowMs          int64
	extDiskNormal  bool
	extDiskMaint   bool
	extMemoryGuard bool
	extPowerGuard  bool
}

// Queue owns the global build queue state, SQLite persistence in `build_job`, strictly 1 hub
// build slot in every profile (R27), multi-slot routing across hub, remote build nodes, cloud
// runners, and the exclusive window, V6 median ETA estimation (R48), coalescing, release sign-off
// (`Held`), operational guards, stream events, and live log fan-out.
type Queue struct {
	cfg          Config
	store        *store.Store
	blobs        *blob.Store
	turnAuth     TurnTokenVerifier
	audit        AuditSink
	roles        RoleChecker
	nodesDir     NodeDirectory
	cloudDir     CloudRunnerDirectory
	windowCtrl   WindowController
	diskGuard    DiskGuard
	memoryGuard  MemoryGuard
	powerGuard   PowerGuard
	devAccounts  DeveloperAccountChecker
	alerts       AlertSink
	log          *slog.Logger
	now          func() time.Time
	logs         *logStore
	allowedKinds map[Kind]bool

	mu               sync.Mutex
	closed           bool
	paused           bool
	pausedBy         string
	pausedAt         *int64
	pauseReason      string
	killSwitch       bool
	diskGuardOn      bool
	memoryGuardOn    bool
	powerGuardOn     bool
	windowState      WindowState
	nodeRequired     map[string]bool
	eta              *etaEstimator
	runningHubJobID  string
	runningNodeJobs  map[string]string              // nodeID -> jobID (strictly 1 per node)
	runningCloudJobs map[string]map[string]struct{} // "cloud:<id>" -> set of jobIDs
	preApproved      map[string]bool                // internal pre-approved jobs
	active           map[string]*Job                // Queued | Held | Preparing | Running
	execData         map[string]*execMeta
	cancelReq        map[string]bool
	cancelCh         map[string]chan struct{}
	subs             map[string]map[*jobSub]struct{}
	wakeCh           chan struct{}
	orderSeq         int64
	windowNotify     func(context.Context)
}

// New initializes a Queue backed by deps.Store, hydrates active build_job rows and V6 median ETA
// history from SQLite, and enforces Caps.BuildJobsOnHub() == 1 (R27).
func New(ctx context.Context, cfg Config, deps Deps) (*Queue, error) {
	if deps.Store == nil {
		return nil, errors.New("buildq: store is required")
	}
	c := cfg.withDefaults()
	if c.Caps.BuildJobsOnHub() != 1 {
		return nil, fmt.Errorf("buildq: BuildJobsOnHub cap is %d, must be 1 (R27)", c.Caps.BuildJobsOnHub())
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	ls, err := newLogStore(c.LogDir, c.MaxLiveLogBytes)
	if err != nil {
		return nil, err
	}
	allowed := make(map[Kind]bool, len(c.AllowedKinds))
	for _, k := range c.AllowedKinds {
		allowed[NormalizeKind(k)] = true
	}
	nr := make(map[string]bool, len(c.NodeRequired))
	for k, v := range c.NodeRequired {
		if v {
			nr[k] = true
		}
	}

	etaEst := newETAEstimator(c.ETASampleLimit, c.ETAMinSamples)
	if err := etaEst.loadFromStore(ctx, deps.Store); err != nil {
		_ = ls.Close()
		return nil, fmt.Errorf("buildq: hydrate ETA history: %w", err)
	}

	defaultWin := WindowState{
		Enabled: c.Caps.RouteHeavyOffHub(),
	}

	q := &Queue{
		cfg:              c,
		store:            deps.Store,
		blobs:            deps.Blobs,
		turnAuth:         deps.TurnAuth,
		audit:            deps.Audit,
		roles:            deps.Roles,
		nodesDir:         deps.Nodes,
		cloudDir:         deps.Cloud,
		windowCtrl:       deps.Window,
		diskGuard:        deps.DiskGuard,
		memoryGuard:      deps.MemoryGuard,
		powerGuard:       deps.PowerGuard,
		devAccounts:      deps.DevAccounts,
		alerts:           deps.Alerts,
		log:              logger,
		now:              now,
		logs:             ls,
		allowedKinds:     allowed,
		windowState:      defaultWin,
		nodeRequired:     nr,
		eta:              etaEst,
		runningNodeJobs:  make(map[string]string),
		runningCloudJobs: make(map[string]map[string]struct{}),
		preApproved:      make(map[string]bool),
		active:           make(map[string]*Job),
		execData:         make(map[string]*execMeta),
		cancelReq:        make(map[string]bool),
		cancelCh:         make(map[string]chan struct{}),
		subs:             make(map[string]map[*jobSub]struct{}),
		wakeCh:           make(chan struct{}),
	}

	if err := q.loadActive(ctx); err != nil {
		_ = ls.Close()
		return nil, err
	}
	return q, nil
}

// Close stops waiting claimers and closes open live log handles.
func (q *Queue) Close() error {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.wakeCh)
		for _, ch := range q.cancelCh {
			safeCloseSignal(ch)
		}
		q.cancelCh = make(map[string]chan struct{})
		for _, set := range q.subs {
			for sub := range set {
				sub.close()
			}
		}
		q.subs = make(map[string]map[*jobSub]struct{})
	}
	q.mu.Unlock()
	return q.logs.Close()
}

// BootID returns guildd's boot ID configured on the queue.
func (q *Queue) BootID() string { return q.cfg.BootID }

// HubSlots returns the enforced hub slot cap (always 1 per R27).
func (q *Queue) HubSlots() int { return q.cfg.Caps.BuildJobsOnHub() }

// ProfileName returns the active hub profile name (`lean`, `standard`, `plus`).
func (q *Queue) ProfileName() string { return string(q.cfg.Caps.Name()) }

func (q *Queue) isKindAllowed(k Kind) bool {
	nk := NormalizeKind(k)
	if !nk.Valid() {
		return false
	}
	if q.cfg.AllowAllKinds {
		return true
	}
	return q.allowedKinds[nk]
}

// readClusterSnapshot gathers live nodes, cloud runners, and exclusive window state outside q.mu.
func (q *Queue) readClusterSnapshot(ctx context.Context) clusterSnapshot {
	var nodes []NodeInfo
	if q.nodesDir != nil {
		if list, err := q.nodesDir.ListNodes(ctx); err == nil {
			nodes = list
		} else {
			q.log.Warn("buildq: list nodes failed", "err", err)
		}
	}
	var runners []CloudRunnerInfo
	if q.cloudDir != nil {
		if list, err := q.cloudDir.ListCloudRunners(ctx); err == nil {
			runners = list
		} else {
			q.log.Warn("buildq: list cloud runners failed", "err", err)
		}
	}
	q.mu.Lock()
	wc := q.windowCtrl
	win := q.windowState
	q.mu.Unlock()
	if wc != nil {
		win = wc.WindowState()
	}
	var extDiskNormal, extDiskMaint, extMemory, extPower bool
	if q.diskGuard != nil {
		extDiskNormal = q.diskGuard.AllowBuildStart(false) != nil
		extDiskMaint = q.diskGuard.AllowBuildStart(true) != nil
	}
	if q.memoryGuard != nil {
		extMemory = q.memoryGuard.AllowBuildStart() != nil
	}
	if q.powerGuard != nil {
		extPower = q.powerGuard.OnBattery()
	}
	return clusterSnapshot{
		nodes:          nodes,
		runners:        runners,
		window:         win,
		nowMs:          q.now().UTC().UnixMilli(),
		extDiskNormal:  extDiskNormal,
		extDiskMaint:   extDiskMaint,
		extMemoryGuard: extMemory,
		extPowerGuard:  extPower,
	}
}

func (q *Queue) guardSnapshotLocked(snap clusterSnapshot) guardSnapshot {
	return guardSnapshot{
		paused:          q.paused,
		killSwitch:      q.killSwitch,
		diskGuardNormal: q.diskGuardOn || snap.extDiskNormal,
		diskGuardMaint:  snap.extDiskMaint,
		memoryGuard:     q.memoryGuardOn || snap.extMemoryGuard,
		powerGuard:      q.powerGuardOn || snap.extPowerGuard,
	}
}

// loadActive hydrates in-memory active jobs from SQLite on startup.
func (q *Queue) loadActive(ctx context.Context) error {
	jobs, err := q.queryJobs(ctx, `
		WHERE state IN ('Queued', 'Held', 'Preparing', 'Running')
		ORDER BY enqueued_at ASC, id ASC`)
	if err != nil {
		return fmt.Errorf("buildq: load active jobs: %w", err)
	}
	snap := q.readClusterSnapshot(ctx)
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, j := range jobs {
		q.active[j.ID] = j
		if j.State == StatePreparing || j.State == StateRunning {
			switch {
			case j.RanOn == RouteHub || j.RanOn == RouteWindow || (j.RanOn == "" && j.NodeID == ""):
				q.runningHubJobID = j.ID
			case strings.HasPrefix(j.RanOn, RouteNodePrefix):
				nid := j.NodeID
				if nid == "" {
					nid = strings.TrimPrefix(j.RanOn, RouteNodePrefix)
				}
				if nid != "" {
					q.runningNodeJobs[nid] = j.ID
				}
			case strings.HasPrefix(j.RanOn, RouteCloudPrefix):
				if q.runningCloudJobs[j.RanOn] == nil {
					q.runningCloudJobs[j.RanOn] = make(map[string]struct{})
				}
				q.runningCloudJobs[j.RanOn][j.ID] = struct{}{}
			}
		}
	}
	q.recomputeAllLocked(snap)
	return nil
}

// Submit validates, classifies, checks admission preconditions (developer accounts, no_windows_builder,
// no_heavy_builder), optionally coalesces superseded queued same-thread compile/test jobs, persists
// to SQLite, emits stream events, and wakes waiting slot claimers.
func (q *Queue) Submit(ctx context.Context, spec SubmitSpec) (*Job, error) {
	kind := NormalizeKind(spec.Kind)
	if kind == "" {
		kind = KindCompile
	}
	if !q.isKindAllowed(kind) {
		if !kind.Valid() {
			return nil, invalidArg(fmt.Sprintf("unknown build job kind %q", kind))
		}
		return nil, invalidArg(fmt.Sprintf("build job kind %q is not enabled on this queue", kind))
	}

	cmdStr := strings.TrimSpace(spec.Cmd)
	tool := strings.TrimSpace(spec.Tool)
	args := append([]string(nil), spec.Args...)
	if cmdStr == "" && tool != "" {
		cmdStr = MarshalCommand(tool, args)
	}
	if cmdStr == "" {
		return nil, invalidArg("build command is required")
	}
	if tool == "" {
		toks := SplitCommand(cmdStr)
		if len(toks) > 0 {
			tool, args = extractToolAndArgs(toks)
		}
	}

	prio := spec.Priority
	if prio == "" {
		if kind == KindMaintenance {
			prio = PriorityMaintenance
		} else {
			prio = PriorityNormal
		}
	}
	if !prio.Valid() {
		return nil, invalidArg(fmt.Sprintf("invalid job priority %q", prio))
	}

	// Copy node_required map under lock before classification.
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return nil, errors.New("buildq: queue is closed")
	}
	nrCopy := make(map[string]bool, len(q.nodeRequired))
	for k, v := range q.nodeRequired {
		nrCopy[k] = v
	}
	q.mu.Unlock()

	cls := ClassifyDetail(kind, tool, args, &spec, q.cfg.Caps, nrCopy)

	timeoutS := spec.TimeoutS
	if timeoutS <= 0 {
		if cls.Class == ClassHeavy && q.cfg.Caps.RouteHeavyOffHub() {
			timeoutS = int32(DefaultHeavyTimeoutLean / time.Second)
		} else {
			timeoutS = int32(kind.DefaultTimeout() / time.Second)
		}
	}
	maxS := int32(MaxTimeoutDuration / time.Second)
	if timeoutS > maxS {
		timeoutS = maxS
	}

	// Persist patch to blob store if available and raw patch bytes were provided.
	patchBlob := spec.SrcPatchBlob
	if patchBlob == "" && len(spec.Patch) > 0 && q.blobs != nil {
		meta, err := q.blobs.Put(ctx, bytes.NewReader(spec.Patch), blob.PutOptions{Class: blob.ClassPatch})
		if err != nil {
			return nil, fmt.Errorf("buildq: store patch blob: %w", err)
		}
		patchBlob = meta.SHA256
	}

	snap := q.readClusterSnapshot(ctx)

	// Optional developer account confirmation gate (Dev Plan §4.2, R44). Windows uses its pluggable
	// provider (default `none`, unsigned) and is never refused for a missing certificate.
	var earlyFailErr error
	if cls.NeedsSigning && !cls.IsWindows && q.devAccounts != nil {
		platform := strings.ToLower(strings.TrimSpace(spec.Platform))
		if platform == "" && spec.Signing != nil {
			platform = strings.ToLower(strings.TrimSpace(spec.Signing.Platform))
		}
		if platform != "" && platform != "windows" {
			confirmed, derr := q.devAccounts.IsAccountConfirmed(ctx, platform, spec.AppKey)
			if derr != nil {
				return nil, fmt.Errorf("buildq: check developer account %s: %w", platform, derr)
			}
			if !confirmed {
				earlyFailErr = ErrDeveloperAccountUnconfirmed
			}
		}
	}

	jobID := "job_" + ulid.Make().String()
	title := strings.TrimSpace(spec.Title)
	if title == "" {
		title = cmdStr
	}

	var signingInfo *SigningInfo
	if spec.Signing != nil {
		cp := *spec.Signing
		signingInfo = &cp
	} else if cls.NeedsSigning || spec.AppKey != "" || spec.Channel != "" {
		signingInfo = &SigningInfo{
			AppKey:   spec.AppKey,
			Platform: strings.ToLower(strings.TrimSpace(spec.Platform)),
			Channel:  spec.Channel,
		}
	}
	var buildNum *int64
	if spec.BuildNumber != nil {
		v := *spec.BuildNumber
		buildNum = &v
	}

	initialState := StateQueued
	if kind.RequiresSignOff() && !spec.PreApproved {
		initialState = StateHeld
	}

	coalesceKey := computeCoalesceKey(spec.ThreadID, kind, cmdStr, spec.CwdRel, spec.Branch)

	job := &Job{
		ID:             jobID,
		Kind:           kind,
		ProjectID:      spec.ProjectID,
		ThreadID:       spec.ThreadID,
		TurnID:         spec.TurnID,
		InitiatorID:    spec.InitiatorID,
		Priority:       prio,
		State:          initialState,
		EnqueuedAt:     snap.nowMs,
		Cmd:            cmdStr,
		Tool:           tool,
		Args:           args,
		CwdRel:         spec.CwdRel,
		Branch:         spec.Branch,
		RepoPath:       spec.RepoPath,
		WorkDir:        spec.WorkDir,
		SrcCommit:      spec.SrcCommit,
		SrcPatchBlob:   patchBlob,
		Patch:          append([]byte(nil), spec.Patch...),
		Untracked:      spec.Untracked,
		Toolchain:      spec.Toolchain,
		TimeoutS:       timeoutS,
		CoalesceKey:    coalesceKey,
		ResourceClass:  cls.Class,
		HeavyType:      cls.HeavyType,
		JobTypeID:      cls.JobTypeID,
		Requires:       cls.Requires,
		PinnedNode:     cls.PinnedNode,
		Route:          RouteHub,
		RouteLabel:     RouteHub,
		RouteReasonKey: RouteReasonHub,
		NeedsSigning:   cls.NeedsSigning,
		Signing:        signingInfo,
		BuildNumber:    buildNum,
		RetryOf:        spec.RetryOf,
		NodeRequired:   cls.NodeRequired,
		Title:          title,
		AppKey:         spec.AppKey,
		Channel:        spec.Channel,
	}
	if signingInfo != nil {
		job.DevinfoCommit = signingInfo.DevinfoCommit
		job.SigningSummary = signingInfo.FormatSummary()
	}

	// Check routing early-failure conditions (no_windows_builder, no_trusted_windows_signer, no_heavy_builder).
	q.mu.Lock()
	g := q.guardSnapshotLocked(snap)
	hubBusy := q.runningHubJobID != ""
	rd := q.evaluateJobRouteLocked(job, snap.nodes, snap.runners, snap.window, g, snap.nowMs, hubBusy, 0, true)
	q.mu.Unlock()
	if earlyFailErr == nil && rd.EarlyFailErr != nil {
		earlyFailErr = rd.EarlyFailErr
	}

	// Early failure at admission (Master Plan C12 line 4691, Dev Plan §4.11, §19.7):
	// Persist the Failed row with end_reason, emit build.job.ended, audit build.failed_early,
	// and return the canonical WireError.
	if earlyFailErr != nil {
		we, _ := asWireError(earlyFailErr)
		endReason := ""
		summary := earlyFailErr.Error()
		if we != nil {
			endReason = we.Reason
			summary = we.Message
		}
		exitCode := int32(69)
		endedAt := snap.nowMs
		job.State = StateFailed
		job.EndedAt = &endedAt
		job.ExitCode = &exitCode
		job.EndReason = endReason
		job.Summary = summary
		job.Route = rd.Route
		job.RouteLabel = rd.RouteLabel
		job.WaitReason = ""
		job.Position = 0

		if err := q.persistEarlyFailure(ctx, job, spec.IdempotencyKey); err != nil {
			return nil, err
		}
		return nil, earlyFailErr
	}

	var (
		jobSnap      *Job
		replacedSnap *Job
		movedJobs    []*Job
	)

	err := q.store.Tx(ctx, func(w *store.Writer) error {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return errors.New("buildq: queue is closed")
		}

		// Coalescing check (§4.3): superseded queued same-thread compile/test job with same key.
		var replacedJob *Job
		canCoalesce := !q.cfg.DisableCoalescing && !spec.NoCoalesce &&
			spec.ThreadID != "" && (kind == KindCompile || kind == KindTest) && initialState == StateQueued
		if canCoalesce {
			for _, existing := range q.active {
				if existing.State == StateQueued && existing.CoalesceKey == coalesceKey {
					if replacedJob == nil || existing.EnqueuedAt < replacedJob.EnqueuedAt {
						replacedJob = existing
					}
				}
			}
		}

		// Capacity check (a coalesced submission replaces an existing queued row rather than growing).
		if replacedJob == nil {
			totalQueued := 0
			threadQueued := 0
			for _, existing := range q.active {
				if existing.State == StateQueued || existing.State == StateHeld {
					totalQueued++
					if spec.ThreadID != "" && existing.ThreadID == spec.ThreadID {
						threadQueued++
					}
				}
			}
			if totalQueued >= q.cfg.MaxQueuedTotal {
				q.mu.Unlock()
				return ErrQueueFull
			}
			if spec.ThreadID != "" && threadQueued >= q.cfg.MaxQueuedPerThread {
				q.mu.Unlock()
				return ErrQueueFull
			}
		} else {
			// Retain the superseded job's enqueued_at so the thread keeps its queue place (§4.3).
			job.EnqueuedAt = replacedJob.EnqueuedAt
		}

		// Apply initial route decision cleanly.
		applyRouteDecision(job, rd)

		// Capture prior positions/ETAs to emit build.job.position for shifted jobs.
		oldPos := make(map[string]int32, len(q.active))
		oldETA := make(map[string]*int64, len(q.active))
		for id, aj := range q.active {
			oldPos[id] = aj.Position
			if aj.EtaAt != nil {
				v := *aj.EtaAt
				oldETA[id] = &v
			}
		}

		// Optimistically update in-memory state to compute exact position & ETA before SQLite insert.
		var savedReplacedExec *execMeta
		if replacedJob != nil {
			delete(q.active, replacedJob.ID)
			savedReplacedExec = q.execData[replacedJob.ID]
			delete(q.execData, replacedJob.ID)
		}
		q.active[job.ID] = job
		q.execData[job.ID] = &execMeta{
			Tool:      tool,
			Args:      args,
			Branch:    spec.Branch,
			RepoPath:  spec.RepoPath,
			WorkDir:   spec.WorkDir,
			Patch:     append([]byte(nil), spec.Patch...),
			Untracked: spec.Untracked,
		}
		if spec.PreApproved {
			q.preApproved[job.ID] = true
		}

		q.recomputeAllLocked(snap)
		jobSnap = cloneJob(job)
		if replacedJob != nil {
			rc := cloneJob(replacedJob)
			rc.State = StateReplaced
			ended := snap.nowMs
			rc.EndedAt = &ended
			rc.ReplacedBy = job.ID
			rc.Position = 0
			rc.EtaAt = nil
			replacedSnap = rc
		}
		movedJobs = nil
		for id, aj := range q.active {
			if id == job.ID {
				continue
			}
			if oldPos[id] != aj.Position || !int64PtrEqual(oldETA[id], aj.EtaAt) {
				movedJobs = append(movedJobs, cloneJob(aj))
			}
		}
		snapshotJobs, snapshotStatus := q.snapshotLocked(snap.window)
		q.mu.Unlock()

		rollbackMem := func() {
			q.mu.Lock()
			delete(q.active, job.ID)
			delete(q.execData, job.ID)
			delete(q.preApproved, job.ID)
			if replacedJob != nil {
				q.active[replacedJob.ID] = replacedJob
				if savedReplacedExec != nil {
					q.execData[replacedJob.ID] = savedReplacedExec
				}
			}
			q.recomputeAllLocked(snap)
			q.mu.Unlock()
		}

		if err := q.insertJobRowTx(ctx, w, jobSnap); err != nil {
			rollbackMem()
			return err
		}

		if replacedSnap != nil {
			if _, err := w.ExecContext(ctx, `
				UPDATE build_job
				SET state = 'Replaced', ended_at = ?, replaced_by = ?, eta_at = NULL
				WHERE id = ? AND state = 'Queued'`,
				snap.nowMs, jobSnap.ID, replacedSnap.ID); err != nil {
				rollbackMem()
				return fmt.Errorf("buildq: coalesce replace job %s: %w", replacedSnap.ID, err)
			}
		}

		if patchBlob != "" && q.blobs != nil {
			if err := q.blobs.AddRef(ctx, w, patchBlob); err != nil {
				rollbackMem()
				return fmt.Errorf("buildq: add patch blob ref %s: %w", patchBlob, err)
			}
		}

		// Persist updated ETAs on shifted jobs.
		for _, mj := range movedJobs {
			if _, err := w.ExecContext(ctx, `UPDATE build_job SET eta_at = ? WHERE id = ?`,
				nullInt64(mj.EtaAt), mj.ID); err != nil {
				rollbackMem()
				return fmt.Errorf("buildq: update eta_at for %s: %w", mj.ID, err)
			}
		}

		// Emit stream events (build.job.ended for replaced, build.job.queued, build.job.position,
		// buildq.changed, build.job.routed).
		if replacedSnap != nil {
			repPayload := &v1.BuildJobPayload{
				Job:      replacedSnap.ToProto(),
				Position: 0,
				Route:    replacedSnap.routeProto(),
				Summary:  "superseded by " + jobSnap.ID,
			}
			if err := q.appendJobEventTx(ctx, w, "job:"+replacedSnap.ID, "build.job.ended", repPayload, ""); err != nil {
				rollbackMem()
				return err
			}
			if replacedSnap.ThreadID != "" {
				if err := q.appendJobEventTx(ctx, w, "thread:"+replacedSnap.ThreadID, "build.job.ended", repPayload, ""); err != nil {
					rollbackMem()
					return err
				}
			}
		}

		queuedPayload := &v1.BuildJobPayload{
			Job:      jobSnap.ToProto(),
			Position: jobSnap.Position,
			EtaAt:    cloneProtoInt64(jobSnap.EtaAt),
			Route:    jobSnap.routeProto(),
		}
		if err := q.appendJobEventTx(ctx, w, "job:"+jobSnap.ID, "build.job.queued", queuedPayload, spec.IdempotencyKey); err != nil {
			rollbackMem()
			return err
		}
		if jobSnap.ThreadID != "" {
			if err := q.appendJobEventTx(ctx, w, "thread:"+jobSnap.ThreadID, "build.job.queued", queuedPayload, spec.IdempotencyKey); err != nil {
				rollbackMem()
				return err
			}
		}
		for _, mj := range movedJobs {
			if err := q.appendPositionEventsTx(ctx, w, mj); err != nil {
				rollbackMem()
				return err
			}
		}
		if err := q.appendBuildqChangedTx(ctx, w, snapshotJobs, snapshotStatus, spec.IdempotencyKey); err != nil {
			rollbackMem()
			return err
		}
		if err := q.appendRoutedEventTx(ctx, w, jobSnap); err != nil {
			rollbackMem()
			return err
		}

		if q.audit != nil {
			actor := jobSnap.InitiatorID
			if actor == "" {
				actor = "system"
			}
			details := map[string]any{
				"kind":           string(jobSnap.Kind),
				"resource_class": string(jobSnap.ResourceClass),
				"route":          jobSnap.Route,
				"priority":       string(jobSnap.Priority),
				"state":          string(jobSnap.State),
				"thread_id":      jobSnap.ThreadID,
				"project_id":     jobSnap.ProjectID,
				"node_required":  jobSnap.NodeRequired,
			}
			if replacedSnap != nil {
				details["replaced_job_id"] = replacedSnap.ID
			}
			if err := q.audit.RecordTx(ctx, w, AuditEvent{
				Actor:   actor,
				Action:  "build.submitted",
				Target:  jobSnap.ID,
				Details: details,
			}); err != nil {
				rollbackMem()
				return fmt.Errorf("buildq: audit build.submitted: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	q.log.Info("build job submitted",
		"job_id", jobSnap.ID,
		"kind", jobSnap.Kind,
		"resource_class", jobSnap.ResourceClass,
		"heavy_type", jobSnap.HeavyType,
		"node_required", jobSnap.NodeRequired,
		"state", jobSnap.State,
		"route", jobSnap.Route,
		"position", jobSnap.Position,
	)

	if replacedSnap != nil {
		q.notifyJob(replacedSnap.ID, JobUpdate{
			Type:       "replaced",
			JobID:      replacedSnap.ID,
			State:      StateReplaced,
			ReplacedBy: jobSnap.ID,
		})
	}
	for _, mj := range movedJobs {
		q.notifyJob(mj.ID, JobUpdate{
			Type:       "position",
			JobID:      mj.ID,
			State:      mj.State,
			Position:   mj.Position,
			EtaAt:      cloneInt64(mj.EtaAt),
			Route:      mj.Route,
			RouteLabel: mj.RouteLabel,
			WaitReason: mj.WaitReason,
		})
	}
	q.wakeClaimers()
	q.notifyWindow(ctx)
	return jobSnap, nil
}

func (q *Queue) persistEarlyFailure(ctx context.Context, job *Job, idempotencyKey string) error {
	return q.store.Tx(ctx, func(w *store.Writer) error {
		if err := q.insertJobRowTx(ctx, w, job); err != nil {
			return err
		}
		endPayload := &v1.BuildJobPayload{
			Job:      job.ToProto(),
			Position: 0,
			Route:    job.routeProto(),
			Summary:  job.Summary,
		}
		if err := q.appendJobEventTx(ctx, w, "job:"+job.ID, "build.job.ended", endPayload, idempotencyKey); err != nil {
			return err
		}
		if job.ThreadID != "" {
			if err := q.appendJobEventTx(ctx, w, "thread:"+job.ThreadID, "build.job.ended", endPayload, idempotencyKey); err != nil {
				return err
			}
		}
		if q.audit != nil {
			actor := job.InitiatorID
			if actor == "" {
				actor = "system"
			}
			if err := q.audit.RecordTx(ctx, w, AuditEvent{
				Actor:  actor,
				Action: "build.failed_early",
				Target: job.ID,
				Details: map[string]any{
					"reason":         job.EndReason,
					"kind":           string(job.Kind),
					"resource_class": string(job.ResourceClass),
					"heavy_type":     job.HeavyType,
					"node_required":  job.NodeRequired,
					"project_id":     job.ProjectID,
				},
			}); err != nil {
				return fmt.Errorf("buildq: audit build.failed_early: %w", err)
			}
		}
		return nil
	})
}

// SignOffRelease records a release-manager sign-off on a Held `release`, `upload`, or
// `signing_maintenance` job (R6, R30, Master Plan C12). Once the required distinct approvals are
// recorded (1 for `release`/`upload`, 2 distinct approvers for `signing_maintenance`), the job
// transitions from Held to Queued and wakes waiting runners.
func (q *Queue) SignOffRelease(ctx context.Context, jobID, approverID, approverRole, idempotencyKey string) (*Job, error) {
	if strings.TrimSpace(jobID) == "" {
		return nil, invalidArg("job_id is required")
	}
	if strings.TrimSpace(approverID) == "" {
		return nil, invalidArg("approver_id is required")
	}

	cur, err := q.GetJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if !cur.Kind.RequiresSignOff() {
		return nil, invalidArg(fmt.Sprintf("job %q of kind %q does not require release sign-off", jobID, cur.Kind))
	}
	if cur.State != StateHeld {
		if cur.State == StateQueued || cur.State == StatePreparing || cur.State == StateRunning {
			return cur, nil
		}
		return nil, invalidArg(fmt.Sprintf("job %q is %s and cannot be signed off", jobID, cur.State))
	}

	if q.roles != nil {
		okRM, rerr := q.roles.HasRole(ctx, approverID, identity.RoleReleaseManager, identity.ScopeAll)
		if rerr != nil {
			return nil, fmt.Errorf("buildq: check release_manager role: %w", rerr)
		}
		allowed := okRM
		if !allowed && cur.Kind == KindSigningMaintenance {
			// R6/R30: signing_maintenance allows release manager + owner (super_admin).
			okSA, serr := q.roles.HasRole(ctx, approverID, identity.RoleSuperAdmin, identity.ScopeAll)
			if serr != nil {
				return nil, fmt.Errorf("buildq: check super_admin role: %w", serr)
			}
			allowed = okSA
		}
		if !allowed {
			return nil, ErrReleaseManagerRequired
		}
	}

	if approverRole == "" {
		approverRole = string(identity.RoleReleaseManager)
	}
	snap := q.readClusterSnapshot(ctx)
	cutoffMs := snap.nowMs - int64(q.cfg.ApprovalTTL/time.Millisecond)
	required := cur.Kind.RequiredApprovals()

	var (
		updated      *Job
		transitioned bool
		movedJobs    []*Job
	)

	err = q.store.Tx(ctx, func(w *store.Writer) error {
		// Load existing non-expired approvals for this job.
		rows, err := w.QueryContext(ctx, `
			SELECT approver_id FROM job_approval
			WHERE job_id = ? AND at >= ?`, jobID, cutoffMs)
		if err != nil {
			return fmt.Errorf("buildq: query job_approval %s: %w", jobID, err)
		}
		existingApprovers := make(map[string]bool)
		for rows.Next() {
			var aid string
			if serr := rows.Scan(&aid); serr != nil {
				_ = rows.Close()
				return serr
			}
			existingApprovers[aid] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		if existingApprovers[approverID] {
			if cur.Kind == KindSigningMaintenance {
				// §0.2 item 22 & R30: same account can never be both approvers.
				return ErrSelfConfirm
			}
		} else {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO job_approval (job_id, approver_id, role, at)
				VALUES (?, ?, ?, ?)
				ON CONFLICT(job_id, approver_id) DO UPDATE SET role = excluded.role, at = excluded.at`,
				jobID, approverID, approverRole, snap.nowMs); err != nil {
				return fmt.Errorf("buildq: insert job_approval %s: %w", jobID, err)
			}
			existingApprovers[approverID] = true
		}

		approvalCount := len(existingApprovers)
		if approvalCount >= required {
			transitioned = true
			q.mu.Lock()
			j := q.active[jobID]
			if j == nil || j.State != StateHeld {
				if j != nil {
					updated = cloneJob(j)
				}
				q.mu.Unlock()
				return nil
			}
			oldPos := make(map[string]int32, len(q.active))
			for id, aj := range q.active {
				oldPos[id] = aj.Position
			}
			j.State = StateQueued
			q.recomputeAllLocked(snap)
			updated = cloneJob(j)
			for id, aj := range q.active {
				if id != jobID && oldPos[id] != aj.Position {
					movedJobs = append(movedJobs, cloneJob(aj))
				}
			}
			snapshotJobs, snapshotSt := q.snapshotLocked(snap.window)
			q.mu.Unlock()

			if _, err := w.ExecContext(ctx, `
				UPDATE build_job
				SET state = 'Queued', route = ?, node_id = ?, wait_reason = ?, detached = ?, eta_at = ?
				WHERE id = ? AND state = 'Held'`,
				updated.Route, nullStr(updated.NodeID), nullStr(updated.WaitReason),
				boolToInt(updated.Detached), nullInt64(updated.EtaAt), jobID); err != nil {
				return fmt.Errorf("buildq: release job %s from Held: %w", jobID, err)
			}

			queuedPayload := &v1.BuildJobPayload{
				Job:      updated.ToProto(),
				Position: updated.Position,
				EtaAt:    cloneProtoInt64(updated.EtaAt),
				Route:    updated.routeProto(),
			}
			if err := q.appendJobEventTx(ctx, w, "job:"+updated.ID, "build.job.queued", queuedPayload, idempotencyKey); err != nil {
				return err
			}
			if updated.ThreadID != "" {
				if err := q.appendJobEventTx(ctx, w, "thread:"+updated.ThreadID, "build.job.queued", queuedPayload, idempotencyKey); err != nil {
					return err
				}
			}
			for _, mj := range movedJobs {
				if err := q.appendPositionEventsTx(ctx, w, mj); err != nil {
					return err
				}
			}
			if err := q.appendBuildqChangedTx(ctx, w, snapshotJobs, snapshotSt, idempotencyKey); err != nil {
				return err
			}
			if err := q.appendRoutedEventTx(ctx, w, updated); err != nil {
				return err
			}
		} else {
			q.mu.Lock()
			if j := q.active[jobID]; j != nil {
				updated = cloneJob(j)
			}
			q.mu.Unlock()
		}

		if q.audit != nil {
			if err := q.audit.RecordTx(ctx, w, AuditEvent{
				Actor:  approverID,
				Action: "build.release_approved",
				Target: jobID,
				Details: map[string]any{
					"role":         approverRole,
					"approvals":    approvalCount,
					"required":     required,
					"transitioned": transitioned,
				},
			}); err != nil {
				return fmt.Errorf("buildq: audit build.release_approved: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if updated == nil {
		return q.GetJob(ctx, jobID)
	}
	if transitioned {
		q.notifyJob(updated.ID, JobUpdate{
			Type:       "state",
			JobID:      updated.ID,
			State:      StateQueued,
			Position:   updated.Position,
			EtaAt:      cloneInt64(updated.EtaAt),
			Route:      updated.Route,
			RouteLabel: updated.RouteLabel,
			WaitReason: updated.WaitReason,
		})
		q.wakeClaimers()
	}
	return updated, nil
}

// ClaimNext long-polls until a hub-eligible Queued job can be assigned to the single hub slot
// (R27), or until waitTimeout / ctx expires. Returns (nil, nil) on timeout with no job ready.
func (q *Queue) ClaimNext(ctx context.Context, runnerID string, waitTimeout time.Duration) (*ClaimedJob, error) {
	return q.claimWithPoll(ctx, waitTimeout, func() (*ClaimedJob, error) {
		return q.TryClaimHub(ctx, runnerID)
	})
}

// ClaimForNode long-polls until an eligible Queued job can be assigned to remote build node
// `nodeID` (strictly 1 job at a time per node, R27), or until waitTimeout / ctx expires.
func (q *Queue) ClaimForNode(ctx context.Context, nodeID string, waitTimeout time.Duration) (*ClaimedJob, error) {
	return q.claimWithPoll(ctx, waitTimeout, func() (*ClaimedJob, error) {
		return q.TryClaimForNode(ctx, nodeID)
	})
}

// ClaimForCloud long-polls until an eligible Queued heavy/windows/node_required non-signing job
// can be assigned to cloud runner `runnerID` (up to its MaxSlots), or until waitTimeout / ctx expires.
func (q *Queue) ClaimForCloud(ctx context.Context, runnerID string, waitTimeout time.Duration) (*ClaimedJob, error) {
	return q.claimWithPoll(ctx, waitTimeout, func() (*ClaimedJob, error) {
		return q.TryClaimForCloud(ctx, runnerID)
	})
}

func (q *Queue) claimWithPoll(ctx context.Context, waitTimeout time.Duration, tryFn func() (*ClaimedJob, error)) (*ClaimedJob, error) {
	if waitTimeout <= 0 {
		waitTimeout = q.cfg.ClaimPollTimeout
	}
	deadline := time.NewTimer(waitTimeout)
	defer deadline.Stop()

	for {
		claimed, err := tryFn()
		if err != nil {
			return nil, err
		}
		if claimed != nil {
			return claimed, nil
		}

		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return nil, context.Canceled
		}
		wake := q.wakeCh
		q.mu.Unlock()

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, nil
		case <-wake:
		}
	}
}

// TryClaimHub attempts a single non-blocking assignment of the highest-ranked hub-eligible Queued
// job onto the single hub build slot (R27).
func (q *Queue) TryClaimHub(ctx context.Context, runnerID string) (*ClaimedJob, error) {
	snap := q.readClusterSnapshot(ctx)

	q.mu.Lock()
	if q.closed || q.runningHubJobID != "" {
		q.mu.Unlock()
		return nil, nil
	}
	q.mu.Unlock()

	var (
		claimedOK    bool
		breachAlert  bool
		jobSnap      *Job
		meta         *execMeta
		routeChanged bool
		movedJobs    []*Job
	)

	err := q.store.Tx(ctx, func(w *store.Writer) error {
		// Hard invariant (R27, Master Plan C12): never run >1 job on the hub slot.
		var runningCount int
		if err := w.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM build_job
			WHERE ran_on = 'hub' AND state IN ('Preparing', 'Running')`).Scan(&runningCount); err != nil {
			return fmt.Errorf("buildq: check hub slot invariant: %w", err)
		}
		if runningCount >= q.cfg.Caps.BuildJobsOnHub() {
			q.mu.Lock()
			inMemIdle := q.runningHubJobID == ""
			q.mu.Unlock()
			if inMemIdle {
				breachAlert = true
			}
			return nil
		}

		q.mu.Lock()
		if q.closed || q.runningHubJobID != "" {
			q.mu.Unlock()
			return nil
		}
		g := q.guardSnapshotLocked(snap)
		ordered := q.orderedQueuedLocked()
		var cand *Job
		for _, j := range ordered {
			if ok, _ := q.eligibleForHubLocked(j, g, snap.window); ok {
				cand = j
				break
			}
		}
		if cand == nil {
			q.mu.Unlock()
			return nil
		}
		candID := cand.ID
		needsApprovalCheck := cand.Kind.RequiresSignOff() && !q.preApproved[candID]
		requiredApprovals := cand.Kind.RequiredApprovals()
		q.mu.Unlock()

		// Enforce 24 h approval TTL for release/upload/signing_maintenance (R6, C12).
		if needsApprovalCheck {
			valid, aerr := q.hasValidApprovalsTx(ctx, w, candID, requiredApprovals, snap.nowMs)
			if aerr != nil {
				return aerr
			}
			if !valid {
				return q.revertToHeldTx(ctx, w, candID, snap)
			}
		}

		// Determine route and manual window metadata.
		q.mu.Lock()
		j := q.active[candID]
		if j == nil || j.State != StateQueued {
			q.mu.Unlock()
			return nil
		}
		oldRoute := j.Route
		newRoute := RouteHub
		newRouteLabel := RouteHub
		newRouteReason := RouteReasonHub
		var mw *ManualWindowInfo
		if j.ResourceClass == ClassHeavy && q.cfg.Caps.RouteHeavyOffHub() {
			// Preserve route = "window" when a heavy job runs in the exclusive window (R17).
			newRoute = RouteWindow
			newRouteLabel = RouteWindow
			newRouteReason = RouteReasonWindow
			if snap.window.Manual != nil {
				cp := *snap.window.Manual
				mw = &cp
			}
		}
		routeChanged = oldRoute != newRoute

		oldPos := make(map[string]int32, len(q.active))
		for id, aj := range q.active {
			oldPos[id] = aj.Position
		}
		q.mu.Unlock()

		var mwBy sql.NullString
		var mwAt sql.NullInt64
		if mw != nil {
			mwBy = nullStr(mw.By)
			mwAt = sql.NullInt64{Int64: mw.At, Valid: true}
		}

		res, err := w.ExecContext(ctx, `
			UPDATE build_job
			SET state = 'Preparing', route = ?, ran_on = 'hub', node_id = NULL,
			    started_at = ?, wait_reason = NULL, eta_at = NULL,
			    manual_window_by = COALESCE(?, manual_window_by),
			    manual_window_at = COALESCE(?, manual_window_at)
			WHERE id = ? AND state = 'Queued'`,
			newRoute, snap.nowMs, mwBy, mwAt, candID)
		if err != nil {
			return fmt.Errorf("buildq: claim hub job %s: %w", candID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		claimedOK = true

		q.mu.Lock()
		j = q.active[candID]
		if j != nil {
			j.State = StatePreparing
			j.Route = newRoute
			j.RouteLabel = newRouteLabel
			j.RouteReasonKey = newRouteReason
			j.NodeID = ""
			j.NodeName = ""
			j.CloudRunnerID = ""
			j.CloudRunner = ""
			j.RanOn = RouteHub
			started := snap.nowMs
			j.StartedAt = &started
			j.WaitReason = ""
			j.EtaAt = nil
			if mw != nil {
				j.ManualWindow = mw
			}
			q.runningHubJobID = j.ID
			if _, ok := q.cancelCh[j.ID]; !ok {
				q.cancelCh[j.ID] = make(chan struct{})
			}
			q.recomputeAllLocked(snap)
			jobSnap = cloneJob(j)
			meta = q.execData[j.ID]
			for id, aj := range q.active {
				if id != candID && oldPos[id] != aj.Position {
					movedJobs = append(movedJobs, cloneJob(aj))
				}
			}
		}
		snapshotJobs, snapshotStatus := q.snapshotLocked(snap.window)
		q.mu.Unlock()

		return q.emitClaimEventsTx(ctx, w, jobSnap, routeChanged, movedJobs, snapshotJobs, snapshotStatus)
	})
	if err != nil {
		return nil, err
	}
	if breachAlert && q.alerts != nil {
		_ = q.alerts.Raise(ctx, Alert{
			Kind:       "buildq_invariant_breach",
			Severity:   "critical",
			Source:     "buildq",
			SubjectRef: "hub",
			Message:    "hub build slot invariant prevented concurrent hub assignment",
		})
	}
	if !claimedOK || jobSnap == nil {
		return nil, nil
	}

	return q.finalizeClaimedJob(ctx, runnerID, jobSnap, meta, movedJobs), nil
}

// TryClaimForNode attempts a single non-blocking assignment of the highest-ranked eligible Queued
// job onto remote build node `nodeID` (strictly 1 job per node, R7, R9, R27).
func (q *Queue) TryClaimForNode(ctx context.Context, nodeID string) (*ClaimedJob, error) {
	if strings.TrimSpace(nodeID) == "" {
		return nil, invalidArg("node_id is required")
	}
	snap := q.readClusterSnapshot(ctx)

	var node NodeInfo
	found := false
	for _, n := range snap.nodes {
		if n.ID == nodeID {
			node = n
			found = true
			break
		}
	}
	if !found || !node.IsAssignable() {
		return nil, nil
	}

	q.mu.Lock()
	if q.closed || q.runningNodeJobs[nodeID] != "" {
		q.mu.Unlock()
		return nil, nil
	}
	q.mu.Unlock()

	var (
		claimedOK    bool
		jobSnap      *Job
		meta         *execMeta
		routeChanged bool
		movedJobs    []*Job
	)

	err := q.store.Tx(ctx, func(w *store.Writer) error {
		// Hard invariant (R27): never run >1 job concurrently on any single build node.
		var runningCount int
		if err := w.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM build_job
			WHERE node_id = ? AND state IN ('Preparing', 'Running')`, nodeID).Scan(&runningCount); err != nil {
			return fmt.Errorf("buildq: check node slot invariant for %s: %w", nodeID, err)
		}
		if runningCount >= 1 {
			return nil
		}

		q.mu.Lock()
		if q.closed || q.runningNodeJobs[nodeID] != "" {
			q.mu.Unlock()
			return nil
		}
		g := q.guardSnapshotLocked(snap)
		hubBusy := q.runningHubJobID != ""
		ordered := q.orderedQueuedLocked()
		hubWaits := q.estimateHubWaitsLocked(snap, ordered)

		var cand *Job
		for _, j := range ordered {
			if q.eligibleForNodeLocked(j, node, g, snap.nowMs, hubBusy, hubWaits[j.ID]) {
				cand = j
				break
			}
		}
		if cand == nil {
			q.mu.Unlock()
			return nil
		}
		candID := cand.ID
		needsApprovalCheck := cand.Kind.RequiresSignOff() && !q.preApproved[candID]
		requiredApprovals := cand.Kind.RequiredApprovals()
		q.mu.Unlock()

		if needsApprovalCheck {
			valid, aerr := q.hasValidApprovalsTx(ctx, w, candID, requiredApprovals, snap.nowMs)
			if aerr != nil {
				return aerr
			}
			if !valid {
				return q.revertToHeldTx(ctx, w, candID, snap)
			}
		}

		targetRoute := RouteNodePrefix + node.ID
		targetLabel := "node: " + nodeDisplayName(node)

		q.mu.Lock()
		j := q.active[candID]
		if j == nil || j.State != StateQueued {
			q.mu.Unlock()
			return nil
		}
		routeChanged = j.Route != targetRoute
		oldPos := make(map[string]int32, len(q.active))
		for id, aj := range q.active {
			oldPos[id] = aj.Position
		}
		q.mu.Unlock()

		res, err := w.ExecContext(ctx, `
			UPDATE build_job
			SET state = 'Preparing', route = ?, ran_on = ?, node_id = ?,
			    started_at = ?, wait_reason = NULL, detached = 0, eta_at = NULL
			WHERE id = ? AND state = 'Queued'`,
			targetRoute, targetRoute, node.ID, snap.nowMs, candID)
		if err != nil {
			return fmt.Errorf("buildq: claim node job %s for %s: %w", candID, node.ID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		claimedOK = true

		q.mu.Lock()
		j = q.active[candID]
		if j != nil {
			j.State = StatePreparing
			j.Route = targetRoute
			j.RouteLabel = targetLabel
			j.RouteReasonKey = RouteReasonNode
			j.NodeID = node.ID
			j.NodeName = nodeDisplayName(node)
			j.CloudRunnerID = ""
			j.CloudRunner = ""
			j.RanOn = targetRoute
			j.Detached = false
			started := snap.nowMs
			j.StartedAt = &started
			j.WaitReason = ""
			j.EtaAt = nil
			q.runningNodeJobs[node.ID] = j.ID
			if _, ok := q.cancelCh[j.ID]; !ok {
				q.cancelCh[j.ID] = make(chan struct{})
			}
			q.recomputeAllLocked(snap)
			jobSnap = cloneJob(j)
			meta = q.execData[j.ID]
			for id, aj := range q.active {
				if id != candID && oldPos[id] != aj.Position {
					movedJobs = append(movedJobs, cloneJob(aj))
				}
			}
		}
		snapshotJobs, snapshotStatus := q.snapshotLocked(snap.window)
		q.mu.Unlock()

		return q.emitClaimEventsTx(ctx, w, jobSnap, routeChanged, movedJobs, snapshotJobs, snapshotStatus)
	})
	if err != nil {
		return nil, err
	}
	if !claimedOK || jobSnap == nil {
		return nil, nil
	}

	return q.finalizeClaimedJob(ctx, "node:"+node.ID, jobSnap, meta, movedJobs), nil
}

// TryClaimForCloud attempts a single non-blocking assignment of the highest-ranked eligible Queued
// heavy/windows/node_required non-signing job onto cloud runner `runnerID` (Dev Plan §4.10, R42).
func (q *Queue) TryClaimForCloud(ctx context.Context, runnerID string) (*ClaimedJob, error) {
	if strings.TrimSpace(runnerID) == "" {
		return nil, invalidArg("runner_id is required")
	}
	snap := q.readClusterSnapshot(ctx)

	var runner CloudRunnerInfo
	found := false
	for _, r := range snap.runners {
		if r.ID == runnerID || (r.ID == "" && r.Name == runnerID) {
			runner = r
			found = true
			break
		}
	}
	if !found || !runner.IsDispatchable(snap.nowMs) {
		return nil, nil
	}

	targetRoute := cloudRouteID(runner)
	targetLabel := "cloud: " + cloudDisplayName(runner)
	maxSlots := runner.MaxSlots()

	q.mu.Lock()
	if q.closed || len(q.runningCloudJobs[targetRoute]) >= maxSlots {
		q.mu.Unlock()
		return nil, nil
	}
	q.mu.Unlock()

	var (
		claimedOK    bool
		jobSnap      *Job
		meta         *execMeta
		routeChanged bool
		movedJobs    []*Job
	)

	err := q.store.Tx(ctx, func(w *store.Writer) error {
		var runningCount int
		if err := w.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM build_job
			WHERE ran_on = ? AND state IN ('Preparing', 'Running')`, targetRoute).Scan(&runningCount); err != nil {
			return fmt.Errorf("buildq: check cloud slot invariant for %s: %w", targetRoute, err)
		}
		if runningCount >= maxSlots {
			return nil
		}

		q.mu.Lock()
		if q.closed || len(q.runningCloudJobs[targetRoute]) >= maxSlots {
			q.mu.Unlock()
			return nil
		}
		g := q.guardSnapshotLocked(snap)
		ordered := q.orderedQueuedLocked()
		var cand *Job
		for _, j := range ordered {
			if q.eligibleForCloudLocked(j, runner, snap.nodes, g, snap.nowMs) {
				cand = j
				break
			}
		}
		if cand == nil {
			q.mu.Unlock()
			return nil
		}
		candID := cand.ID
		routeChanged = cand.Route != targetRoute
		oldPos := make(map[string]int32, len(q.active))
		for id, aj := range q.active {
			oldPos[id] = aj.Position
		}
		q.mu.Unlock()

		res, err := w.ExecContext(ctx, `
			UPDATE build_job
			SET state = 'Preparing', route = ?, ran_on = ?, node_id = NULL,
			    started_at = ?, wait_reason = NULL, detached = 0, eta_at = NULL
			WHERE id = ? AND state = 'Queued'`,
			targetRoute, targetRoute, snap.nowMs, candID)
		if err != nil {
			return fmt.Errorf("buildq: claim cloud job %s for %s: %w", candID, targetRoute, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		claimedOK = true

		q.mu.Lock()
		j := q.active[candID]
		if j != nil {
			j.State = StatePreparing
			j.Route = targetRoute
			j.RouteLabel = targetLabel
			j.RouteReasonKey = RouteReasonCloud
			j.NodeID = ""
			j.NodeName = ""
			j.CloudRunnerID = runner.ID
			if j.CloudRunnerID == "" {
				j.CloudRunnerID = runner.Name
			}
			j.CloudRunner = cloudDisplayName(runner)
			j.RanOn = targetRoute
			j.Detached = false
			started := snap.nowMs
			j.StartedAt = &started
			j.WaitReason = ""
			j.EtaAt = nil
			if q.runningCloudJobs[targetRoute] == nil {
				q.runningCloudJobs[targetRoute] = make(map[string]struct{})
			}
			q.runningCloudJobs[targetRoute][j.ID] = struct{}{}
			if _, ok := q.cancelCh[j.ID]; !ok {
				q.cancelCh[j.ID] = make(chan struct{})
			}
			q.recomputeAllLocked(snap)
			jobSnap = cloneJob(j)
			meta = q.execData[j.ID]
			for id, aj := range q.active {
				if id != candID && oldPos[id] != aj.Position {
					movedJobs = append(movedJobs, cloneJob(aj))
				}
			}
		}
		snapshotJobs, snapshotStatus := q.snapshotLocked(snap.window)
		q.mu.Unlock()

		return q.emitClaimEventsTx(ctx, w, jobSnap, routeChanged, movedJobs, snapshotJobs, snapshotStatus)
	})
	if err != nil {
		return nil, err
	}
	if !claimedOK || jobSnap == nil {
		return nil, nil
	}

	return q.finalizeClaimedJob(ctx, targetRoute, jobSnap, meta, movedJobs), nil
}

func (q *Queue) hasValidApprovalsTx(ctx context.Context, w *store.Writer, jobID string, required int, nowMs int64) (bool, error) {
	cutoff := nowMs - int64(q.cfg.ApprovalTTL/time.Millisecond)
	var count int
	if err := w.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT approver_id) FROM job_approval
		WHERE job_id = ? AND at >= ?`, jobID, cutoff).Scan(&count); err != nil {
		return false, fmt.Errorf("buildq: check approvals for %s: %w", jobID, err)
	}
	return count >= required, nil
}

func (q *Queue) revertToHeldTx(ctx context.Context, w *store.Writer, jobID string, snap clusterSnapshot) error {
	if _, err := w.ExecContext(ctx, `
		UPDATE build_job SET state = 'Held', wait_reason = ?, eta_at = NULL
		WHERE id = ? AND state = 'Queued'`, WaitReasonSignoffRequired, jobID); err != nil {
		return fmt.Errorf("buildq: revert expired approval job %s to Held: %w", jobID, err)
	}
	q.mu.Lock()
	if j := q.active[jobID]; j != nil && j.State == StateQueued {
		j.State = StateHeld
		j.WaitReason = WaitReasonSignoffRequired
		j.Position = 0
		j.EtaAt = nil
		q.recomputeAllLocked(snap)
	}
	snapshotJobs, snapshotSt := q.snapshotLocked(snap.window)
	q.mu.Unlock()
	return q.appendBuildqChangedTx(ctx, w, snapshotJobs, snapshotSt, "")
}

func (q *Queue) emitClaimEventsTx(
	ctx context.Context,
	w *store.Writer,
	jobSnap *Job,
	routeChanged bool,
	movedJobs []*Job,
	snapshotJobs []*Job,
	snapshotStatus QueueStatus,
) error {
	if jobSnap == nil {
		return nil
	}
	if err := q.appendJobEventTx(ctx, w, "job:"+jobSnap.ID, "build.job.progress", &v1.BuildJobPayload{
		Job:      jobSnap.ToProto(),
		Position: jobSnap.Position,
		Route:    jobSnap.routeProto(),
		Label:    "preparing",
	}, ""); err != nil {
		return err
	}
	for _, mj := range movedJobs {
		if _, err := w.ExecContext(ctx, `UPDATE build_job SET eta_at = ? WHERE id = ?`,
			nullInt64(mj.EtaAt), mj.ID); err != nil {
			return fmt.Errorf("buildq: update eta_at for %s: %w", mj.ID, err)
		}
		if err := q.appendPositionEventsTx(ctx, w, mj); err != nil {
			return err
		}
	}
	if err := q.appendBuildqChangedTx(ctx, w, snapshotJobs, snapshotStatus, ""); err != nil {
		return err
	}
	if routeChanged {
		if err := q.appendRoutedEventTx(ctx, w, jobSnap); err != nil {
			return err
		}
	}
	return nil
}

func (q *Queue) finalizeClaimedJob(ctx context.Context, runnerID string, jobSnap *Job, meta *execMeta, movedJobs []*Job) *ClaimedJob {
	claimed := &ClaimedJob{
		JobID:         jobSnap.ID,
		Kind:          jobSnap.Kind,
		ResourceClass: jobSnap.ResourceClass,
		HeavyType:     jobSnap.HeavyType,
		Route:         jobSnap.Route,
		RouteLabel:    jobSnap.RouteLabel,
		NodeID:        jobSnap.NodeID,
		CloudRunnerID: jobSnap.CloudRunnerID,
		NeedsSigning:  jobSnap.NeedsSigning,
		Requires:      append([]string(nil), jobSnap.Requires...),
		Cmd:           jobSnap.Cmd,
		CwdRel:        jobSnap.CwdRel,
		SrcCommit:     jobSnap.SrcCommit,
		Toolchain:     jobSnap.Toolchain,
		TimeoutS:      jobSnap.TimeoutS,
	}
	if meta != nil {
		claimed.Tool = meta.Tool
		claimed.Args = append([]string(nil), meta.Args...)
		claimed.RepoPath = meta.RepoPath
		claimed.WorkDir = meta.WorkDir
		claimed.Patch = append([]byte(nil), meta.Patch...)
		if len(meta.Untracked) > 0 {
			claimed.Untracked = make([]UntrackedFile, len(meta.Untracked))
			for i, u := range meta.Untracked {
				claimed.Untracked[i] = UntrackedFile{
					Path: u.Path,
					Mode: u.Mode,
					Data: append([]byte(nil), u.Data...),
				}
			}
		}
	}
	if len(claimed.Patch) == 0 && jobSnap.SrcPatchBlob != "" && q.blobs != nil {
		f, _, berr := q.blobs.OpenFile(ctx, jobSnap.SrcPatchBlob)
		if berr == nil {
			patchBytes, rerr := io.ReadAll(f)
			_ = f.Close()
			if rerr == nil {
				claimed.Patch = patchBytes
			}
		}
	}

	q.log.Info("build job claimed",
		"job_id", claimed.JobID,
		"runner_id", runnerID,
		"route", claimed.Route,
		"resource_class", claimed.ResourceClass,
	)

	q.notifyJob(jobSnap.ID, JobUpdate{
		Type:       "state",
		JobID:      jobSnap.ID,
		State:      StatePreparing,
		Position:   jobSnap.Position,
		Route:      jobSnap.Route,
		RouteLabel: jobSnap.RouteLabel,
	})
	for _, mj := range movedJobs {
		q.notifyJob(mj.ID, JobUpdate{
			Type:       "position",
			JobID:      mj.ID,
			State:      mj.State,
			Position:   mj.Position,
			EtaAt:      cloneInt64(mj.EtaAt),
			Route:      mj.Route,
			RouteLabel: mj.RouteLabel,
			WaitReason: mj.WaitReason,
		})
	}
	return claimed
}

// ReportState updates an active job's state (Preparing or Running) from guild-buildd or a node/cloud runner.
func (q *Queue) ReportState(ctx context.Context, jobID string, state State, label string) error {
	if state != StatePreparing && state != StateRunning {
		return invalidArg(fmt.Sprintf("invalid runner state %q", state))
	}

	snap := q.readClusterSnapshot(ctx)
	var jobSnap *Job
	err := q.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx, `
			UPDATE build_job SET state = ?
			WHERE id = ? AND state IN ('Preparing', 'Running')`, string(state), jobID)
		if err != nil {
			return fmt.Errorf("buildq: update job state %s: %w", jobID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return notFoundErr(jobID)
		}

		q.mu.Lock()
		if j := q.active[jobID]; j != nil {
			j.State = state
			q.recomputeAllLocked(snap)
			jobSnap = cloneJob(j)
		}
		snapshotJobs, snapshotStatus := q.snapshotLocked(snap.window)
		q.mu.Unlock()

		if jobSnap != nil {
			evType := "build.job.progress"
			if state == StateRunning {
				evType = "build.job.started"
			}
			payload := &v1.BuildJobPayload{
				Job:      jobSnap.ToProto(),
				Position: jobSnap.Position,
				Route:    jobSnap.routeProto(),
				Label:    label,
			}
			if err := q.appendJobEventTx(ctx, w, "job:"+jobSnap.ID, evType, payload, ""); err != nil {
				return err
			}
			if jobSnap.ThreadID != "" {
				if err := q.appendJobEventTx(ctx, w, "thread:"+jobSnap.ThreadID, evType, payload, ""); err != nil {
					return err
				}
			}
			if err := q.appendBuildqChangedTx(ctx, w, snapshotJobs, snapshotStatus, ""); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if jobSnap != nil {
		q.notifyJob(jobID, JobUpdate{
			Type:       "state",
			JobID:      jobID,
			State:      state,
			Position:   jobSnap.Position,
			Route:      jobSnap.Route,
			RouteLabel: jobSnap.RouteLabel,
		})
	}
	return nil
}

// Heartbeat records runner liveness/progress and returns whether cancellation has been requested.
func (q *Queue) Heartbeat(ctx context.Context, jobID string, percent *int32, label string) (bool, error) {
	q.mu.Lock()
	j, active := q.active[jobID]
	cancelRequested := q.cancelReq[jobID]
	var jobSnap *Job
	if active {
		jobSnap = cloneJob(j)
	}
	q.mu.Unlock()

	if !active {
		return cancelRequested, nil
	}

	if label != "" || percent != nil {
		payload := &v1.BuildJobPayload{
			Job:      jobSnap.ToProto(),
			Position: jobSnap.Position,
			Route:    jobSnap.routeProto(),
			Percent:  percent,
			Label:    label,
		}
		_ = q.store.Tx(ctx, func(w *store.Writer) error {
			return q.appendJobEventTx(ctx, w, "job:"+jobID, "build.job.progress", payload, "")
		})
	}
	return cancelRequested, nil
}

// WatchCancel blocks until jobID is cancelled, finishes, or ctx expires.
func (q *Queue) WatchCancel(ctx context.Context, jobID string) bool {
	q.mu.Lock()
	if q.cancelReq[jobID] {
		q.mu.Unlock()
		return true
	}
	if _, active := q.active[jobID]; !active {
		q.mu.Unlock()
		return false
	}
	ch, ok := q.cancelCh[jobID]
	if !ok {
		ch = make(chan struct{})
		q.cancelCh[jobID] = ch
	}
	q.mu.Unlock()

	select {
	case <-ctx.Done():
		return false
	case <-ch:
		q.mu.Lock()
		cancelled := q.cancelReq[jobID]
		q.mu.Unlock()
		return cancelled
	}
}

// AppendLog appends one 200 ms log chunk from guild-buildd, publishes `job.log` on topic `job:<id>`,
// and fans out live bytes to subscribed shims.
func (q *Queue) AppendLog(ctx context.Context, chunk LogChunk) error {
	if chunk.JobID == "" {
		return invalidArg("job_id is required")
	}
	offset, accepted, err := q.logs.Append(chunk.JobID, chunk.Seq, chunk.Data)
	if err != nil {
		return err
	}
	if !accepted || len(chunk.Data) == 0 {
		return nil
	}

	if err := q.store.Tx(ctx, func(w *store.Writer) error {
		encoded, err := stream.EncodePayload("job.log", &v1.JobLogPayload{
			JobId:  chunk.JobID,
			Offset: offset,
			Data:   chunk.Data,
		}, "")
		if err != nil {
			return fmt.Errorf("buildq: encode job.log: %w", err)
		}
		if _, err := w.AppendEvent(ctx, "job:"+chunk.JobID, "job.log", encoded); err != nil {
			return fmt.Errorf("buildq: append job.log: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	streamName := chunk.Stream
	if streamName == "" {
		streamName = "stdout"
	}
	q.notifyJob(chunk.JobID, JobUpdate{
		Type:   "log",
		JobID:  chunk.JobID,
		Offset: offset,
		Stream: streamName,
		Data:   append([]byte(nil), chunk.Data...),
	})
	return nil
}

// Finish marks a Preparing or Running job as finished (Succeeded, Failed, Cancelled, Timed out, or
// Interrupted), persists logs/artifacts/signing_summary, records V6 median ETA duration sample,
// releases the occupied slot (hub, node, or cloud), updates positions & ETAs, emits events, and
// wakes waiting runners immediately.
func (q *Queue) Finish(ctx context.Context, jobID string, report FinishReport) (*Job, error) {
	if jobID == "" {
		return nil, invalidArg("job_id is required")
	}
	state := report.State
	if !state.IsTerminal() {
		if report.ExitCode == 0 {
			state = StateSucceeded
		} else {
			state = StateFailed
		}
	}

	logBlob, err := q.logs.PersistToBlob(ctx, jobID, q.blobs)
	if err != nil {
		q.log.Warn("buildq: failed to persist log blob", "job_id", jobID, "err", err)
	}

	snap := q.readClusterSnapshot(ctx)
	exitCode := report.ExitCode

	var artifactsJSON sql.NullString
	if len(report.Artifacts) > 0 {
		if b, merr := json.Marshal(report.Artifacts); merr == nil {
			artifactsJSON = sql.NullString{String: string(b), Valid: true}
		}
	}
	var signingJSON sql.NullString
	var devinfoCommit sql.NullString
	signingSummary := strings.TrimSpace(report.SigningSummary)
	if report.SignedWith != nil {
		if b, merr := json.Marshal(report.SignedWith); merr == nil {
			signingJSON = sql.NullString{String: string(b), Valid: true}
		}
		if report.SignedWith.DevinfoCommit != "" {
			devinfoCommit = sql.NullString{String: report.SignedWith.DevinfoCommit, Valid: true}
		}
		if signingSummary == "" {
			signingSummary = report.SignedWith.FormatSummary()
		}
	}

	var (
		finishedJob  *Job
		movedJobs    []*Job
		snapshotJobs []*Job
		snapshotSt   QueueStatus
	)

	err = q.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx, `
			UPDATE build_job
			SET state = ?, ended_at = ?, exit_code = ?, end_reason = ?, summary = ?, log_blob = ?,
			    artifacts = COALESCE(?, artifacts),
			    signing = COALESCE(?, signing),
			    devinfo_commit = COALESCE(?, devinfo_commit),
			    signing_summary = COALESCE(?, signing_summary),
			    eta_at = NULL
			WHERE id = ? AND state IN ('Queued', 'Held', 'Preparing', 'Running')`,
			string(state), snap.nowMs, exitCode, nullStr(report.EndReason), nullStr(report.Summary),
			nullStr(logBlob), artifactsJSON, signingJSON, devinfoCommit, nullStr(signingSummary), jobID)
		if err != nil {
			return fmt.Errorf("buildq: finish job %s: %w", jobID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return notFoundErr(jobID)
		}

		if logBlob != "" && q.blobs != nil {
			if err := q.blobs.AddRef(ctx, w, logBlob); err != nil {
				return fmt.Errorf("buildq: add log blob ref %s: %w", logBlob, err)
			}
		}

		q.mu.Lock()
		oldPositions := make(map[string]int32, len(q.active))
		oldETAs := make(map[string]*int64, len(q.active))
		for id, aj := range q.active {
			oldPositions[id] = aj.Position
			if aj.EtaAt != nil {
				v := *aj.EtaAt
				oldETAs[id] = &v
			}
		}
		if j, ok := q.active[jobID]; ok {
			j.State = state
			ended := snap.nowMs
			j.EndedAt = &ended
			j.ExitCode = &exitCode
			j.EndReason = report.EndReason
			j.Summary = report.Summary
			j.LogBlob = logBlob
			if len(report.Artifacts) > 0 {
				j.Artifacts = append([]Artifact(nil), report.Artifacts...)
			}
			if report.SignedWith != nil {
				cp := *report.SignedWith
				j.Signing = &cp
				if cp.DevinfoCommit != "" {
					j.DevinfoCommit = cp.DevinfoCommit
				}
			}
			if signingSummary != "" {
				j.SigningSummary = signingSummary
			}
			j.Position = 0
			j.EtaAt = nil

			// Record V6 median ETA duration sample for Succeeded or Failed jobs (R48).
			durMs := report.DurationMs
			if durMs <= 0 && j.StartedAt != nil && snap.nowMs > *j.StartedAt {
				durMs = snap.nowMs - *j.StartedAt
			}
			q.eta.Record(j.ProjectID, j.ResourceClass, state, durMs)

			// Release whichever execution slot held this job.
			if q.runningHubJobID == jobID {
				q.runningHubJobID = ""
			}
			if j.NodeID != "" && q.runningNodeJobs[j.NodeID] == jobID {
				delete(q.runningNodeJobs, j.NodeID)
			}
			if strings.HasPrefix(j.RanOn, RouteNodePrefix) {
				nid := strings.TrimPrefix(j.RanOn, RouteNodePrefix)
				if q.runningNodeJobs[nid] == jobID {
					delete(q.runningNodeJobs, nid)
				}
			}
			if strings.HasPrefix(j.RanOn, RouteCloudPrefix) {
				if set := q.runningCloudJobs[j.RanOn]; set != nil {
					delete(set, jobID)
					if len(set) == 0 {
						delete(q.runningCloudJobs, j.RanOn)
					}
				}
			}

			finishedJob = cloneJob(j)
			delete(q.active, jobID)
		}
		delete(q.execData, jobID)
		delete(q.preApproved, jobID)
		delete(q.cancelReq, jobID)
		if ch, ok := q.cancelCh[jobID]; ok {
			safeCloseSignal(ch)
			delete(q.cancelCh, jobID)
		}
		q.recomputeAllLocked(snap)
		for id, aj := range q.active {
			if oldPositions[id] != aj.Position || !int64PtrEqual(oldETAs[id], aj.EtaAt) {
				movedJobs = append(movedJobs, cloneJob(aj))
			}
		}
		snapshotJobs, snapshotSt = q.snapshotLocked(snap.window)
		q.mu.Unlock()

		if finishedJob == nil {
			rowJob, rerr := q.scanJobRow(w.QueryRowContext(ctx, selectJobSQL+` WHERE id = ?`, jobID))
			if rerr == nil {
				finishedJob = rowJob
			}
		}

		if finishedJob != nil {
			endPayload := &v1.BuildJobPayload{
				Job:      finishedJob.ToProto(),
				Position: 0,
				Route:    finishedJob.routeProto(),
				Summary:  finishedJob.Summary,
			}
			if err := q.appendJobEventTx(ctx, w, "job:"+finishedJob.ID, "build.job.ended", endPayload, ""); err != nil {
				return err
			}
			if finishedJob.ThreadID != "" {
				if err := q.appendJobEventTx(ctx, w, "thread:"+finishedJob.ThreadID, "build.job.ended", endPayload, ""); err != nil {
					return err
				}
			}
		}
		for _, mj := range movedJobs {
			if _, err := w.ExecContext(ctx, `UPDATE build_job SET eta_at = ? WHERE id = ?`,
				nullInt64(mj.EtaAt), mj.ID); err != nil {
				return fmt.Errorf("buildq: update eta_at for %s: %w", mj.ID, err)
			}
			if err := q.appendPositionEventsTx(ctx, w, mj); err != nil {
				return err
			}
		}
		if err := q.appendBuildqChangedTx(ctx, w, snapshotJobs, snapshotSt, ""); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	q.log.Info("build job finished",
		"job_id", jobID,
		"state", state,
		"exit_code", exitCode,
		"end_reason", report.EndReason,
		"duration_ms", report.DurationMs,
	)

	q.notifyJob(jobID, JobUpdate{
		Type:      "ended",
		JobID:     jobID,
		State:     state,
		ExitCode:  &exitCode,
		EndReason: report.EndReason,
		Summary:   report.Summary,
	})
	for _, mj := range movedJobs {
		q.notifyJob(mj.ID, JobUpdate{
			Type:       "position",
			JobID:      mj.ID,
			State:      mj.State,
			Position:   mj.Position,
			EtaAt:      cloneInt64(mj.EtaAt),
			Route:      mj.Route,
			RouteLabel: mj.RouteLabel,
			WaitReason: mj.WaitReason,
		})
	}
	q.wakeClaimers()
	q.notifyWindow(ctx)

	return finishedJob, nil
}

// HandleNodeLost marks any Preparing/Running job on `nodeID` as Interrupted (`node_offline`).
// Per R8 and Master Plan Part 21.9, non-side-effecting kinds (`compile`, `test`, `ui-test`,
// `windows`) with no prior retry are automatically re-queued once; signing/release/upload/
// signing_maintenance jobs are NEVER re-queued automatically.
func (q *Queue) HandleNodeLost(ctx context.Context, nodeID string) (*Job, *Job, error) {
	if strings.TrimSpace(nodeID) == "" {
		return nil, nil, invalidArg("node_id is required")
	}
	q.mu.Lock()
	jobID := q.runningNodeJobs[nodeID]
	var orig *Job
	if jobID != "" {
		if j := q.active[jobID]; j != nil {
			orig = cloneJob(j)
		}
	}
	q.mu.Unlock()
	if jobID == "" || orig == nil {
		return nil, nil, nil
	}

	interrupted, err := q.Finish(ctx, jobID, FinishReport{
		State:     StateInterrupted,
		ExitCode:  1,
		EndReason: EndReasonNodeOffline,
		Summary:   "build node went offline",
	})
	if err != nil {
		return nil, nil, err
	}

	var requeued *Job
	if orig.Kind.CanAutoRequeueOnNodeLoss() && orig.RetryOf == "" {
		rq, rerr := q.Submit(ctx, SubmitSpec{
			Kind:         orig.Kind,
			ProjectID:    orig.ProjectID,
			ThreadID:     orig.ThreadID,
			TurnID:       orig.TurnID,
			InitiatorID:  orig.InitiatorID,
			SrcCommit:    orig.SrcCommit,
			SrcPatchBlob: orig.SrcPatchBlob,
			Cmd:          orig.Cmd,
			CwdRel:       orig.CwdRel,
			Branch:       orig.Branch,
			Toolchain:    orig.Toolchain,
			Priority:     orig.Priority,
			TimeoutS:     orig.TimeoutS,
			Title:        orig.Title,
			RetryOf:      orig.ID,
			Requires:     orig.Requires,
			PinnedNode:   orig.PinnedNode,
			NodeRequired: orig.NodeRequired,
			NoCoalesce:   true,
		})
		if rerr == nil {
			requeued = rq
		}
	}
	return interrupted, requeued, nil
}

// Cancel cancels a queued/held job immediately or signals a running job for cancellation.
func (q *Queue) Cancel(ctx context.Context, jobID, actor, reason, idempotencyKey string) (*Job, error) {
	if jobID == "" {
		return nil, invalidArg("job_id is required")
	}

	q.mu.Lock()
	j, active := q.active[jobID]
	if !active {
		q.mu.Unlock()
		existing, err := q.GetJob(ctx, jobID)
		if err != nil {
			return nil, err
		}
		return existing, nil
	}
	state := j.State
	if state == StatePreparing || state == StateRunning {
		q.cancelReq[jobID] = true
		if ch, ok := q.cancelCh[jobID]; ok {
			safeCloseSignal(ch)
		}
		snap := cloneJob(j)
		q.mu.Unlock()
		if q.audit != nil {
			_ = q.store.Tx(ctx, func(w *store.Writer) error {
				return q.audit.RecordTx(ctx, w, AuditEvent{
					Actor:  actor,
					Action: "build.cancelled",
					Target: jobID,
					Details: map[string]any{
						"reason": reason,
						"state":  string(state),
					},
				})
			})
		}
		return snap, nil
	}
	q.mu.Unlock()

	snap := q.readClusterSnapshot(ctx)
	exitCode := int32(130)
	var (
		cancelledJob *Job
		movedJobs    []*Job
	)
	err := q.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx, `
			UPDATE build_job
			SET state = 'Cancelled', ended_at = ?, exit_code = ?, end_reason = 'cancelled', summary = ?, eta_at = NULL
			WHERE id = ? AND state IN ('Queued', 'Held')`,
			snap.nowMs, exitCode, nullStr(reason), jobID)
		if err != nil {
			return fmt.Errorf("buildq: cancel job %s: %w", jobID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}

		q.mu.Lock()
		oldPositions := make(map[string]int32, len(q.active))
		oldETAs := make(map[string]*int64, len(q.active))
		for id, aj := range q.active {
			oldPositions[id] = aj.Position
			if aj.EtaAt != nil {
				v := *aj.EtaAt
				oldETAs[id] = &v
			}
		}
		if aj, ok := q.active[jobID]; ok {
			aj.State = StateCancelled
			ended := snap.nowMs
			aj.EndedAt = &ended
			aj.ExitCode = &exitCode
			aj.EndReason = EndReasonCancelled
			aj.Summary = reason
			aj.Position = 0
			aj.EtaAt = nil
			cancelledJob = cloneJob(aj)
			delete(q.active, jobID)
		}
		delete(q.execData, jobID)
		delete(q.preApproved, jobID)
		q.recomputeAllLocked(snap)
		for id, aj := range q.active {
			if oldPositions[id] != aj.Position || !int64PtrEqual(oldETAs[id], aj.EtaAt) {
				movedJobs = append(movedJobs, cloneJob(aj))
			}
		}
		snapshotJobs, snapshotSt := q.snapshotLocked(snap.window)
		q.mu.Unlock()

		if cancelledJob != nil {
			endPayload := &v1.BuildJobPayload{
				Job:      cancelledJob.ToProto(),
				Position: 0,
				Route:    cancelledJob.routeProto(),
				Summary:  reason,
			}
			if err := q.appendJobEventTx(ctx, w, "job:"+jobID, "build.job.ended", endPayload, idempotencyKey); err != nil {
				return err
			}
			if cancelledJob.ThreadID != "" {
				if err := q.appendJobEventTx(ctx, w, "thread:"+cancelledJob.ThreadID, "build.job.ended", endPayload, idempotencyKey); err != nil {
					return err
				}
			}
		}
		for _, mj := range movedJobs {
			if _, err := w.ExecContext(ctx, `UPDATE build_job SET eta_at = ? WHERE id = ?`,
				nullInt64(mj.EtaAt), mj.ID); err != nil {
				return err
			}
			if err := q.appendPositionEventsTx(ctx, w, mj); err != nil {
				return err
			}
		}
		if err := q.appendBuildqChangedTx(ctx, w, snapshotJobs, snapshotSt, idempotencyKey); err != nil {
			return err
		}
		if q.audit != nil {
			if err := q.audit.RecordTx(ctx, w, AuditEvent{
				Actor:  actor,
				Action: "build.cancelled",
				Target: jobID,
				Details: map[string]any{
					"reason": reason,
					"state":  string(state),
				},
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if cancelledJob == nil {
		return q.Cancel(ctx, jobID, actor, reason, idempotencyKey)
	}

	q.notifyJob(jobID, JobUpdate{
		Type:      "ended",
		JobID:     jobID,
		State:     StateCancelled,
		ExitCode:  &exitCode,
		EndReason: EndReasonCancelled,
		Summary:   reason,
	})
	for _, mj := range movedJobs {
		q.notifyJob(mj.ID, JobUpdate{
			Type:       "position",
			JobID:      mj.ID,
			State:      mj.State,
			Position:   mj.Position,
			EtaAt:      cloneInt64(mj.EtaAt),
			Route:      mj.Route,
			RouteLabel: mj.RouteLabel,
			WaitReason: mj.WaitReason,
		})
	}
	q.wakeClaimers()
	q.notifyWindow(ctx)
	return cancelledJob, nil
}

// SetPriority changes a queued/held job's priority, reorders the queue, recomputes ETAs, and
// publishes build.job.position + buildq.changed.
func (q *Queue) SetPriority(ctx context.Context, jobID string, prio Priority, actor, idempotencyKey string) (*Job, error) {
	if jobID == "" {
		return nil, invalidArg("job_id is required")
	}
	if !prio.Valid() {
		return nil, invalidArg(fmt.Sprintf("invalid priority %q", prio))
	}

	snap := q.readClusterSnapshot(ctx)
	var (
		updated   *Job
		movedJobs []*Job
	)
	err := q.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx, `
			UPDATE build_job SET priority = ?
			WHERE id = ? AND state IN ('Queued', 'Held')`, string(prio), jobID)
		if err != nil {
			return fmt.Errorf("buildq: set priority %s: %w", jobID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return invalidArg(fmt.Sprintf("job %q is not queued", jobID))
		}

		q.mu.Lock()
		oldPos := make(map[string]int32, len(q.active))
		oldETA := make(map[string]*int64, len(q.active))
		for id, aj := range q.active {
			oldPos[id] = aj.Position
			if aj.EtaAt != nil {
				v := *aj.EtaAt
				oldETA[id] = &v
			}
		}
		if j, ok := q.active[jobID]; ok {
			j.Priority = prio
			q.recomputeAllLocked(snap)
			updated = cloneJob(j)
		}
		for id, aj := range q.active {
			if oldPos[id] != aj.Position || !int64PtrEqual(oldETA[id], aj.EtaAt) {
				movedJobs = append(movedJobs, cloneJob(aj))
			}
		}
		snapshotJobs, snapshotSt := q.snapshotLocked(snap.window)
		q.mu.Unlock()

		for _, mj := range movedJobs {
			if _, err := w.ExecContext(ctx, `UPDATE build_job SET eta_at = ? WHERE id = ?`,
				nullInt64(mj.EtaAt), mj.ID); err != nil {
				return err
			}
			if err := q.appendPositionEventsTx(ctx, w, mj); err != nil {
				return err
			}
		}
		if err := q.appendBuildqChangedTx(ctx, w, snapshotJobs, snapshotSt, idempotencyKey); err != nil {
			return err
		}
		if q.audit != nil {
			if err := q.audit.RecordTx(ctx, w, AuditEvent{
				Actor:  actor,
				Action: "build.priority_set",
				Target: jobID,
				Details: map[string]any{
					"priority": string(prio),
				},
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, mj := range movedJobs {
		q.notifyJob(mj.ID, JobUpdate{
			Type:       "position",
			JobID:      mj.ID,
			State:      mj.State,
			Position:   mj.Position,
			EtaAt:      cloneInt64(mj.EtaAt),
			Route:      mj.Route,
			RouteLabel: mj.RouteLabel,
			WaitReason: mj.WaitReason,
		})
	}
	q.wakeClaimers()
	return updated, nil
}

// ReorderJob moves queued `jobID` ahead of `beforeJobID` within the same priority tier (respecting
// policy: never reorders a lower-priority job ahead of a higher-priority job such as P0).
func (q *Queue) ReorderJob(ctx context.Context, jobID, beforeJobID, actor, idempotencyKey string) (*Job, error) {
	if jobID == "" || beforeJobID == "" {
		return nil, invalidArg("job_id and before_job_id are required")
	}
	if jobID == beforeJobID {
		return q.GetJob(ctx, jobID)
	}

	snap := q.readClusterSnapshot(ctx)
	var (
		updated   *Job
		movedJobs []*Job
	)
	err := q.store.Tx(ctx, func(w *store.Writer) error {
		q.mu.Lock()
		target := q.active[jobID]
		anchor := q.active[beforeJobID]
		if target == nil || target.State != StateQueued {
			q.mu.Unlock()
			return invalidArg(fmt.Sprintf("job %q is not queued", jobID))
		}
		if anchor == nil || anchor.State != StateQueued {
			q.mu.Unlock()
			return invalidArg(fmt.Sprintf("anchor job %q is not queued", beforeJobID))
		}
		if target.Priority.Rank() > anchor.Priority.Rank() {
			q.mu.Unlock()
			return invalidArg("cannot reorder a job ahead of a higher-priority job")
		}
		oldPos := make(map[string]int32, len(q.active))
		for id, aj := range q.active {
			oldPos[id] = aj.Position
		}
		q.orderSeq++
		if anchor.OrderHint != 0 {
			target.OrderHint = anchor.OrderHint - 1
		} else {
			target.OrderHint = -q.orderSeq
		}
		q.recomputeAllLocked(snap)
		updated = cloneJob(target)
		for id, aj := range q.active {
			if oldPos[id] != aj.Position {
				movedJobs = append(movedJobs, cloneJob(aj))
			}
		}
		snapshotJobs, snapshotSt := q.snapshotLocked(snap.window)
		q.mu.Unlock()

		for _, mj := range movedJobs {
			if _, err := w.ExecContext(ctx, `UPDATE build_job SET eta_at = ? WHERE id = ?`,
				nullInt64(mj.EtaAt), mj.ID); err != nil {
				return err
			}
			if err := q.appendPositionEventsTx(ctx, w, mj); err != nil {
				return err
			}
		}
		if err := q.appendBuildqChangedTx(ctx, w, snapshotJobs, snapshotSt, idempotencyKey); err != nil {
			return err
		}
		if q.audit != nil {
			if err := q.audit.RecordTx(ctx, w, AuditEvent{
				Actor:  actor,
				Action: "build.reordered",
				Target: jobID,
				Details: map[string]any{
					"before_job_id": beforeJobID,
					"position":      updated.Position,
				},
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, mj := range movedJobs {
		q.notifyJob(mj.ID, JobUpdate{
			Type:       "position",
			JobID:      mj.ID,
			State:      mj.State,
			Position:   mj.Position,
			EtaAt:      cloneInt64(mj.EtaAt),
			Route:      mj.Route,
			RouteLabel: mj.RouteLabel,
			WaitReason: mj.WaitReason,
		})
	}
	q.wakeClaimers()
	return updated, nil
}

// Pause pauses queue dispatch across every target (hub, nodes, cloud, window). Running jobs finish;
// no new job starts until Resume is called. Audited as `queue.paused` (R56).
func (q *Queue) Pause(ctx context.Context, actor, reason, idempotencyKey string) (QueueStatus, error) {
	snap := q.readClusterSnapshot(ctx)
	var (
		snapshotSt QueueStatus
		movedJobs  []*Job
	)
	err := q.store.Tx(ctx, func(w *store.Writer) error {
		q.mu.Lock()
		q.paused = true
		q.pausedBy = actor
		pausedAt := snap.nowMs
		q.pausedAt = &pausedAt
		q.pauseReason = reason
		q.recomputeAllLocked(snap)
		for _, aj := range q.active {
			if aj.State == StateQueued {
				movedJobs = append(movedJobs, cloneJob(aj))
			}
		}
		snapshotJobs, st := q.snapshotLocked(snap.window)
		snapshotSt = st
		q.mu.Unlock()

		for _, mj := range movedJobs {
			if _, err := w.ExecContext(ctx, `UPDATE build_job SET wait_reason = ?, eta_at = NULL WHERE id = ?`,
				nullStr(mj.WaitReason), mj.ID); err != nil {
				return err
			}
			if err := q.appendPositionEventsTx(ctx, w, mj); err != nil {
				return err
			}
		}
		if err := q.appendBuildqChangedTx(ctx, w, snapshotJobs, snapshotSt, idempotencyKey); err != nil {
			return err
		}
		if q.audit != nil {
			if err := q.audit.RecordTx(ctx, w, AuditEvent{
				Actor:  actor,
				Action: "queue.paused",
				Target: "buildq",
				Details: map[string]any{
					"reason": reason,
				},
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return snapshotSt, err
}

// Resume resumes queue dispatch, recomputes routes/ETAs, audits `queue.resumed` (R56), and wakes
// all waiting runners immediately.
func (q *Queue) Resume(ctx context.Context, actor, idempotencyKey string) (QueueStatus, error) {
	snap := q.readClusterSnapshot(ctx)
	var (
		snapshotSt QueueStatus
		movedJobs  []*Job
	)
	err := q.store.Tx(ctx, func(w *store.Writer) error {
		q.mu.Lock()
		q.paused = false
		q.pausedBy = ""
		q.pausedAt = nil
		q.pauseReason = ""
		q.recomputeAllLocked(snap)
		for _, aj := range q.active {
			if aj.State == StateQueued {
				movedJobs = append(movedJobs, cloneJob(aj))
			}
		}
		snapshotJobs, st := q.snapshotLocked(snap.window)
		snapshotSt = st
		q.mu.Unlock()

		for _, mj := range movedJobs {
			if _, err := w.ExecContext(ctx, `UPDATE build_job SET wait_reason = ?, eta_at = ? WHERE id = ?`,
				nullStr(mj.WaitReason), nullInt64(mj.EtaAt), mj.ID); err != nil {
				return err
			}
			if err := q.appendPositionEventsTx(ctx, w, mj); err != nil {
				return err
			}
		}
		if err := q.appendBuildqChangedTx(ctx, w, snapshotJobs, snapshotSt, idempotencyKey); err != nil {
			return err
		}
		if q.audit != nil {
			if err := q.audit.RecordTx(ctx, w, AuditEvent{
				Actor:   actor,
				Action:  "queue.resumed",
				Target:  "buildq",
				Details: map[string]any{},
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		q.wakeClaimers()
	}
	return snapshotSt, err
}

// SetKillSwitch activates or clears the global build kill switch guard and reconciles queue state.
func (q *Queue) SetKillSwitch(ctx context.Context, active bool) error {
	q.mu.Lock()
	q.killSwitch = active
	q.mu.Unlock()
	return q.Reconcile(ctx)
}

// SetDiskGuard activates or clears the hub disk >= 85% guard (maintenance & P0 exempt, §4.3).
func (q *Queue) SetDiskGuard(ctx context.Context, active bool) error {
	q.mu.Lock()
	q.diskGuardOn = active
	q.mu.Unlock()
	return q.Reconcile(ctx)
}

// SetMemoryGuard activates or clears the hub memory guard critical block (§4.3).
func (q *Queue) SetMemoryGuard(ctx context.Context, active bool) error {
	q.mu.Lock()
	q.memoryGuardOn = active
	q.mu.Unlock()
	return q.Reconcile(ctx)
}

// SetPowerGuard activates or clears the UPS battery power guard (`wait_reason = power`, §4.3).
func (q *Queue) SetPowerGuard(ctx context.Context, onBattery bool) error {
	q.mu.Lock()
	q.powerGuardOn = onBattery
	q.mu.Unlock()
	return q.Reconcile(ctx)
}

// SetNodeRequired updates a `node_required` heavy-type entry on 8 GB lean hubs (WP-035, R14).
func (q *Queue) SetNodeRequired(ctx context.Context, typeKey string, required bool) error {
	q.mu.Lock()
	if required {
		q.nodeRequired[typeKey] = true
	} else {
		delete(q.nodeRequired, typeKey)
	}
	q.mu.Unlock()
	return q.Reconcile(ctx)
}

// SetOverflowConfig updates the global R7 overflow master switch, wait threshold, and lean
// `nodes_take_standard` toggle at runtime, then reconciles routing.
func (q *Queue) SetOverflowConfig(ctx context.Context, overflowToNodes bool, overflowAfter time.Duration, nodesTakeStandard bool) error {
	q.mu.Lock()
	q.cfg.OverflowToNodes = overflowToNodes
	if overflowAfter > 0 {
		q.cfg.OverflowAfter = overflowAfter
	}
	q.cfg.NodesTakeStandard = nodesTakeStandard
	q.mu.Unlock()
	return q.Reconcile(ctx)
}

// SetWindowState updates the built-in exclusive window state (WP-114 controller hook), publishes
// `build.job.manual_window` when a manual window starts, reconciles routes/ETAs, and wakes runners.
func (q *Queue) SetWindowState(ctx context.Context, st WindowState) error {
	q.mu.Lock()
	prevManual := q.windowState.Manual
	q.windowState = st
	manualStarted := st.Active && st.Manual != nil &&
		(prevManual == nil || prevManual.At != st.Manual.At || prevManual.By != st.Manual.By)
	q.mu.Unlock()

	if manualStarted {
		mw := st.Manual
		if err := q.store.Tx(ctx, func(w *store.Writer) error {
			return q.appendJobEventTx(ctx, w, "buildq", "build.job.manual_window", &v1.ManualWindowPayload{
				ManualWindow: &v1.ManualWindow{
					By:     mw.By,
					ByName: mw.ByName,
					At:     mw.At,
				},
			}, "")
		}); err != nil {
			return err
		}
	}
	return q.Reconcile(ctx)
}

// Reconcile re-evaluates routes, wait reasons, queue positions, and V6 median ETAs across all
// active jobs after any external cluster change (node online/offline, cloud runner enable/disable,
// exclusive window open/close, guard change), persists updates, emits stream events, and wakes
// waiting slot claimers.
func (q *Queue) Reconcile(ctx context.Context) error {
	snap := q.readClusterSnapshot(ctx)

	var (
		routedJobs []*Job
		movedJobs  []*Job
	)
	err := q.store.Tx(ctx, func(w *store.Writer) error {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return nil
		}
		type prevState struct {
			route      string
			nodeID     string
			waitReason string
			pos        int32
			etaAt      *int64
		}
		before := make(map[string]prevState, len(q.active))
		for id, aj := range q.active {
			before[id] = prevState{
				route:      aj.Route,
				nodeID:     aj.NodeID,
				waitReason: aj.WaitReason,
				pos:        aj.Position,
				etaAt:      cloneInt64(aj.EtaAt),
			}
		}

		q.recomputeAllLocked(snap)

		for id, aj := range q.active {
			if aj.State != StateQueued && aj.State != StateHeld {
				continue
			}
			b := before[id]
			if b.route != aj.Route || b.nodeID != aj.NodeID {
				routedJobs = append(routedJobs, cloneJob(aj))
			}
			if b.pos != aj.Position || b.waitReason != aj.WaitReason || !int64PtrEqual(b.etaAt, aj.EtaAt) {
				movedJobs = append(movedJobs, cloneJob(aj))
			}
		}
		snapshotJobs, snapshotSt := q.snapshotLocked(snap.window)
		q.mu.Unlock()

		// Persist route, node_id, wait_reason, detached, eta_at changes.
		seenPersist := make(map[string]bool)
		persistJob := func(j *Job) error {
			if seenPersist[j.ID] {
				return nil
			}
			seenPersist[j.ID] = true
			_, err := w.ExecContext(ctx, `
				UPDATE build_job
				SET route = ?, node_id = ?, wait_reason = ?, detached = ?, eta_at = ?
				WHERE id = ? AND state IN ('Queued', 'Held')`,
				j.Route, nullStr(j.NodeID), nullStr(j.WaitReason),
				boolToInt(j.Detached), nullInt64(j.EtaAt), j.ID)
			return err
		}
		for _, rj := range routedJobs {
			if err := persistJob(rj); err != nil {
				return err
			}
		}
		for _, mj := range movedJobs {
			if err := persistJob(mj); err != nil {
				return err
			}
		}

		if len(routedJobs) > 0 || len(movedJobs) > 0 {
			if err := q.appendBuildqChangedTx(ctx, w, snapshotJobs, snapshotSt, ""); err != nil {
				return err
			}
		}
		for _, rj := range routedJobs {
			if err := q.appendRoutedEventTx(ctx, w, rj); err != nil {
				return err
			}
		}
		for _, mj := range movedJobs {
			if err := q.appendPositionEventsTx(ctx, w, mj); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	for _, mj := range movedJobs {
		q.notifyJob(mj.ID, JobUpdate{
			Type:       "position",
			JobID:      mj.ID,
			State:      mj.State,
			Position:   mj.Position,
			EtaAt:      cloneInt64(mj.EtaAt),
			Route:      mj.Route,
			RouteLabel: mj.RouteLabel,
			WaitReason: mj.WaitReason,
		})
	}
	q.wakeClaimers()
	return nil
}

// Retry creates a new job copying the spec of a finished job with retry_of set.
func (q *Queue) Retry(ctx context.Context, jobID, initiatorID, idempotencyKey string) (*Job, error) {
	orig, err := q.GetJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if !orig.State.IsTerminal() {
		return nil, invalidArg(fmt.Sprintf("job %q is still %s", jobID, orig.State))
	}
	if initiatorID == "" {
		initiatorID = orig.InitiatorID
	}
	return q.Submit(ctx, SubmitSpec{
		IdempotencyKey: idempotencyKey,
		Kind:           orig.Kind,
		ProjectID:      orig.ProjectID,
		ThreadID:       orig.ThreadID,
		TurnID:         orig.TurnID,
		InitiatorID:    initiatorID,
		SrcCommit:      orig.SrcCommit,
		SrcPatchBlob:   orig.SrcPatchBlob,
		Cmd:            orig.Cmd,
		CwdRel:         orig.CwdRel,
		Branch:         orig.Branch,
		Toolchain:      orig.Toolchain,
		Priority:       orig.Priority,
		TimeoutS:       orig.TimeoutS,
		Title:          orig.Title,
		RetryOf:        orig.ID,
		Requires:       orig.Requires,
		PinnedNode:     orig.PinnedNode,
		NeedsSigning:   orig.NeedsSigning,
		AppKey:         orig.AppKey,
		Channel:        orig.Channel,
		Signing:        orig.Signing,
		NodeRequired:   orig.NodeRequired,
		NoCoalesce:     true,
	})
}

// GetJob fetches a job by ID (live position, route, and ETA included for active jobs).
func (q *Queue) GetJob(ctx context.Context, jobID string) (*Job, error) {
	if jobID == "" {
		return nil, invalidArg("job_id is required")
	}
	q.mu.Lock()
	if j, ok := q.active[jobID]; ok {
		cp := cloneJob(j)
		q.mu.Unlock()
		return cp, nil
	}
	q.mu.Unlock()

	var job *Job
	err := q.store.Read(ctx, func(r *store.Reader) error {
		var err error
		job, err = q.scanJobRow(r.QueryRowContext(ctx, selectJobSQL+` WHERE id = ?`, jobID))
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFoundErr(jobID)
	}
	if err != nil {
		return nil, fmt.Errorf("buildq: get job %s: %w", jobID, err)
	}
	return job, nil
}

// ListOptions filters ListQueue results.
type ListOptions struct {
	ProjectID     string
	InitiatorID   string
	IncludeRecent bool
}

// ListQueue returns active jobs in queue order (and optionally recent finished jobs from the last 24 h)
// together with the current QueueStatus.
func (q *Queue) ListQueue(ctx context.Context, opts ListOptions) ([]*Job, QueueStatus, error) {
	snap := q.readClusterSnapshot(ctx)
	q.mu.Lock()
	q.recomputeAllLocked(snap)
	activeJobs, status := q.snapshotLocked(snap.window)
	q.mu.Unlock()

	out := make([]*Job, 0, len(activeJobs))
	for _, j := range activeJobs {
		if opts.ProjectID != "" && j.ProjectID != opts.ProjectID {
			continue
		}
		if opts.InitiatorID != "" && j.InitiatorID != opts.InitiatorID {
			continue
		}
		out = append(out, j)
	}

	if opts.IncludeRecent {
		cutoff := q.now().UTC().Add(-24 * time.Hour).UnixMilli()
		where := ` WHERE state NOT IN ('Queued','Held','Preparing','Running') AND COALESCE(ended_at, enqueued_at) >= ?`
		args := []any{cutoff}
		if opts.ProjectID != "" {
			where += ` AND project_id = ?`
			args = append(args, opts.ProjectID)
		}
		if opts.InitiatorID != "" {
			where += ` AND initiator_id = ?`
			args = append(args, opts.InitiatorID)
		}
		where += ` ORDER BY COALESCE(ended_at, enqueued_at) DESC LIMIT 100`
		recent, err := q.queryJobs(ctx, where, args...)
		if err != nil {
			return nil, QueueStatus{}, fmt.Errorf("buildq: list recent jobs: %w", err)
		}
		out = append(out, recent...)
	}

	return out, status, nil
}

// GetJobLog returns a byte range of a job's log from live storage or the persisted log blob.
func (q *Queue) GetJobLog(ctx context.Context, jobID string, offset, length int64) (data []byte, total int64, complete bool, err error) {
	job, err := q.GetJob(ctx, jobID)
	if err != nil {
		return nil, 0, false, err
	}
	if offset < 0 {
		offset = 0
	}
	if length <= 0 || length > DefaultMaxLogRangeBytes {
		length = DefaultMaxLogRangeBytes
	}
	complete = job.State.IsTerminal()

	if job.LogBlob != "" && q.blobs != nil {
		f, meta, berr := q.blobs.OpenFile(ctx, job.LogBlob)
		if berr == nil {
			defer func() { _ = f.Close() }()
			total = meta.Size
			if offset >= total {
				return []byte{}, total, complete, nil
			}
			want := length
			if offset+want > total {
				want = total - offset
			}
			buf := make([]byte, want)
			n, rerr := f.ReadAt(buf, offset)
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				return nil, total, complete, fmt.Errorf("buildq: read log blob %s: %w", job.LogBlob, rerr)
			}
			return buf[:n], total, complete, nil
		}
	}

	liveData, liveTotal, found, lerr := q.logs.ReadRange(jobID, offset, length)
	if lerr != nil {
		return nil, 0, complete, lerr
	}
	if !found {
		return []byte{}, 0, complete, nil
	}
	return liveData, liveTotal, complete, nil
}

// SubscribeJob returns a live update channel for jobID plus an unsubscribe callback.
// Existing log bytes from fromOffset are replayed before live chunks so callers miss nothing.
func (q *Queue) SubscribeJob(ctx context.Context, jobID string, fromOffset int64) (<-chan JobUpdate, func(), error) {
	job, err := q.GetJob(ctx, jobID)
	if err != nil {
		return nil, nil, err
	}

	sub := &jobSub{
		ch:   make(chan JobUpdate, 128),
		done: make(chan struct{}),
	}

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return nil, nil, errors.New("buildq: queue is closed")
	}
	if q.subs[jobID] == nil {
		q.subs[jobID] = make(map[*jobSub]struct{})
	}
	q.subs[jobID][sub] = struct{}{}
	q.mu.Unlock()

	unsub := func() {
		q.mu.Lock()
		if set := q.subs[jobID]; set != nil {
			delete(set, sub)
			if len(set) == 0 {
				delete(q.subs, jobID)
			}
		}
		q.mu.Unlock()
		sub.close()
	}

	out := make(chan JobUpdate, 128)
	go func() {
		defer close(out)
		defer unsub()

		sentUpTo := fromOffset
		if existing, total, _, gerr := q.GetJobLog(ctx, jobID, fromOffset, DefaultMaxLogRangeBytes); gerr == nil && len(existing) > 0 {
			sentUpTo = fromOffset + int64(len(existing))
			select {
			case out <- JobUpdate{
				Type:   "log",
				JobID:  jobID,
				Offset: fromOffset,
				Stream: "stdout",
				Data:   existing,
			}:
			case <-ctx.Done():
				return
			case <-sub.done:
				return
			}
			_ = total
		}

		cur, gerr := q.GetJob(ctx, jobID)
		if gerr == nil && cur.State.IsTerminal() {
			if tail, _, _, terr := q.GetJobLog(ctx, jobID, sentUpTo, DefaultMaxLogRangeBytes); terr == nil && len(tail) > 0 {
				select {
				case out <- JobUpdate{
					Type:   "log",
					JobID:  jobID,
					Offset: sentUpTo,
					Stream: "stdout",
					Data:   tail,
				}:
				case <-ctx.Done():
					return
				case <-sub.done:
					return
				}
			}
			evType := "ended"
			if cur.State == StateReplaced {
				evType = "replaced"
			}
			select {
			case out <- JobUpdate{
				Type:       evType,
				JobID:      cur.ID,
				State:      cur.State,
				ExitCode:   cur.ExitCode,
				EndReason:  cur.EndReason,
				Summary:    cur.Summary,
				ReplacedBy: cur.ReplacedBy,
			}:
			case <-ctx.Done():
			case <-sub.done:
			}
			return
		}

		for {
			select {
			case <-ctx.Done():
				return
			case <-sub.done:
				return
			case ev := <-sub.ch:
				if ev.Type == "log" {
					endOff := ev.Offset + int64(len(ev.Data))
					if endOff <= sentUpTo {
						continue
					}
					if ev.Offset < sentUpTo {
						skip := sentUpTo - ev.Offset
						ev.Data = ev.Data[skip:]
						ev.Offset = sentUpTo
					}
					sentUpTo = ev.Offset + int64(len(ev.Data))
				}
				select {
				case out <- ev:
				case <-ctx.Done():
					return
				case <-sub.done:
					return
				}
				if ev.Type == "ended" || ev.Type == "replaced" {
					return
				}
			}
		}
	}()

	_ = job
	return out, unsub, nil
}

// BuildqSnapshot implements stream.SnapshotProvider for topic `buildq`.
func (q *Queue) BuildqSnapshot(ctx context.Context, req stream.SnapshotRequest) (*v1.Snapshot, error) {
	var seq int64
	_ = q.store.Read(ctx, func(r *store.Reader) error {
		_ = r.QueryRowContext(ctx, `SELECT last_seq FROM topic_seq WHERE topic = 'buildq'`).Scan(&seq)
		return nil
	})
	snap := q.readClusterSnapshot(ctx)
	q.mu.Lock()
	q.recomputeAllLocked(snap)
	jobs, status := q.snapshotLocked(snap.window)
	q.mu.Unlock()

	pbJobs := make([]*v1.BuildJob, 0, len(jobs))
	for _, j := range jobs {
		pbJobs = append(pbJobs, j.ToProto())
	}
	return &v1.Snapshot{
		Topic:  req.Topic,
		Seq:    seq,
		Reason: req.Reason,
		State: &v1.Snapshot_Buildq{
			Buildq: &v1.BuildqSnapshot{
				Jobs:   pbJobs,
				Status: status.ToProto(),
			},
		},
	}, nil
}

// JobSnapshot implements stream.SnapshotProvider for topic `job:<id>`.
func (q *Queue) JobSnapshot(ctx context.Context, req stream.SnapshotRequest) (*v1.Snapshot, error) {
	jobID := strings.TrimPrefix(req.Topic, "job:")
	job, err := q.GetJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	var seq int64
	_ = q.store.Read(ctx, func(r *store.Reader) error {
		_ = r.QueryRowContext(ctx, `SELECT last_seq FROM topic_seq WHERE topic = ?`, req.InternalTopic).Scan(&seq)
		return nil
	})
	tail, offset, _ := q.logs.Tail(jobID)
	return &v1.Snapshot{
		Topic:  req.Topic,
		Seq:    seq,
		Reason: req.Reason,
		State: &v1.Snapshot_Job{
			Job: &v1.JobSnapshot{
				Job:       job.ToProto(),
				LogTail:   tail,
				LogOffset: offset,
			},
		},
	}, nil
}

// ---------- internal ordering, routing, ETA, notification, and SQLite helpers ----------

func (q *Queue) wakeClaimers() {
	q.mu.Lock()
	if !q.closed {
		close(q.wakeCh)
		q.wakeCh = make(chan struct{})
	}
	q.mu.Unlock()
}

func (q *Queue) notifyJob(jobID string, ev JobUpdate) {
	q.mu.Lock()
	set := q.subs[jobID]
	if len(set) == 0 {
		q.mu.Unlock()
		return
	}
	subs := make([]*jobSub, 0, len(set))
	for s := range set {
		subs = append(subs, s)
	}
	q.mu.Unlock()

	for _, s := range subs {
		select {
		case s.ch <- ev:
		case <-s.done:
		default:
		}
	}
}

func applyRouteDecision(j *Job, rd routeDecision) {
	j.Route = rd.Route
	j.RouteLabel = rd.RouteLabel
	j.RouteReasonKey = rd.RouteReasonKey
	j.NodeID = rd.NodeID
	j.NodeName = rd.NodeName
	j.CloudRunnerID = rd.CloudRunnerID
	j.CloudRunner = rd.CloudRunnerName
	j.WaitReason = rd.WaitReason
	j.Detached = rd.Detached
}

// orderedQueuedLocked returns all StateQueued jobs sorted by Dev Plan §4.3:
// priority (P0 < maintenance < normal < background), then fairness rank max(0, k-2) per initiator
// (falling back to thread when initiator is empty) within the same priority, then optional
// within-priority manual order hint, then enqueued_at, then id.
func (q *Queue) orderedQueuedLocked() []*Job {
	queued := make([]*Job, 0, len(q.active))
	for _, j := range q.active {
		if j.State == StateQueued {
			queued = append(queued, j)
		}
	}
	sort.Slice(queued, func(i, j int) bool {
		if queued[i].EnqueuedAt != queued[j].EnqueuedAt {
			return queued[i].EnqueuedAt < queued[j].EnqueuedAt
		}
		return queued[i].ID < queued[j].ID
	})

	type groupKey struct {
		prio Priority
		init string
	}
	counts := make(map[groupKey]int)
	fairRank := make(map[string]int, len(queued))
	for _, j := range queued {
		initKey := j.InitiatorID
		if initKey == "" && j.ThreadID != "" {
			initKey = "thread:" + j.ThreadID
		}
		gk := groupKey{prio: j.Priority, init: initKey}
		counts[gk]++
		k := counts[gk]
		if k > 2 {
			fairRank[j.ID] = k - 2
		} else {
			fairRank[j.ID] = 0
		}
	}

	sort.Slice(queued, func(i, j int) bool {
		pi, pj := queued[i].Priority.Rank(), queued[j].Priority.Rank()
		if pi != pj {
			return pi < pj
		}
		fi, fj := fairRank[queued[i].ID], fairRank[queued[j].ID]
		if fi != fj {
			return fi < fj
		}
		if queued[i].OrderHint != queued[j].OrderHint {
			return queued[i].OrderHint < queued[j].OrderHint
		}
		if queued[i].EnqueuedAt != queued[j].EnqueuedAt {
			return queued[i].EnqueuedAt < queued[j].EnqueuedAt
		}
		return queued[i].ID < queued[j].ID
	})
	return queued
}

// estimateHubWaitsLocked computes estimated hub wait per queued job before overflow evaluation.
func (q *Queue) estimateHubWaitsLocked(snap clusterSnapshot, ordered []*Job) map[string]time.Duration {
	var running []*Job
	for _, j := range q.active {
		if j.State == StatePreparing || j.State == StateRunning {
			running = append(running, j)
		}
	}
	sim := q.eta.simulateETAs(
		snap.nowMs,
		q.paused || q.killSwitch,
		snap.window,
		running,
		ordered,
		snap.nodes,
		snap.runners,
		func(j *Job) []string {
			if j.Route == RouteWindow {
				return []string{RouteWindow}
			}
			if j.PinnedNode != "" {
				return []string{RouteNodePrefix + strings.TrimPrefix(j.PinnedNode, RouteNodePrefix)}
			}
			return []string{RouteHub}
		},
	)
	return sim.hubWait
}

// recomputeAllLocked refreshes routes, wait reasons, target-aware positions, and V6 median ETAs
// for all active jobs under q.mu.
func (q *Queue) recomputeAllLocked(snap clusterSnapshot) {
	var running []*Job
	var held []*Job
	for _, j := range q.active {
		switch j.State {
		case StatePreparing, StateRunning:
			running = append(running, j)
		case StateHeld:
			held = append(held, j)
		}
	}
	sort.Slice(running, func(i, j int) bool {
		if running[i].EnqueuedAt != running[j].EnqueuedAt {
			return running[i].EnqueuedAt < running[j].EnqueuedAt
		}
		return running[i].ID < running[j].ID
	})

	queued := q.orderedQueuedLocked()
	g := q.guardSnapshotLocked(snap)
	hubBusy := q.runningHubJobID != ""

	// Pass 1: estimate hub waits for R7 `overflow_after` checks.
	hubWaits := q.estimateHubWaitsLocked(snap, queued)

	// Pass 2: refresh route and wait reason on every Queued/Held job.
	for _, j := range queued {
		rd := q.evaluateJobRouteLocked(j, snap.nodes, snap.runners, snap.window, g, snap.nowMs, hubBusy, hubWaits[j.ID], false)
		if rd.EarlyFailErr == nil {
			applyRouteDecision(j, rd)
		} else {
			// Already-admitted job whose builder disappeared waits for builder to return.
			j.WaitReason = WaitReasonNodeOffline
		}
	}
	for _, j := range held {
		j.Position = 0
		if j.Kind.RequiresSignOff() {
			rd := q.evaluateJobRouteLocked(j, snap.nodes, snap.runners, snap.window, g, snap.nowMs, hubBusy, 0, false)
			if rd.EarlyFailErr == nil {
				applyRouteDecision(j, rd)
			}
			j.WaitReason = WaitReasonSignoffRequired
			j.EtaAt = nil
		} else if j.WaitReason == "" && j.Route == RouteWindow {
			j.WaitReason = WaitReasonHeavyWindow
		}
	}

	// Pass 3: compute target-aware positions (overlapping target count + 1, ADR 0095 & C12).
	runningTargets := make(map[string]map[string]bool, len(running))
	for _, r := range running {
		r.Position = 1
		r.EtaAt = nil
		t := r.RanOn
		if t == "" {
			t = RouteHub
		}
		m := map[string]bool{t: true}
		if t == RouteHub {
			m[RouteWindow] = true
		}
		runningTargets[r.ID] = m
	}

	queuedTargets := make(map[string]map[string]bool, len(queued))
	for _, j := range queued {
		keys := q.eligibleTargetKeysLocked(j, snap.nodes, snap.runners, snap.window, g, snap.nowMs, hubBusy, hubWaits[j.ID])
		m := make(map[string]bool, len(keys))
		for _, k := range keys {
			m[k] = true
		}
		queuedTargets[j.ID] = m
	}

	for idx, j := range queued {
		ahead := int32(0)
		jt := queuedTargets[j.ID]
		for _, r := range running {
			if targetsOverlap(jt, runningTargets[r.ID]) {
				ahead++
			}
		}
		for prevIdx := 0; prevIdx < idx; prevIdx++ {
			if targetsOverlap(jt, queuedTargets[queued[prevIdx].ID]) {
				ahead++
			}
		}
		j.Position = ahead + 1
	}

	// Pass 4: V6 median ETA simulation across all slots (R48, Dev Plan §4.3).
	sim := q.eta.simulateETAs(
		snap.nowMs,
		g.globalWaitReason() != "",
		snap.window,
		running,
		queued,
		snap.nodes,
		snap.runners,
		func(j *Job) []string {
			return q.eligibleTargetKeysLocked(j, snap.nodes, snap.runners, snap.window, g, snap.nowMs, hubBusy, hubWaits[j.ID])
		},
	)
	for _, j := range queued {
		j.EtaAt = cloneInt64(sim.jobETA[j.ID])
	}
}

func targetsOverlap(a, b map[string]bool) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

func (q *Queue) snapshotLocked(win WindowState) ([]*Job, QueueStatus) {
	var running []*Job
	var held []*Job
	for _, j := range q.active {
		switch j.State {
		case StatePreparing, StateRunning:
			running = append(running, cloneJob(j))
		case StateHeld:
			held = append(held, cloneJob(j))
		}
	}
	sort.Slice(running, func(i, j int) bool {
		if running[i].Position != running[j].Position {
			return running[i].Position < running[j].Position
		}
		if running[i].EnqueuedAt != running[j].EnqueuedAt {
			return running[i].EnqueuedAt < running[j].EnqueuedAt
		}
		return running[i].ID < running[j].ID
	})
	sort.Slice(held, func(i, j int) bool {
		if held[i].EnqueuedAt != held[j].EnqueuedAt {
			return held[i].EnqueuedAt < held[j].EnqueuedAt
		}
		return held[i].ID < held[j].ID
	})
	queued := q.orderedQueuedLocked()
	out := make([]*Job, 0, len(running)+len(queued)+len(held))
	out = append(out, running...)
	for _, j := range queued {
		out = append(out, cloneJob(j))
	}
	out = append(out, held...)

	st := QueueStatus{
		Paused:       q.paused,
		PausedBy:     q.pausedBy,
		PauseReason:  q.pauseReason,
		Length:       int32(len(queued)),
		RunningJobID: q.runningHubJobID,
	}
	if q.pausedAt != nil {
		v := *q.pausedAt
		st.PausedAt = &v
	}
	if win.Active && win.Manual != nil {
		mw := *win.Manual
		st.ManualWindow = &mw
	}
	return out, st
}

func (q *Queue) insertJobRowTx(ctx context.Context, w *store.Writer, j *Job) error {
	var needsJSON sql.NullString
	if len(j.Requires) > 0 {
		if b, err := json.Marshal(j.Requires); err == nil {
			needsJSON = sql.NullString{String: string(b), Valid: true}
		}
	}
	var signingJSON sql.NullString
	if j.Signing != nil {
		if b, err := json.Marshal(j.Signing); err == nil {
			signingJSON = sql.NullString{String: string(b), Valid: true}
		}
	}
	var mwBy sql.NullString
	var mwAt sql.NullInt64
	if j.ManualWindow != nil {
		mwBy = nullStr(j.ManualWindow.By)
		mwAt = sql.NullInt64{Int64: j.ManualWindow.At, Valid: true}
	}

	_, err := w.ExecContext(ctx, `
		INSERT INTO build_job (
			id, kind, project_id, thread_id, turn_id, initiator_id,
			priority, state, enqueued_at, started_at, ended_at,
			cmd, cwd_rel, src_commit, src_patch_blob, toolchain,
			timeout_s, exit_code, summary, coalesce_key,
			resource_class, needs, route, ran_on, node_id, wait_reason,
			detached, needs_signing, signing, devinfo_commit, build_number,
			retry_of, end_reason, signing_summary,
			eta_at, node_required, manual_window_by, manual_window_at
		) VALUES (
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?, ?,
			?, ?, ?, ?, ?,
			?, ?, ?, ?,
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?, ?,
			?, ?, ?,
			?, ?, ?, ?
		)`,
		j.ID, string(j.Kind), nullStr(j.ProjectID), nullStr(j.ThreadID),
		nullStr(j.TurnID), nullStr(j.InitiatorID),
		string(j.Priority), string(j.State), j.EnqueuedAt, nullInt64(j.StartedAt), nullInt64(j.EndedAt),
		j.Cmd, nullStr(j.CwdRel), nullStr(j.SrcCommit), nullStr(j.SrcPatchBlob), nullStr(j.Toolchain),
		j.TimeoutS, nullInt32(j.ExitCode), nullStr(j.Summary), nullStr(j.CoalesceKey),
		string(j.ResourceClass), needsJSON, j.Route, nullStr(j.RanOn), nullStr(j.NodeID), nullStr(j.WaitReason),
		boolToInt(j.Detached), boolToInt(j.NeedsSigning), signingJSON, nullStr(j.DevinfoCommit), nullInt64(j.BuildNumber),
		nullStr(j.RetryOf), nullStr(j.EndReason), nullStr(j.SigningSummary),
		nullInt64(j.EtaAt), boolToInt(j.NodeRequired), mwBy, mwAt,
	)
	if err != nil {
		return fmt.Errorf("buildq: insert build_job %s: %w", j.ID, err)
	}
	return nil
}

func (q *Queue) appendJobEventTx(ctx context.Context, w *store.Writer, topic, eventType string, payload proto.Message, idempotencyKey string) error {
	encoded, err := stream.EncodePayload(eventType, payload, idempotencyKey)
	if err != nil {
		return fmt.Errorf("buildq: encode %s: %w", eventType, err)
	}
	if _, err := w.AppendEvent(ctx, topic, eventType, encoded); err != nil {
		return fmt.Errorf("buildq: append %s on %s: %w", eventType, topic, err)
	}
	return nil
}

func (q *Queue) appendPositionEventsTx(ctx context.Context, w *store.Writer, mj *Job) error {
	posPayload := &v1.BuildJobPayload{
		Job:      mj.ToProto(),
		Position: mj.Position,
		EtaAt:    cloneProtoInt64(mj.EtaAt),
		Route:    mj.routeProto(),
	}
	if err := q.appendJobEventTx(ctx, w, "job:"+mj.ID, "build.job.position", posPayload, ""); err != nil {
		return err
	}
	if mj.ThreadID != "" {
		if err := q.appendJobEventTx(ctx, w, "thread:"+mj.ThreadID, "build.job.position", posPayload, ""); err != nil {
			return err
		}
	}
	return nil
}

func (q *Queue) appendRoutedEventTx(ctx context.Context, w *store.Writer, j *Job) error {
	nodeLabel := j.NodeName
	if nodeLabel == "" {
		nodeLabel = j.NodeID
	}
	payload := &v1.BuildJobRouted{
		JobId:        j.ID,
		Route:        j.routeProto(),
		Node:         nodeLabel,
		NodeRequired: j.NodeRequired,
	}
	if err := q.appendJobEventTx(ctx, w, "buildq", "build.job.routed", payload, ""); err != nil {
		return err
	}
	if err := q.appendJobEventTx(ctx, w, "job:"+j.ID, "build.job.routed", payload, ""); err != nil {
		return err
	}
	if j.ThreadID != "" {
		if err := q.appendJobEventTx(ctx, w, "thread:"+j.ThreadID, "build.job.routed", payload, ""); err != nil {
			return err
		}
	}
	return nil
}

func (q *Queue) appendBuildqChangedTx(ctx context.Context, w *store.Writer, jobs []*Job, st QueueStatus, idempotencyKey string) error {
	pbJobs := make([]*v1.BuildJob, 0, len(jobs))
	for _, j := range jobs {
		pbJobs = append(pbJobs, j.ToProto())
	}
	payload := &v1.BuildqChanged{
		Jobs:   pbJobs,
		Status: st.ToProto(),
	}
	return q.appendJobEventTx(ctx, w, "buildq", "buildq.changed", payload, idempotencyKey)
}

const selectJobSQL = `
	SELECT id, kind, project_id, thread_id, turn_id, initiator_id,
		priority, state, enqueued_at, started_at, ended_at,
		cmd, cwd_rel, src_commit, src_patch_blob, toolchain,
		timeout_s, exit_code, log_blob, summary, artifacts, replaced_by, coalesce_key,
		resource_class, needs, route, ran_on, node_id, wait_reason,
		detached, needs_signing, signing, devinfo_commit, build_number,
		retry_of, end_reason, signing_summary,
		eta_at, node_required, manual_window_by, manual_window_at
	FROM build_job`

type rowScanner interface {
	Scan(dest ...any) error
}

func (q *Queue) scanJobRow(sc rowScanner) (*Job, error) {
	var (
		j                                                   Job
		kindStr, prioStr, stateStr, rcStr                   string
		projectID, threadID, turnID, initiatorID            sql.NullString
		startedAt, endedAt, exitCode, etaAt, buildNum       sql.NullInt64
		cwdRel, srcCommit, srcPatchBlob, toolchain, logBlob sql.NullString
		summary, artifactsRaw, replacedBy, coalesceKey      sql.NullString
		needsRaw, route, ranOn, nodeID, waitReason          sql.NullString
		signingRaw, devinfoCommit, retryOf, endReason       sql.NullString
		signingSummary, mwBy                                sql.NullString
		mwAt                                                sql.NullInt64
		detached, needsSigning, nodeRequired                int
	)
	if err := sc.Scan(
		&j.ID, &kindStr, &projectID, &threadID, &turnID, &initiatorID,
		&prioStr, &stateStr, &j.EnqueuedAt, &startedAt, &endedAt,
		&j.Cmd, &cwdRel, &srcCommit, &srcPatchBlob, &toolchain,
		&j.TimeoutS, &exitCode, &logBlob, &summary, &artifactsRaw, &replacedBy, &coalesceKey,
		&rcStr, &needsRaw, &route, &ranOn, &nodeID, &waitReason,
		&detached, &needsSigning, &signingRaw, &devinfoCommit, &buildNum,
		&retryOf, &endReason, &signingSummary,
		&etaAt, &nodeRequired, &mwBy, &mwAt,
	); err != nil {
		return nil, err
	}
	j.Kind = NormalizeKind(Kind(kindStr))
	j.Priority = Priority(prioStr)
	j.State = State(stateStr)
	j.ResourceClass = ResourceClass(rcStr)
	if j.ResourceClass == "" {
		j.ResourceClass = ClassStandard
	}
	j.ProjectID = projectID.String
	j.ThreadID = threadID.String
	j.TurnID = turnID.String
	j.InitiatorID = initiatorID.String
	if startedAt.Valid {
		v := startedAt.Int64
		j.StartedAt = &v
	}
	if endedAt.Valid {
		v := endedAt.Int64
		j.EndedAt = &v
	}
	j.CwdRel = cwdRel.String
	j.SrcCommit = srcCommit.String
	j.SrcPatchBlob = srcPatchBlob.String
	j.Toolchain = toolchain.String
	if exitCode.Valid {
		v := int32(exitCode.Int64)
		j.ExitCode = &v
	}
	j.LogBlob = logBlob.String
	j.Summary = summary.String
	if artifactsRaw.Valid && artifactsRaw.String != "" {
		_ = json.Unmarshal([]byte(artifactsRaw.String), &j.Artifacts)
	}
	j.ReplacedBy = replacedBy.String
	j.CoalesceKey = coalesceKey.String
	if needsRaw.Valid && needsRaw.String != "" {
		_ = json.Unmarshal([]byte(needsRaw.String), &j.Requires)
	}
	j.Route = route.String
	if j.Route == "" {
		j.Route = RouteHub
	}
	j.RouteLabel = j.Route
	j.RanOn = ranOn.String
	j.NodeID = nodeID.String
	j.WaitReason = waitReason.String
	j.Detached = detached != 0
	j.NeedsSigning = needsSigning != 0
	if signingRaw.Valid && signingRaw.String != "" {
		var si SigningInfo
		if err := json.Unmarshal([]byte(signingRaw.String), &si); err == nil {
			j.Signing = &si
			j.AppKey = si.AppKey
			j.Channel = si.Channel
		}
	}
	j.DevinfoCommit = devinfoCommit.String
	if buildNum.Valid {
		v := buildNum.Int64
		j.BuildNumber = &v
	}
	j.RetryOf = retryOf.String
	j.EndReason = endReason.String
	j.SigningSummary = signingSummary.String
	if etaAt.Valid {
		v := etaAt.Int64
		j.EtaAt = &v
	}
	j.NodeRequired = nodeRequired != 0
	if mwBy.Valid && mwAt.Valid {
		j.ManualWindow = &ManualWindowInfo{
			By: mwBy.String,
			At: mwAt.Int64,
		}
	}
	j.Title = j.Cmd
	if j.ResourceClass == ClassHeavy {
		toks := SplitCommand(j.Cmd)
		t, a := extractToolAndArgs(toks)
		j.HeavyType = resolveHeavyType(j.Kind, t, a, isWindowsJob(&j))
		if j.HeavyType != "" && j.ProjectID != "" {
			j.JobTypeID = j.ProjectID + ":" + j.HeavyType
		} else {
			j.JobTypeID = j.HeavyType
		}
	}
	return &j, nil
}

func (q *Queue) queryJobs(ctx context.Context, where string, args ...any) ([]*Job, error) {
	var out []*Job
	err := q.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, selectJobSQL+where, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			j, err := q.scanJobRow(rows)
			if err != nil {
				return err
			}
			out = append(out, j)
		}
		return rows.Err()
	})
	return out, err
}

func computeCoalesceKey(threadID string, kind Kind, cmd, cwdRel, branch string) string {
	normCmd := strings.Join(strings.Fields(cmd), " ")
	h := sha256.New()
	_, _ = h.Write([]byte(threadID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(NormalizeKind(kind)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(normCmd))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(cwdRel))
	if branch != "" {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(branch))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func nullStr(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func nullInt64(v *int64) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *v, Valid: true}
}

func nullInt32(v *int32) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func cloneInt64(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneProtoInt64(p *int64) *int64 {
	if p == nil {
		return nil
	}
	return proto.Int64(*p)
}

func int64PtrEqual(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func safeCloseSignal(ch chan struct{}) {
	if ch == nil {
		return
	}
	select {
	case <-ch:
	default:
		close(ch)
	}
}
