package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const (
	wsReadLimitBytes  = 4 << 20
	wsWriteTimeout    = 10 * time.Second
	wsDialTimeout     = 15 * time.Second
	defaultMinBackoff = 500 * time.Millisecond
	defaultMaxBackoff = 30 * time.Second
)

// AgentConfig configures the long-running `guild-buildd --node run` agent.
type AgentConfig struct {
	HomeDir            string
	HubURLOverride     string
	Version            string
	ProfileFlag        string
	DiskClassFlag      string
	ToolchainsLockPath string
	CacheCapOverride   int64
	HeartbeatOverride  time.Duration // optional test override (default: hub welcome / 10 s)
	ReprobeInterval    time.Duration // default 6 h
	CertRenewBefore    time.Duration // default 30 d
	CertRenewCheckInt  time.Duration // default 1 h
	ReconnectMinWait   time.Duration // default 500 ms
	ReconnectMaxWait   time.Duration // default 30 s
	SigningHubGrace    time.Duration // default 120 s (§20.9)
	MaxLogBufferBytes  int64         // default 64 MiB (§20.8)
	Prober             Prober
	ProfileProbe       profile.Probe
	TeardownRunner     buildrun.TeardownToolRunner
	XCResultExporter   buildrun.XCResultExporter
	Now                func() time.Time
	Logger             *slog.Logger

	// Optional test hooks for deterministic assertions.
	OnConnected   func(welcome *v1.NodeWelcome)
	OnCertRenewed func(newSHA string, newNotAfter int64)
	OnJobFinished func(res JobRunResult)
	OnOfferAction func(jobID string, accepted bool, declineReason string)
}

// Agent connects to the hub's mTLS node channel, streams heartbeats & capabilities, handles
// certificate renewal, enforces disk (>= 85%) and signing (R9) guards, and executes jobs one at
// a time via JobRunner.
type Agent struct {
	cfg      AgentConfig
	layout   Layout
	nodeCfg  *Config
	httpBase string
	wsURL    string
	bootID   string
	prober   Prober
	now      func() time.Time
	logger   *slog.Logger
	deleter  buildrun.Deleter
	cache    *CacheManager
	baseLock *buildrun.ToolchainLock
	caps     limits.Caps

	mu                sync.Mutex
	creds             *nodes.EnrolledCredentials
	probedCaps        []string
	synthLock         *buildrun.ToolchainLock
	draining          bool
	revoked           bool
	lastDiskLow       bool
	lastBusyLocal     bool
	heartbeatSeq      int64
	activeConn        *wsChannel
	activeJob         *runningJobState
	pendingResult     *JobRunResult
	logBatchMs        int32
	disconnectedSince time.Time
	renewReconnectCh  chan struct{}
}

type wsChannel struct {
	ws      *websocket.Conn
	writeMu sync.Mutex
}

func (c *wsChannel) send(ctx context.Context, fr *v1.NodeClientFrame) error {
	raw, err := proto.Marshal(fr)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	wctx, cancel := context.WithTimeout(ctx, wsWriteTimeout)
	defer cancel()
	return c.ws.Write(wctx, websocket.MessageBinary, raw)
}

type runningJobState struct {
	jobID        string
	needsSigning bool
	cancelCh     chan struct{}
	cancelOnce   sync.Once
	doneCh       chan struct{}

	mu           sync.Mutex
	phase        v1.JobPhase
	unacked      []*v1.LogBatch
	unackedBytes int64
	lastAckSeq   int64
}

func (j *runningJobState) cancel() {
	j.cancelOnce.Do(func() {
		close(j.cancelCh)
	})
}

func (j *runningJobState) setPhase(p v1.JobPhase) {
	j.mu.Lock()
	j.phase = p
	j.mu.Unlock()
}

func (j *runningJobState) getPhase() v1.JobPhase {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.phase
}

func (j *runningJobState) recordLog(batch *v1.LogBatch, maxBytes int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if batch.GetSeq() <= j.lastAckSeq {
		return
	}
	sz := int64(len(batch.GetData()))
	if maxBytes > 0 && j.unackedBytes+sz > maxBytes {
		for len(j.unacked) > 0 && j.unackedBytes+sz > maxBytes {
			j.unackedBytes -= int64(len(j.unacked[0].GetData()))
			j.unacked = j.unacked[1:]
		}
	}
	j.unacked = append(j.unacked, batch)
	j.unackedBytes += sz
}

func (j *runningJobState) ackUpTo(seq int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if seq <= j.lastAckSeq {
		return
	}
	j.lastAckSeq = seq
	kept := j.unacked[:0]
	var bytesKept int64
	for _, b := range j.unacked {
		if b.GetSeq() > seq {
			kept = append(kept, b)
			bytesKept += int64(len(b.GetData()))
		}
	}
	j.unacked = kept
	j.unackedBytes = bytesKept
}

