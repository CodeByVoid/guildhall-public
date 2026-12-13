package testkit

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// NodeChannelSubprotocol is the WebSocket subprotocol for the remote build node channel (node.proto).
const NodeChannelSubprotocol = "guildhall.node.v1"

// FakeNodeJobPlan scripts how FakeNode executes one offered build job.
type FakeNodeJobPlan struct {
	DeclineReason string // non-empty causes FakeNode to send JobDecline instead of JobAccept
	LogChunks     []string
	ChunkDelay    time.Duration
	ExitCode      int32
	Outcome       v1.NodeJobOutcome
	Summary       string
	EndReason     string
	Artifacts     []*v1.Artifact
	DisconnectAt  int // >0 simulates dropping the socket after emitting DisconnectAt log chunks
}

// FakeNodeConfig configures a FakeNode simulator.
type FakeNodeConfig struct {
	NodeID         string
	Name           string
	OS             v1.NodeOs
	Arch           string
	Version        string
	BootID         string
	Capabilities   []string
	Labels         []string
	PinnedKinds    []v1.JobKind
	ReadyKinds     []v1.JobKind
	TrustedSigning bool
	Overflow       bool
	CPUCores       int32
	MemBytes       int64
	DiskFreeBytes  int64
	DiskTotalBytes int64
	ClockSkew      time.Duration
	Clock          func() time.Time
}

// FakeNode simulates a remote build node (`guild-buildnode`) speaking `guildhall.node.v1`
// binary protobuf frames (`NodeClientFrame` / `NodeServerFrame`) over WebSocket (R8, R26, R43).
type FakeNode struct {
	cfg FakeNodeConfig

	mu            sync.Mutex
	state         v1.NodeState
	runningJobID  string
	jobPhase      v1.JobPhase
	lastLogAckSeq int64
	hbSeq         atomic.Int64
	defaultPlan   FakeNodeJobPlan
	queuedPlans   []FakeNodeJobPlan
	acceptedJobs  []string
	declinedJobs  map[string]string
	cancelledJobs []string
	drained       bool
	revoked       bool
	welcome       *v1.NodeWelcome
	conn          *websocket.Conn
	connCancel    context.CancelFunc
	runWG         sync.WaitGroup
}

// NewFakeNode creates a FakeNode with sensible macOS arm64 defaults if unspecified.
func NewFakeNode(cfg FakeNodeConfig) *FakeNode {
	if cfg.NodeID == "" {
		cfg.NodeID = "nod_fake_01"
	}
	if cfg.Name == "" {
		cfg.Name = "mac-studio-node-1"
	}
	if cfg.OS == v1.NodeOs_NODE_OS_UNSPECIFIED {
		cfg.OS = v1.NodeOs_NODE_OS_MACOS
	}
	if cfg.Arch == "" {
		cfg.Arch = "arm64"
	}
	if cfg.Version == "" {
		cfg.Version = "0.1.0-fake"
	}
	if cfg.BootID == "" {
		cfg.BootID = "boot_node_fake_1"
	}
	if len(cfg.Capabilities) == 0 {
		cfg.Capabilities = []string{"os:macos", "arch:arm64", "xcode:26.0", "heavy:true"}
	}
	if len(cfg.ReadyKinds) == 0 {
		cfg.ReadyKinds = []v1.JobKind{
			v1.JobKind_JOB_KIND_COMPILE,
			v1.JobKind_JOB_KIND_TEST,
			v1.JobKind_JOB_KIND_PACKAGE,
			v1.JobKind_JOB_KIND_UI_TEST,
		}
	}
	if cfg.CPUCores == 0 {
		cfg.CPUCores = 12
	}
	if cfg.MemBytes == 0 {
		cfg.MemBytes = 32 << 30
	}
	if cfg.DiskTotalBytes == 0 {
		cfg.DiskTotalBytes = 500 << 30
	}
	if cfg.DiskFreeBytes == 0 {
		cfg.DiskFreeBytes = 320 << 30
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	return &FakeNode{
		cfg:          cfg,
		state:        v1.NodeState_NODE_STATE_ONLINE,
		declinedJobs: make(map[string]string),
		defaultPlan: FakeNodeJobPlan{
			LogChunks: []string{
				"[node] preparing detached worktree\n",
				"[node] running build command\n",
				"[node] build succeeded\n",
			},
			ChunkDelay: 5 * time.Millisecond,
			ExitCode:   0,
			Outcome:    v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED,
			Summary:    "Build succeeded on " + cfg.Name,
		},
	}
}

// SetDefaultPlan configures the default execution script for offered jobs.
func (n *FakeNode) SetDefaultPlan(p FakeNodeJobPlan) {
	n.mu.Lock()
	n.defaultPlan = p
	n.mu.Unlock()
}

// EnqueuePlan pushes one or more FIFO job plans consumed on upcoming JobOffers.
func (n *FakeNode) EnqueuePlan(plans ...FakeNodeJobPlan) {
	n.mu.Lock()
	n.queuedPlans = append(n.queuedPlans, plans...)
	n.mu.Unlock()
}

// SetDiskUsage updates the node's reported free/total disk bytes (e.g. >85% used triggers R26 disk_guard).
func (n *FakeNode) SetDiskUsage(freeBytes, totalBytes int64) {
	n.mu.Lock()
	n.cfg.DiskFreeBytes = freeBytes
	n.cfg.DiskTotalBytes = totalBytes
	n.mu.Unlock()
}

// DiskUsedPercent returns the node's current disk utilization percentage [0..100].
func (n *FakeNode) DiskUsedPercent() float64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.cfg.DiskTotalBytes <= 0 {
		return 0
	}
	used := n.cfg.DiskTotalBytes - n.cfg.DiskFreeBytes
	if used < 0 {
		used = 0
	}
	return float64(used) * 100.0 / float64(n.cfg.DiskTotalBytes)
}

// Resources builds the current NodeResources protobuf snapshot.
func (n *FakeNode) Resources() *v1.NodeResources {
	n.mu.Lock()
	defer n.mu.Unlock()
	return &v1.NodeResources{
		CpuCores:       n.cfg.CPUCores,
		MemBytes:       n.cfg.MemBytes,
		DiskFreeBytes:  n.cfg.DiskFreeBytes,
		DiskTotalBytes: n.cfg.DiskTotalBytes,
		Load1:          0.42,
		NodeTimeMs:     n.cfg.Clock().UTC().Add(n.cfg.ClockSkew).UnixMilli(),
	}
}

// BuildNodeProto returns a *v1.BuildNode summary suitable for AdminService.ListBuildNodes / HubSnapshot.
func (n *FakeNode) BuildNodeProto(owner *v1.MemberRef, createdAtMs int64) *v1.BuildNode {
	n.mu.Lock()
	defer n.mu.Unlock()
	nowMs := n.cfg.Clock().UTC().UnixMilli()
	skewMs := n.cfg.ClockSkew.Milliseconds()
	return &v1.BuildNode{
		Id:             n.cfg.NodeID,
		Name:           n.cfg.Name,
		Os:             n.cfg.OS,
		Arch:           n.cfg.Arch,
		Owner:          owner,
		State:          n.state,
		Capabilities:   append([]string(nil), n.cfg.Capabilities...),
		Labels:         append([]string(nil), n.cfg.Labels...),
		PinnedKinds:    append([]v1.JobKind(nil), n.cfg.PinnedKinds...),
		TrustedSigning: n.cfg.TrustedSigning,
		Overflow:       n.cfg.Overflow,
		Enabled:        n.state != v1.NodeState_NODE_STATE_DISABLED && n.state != v1.NodeState_NODE_STATE_REVOKED,
		Resources: &v1.NodeResources{
			CpuCores:       n.cfg.CPUCores,
			MemBytes:       n.cfg.MemBytes,
			DiskFreeBytes:  n.cfg.DiskFreeBytes,
			DiskTotalBytes: n.cfg.DiskTotalBytes,
			Load1:          0.42,
			NodeTimeMs:     nowMs + skewMs,
		},
		LastSeenAt:   proto.Int64(nowMs),
		Version:      n.cfg.Version,
		CertNotAfter: proto.Int64(nowMs + (89 * 24 * time.Hour).Milliseconds()),
		RunningJobId: n.runningJobID,
		ClockSkewMs:  proto.Int64(skewMs),
		CreatedAt:    createdAtMs,
		VersionRow:   1,
	}
}