func (j *runningJobState) replaySince(resumeSeq int64) []*v1.LogBatch {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []*v1.LogBatch
	for _, b := range j.unacked {
		if b.GetSeq() > resumeSeq {
			out = append(out, b)
		}
	}
	return out
}

// NewAgent loads persisted enrollment state from cfg.HomeDir and prepares the build-node Agent.
func NewAgent(cfg AgentConfig) (*Agent, error) {
	homeDir, err := ResolveHomeDir(cfg.HomeDir)
	if err != nil {
		return nil, err
	}
	layout := LayoutFor(homeDir)
	if err := EnsureLayout(layout); err != nil {
		return nil, err
	}

	nodeCfg, err := LoadConfig(layout)
	if err != nil {
		return nil, err
	}
	creds, err := LoadCredentials(layout, nodeCfg)
	if err != nil {
		return nil, err
	}

	rawHub := strings.TrimSpace(cfg.HubURLOverride)
	if rawHub == "" {
		rawHub = nodeCfg.HubURL
	}
	httpBase, wsURL, err := NormalizeHubURL(rawHub)
	if err != nil {
		return nil, err
	}

	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Prober == nil {
		cfg.Prober = NewSystemProber()
	}
	if cfg.Version == "" {
		cfg.Version = "0.2.0"
	}
	if cfg.ReprobeInterval <= 0 {
		cfg.ReprobeInterval = DefaultReprobeInterval
	}
	if cfg.CertRenewBefore <= 0 {
		cfg.CertRenewBefore = DefaultCertRenewBefore
	}
	if cfg.CertRenewCheckInt <= 0 {
		cfg.CertRenewCheckInt = time.Hour
	}
	if cfg.ReconnectMinWait <= 0 {
		cfg.ReconnectMinWait = defaultMinBackoff
	}
	if cfg.ReconnectMaxWait <= 0 {
		cfg.ReconnectMaxWait = defaultMaxBackoff
	}
	if cfg.SigningHubGrace <= 0 {
		cfg.SigningHubGrace = DefaultSigningHubGrace
	}
	if cfg.MaxLogBufferBytes <= 0 {
		cfg.MaxLogBufferBytes = DefaultMaxLogBufferBytes
	}

	var baseLock *buildrun.ToolchainLock
	if p := strings.TrimSpace(cfg.ToolchainsLockPath); p != "" {
		loaded, lerr := buildrun.LoadToolchainLock(p)
		if lerr != nil {
			return nil, fmt.Errorf("node: load toolchains lock %q: %w", p, lerr)
		}
		baseLock = loaded
	}

	deleter, err := NewNodeDeleter(layout.Home, cfg.Logger)
	if err != nil {
		return nil, err
	}

	capBytes := cfg.CacheCapOverride
	if capBytes <= 0 {
		capBytes = nodeCfg.EffectiveCacheCapBytes()
	}
	cacheMgr := NewCacheManager(layout, capBytes, deleter)

	// Detect the node's own hardware profile for C13 tuning (Master Plan C15 Resource budget).
	hwProbe := cfg.ProfileProbe
	if hwProbe == nil {
		hwProbe = profile.SystemProbe()
	}
	resolvedCaps := limits.For(limits.Lean, limits.DiskNormal)
	if res, perr := profile.Resolve(profile.Config{
		Profile:   cfg.ProfileFlag,
		DiskClass: cfg.DiskClassFlag,
		DataRoot:  layout.Home,
	}, hwProbe); perr == nil {
		if c, cerr := limits.Lookup(res.Name, res.Disk); cerr == nil {
			resolvedCaps = c
		}
	}

	return &Agent{
		cfg:              cfg,
		layout:           layout,
		nodeCfg:          nodeCfg,
		httpBase:         httpBase,
		wsURL:            wsURL,
		bootID:           "nboot_" + ulid.Make().String(),
		prober:           cfg.Prober,
		now:              cfg.Now,
		logger:           cfg.Logger.With("mod", "node", "node_id", creds.NodeID),
		deleter:          deleter,
		cache:            cacheMgr,
		baseLock:         baseLock,
		caps:             resolvedCaps,
		creds:            creds,
		logBatchMs:       int32(DefaultLogBatchInterval / time.Millisecond),
		renewReconnectCh: make(chan struct{}, 1),
	}, nil
}

// Run maintains the persistent mTLS WebSocket connection to the hub until ctx is cancelled or the
// hub revokes this node (returning ErrNodeRevoked).
func (a *Agent) Run(ctx context.Context) error {
	// Initial host capability probe.
	if err := a.refreshProbe(ctx); err != nil {
		a.logger.Warn("node: initial capability probe failed", "err", err)
	}

	backoff := a.cfg.ReconnectMinWait
	for {
		if ctx.Err() != nil {
			a.cancelActiveJob()
			a.waitActiveJob()
			return nil
		}

		// Renew certificate before dialing if within the renewal window and still valid.
		_ = a.maybeRenewCert(ctx, false)

		connectedAt := a.now()
		err := a.runSession(ctx)
		if errors.Is(err, ErrNodeRevoked) {
			a.cancelActiveJob()
			a.waitActiveJob()
			return ErrNodeRevoked
		}
		if ctx.Err() != nil {
			a.cancelActiveJob()
			a.waitActiveJob()
			return nil
		}
		if errors.Is(err, errCertRenewedReconnect) {
			backoff = a.cfg.ReconnectMinWait
			continue
		}

		// Reset backoff if the previous session stayed healthy for >= 30 s.
		if a.now().Sub(connectedAt) >= 30*time.Second {
			backoff = a.cfg.ReconnectMinWait
		}

		// Track hub-disconnect grace for trusted signing jobs (§20.9: abort after 120 s offline).
		a.mu.Lock()
		if a.disconnectedSince.IsZero() {
			a.disconnectedSince = a.now()
		}
		if a.activeJob != nil && a.activeJob.needsSigning && a.now().Sub(a.disconnectedSince) > a.cfg.SigningHubGrace {
			a.logger.Error("node: hub unreachable beyond signing grace; aborting signing job",
				"job_id", a.activeJob.jobID)
			a.activeJob.cancel()
		}
		a.mu.Unlock()

		a.logger.Warn("node: session ended; reconnecting", "backoff", backoff, "err", err)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			a.cancelActiveJob()
			a.waitActiveJob()
			return nil
		case <-timer.C:
		}
		backoff *= 2
		if backoff > a.cfg.ReconnectMaxWait {
			backoff = a.cfg.ReconnectMaxWait
		}
	}
}

func (a *Agent) runSession(ctx context.Context) error {
	creds := a.currentCreds()
	httpClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: creds.TLSConfig(a.now),
		},
		Timeout: wsDialTimeout,
	}
	defer httpClient.CloseIdleConnections()

	dialCtx, dialCancel := context.WithTimeout(ctx, wsDialTimeout)
	ws, _, err := websocket.Dial(dialCtx, a.wsURL, &websocket.DialOptions{
		Subprotocols: []string{nodes.ChannelSubprotocol},
		HTTPClient:   httpClient,
	})
	dialCancel()
	if err != nil {
		return fmt.Errorf("dial %s: %w", a.wsURL, err)
	}
	ws.SetReadLimit(wsReadLimitBytes)
	defer func() { _ = ws.Close(websocket.StatusNormalClosure, "closing") }()

	ch := &wsChannel{ws: ws}

	// Build NodeHello with probed capabilities, current resources, running_job_id, and cached repos.
	sample, _ := a.prober.SampleResources(ctx, a.layout.Home)
	diskLow := sample.Disk.IsLow(a.nodeCfg.EffectiveDiskGuardPct())
	busyLocal := !a.nodeCfg.EffectiveRunWhenUserActive() && sample.UserActive

	a.mu.Lock()
	runningJobID := ""
	if a.activeJob != nil {
		runningJobID = a.activeJob.jobID
	} else if a.pendingResult != nil && a.pendingResult.Result != nil {
		runningJobID = a.pendingResult.Result.GetJobId()
	}
	caps := a.effectiveAdvertisedCapsLocked(diskLow, busyLocal)
	a.lastDiskLow = diskLow
	a.lastBusyLocal = busyLocal
	a.mu.Unlock()

	cachedRepos := a.cache.ScanCachedRepos(ctx)
	if err := ch.send(ctx, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Hello{
			Hello: &v1.NodeHello{
				NodeId:       creds.NodeID,
				Version:      a.cfg.Version,
				BootId:       a.bootID,
				Capabilities: caps,
				Resources:    sample.Resources,
				RunningJobId: runningJobID,
				CachedRepos:  cachedRepos,
			},
		},
	}); err != nil {
		return fmt.Errorf("send NodeHello: %w", err)
	}

	// Wait for NodeWelcome.
	welCtx, welCancel := context.WithTimeout(ctx, wsDialTimeout)
	welFrame, err := readServerFrame(welCtx, ws)
	welCancel()
	if err != nil {
		return fmt.Errorf("read NodeWelcome: %w", err)
	}
	if rev := welFrame.GetRevoked(); rev != nil {
		a.markRevoked()
		return fmt.Errorf("%w: %s", ErrNodeRevoked, rev.GetReason())
	}
	welcome := welFrame.GetWelcome()
	if welcome == nil {
		return errors.New("expected NodeWelcome as first server frame")
	}

	a.mu.Lock()
	a.activeConn = ch
	a.disconnectedSince = time.Time{}
	if welcome.GetLogBatchMs() > 0 {
		a.logBatchMs = welcome.GetLogBatchMs()
	}
	aj := a.activeJob
	pend := a.pendingResult
	a.mu.Unlock()

	defer func() {
		a.mu.Lock()
		if a.activeConn == ch {
			a.activeConn = nil
		}
		a.mu.Unlock()
	}()

	if a.cfg.OnConnected != nil {
		a.cfg.OnConnected(welcome)
	}

	// Replay any unacknowledged log chunks from an in-flight job after reconnect (§20.8).
	if aj != nil {
		for _, batch := range aj.replaySince(welcome.GetResumeLogSeq()) {
			if err := ch.send(ctx, &v1.NodeClientFrame{
				Frame: &v1.NodeClientFrame_Log{Log: batch},
			}); err != nil {
				return fmt.Errorf("replay log seq %d: %w", batch.GetSeq(), err)
			}
		}
	}

	// Flush any completed job result that finished while disconnected.
	if pend != nil && pend.Result != nil {
		if pend.CachedRepo != nil {
			_ = ch.send(ctx, &v1.NodeClientFrame{Frame: &v1.NodeClientFrame_Cached{Cached: pend.CachedRepo}})
		}
		if err := ch.send(ctx, &v1.NodeClientFrame{Frame: &v1.NodeClientFrame_Result{Result: pend.Result}}); err != nil {
			return fmt.Errorf("send pending JobResult: %w", err)
		}
		a.mu.Lock()
		a.pendingResult = nil
		a.mu.Unlock()
	}

	// Advertise NodeReady if idle, not draining, not disk_low, and not busy_local.
	if err := a.sendReadyIfEligible(ctx, ch); err != nil {
		return fmt.Errorf("send NodeReady: %w", err)
	}

	// Start session background loops (heartbeat, capability re-probe, cert renewal).
	sessCtx, sessCancel := context.WithCancel(ctx)
	defer sessCancel()

	hbInterval := a.cfg.HeartbeatOverride
	if hbInterval <= 0 {
		if welcome.GetHeartbeatS() > 0 {
			hbInterval = time.Duration(welcome.GetHeartbeatS()) * time.Second
		} else {
			hbInterval = DefaultHeartbeatInterval
		}
	}

	var bgWG sync.WaitGroup
	bgErrCh := make(chan error, 2)

	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		a.heartbeatLoop(sessCtx, ch, hbInterval, bgErrCh)
	}()

	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		a.maintenanceLoop(sessCtx, sessCancel, ch, bgErrCh)
	}()

	// Main read loop.
	var readErr error
	for {
		fr, err := readServerFrame(sessCtx, ws)
		if err != nil {
			readErr = err
			break
		}
		if err := a.handleServerFrame(sessCtx, ch, fr); err != nil {
			readErr = err
			break
		}
	}

	sessCancel()
	bgWG.Wait()

	select {
	case berr := <-bgErrCh:
		if errors.Is(berr, errCertRenewedReconnect) {
			return berr
		}
		if readErr == nil {
			readErr = berr
		}
	default:
	}
	return readErr
}