// Welcome returns the last NodeWelcome frame received from the hub.
func (n *FakeNode) Welcome() *v1.NodeWelcome {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.welcome == nil {
		return nil
	}
	return proto.Clone(n.welcome).(*v1.NodeWelcome)
}

// AcceptedJobs returns IDs of all jobs accepted by this FakeNode.
func (n *FakeNode) AcceptedJobs() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.acceptedJobs...)
}

// DeclinedJobs returns a copy of jobID -> decline reason.
func (n *FakeNode) DeclinedJobs() map[string]string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make(map[string]string, len(n.declinedJobs))
	for k, v := range n.declinedJobs {
		out[k] = v
	}
	return out
}

// Drained reports whether the hub sent NodeDrain.
func (n *FakeNode) Drained() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.drained
}

// Revoked reports whether the hub sent NodeRevoked.
func (n *FakeNode) Revoked() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.revoked
}

// Connect dials a node-channel WebSocket (`guildhall.node.v1`), performs the NodeHello/NodeWelcome
// handshake, sends NodeReady, and handles Heartbeats, JobOffers, Cancels, Drains, and Revokes
// until Disconnect() is called or ctx is canceled.
func (n *FakeNode) Connect(ctx context.Context, wsURL string, tlsCfg *tls.Config) error {
	dialOpts := &websocket.DialOptions{
		Subprotocols: []string{NodeChannelSubprotocol},
	}
	if tlsCfg != nil {
		dialOpts.HTTPClient = &http.Client{
			Transport: &http.Transport{TLSClientConfig: tlsCfg},
		}
	}
	ws, _, err := websocket.Dial(ctx, wsURL, dialOpts)
	if err != nil {
		return fmt.Errorf("testkit: fake node dial %s: %w", wsURL, err)
	}
	if ws.Subprotocol() != NodeChannelSubprotocol {
		_ = ws.Close(websocket.StatusProtocolError, "unexpected subprotocol")
		return fmt.Errorf("testkit: fake node expected subprotocol %s, got %q", NodeChannelSubprotocol, ws.Subprotocol())
	}

	n.mu.Lock()
	runningJob := n.runningJobID
	n.mu.Unlock()

	if err := writeNodeFrame(ctx, ws, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Hello{
			Hello: &v1.NodeHello{
				NodeId:       n.cfg.NodeID,
				Version:      n.cfg.Version,
				BootId:       n.cfg.BootID,
				Capabilities: append([]string(nil), n.cfg.Capabilities...),
				Resources:    n.Resources(),
				RunningJobId: runningJob,
			},
		},
	}); err != nil {
		_ = ws.Close(websocket.StatusInternalError, "hello failed")
		return fmt.Errorf("testkit: fake node send hello: %w", err)
	}

	srvFrame, err := readNodeServerFrame(ctx, ws)
	if err != nil {
		_ = ws.Close(websocket.StatusInternalError, "welcome read failed")
		return fmt.Errorf("testkit: fake node read welcome: %w", err)
	}
	wel, ok := srvFrame.GetFrame().(*v1.NodeServerFrame_Welcome)
	if !ok || wel.Welcome == nil {
		_ = ws.Close(websocket.StatusProtocolError, "expected welcome")
		return errors.New("testkit: fake node expected NodeWelcome as first server frame")
	}

	runCtx, cancel := context.WithCancel(context.Background())
	n.mu.Lock()
	n.welcome = wel.Welcome
	n.conn = ws
	n.connCancel = cancel
	n.state = v1.NodeState_NODE_STATE_ONLINE
	n.mu.Unlock()

	if err := writeNodeFrame(ctx, ws, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Ready{
			Ready: &v1.NodeReady{Kinds: append([]v1.JobKind(nil), n.cfg.ReadyKinds...)},
		},
	}); err != nil {
		cancel()
		_ = ws.Close(websocket.StatusInternalError, "ready failed")
		return fmt.Errorf("testkit: fake node send ready: %w", err)
	}

	n.runWG.Add(1)
	go n.serveLoop(runCtx, ws)
	return nil
}