var errCertRenewedReconnect = errors.New("node: reconnecting with renewed client certificate")

func (a *Agent) heartbeatLoop(ctx context.Context, ch *wsChannel, interval time.Duration, errCh chan<- error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Emit an initial health snapshot immediately.
	a.writeLocalHealth(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := a.sendHeartbeat(ctx, ch); err != nil {
				select {
				case errCh <- err:
				default:
				}
				return
			}
		}
	}
}

func (a *Agent) maintenanceLoop(ctx context.Context, sessCancel context.CancelFunc, ch *wsChannel, errCh chan<- error) {
	reprobeTicker := time.NewTicker(a.cfg.ReprobeInterval)
	defer reprobeTicker.Stop()

	renewTicker := time.NewTicker(a.cfg.CertRenewCheckInt)
	defer renewTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-reprobeTicker.C:
			if err := a.refreshProbe(ctx); err == nil {
				sample, _ := a.prober.SampleResources(ctx, a.layout.Home)
				diskLow := sample.Disk.IsLow(a.nodeCfg.EffectiveDiskGuardPct())
				busyLocal := !a.nodeCfg.EffectiveRunWhenUserActive() && sample.UserActive
				a.mu.Lock()
				caps := a.effectiveAdvertisedCapsLocked(diskLow, busyLocal)
				a.mu.Unlock()
				_ = ch.send(ctx, &v1.NodeClientFrame{
					Frame: &v1.NodeClientFrame_Caps{
						Caps: &v1.CapabilitiesUpdate{
							Capabilities: caps,
							Resources:    sample.Resources,
						},
					},
				})
				_ = a.sendReadyIfEligible(ctx, ch)
			}
		case <-renewTicker.C:
			if renewed := a.maybeRenewCert(ctx, true); renewed {
				select {
				case errCh <- errCertRenewedReconnect:
				default:
				}
				sessCancel()
				return
			}
		case <-a.renewReconnectCh:
			select {
			case errCh <- errCertRenewedReconnect:
			default:
			}
			sessCancel()
			return
		}
	}
}

func (a *Agent) writeLocalHealth(ctx context.Context) {
	sample, _ := a.prober.SampleResources(ctx, a.layout.Home)
	diskLow := sample.Disk.IsLow(a.nodeCfg.EffectiveDiskGuardPct())
	busyLocal := !a.nodeCfg.EffectiveRunWhenUserActive() && sample.UserActive

	a.mu.Lock()
	jobID := ""
	if a.activeJob != nil {
		jobID = a.activeJob.jobID
	}
	draining := a.draining
	nodeID := a.creds.NodeID
	a.mu.Unlock()

	writeHealthSnapshot(a.layout.HealthFile, HealthSnapshot{
		NodeID:      nodeID,
		DiskUsedPct: sample.Disk.UsedPct(),
		DiskLow:     diskLow,
		BusyLocal:   busyLocal,
		FreeBytes:   sample.Disk.FreeBytes,
		TotalBytes:  sample.Disk.TotalBytes,
		RunningJob:  jobID,
		Draining:    draining,
		UpdatedAtMs: a.now().UTC().UnixMilli(),
	})
}

func (a *Agent) sendHeartbeat(ctx context.Context, ch *wsChannel) error {
	sample, _ := a.prober.SampleResources(ctx, a.layout.Home)
	diskLow := sample.Disk.IsLow(a.nodeCfg.EffectiveDiskGuardPct())
	busyLocal := !a.nodeCfg.EffectiveRunWhenUserActive() && sample.UserActive

	a.mu.Lock()
	a.heartbeatSeq++
	seq := a.heartbeatSeq
	var (
		runningID string
		phase     v1.JobPhase
	)
	if a.activeJob != nil {
		runningID = a.activeJob.jobID
		phase = a.activeJob.getPhase()
	}
	draining := a.draining
	nodeID := a.creds.NodeID
	healthChanged := (diskLow != a.lastDiskLow) || (busyLocal != a.lastBusyLocal)
	a.lastDiskLow = diskLow
	a.lastBusyLocal = busyLocal
	caps := a.effectiveAdvertisedCapsLocked(diskLow, busyLocal)
	a.mu.Unlock()

	writeHealthSnapshot(a.layout.HealthFile, HealthSnapshot{
		NodeID:      nodeID,
		DiskUsedPct: sample.Disk.UsedPct(),
		DiskLow:     diskLow,
		BusyLocal:   busyLocal,
		FreeBytes:   sample.Disk.FreeBytes,
		TotalBytes:  sample.Disk.TotalBytes,
		RunningJob:  runningID,
		Draining:    draining,
		UpdatedAtMs: a.now().UTC().UnixMilli(),
	})

	if err := ch.send(ctx, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Heartbeat{
			Heartbeat: &v1.Heartbeat{
				Seq:          seq,
				Resources:    sample.Resources,
				RunningJobId: runningID,
				JobPhase:     phase,
			},
		},
	}); err != nil {
		return err
	}

	if healthChanged {
		_ = ch.send(ctx, &v1.NodeClientFrame{
			Frame: &v1.NodeClientFrame_Caps{
				Caps: &v1.CapabilitiesUpdate{
					Capabilities: caps,
					Resources:    sample.Resources,
				},
			},
		})
		if !diskLow && !busyLocal {
			_ = a.sendReadyIfEligible(ctx, ch)
		}
	}
	return nil
}

func (a *Agent) handleServerFrame(ctx context.Context, ch *wsChannel, fr *v1.NodeServerFrame) error {
	switch f := fr.GetFrame().(type) {
	case *v1.NodeServerFrame_Offer:
		if f.Offer != nil {
			a.handleJobOffer(ctx, ch, f.Offer)
		}
	case *v1.NodeServerFrame_Cancel:
		if f.Cancel != nil {
			a.handleCancel(f.Cancel)
		}
	case *v1.NodeServerFrame_Drain:
		reason := ""
		if f.Drain != nil {
			reason = f.Drain.GetReason()
		}
		a.mu.Lock()
		a.draining = true
		a.mu.Unlock()
		a.logger.Info("node: entered draining state; finishing running job if any", "reason", reason)
	case *v1.NodeServerFrame_Signing:
		a.handleSigningMaterial(f.Signing)
	case *v1.NodeServerFrame_Ack:
		if f.Ack != nil {
			a.mu.Lock()
			aj := a.activeJob
			a.mu.Unlock()
			if aj != nil && aj.jobID == f.Ack.GetJobId() {
				aj.ackUpTo(f.Ack.GetSeq())
			}
		}
	case *v1.NodeServerFrame_Revoked:
		reason := ""
		if f.Revoked != nil {
			reason = f.Revoked.GetReason()
		}
		a.markRevoked()
		return fmt.Errorf("%w: %s", ErrNodeRevoked, reason)
	}
	return nil
}