// SendHeartbeat sends one Heartbeat frame immediately over the active connection.
func (n *FakeNode) SendHeartbeat(ctx context.Context) error {
	n.mu.Lock()
	ws := n.conn
	jobID := n.runningJobID
	phase := n.jobPhase
	n.mu.Unlock()
	if ws == nil {
		return errors.New("testkit: fake node not connected")
	}
	return writeNodeFrame(ctx, ws, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Heartbeat{
			Heartbeat: &v1.Heartbeat{
				Seq:          n.hbSeq.Add(1),
				Resources:    n.Resources(),
				RunningJobId: jobID,
				JobPhase:     phase,
			},
		},
	})
}

// Disconnect drops the active WebSocket connection cleanly (or simulates abrupt offline transition).
func (n *FakeNode) Disconnect() {
	n.mu.Lock()
	ws := n.conn
	cancel := n.connCancel
	n.conn = nil
	n.connCancel = nil
	n.state = v1.NodeState_NODE_STATE_OFFLINE
	n.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if ws != nil {
		_ = ws.Close(websocket.StatusGoingAway, "fake node disconnect")
	}
	n.runWG.Wait()
}

func (n *FakeNode) popPlan() FakeNodeJobPlan {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.queuedPlans) > 0 {
		p := n.queuedPlans[0]
		n.queuedPlans = n.queuedPlans[1:]
		return p
	}
	return n.defaultPlan
}