func (a *Agent) handleJobOffer(ctx context.Context, ch *wsChannel, offer *v1.JobOffer) {
	spec := offer.GetSpec()
	if spec == nil {
		return
	}
	jobID := strings.TrimSpace(spec.GetJobId())
	if jobID == "" {
		return
	}

	decline := func(reason string) {
		a.logger.Info("node: declining job offer", "job_id", jobID, "reason", reason)
		_ = ch.send(ctx, &v1.NodeClientFrame{
			Frame: &v1.NodeClientFrame_Decline{
				Decline: &v1.JobDecline{
					JobId:  jobID,
					Reason: reason,
				},
			},
		})
		if a.cfg.OnOfferAction != nil {
			a.cfg.OnOfferAction(jobID, false, reason)
		}
	}

	// 1. R9 Signing & hub-only job guard (defense-in-depth on the node itself).
	kind := protoKindToBuildq(spec.GetKind())
	if kind.IsHubOnly() {
		decline("signing_not_allowed_here")
		return
	}
	needsSigning := spec.GetNeedsSigning() ||
		kind == buildq.KindRelease ||
		kind == buildq.KindSigningMaintenance ||
		strings.TrimSpace(offer.GetSigningSessionId()) != ""
	if needsSigning && !a.nodeCfg.SigningAllowed() {
		a.logger.Warn("node: refused signing job offer (trusted_signing disabled or signer binary unconfigured)",
			"job_id", jobID, "kind", string(kind))
		decline("signing_not_allowed_here")
		return
	}

	// 2. Disk guard (>= 85% used -> refuse offer with `disk_low` and report immediately).
	sample, _ := a.prober.SampleResources(ctx, a.layout.Home)
	if sample.Disk.IsLow(a.nodeCfg.EffectiveDiskGuardPct()) {
		_ = a.sendHeartbeat(ctx, ch)
		decline("disk_low")
		return
	}

	// 3. Local user activity guard (`run_when_user_active=false`).
	if !a.nodeCfg.EffectiveRunWhenUserActive() && sample.UserActive {
		_ = a.sendHeartbeat(ctx, ch)
		decline("busy_local")
		return
	}

	// 4. Draining, single-slot occupancy, and exact toolchain pin checks.
	a.mu.Lock()
	if a.draining {
		a.mu.Unlock()
		decline("draining")
		return
	}
	if a.activeJob != nil {
		a.mu.Unlock()
		decline("busy_local")
		return
	}
	for k, v := range spec.GetToolchainPins() {
		if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			continue
		}
		if !nodes.HasExactCapability(a.probedCaps, k, v) {
			a.mu.Unlock()
			decline("toolchain_missing")
			return
		}
	}

	rjs := &runningJobState{
		jobID:        jobID,
		needsSigning: needsSigning,
		cancelCh:     make(chan struct{}),
		doneCh:       make(chan struct{}),
		phase:        v1.JobPhase_JOB_PHASE_PREPARE,
	}
	a.activeJob = rjs
	creds := a.creds
	lock := a.synthLock
	logBatchMs := a.logBatchMs
	a.mu.Unlock()

	// Accept offer immediately (within 10 s hub OfferAcceptTimeout).
	if err := ch.send(ctx, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Accept{
			Accept: &v1.JobAccept{JobId: jobID},
		},
	}); err != nil {
		a.mu.Lock()
		if a.activeJob == rjs {
			a.activeJob = nil
		}
		a.mu.Unlock()
		close(rjs.doneCh)
		return
	}
	if a.cfg.OnOfferAction != nil {
		a.cfg.OnOfferAction(jobID, true, "")
	}

	// Run job in a dedicated goroutine so heartbeats, LogAcks, Cancel, and Drain stay responsive.
	go a.executeAcceptedJob(spec, creds, lock, logBatchMs, rjs)
}

func (a *Agent) executeAcceptedJob(
	spec *v1.JobSpec,
	creds *nodes.EnrolledCredentials,
	lock *buildrun.ToolchainLock,
	logBatchMs int32,
	rjs *runningJobState,
) {
	defer close(rjs.doneCh)

	// Decouple job context from a transient WebSocket drop so non-signing jobs survive reconnects (§20.9).
	jobCtx, jobCancel := context.WithCancel(context.Background())
	defer jobCancel()
	go func() {
		select {
		case <-rjs.cancelCh:
			jobCancel()
		case <-jobCtx.Done():
		}
	}()

	httpClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: creds.TLSConfig(a.now),
		},
		Timeout: transferHTTPTimeout,
	}
	defer httpClient.CloseIdleConnections()

	runner, err := NewJobRunner(JobRunnerConfig{
		Layout:           a.layout,
		NodeID:           creds.NodeID,
		HubBaseURL:       a.httpBase,
		Caps:             a.caps,
		Lock:             lock,
		Deleter:          a.deleter,
		Cache:            a.cache,
		LogBatchInterval: time.Duration(logBatchMs) * time.Millisecond,
		TeardownRunner:   a.cfg.TeardownRunner,
		XCResultExporter: a.cfg.XCResultExporter,
		Logger:           a.logger,
	})
	var res JobRunResult
	if err != nil {
		res = JobRunResult{
			Result: &v1.JobResult{
				JobId:     spec.GetJobId(),
				ExitCode:  1,
				Outcome:   v1.NodeJobOutcome_NODE_JOB_OUTCOME_FAILED,
				Summary:   fmt.Sprintf("init job runner: %v", err),
				EndReason: buildq.EndReasonPrepareFailed,
			},
			JobDirClean: true,
		}
	} else {
		res = runner.Run(jobCtx, spec, httpClient, rjs.cancelCh, JobCallbacks{
			OnProgress: func(_ context.Context, phase v1.JobPhase, label string) {
				rjs.setPhase(phase)
				a.sendBestEffort(&v1.NodeClientFrame{
					Frame: &v1.NodeClientFrame_Progress{
						Progress: &v1.JobProgress{
							JobId: spec.GetJobId(),
							Phase: phase,
							Label: label,
						},
					},
				})
			},
			OnLogChunk: func(_ context.Context, chunk buildq.LogChunk) error {
				stream := v1.LogStream_LOG_STREAM_STDOUT
				if strings.EqualFold(chunk.Stream, "stderr") {
					stream = v1.LogStream_LOG_STREAM_STDERR
				}
				batch := &v1.LogBatch{
					JobId:  chunk.JobID,
					Seq:    chunk.Seq,
					Data:   chunk.Data,
					Stream: stream,
				}
				rjs.recordLog(batch, a.cfg.MaxLogBufferBytes)
				a.sendBestEffort(&v1.NodeClientFrame{
					Frame: &v1.NodeClientFrame_Log{Log: batch},
				})
				return nil
			},
		})
	}

	// Send CachedRepo + JobResult on active channel, or stash for delivery on reconnect.
	a.mu.Lock()
	ch := a.activeConn
	if ch == nil {
		resCopy := res
		a.pendingResult = &resCopy
	}
	if a.activeJob == rjs {
		a.activeJob = nil
	}
	a.mu.Unlock()

	if ch != nil {
		if res.CachedRepo != nil {
			_ = ch.send(context.Background(), &v1.NodeClientFrame{
				Frame: &v1.NodeClientFrame_Cached{Cached: res.CachedRepo},
			})
		}
		if err := ch.send(context.Background(), &v1.NodeClientFrame{
			Frame: &v1.NodeClientFrame_Result{Result: res.Result},
		}); err != nil {
			a.mu.Lock()
			resCopy := res
			a.pendingResult = &resCopy
			a.mu.Unlock()
		} else {
			_ = a.sendReadyIfEligible(context.Background(), ch)
		}
	}

	if a.cfg.OnJobFinished != nil {
		a.cfg.OnJobFinished(res)
	}
}

func (a *Agent) handleCancel(c *v1.Cancel) {
	a.mu.Lock()
	aj := a.activeJob
	a.mu.Unlock()
	if aj != nil && aj.jobID == strings.TrimSpace(c.GetJobId()) {
		a.logger.Info("node: cancelling active job", "job_id", aj.jobID, "reason", c.GetReason())
		aj.cancel()
	}
}

func (a *Agent) handleSigningMaterial(sm *v1.SigningMaterial) {
	if sm == nil {
		return
	}
	// Always wipe ciphertext bytes in memory when untrusted or unsolicited (R9).
	if !a.nodeCfg.SigningAllowed() {
		secrets.ZeroBytes(sm.AgeCiphertext)
		a.logger.Warn("node: discarded unsolicited SigningMaterial on untrusted node", "job_id", sm.GetJobId())
		return
	}
	a.mu.Lock()
	aj := a.activeJob
	a.mu.Unlock()
	if aj == nil || !aj.needsSigning || aj.jobID != strings.TrimSpace(sm.GetJobId()) {
		secrets.ZeroBytes(sm.AgeCiphertext)
		a.logger.Warn("node: discarded SigningMaterial with no matching active signing job", "job_id", sm.GetJobId())
		return
	}
	// Trusted signing handoff to local guild-signer is integrated in WP-120; zero buffer once handled.
	secrets.ZeroBytes(sm.AgeCiphertext)
}