func (n *FakeNode) serveLoop(ctx context.Context, ws *websocket.Conn) {
	defer n.runWG.Done()
	defer func() { _ = ws.Close(websocket.StatusNormalClosure, "bye") }()

	var writeMu sync.Mutex
	send := func(fr *v1.NodeClientFrame) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeNodeFrame(ctx, ws, fr)
	}

	var cancelMu sync.Mutex
	jobCancels := make(map[string]context.CancelFunc)
	var jobWG sync.WaitGroup
	defer jobWG.Wait()

	for {
		sf, err := readNodeServerFrame(ctx, ws)
		if err != nil {
			cancelMu.Lock()
			for _, cf := range jobCancels {
				cf()
			}
			cancelMu.Unlock()
			return
		}

		switch f := sf.GetFrame().(type) {
		case *v1.NodeServerFrame_Offer:
			if f.Offer == nil || f.Offer.GetSpec() == nil {
				continue
			}
			spec := f.Offer.GetSpec()
			plan := n.popPlan()
			declineReason := plan.DeclineReason
			// R26: a node refuses jobs at >= 85% disk usage.
			if declineReason == "" && n.DiskUsedPercent() >= 85.0 {
				declineReason = "disk_guard"
			}
			if declineReason != "" {
				n.mu.Lock()
				n.declinedJobs[spec.GetJobId()] = declineReason
				n.mu.Unlock()
				_ = send(&v1.NodeClientFrame{
					Frame: &v1.NodeClientFrame_Decline{
						Decline: &v1.JobDecline{JobId: spec.GetJobId(), Reason: declineReason},
					},
				})
				continue
			}

			n.mu.Lock()
			n.acceptedJobs = append(n.acceptedJobs, spec.GetJobId())
			n.runningJobID = spec.GetJobId()
			n.jobPhase = v1.JobPhase_JOB_PHASE_PREPARE
			n.mu.Unlock()

			_ = send(&v1.NodeClientFrame{
				Frame: &v1.NodeClientFrame_Accept{Accept: &v1.JobAccept{JobId: spec.GetJobId()}},
			})

			jobCtx, jobCancel := context.WithCancel(ctx)
			cancelMu.Lock()
			jobCancels[spec.GetJobId()] = jobCancel
			cancelMu.Unlock()

			jobWG.Add(1)
			go func(jobID string, jCtx context.Context, jCancel context.CancelFunc, jp FakeNodeJobPlan) {
				defer jobWG.Done()
				defer jCancel()
				defer func() {
					cancelMu.Lock()
					delete(jobCancels, jobID)
					cancelMu.Unlock()
					n.mu.Lock()
					if n.runningJobID == jobID {
						n.runningJobID = ""
						n.jobPhase = v1.JobPhase_JOB_PHASE_UNSPECIFIED
					}
					n.mu.Unlock()
				}()

				_ = send(&v1.NodeClientFrame{
					Frame: &v1.NodeClientFrame_Progress{
						Progress: &v1.JobProgress{JobId: jobID, Phase: v1.JobPhase_JOB_PHASE_RUN, Percent: proto.Int32(25), Label: "running"},
					},
				})
				n.mu.Lock()
				n.jobPhase = v1.JobPhase_JOB_PHASE_RUN
				n.mu.Unlock()

				for i, chunk := range jp.LogChunks {
					if jp.ChunkDelay > 0 {
						t := time.NewTimer(jp.ChunkDelay)
						select {
						case <-t.C:
						case <-jCtx.Done():
							t.Stop()
							_ = send(&v1.NodeClientFrame{
								Frame: &v1.NodeClientFrame_Result{
									Result: &v1.JobResult{
										JobId:     jobID,
										ExitCode:  -1,
										Outcome:   v1.NodeJobOutcome_NODE_JOB_OUTCOME_CANCELLED,
										EndReason: "cancelled",
									},
								},
							})
							return
						}
					}
					_ = send(&v1.NodeClientFrame{
						Frame: &v1.NodeClientFrame_Log{
							Log: &v1.LogBatch{
								JobId:  jobID,
								Seq:    int64(i + 1),
								Data:   []byte(chunk),
								Stream: v1.LogStream_LOG_STREAM_STDOUT,
							},
						},
					})
					if jp.DisconnectAt > 0 && i+1 == jp.DisconnectAt {
						_ = ws.Close(websocket.StatusGoingAway, "simulated mid-job disconnect")
						return
					}
				}

				outcome := jp.Outcome
				if outcome == v1.NodeJobOutcome_NODE_JOB_OUTCOME_UNSPECIFIED {
					outcome = v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED
				}
				_ = send(&v1.NodeClientFrame{
					Frame: &v1.NodeClientFrame_Result{
						Result: &v1.JobResult{
							JobId:     jobID,
							ExitCode:  jp.ExitCode,
							Outcome:   outcome,
							Summary:   jp.Summary,
							Artifacts: jp.Artifacts,
							EndReason: jp.EndReason,
						},
					},
				})
				if !n.Drained() && !n.Revoked() {
					_ = send(&v1.NodeClientFrame{
						Frame: &v1.NodeClientFrame_Ready{
							Ready: &v1.NodeReady{Kinds: append([]v1.JobKind(nil), n.cfg.ReadyKinds...)},
						},
					})
				}
			}(spec.GetJobId(), jobCtx, jobCancel, plan)

		case *v1.NodeServerFrame_Cancel:
			if f.Cancel == nil {
				continue
			}
			n.mu.Lock()
			n.cancelledJobs = append(n.cancelledJobs, f.Cancel.GetJobId())
			n.mu.Unlock()
			cancelMu.Lock()
			if cf, ok := jobCancels[f.Cancel.GetJobId()]; ok {
				cf()
			}
			cancelMu.Unlock()

		case *v1.NodeServerFrame_Drain:
			n.mu.Lock()
			n.drained = true
			n.state = v1.NodeState_NODE_STATE_DRAINING
			n.mu.Unlock()

		case *v1.NodeServerFrame_Ack:
			if f.Ack != nil {
				n.mu.Lock()
				if f.Ack.GetSeq() > n.lastLogAckSeq {
					n.lastLogAckSeq = f.Ack.GetSeq()
				}
				n.mu.Unlock()
			}

		case *v1.NodeServerFrame_Revoked:
			n.mu.Lock()
			n.revoked = true
			n.state = v1.NodeState_NODE_STATE_REVOKED
			n.mu.Unlock()
			return
		}
	}
}

func writeNodeFrame(ctx context.Context, ws *websocket.Conn, fr *v1.NodeClientFrame) error {
	raw, err := proto.Marshal(fr)
	if err != nil {
		return err
	}
	return ws.Write(ctx, websocket.MessageBinary, raw)
}

func readNodeServerFrame(ctx context.Context, ws *websocket.Conn) (*v1.NodeServerFrame, error) {
	_, raw, err := ws.Read(ctx)
	if err != nil {
		return nil, err
	}
	var sf v1.NodeServerFrame
	if err := proto.Unmarshal(raw, &sf); err != nil {
		return nil, err
	}
	return &sf, nil
}