func (a *Agent) maybeRenewCert(ctx context.Context, requireIdle bool) bool {
	a.mu.Lock()
	if requireIdle && a.activeJob != nil {
		a.mu.Unlock()
		return false
	}
	creds := a.creds
	a.mu.Unlock()

	if creds == nil || creds.CertNotAfter <= 0 {
		return false
	}
	remaining := time.UnixMilli(creds.CertNotAfter).UTC().Sub(a.now().UTC())
	if remaining <= 0 || remaining > a.cfg.CertRenewBefore {
		return false
	}

	renewCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	newCreds, err := nodes.RenewNodeCert(renewCtx, a.httpBase, creds, a.now)
	if err != nil {
		a.logger.Warn("node: client certificate renewal failed", "err", err)
		return false
	}
	defer secrets.ZeroBytes(newCreds.KeyPEM)

	if err := SaveCredentials(a.layout, newCreds); err != nil {
		a.logger.Error("node: save renewed credentials failed", "err", err)
		return false
	}

	// Reload from disk so KeyPEM isn't held as zeroed slice.
	reloaded, err := LoadCredentials(a.layout, a.nodeCfg)
	if err != nil {
		a.logger.Error("node: reload renewed credentials failed", "err", err)
		return false
	}

	a.mu.Lock()
	a.creds = reloaded
	a.nodeCfg.CertSHA256 = reloaded.CertSHA256
	a.nodeCfg.CertNotAfter = reloaded.CertNotAfter
	cfgCopy := *a.nodeCfg
	a.mu.Unlock()

	if err := SaveConfig(a.layout, &cfgCopy); err != nil {
		a.logger.Warn("node: persist renewed cert metadata failed", "err", err)
	}

	a.logger.Info("node: renewed client mTLS certificate",
		"cert_sha256", reloaded.CertSHA256,
		"cert_not_after", reloaded.CertNotAfter,
	)
	if a.cfg.OnCertRenewed != nil {
		a.cfg.OnCertRenewed(reloaded.CertSHA256, reloaded.CertNotAfter)
	}
	return true
}

func (a *Agent) refreshProbe(ctx context.Context) error {
	res, err := a.prober.Probe(ctx, a.layout.Home)
	if err != nil {
		return err
	}
	caps := append([]string(nil), res.Capabilities...)
	caps = append(caps, a.nodeCfg.ExtraCapabilities...)
	caps = nodes.SanitizeCapabilities(caps)
	synth := BuildSynthesizedLock(res.ToolchainEntries, a.baseLock)

	a.mu.Lock()
	a.probedCaps = caps
	a.synthLock = synth
	a.mu.Unlock()
	return nil
}

func (a *Agent) effectiveAdvertisedCapsLocked(diskLow, busyLocal bool) []string {
	out := make([]string, 0, len(a.probedCaps)+2)
	out = append(out, a.probedCaps...)
	if diskLow {
		out = append(out, "disk_low:true")
	}
	if busyLocal {
		out = append(out, "busy_local:true")
	}
	return nodes.SanitizeCapabilities(out)
}

func (a *Agent) sendReadyIfEligible(ctx context.Context, ch *wsChannel) error {
	sample, _ := a.prober.SampleResources(ctx, a.layout.Home)
	diskLow := sample.Disk.IsLow(a.nodeCfg.EffectiveDiskGuardPct())
	busyLocal := !a.nodeCfg.EffectiveRunWhenUserActive() && sample.UserActive

	a.mu.Lock()
	if a.draining || a.activeJob != nil || diskLow || busyLocal {
		a.mu.Unlock()
		return nil
	}
	caps := append([]string(nil), a.probedCaps...)
	a.mu.Unlock()

	kinds := DeriveReadyKinds(caps, a.nodeCfg.TrustedSigning, a.nodeCfg.SigningAllowed())
	return ch.send(ctx, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Ready{
			Ready: &v1.NodeReady{Kinds: kinds},
		},
	})
}

func (a *Agent) sendBestEffort(fr *v1.NodeClientFrame) {
	a.mu.Lock()
	ch := a.activeConn
	a.mu.Unlock()
	if ch == nil {
		return
	}
	_ = ch.send(context.Background(), fr)
}

func (a *Agent) currentCreds() *nodes.EnrolledCredentials {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.creds
}

func (a *Agent) markRevoked() {
	a.mu.Lock()
	a.revoked = true
	a.mu.Unlock()
}

func (a *Agent) cancelActiveJob() {
	a.mu.Lock()
	aj := a.activeJob
	a.mu.Unlock()
	if aj != nil {
		aj.cancel()
	}
}

func (a *Agent) waitActiveJob() {
	a.mu.Lock()
	aj := a.activeJob
	a.mu.Unlock()
	if aj != nil {
		<-aj.doneCh
	}
}

func readServerFrame(ctx context.Context, ws *websocket.Conn) (*v1.NodeServerFrame, error) {
	typ, raw, err := ws.Read(ctx)
	if err != nil {
		return nil, err
	}
	if typ != websocket.MessageBinary {
		return nil, errors.New("node: expected binary protobuf server frame")
	}
	var fr v1.NodeServerFrame
	if err := proto.Unmarshal(raw, &fr); err != nil {
		return nil, fmt.Errorf("node: unmarshal NodeServerFrame: %w", err)
	}
	return &fr, nil
}
