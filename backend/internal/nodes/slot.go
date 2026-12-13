package nodes

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type offerDecision struct {
	accepted bool
	reason   string
}

type activeNodeJob struct {
	jobID     string
	nodeID    string
	repoID    string
	commitSHA string

	offerCh chan offerDecision
	doneCh  chan JobCompletion

	mu                 sync.Mutex
	patchBlob          string
	bundle             *BundleArtifact
	accepted           bool
	finished           bool
	lateOnly           bool
	lastSeq            int64
	logBuf             bytes.Buffer
	logTruncated       bool
	phase              v1.JobPhase
	uploadedArtifacts  map[string]buildq.Artifact // name -> uploaded artifact
	totalArtifactBytes int64
}

func (j *activeNodeJob) setBundle(b *BundleArtifact) {
	j.mu.Lock()
	j.bundle = b
	j.mu.Unlock()
}

func (j *activeNodeJob) getBundle() *BundleArtifact {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.bundle
}

func (j *activeNodeJob) setPatchBlob(sha string) {
	j.mu.Lock()
	j.patchBlob = sha
	j.mu.Unlock()
}

func (j *activeNodeJob) getPatchBlob() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.patchBlob
}

func newActiveNodeJob(jobID, nodeID, repoID, commitSHA string) *activeNodeJob {
	return &activeNodeJob{
		jobID:             jobID,
		nodeID:            nodeID,
		repoID:            repoID,
		commitSHA:         commitSHA,
		offerCh:           make(chan offerDecision, 1),
		doneCh:            make(chan JobCompletion, 1),
		uploadedArtifacts: make(map[string]buildq.Artifact),
	}
}

func (j *activeNodeJob) lastLogSeq() int64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.lastSeq
}

func (j *activeNodeJob) appendLog(seq int64, data []byte, maxBytes int64) (appended bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if seq <= j.lastSeq {
		return false
	}
	j.lastSeq = seq
	if len(data) > 0 && !j.logTruncated {
		if int64(j.logBuf.Len()+len(data)) <= maxBytes {
			_, _ = j.logBuf.Write(data)
		} else {
			remain := int(maxBytes) - j.logBuf.Len()
			if remain > 0 {
				_, _ = j.logBuf.Write(data[:remain])
			}
			j.logTruncated = true
		}
	}
	return true
}

func (j *activeNodeJob) logBytesCopy() []byte {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.logBuf.Len() == 0 {
		return nil
	}
	out := make([]byte, j.logBuf.Len())
	copy(out, j.logBuf.Bytes())
	return out
}

func (j *activeNodeJob) recordArtifact(art buildq.Artifact) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if prev, ok := j.uploadedArtifacts[art.Name]; ok {
		j.totalArtifactBytes -= prev.SizeBytes
	}
	j.uploadedArtifacts[art.Name] = art
	j.totalArtifactBytes += art.SizeBytes
}

func (j *activeNodeJob) remainingArtifactQuota(maxJobBytes int64) int64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	rem := maxJobBytes - j.totalArtifactBytes
	if rem < 0 {
		return 0
	}
	return rem
}

func (j *activeNodeJob) signalOffer(dec offerDecision) {
	select {
	case j.offerCh <- dec:
	default:
	}
}

func (j *activeNodeJob) finishOnce(comp JobCompletion) bool {
	j.mu.Lock()
	if j.finished {
		j.mu.Unlock()
		return false
	}
	j.finished = true
	j.mu.Unlock()
	select {
	case j.doneCh <- comp:
	default:
	}
	return true
}

// DispatchJob dispatches one build job to a connected remote build node.
// Strictly enforces:
//   - Node must be online, enabled, not draining, not busy_local, not disk_low.
//   - Strict one job at a time per node (returns ErrNodeBusy if a job is already running/offered).
//   - Strict capability, kind, toolchain pin, and signing enforcement (NodeMatchesDispatch);
//     refuses before sending any frame to the node on mismatch.
//   - Packages source via `git bundle create` when Commit is set, plus optional patch blob.
func (m *Manager) DispatchJob(ctx context.Context, nodeID string, req DispatchRequest) (*DispatchedJob, error) {
	nodeID = strings.TrimSpace(nodeID)
	req.JobID = strings.TrimSpace(req.JobID)
	if nodeID == "" {
		return nil, invalidArg("node_id is required")
	}
	if req.JobID == "" {
		return nil, invalidArg("job_id is required")
	}
	req.Kind = buildq.NormalizeKind(req.Kind)
	if !req.Kind.Valid() {
		return nil, invalidArg(fmt.Sprintf("invalid job kind %q", req.Kind))
	}

	nodeRec, err := m.GetNodeRecord(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if !nodeRec.ToNodeInfo().IsAssignable() {
		return nil, wrapWire(ErrNodeOffline, fmt.Sprintf("node %q is not assignable (state=%s)", nodeRec.Name, nodeRec.State), nil)
	}

	// Strict capability, kind, toolchain pin, signing & upload-prohibition check BEFORE reserving or sending anything.
	if err := NodeMatchesDispatch(nodeRec, req); err != nil {
		return nil, err
	}

	// Atomically verify connected session and reserve the node's single slot.
	m.mu.Lock()
	sess := m.sessions[nodeID]
	if sess == nil {
		m.mu.Unlock()
		return nil, wrapWire(ErrNodeOffline, fmt.Sprintf("node %q has no active channel session", nodeRec.Name), nil)
	}
	if existingJob := m.nodeRunningJob[nodeID]; existingJob != "" {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: node %s is already running %s", ErrNodeBusy, nodeID, existingJob)
	}
	if _, dup := m.activeJobs[req.JobID]; dup {
		m.mu.Unlock()
		return nil, invalidArg(fmt.Sprintf("job %q is already dispatched", req.JobID))
	}
	aj := newActiveNodeJob(req.JobID, nodeID, req.RepoID, req.Commit)
	m.nodeRunningJob[nodeID] = req.JobID
	m.activeJobs[req.JobID] = aj
	m.mu.Unlock()

	releaseOnError := true
	defer func() {
		if releaseOnError {
			CleanupBundle(context.Background(), aj.getBundle())
			m.mu.Lock()
			if m.nodeRunningJob[nodeID] == req.JobID {
				delete(m.nodeRunningJob, nodeID)
			}
			delete(m.activeJobs, req.JobID)
			m.mu.Unlock()
		}
	}()

	// Package source via `git bundle create` when commit is provided (§20.7).
	if strings.TrimSpace(req.Commit) != "" {
		barePath, err := m.resolveRepoBarePath(ctx, req.RepoID, req.RepoPath)
		if err != nil {
			return nil, fmt.Errorf("nodes: resolve bare repo for %s: %w", req.JobID, err)
		}
		if barePath != "" {
			bases := sess.cachedTips(req.RepoID)
			if len(bases) == 0 && nodeRec.Meta.CachedRepos != nil {
				bases = nodeRec.Meta.CachedRepos[req.RepoID]
			}
			bundlePath := filepath.Join(m.bundleDir, sanitizeFilePart(req.JobID)+".bundle")
			bundleArt, err := CreateBundle(ctx, barePath, req.JobID, req.Commit, bases, bundlePath, m.cfg.MaxBundleBytes)
			if err != nil {
				return nil, err
			}
			aj.setBundle(bundleArt)
		}
	}

	// Store raw patch bytes into BlobStore if provided directly.
	patchSHA := strings.TrimSpace(req.PatchBlob)
	if patchSHA == "" && len(req.PatchBytes) > 0 {
		if m.blobs == nil {
			return nil, errors.New("nodes: blob store is required to attach patch bytes")
		}
		meta, err := m.blobs.Put(ctx, bytes.NewReader(req.PatchBytes), blob.PutOptions{
			Class: blob.ClassPatch,
		})
		if err != nil {
			return nil, fmt.Errorf("nodes: store patch blob for %s: %w", req.JobID, err)
		}
		patchSHA = meta.SHA256
	}
	aj.setPatchBlob(patchSHA)

	spec := &v1.JobSpec{
		JobId:         req.JobID,
		Kind:          kindToProto(req.Kind),
		ResourceClass: resourceClassToProto(req.ResourceClass),
		RepoId:        req.RepoID,
		Commit:        req.Commit,
		PatchBlob:     patchSHA,
		Command:       req.Command,
		CwdRel:        req.CwdRel,
		ToolchainPins: req.ToolchainPins,
		EnvAllowlist:  req.EnvAllowlist,
		TimeoutS:      req.TimeoutS,
		Tuning:        req.Tuning,
		ArtifactGlobs: req.ArtifactGlobs,
		ResultParsers: req.ResultParsers,
		NeedsSigning:  req.NeedsSigning,
	}
	if b := aj.getBundle(); b != nil {
		spec.Commit = b.CommitSHA
		spec.BundleSha256 = b.SHA256
		spec.BundleBytes = b.SizeBytes
	}

	signingSession := ""
	if req.NeedsSigning && nodeRec.TrustedSigning && nodeRec.OS != OSLinux {
		signingSession = req.SigningSession
	}

	acceptWithin := int32(m.cfg.OfferAcceptTimeout / time.Second)
	if acceptWithin <= 0 {
		acceptWithin = 10
	}

	offerFrame := &v1.NodeServerFrame{
		Frame: &v1.NodeServerFrame_Offer{
			Offer: &v1.JobOffer{
				Spec:             spec,
				SigningSessionId: signingSession,
				AcceptWithinS:    acceptWithin,
			},
		},
	}
	if err := sess.send(ctx, offerFrame); err != nil {
		return nil, fmt.Errorf("nodes: send JobOffer for %s to %s: %w", req.JobID, nodeID, err)
	}

	// Wait for JobAccept or JobDecline within OfferAcceptTimeout (default 10 s, §20.6).
	timer := time.NewTimer(m.cfg.OfferAcceptTimeout)
	defer timer.Stop()

	select {
	case dec := <-aj.offerCh:
		if !dec.accepted {
			return nil, fmt.Errorf("%w: %s", ErrJobDeclined, dec.reason)
		}
	case <-timer.C:
		return nil, fmt.Errorf("%w: job %s on node %s", ErrOfferTimeout, req.JobID, nodeID)
	case <-sess.ctx.Done():
		return nil, wrapWire(ErrNodeOffline, fmt.Sprintf("node %q disconnected before accepting job %s", nodeRec.Name, req.JobID), nil)
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	releaseOnError = false
	res := &DispatchedJob{
		JobID:     req.JobID,
		NodeID:    nodeID,
		PatchBlob: patchSHA,
		Done:      aj.doneCh,
	}
	if b := aj.getBundle(); b != nil {
		res.BundleSHA256 = b.SHA256
		res.BundleBytes = b.SizeBytes
	}
	return res, nil
}

// CancelJob sends a Cancel frame for a running remote job to its assigned node.
func (m *Manager) CancelJob(ctx context.Context, jobID, reason string) error {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return invalidArg("job_id is required")
	}
	m.mu.Lock()
	aj := m.activeJobs[jobID]
	var sess *nodeSession
	if aj != nil {
		sess = m.sessions[aj.nodeID]
	}
	m.mu.Unlock()
	if aj == nil {
		return &WireError{Code: connect.CodeNotFound, Message: fmt.Sprintf("active node job %q not found", jobID)}
	}
	if sess == nil {
		return wrapWire(ErrNodeOffline, "assigned node is offline", nil)
	}
	return sess.send(ctx, &v1.NodeServerFrame{
		Frame: &v1.NodeServerFrame_Cancel{
			Cancel: &v1.Cancel{JobId: jobID, Reason: reason},
		},
	})
}

func (m *Manager) handleJobAcceptFrame(ctx context.Context, nodeID string, acc *v1.JobAccept) {
	jobID := strings.TrimSpace(acc.GetJobId())
	m.mu.Lock()
	aj := m.activeJobs[jobID]
	m.mu.Unlock()
	if aj == nil || aj.nodeID != nodeID {
		return
	}
	aj.mu.Lock()
	aj.accepted = true
	aj.phase = v1.JobPhase_JOB_PHASE_PREPARE
	aj.mu.Unlock()

	aj.signalOffer(offerDecision{accepted: true})

	if err := m.jobs.OnJobAccepted(ctx, jobID, nodeID); err != nil {
		m.logger.Warn("nodes: OnJobAccepted callback error", "job_id", jobID, "node_id", nodeID, "err", err)
	}
}

func (m *Manager) handleJobDeclineFrame(ctx context.Context, nodeID string, dec *v1.JobDecline) {
	jobID := strings.TrimSpace(dec.GetJobId())
	reason := strings.TrimSpace(dec.GetReason())
	m.mu.Lock()
	aj := m.activeJobs[jobID]
	m.mu.Unlock()
	if aj == nil || aj.nodeID != nodeID {
		return
	}

	// Reflect busy_local or disk_guard/disk_low declines in health_json immediately (C15, R26).
	if reason == "busy_local" || reason == "disk_guard" || reason == "disk_low" {
		m.updateNodeHealthFlag(ctx, nodeID, reason == "busy_local", reason == "disk_guard" || reason == "disk_low")
	}

	aj.signalOffer(offerDecision{accepted: false, reason: reason})

	if err := m.jobs.OnJobDeclined(ctx, jobID, nodeID, reason); err != nil {
		m.logger.Warn("nodes: OnJobDeclined callback error", "job_id", jobID, "node_id", nodeID, "err", err)
	}
}

func (m *Manager) handleLogBatchFrame(ctx context.Context, sess *nodeSession, batch *v1.LogBatch) {
	jobID := strings.TrimSpace(batch.GetJobId())
	m.mu.Lock()
	aj := m.activeJobs[jobID]
	if aj == nil {
		aj = m.interruptedJobs[jobID]
	}
	m.mu.Unlock()
	if aj == nil || aj.nodeID != sess.nodeID {
		return
	}

	seq := batch.GetSeq()
	appended := aj.appendLog(seq, batch.GetData(), m.cfg.MaxLogBufferBytes)

	// Always acknowledge log seq so node can advance its unacknowledged buffer (§20.8).
	_ = sess.send(ctx, &v1.NodeServerFrame{
		Frame: &v1.NodeServerFrame_Ack{
			Ack: &v1.LogAck{JobId: jobID, Seq: seq},
		},
	})

	if appended {
		if err := m.jobs.OnJobLog(ctx, jobID, sess.nodeID, seq, batch.GetStream(), batch.GetData()); err != nil {
			m.logger.Warn("nodes: OnJobLog callback error", "job_id", jobID, "node_id", sess.nodeID, "err", err)
		}
	}
}

func (m *Manager) handleJobProgressFrame(ctx context.Context, sess *nodeSession, prog *v1.JobProgress) {
	jobID := strings.TrimSpace(prog.GetJobId())
	m.mu.Lock()
	aj := m.activeJobs[jobID]
	m.mu.Unlock()
	if aj == nil || aj.nodeID != sess.nodeID {
		return
	}
	aj.mu.Lock()
	aj.phase = prog.GetPhase()
	aj.mu.Unlock()

	var pct *int32
	if prog.Percent != nil {
		v := prog.GetPercent()
		pct = &v
	}
	if err := m.jobs.OnJobProgress(ctx, jobID, sess.nodeID, prog.GetPhase(), pct, prog.GetLabel()); err != nil {
		m.logger.Warn("nodes: OnJobProgress callback error", "job_id", jobID, "node_id", sess.nodeID, "err", err)
	}
}

func (m *Manager) handleJobResultFrame(ctx context.Context, nodeID string, res *v1.JobResult) {
	jobID := strings.TrimSpace(res.GetJobId())
	m.mu.Lock()
	aj := m.activeJobs[jobID]
	late := false
	if aj == nil {
		if ij := m.interruptedJobs[jobID]; ij != nil && ij.nodeID == nodeID {
			aj = ij
			late = true
		}
	}
	m.mu.Unlock()
	if aj == nil || aj.nodeID != nodeID {
		return
	}

	// Verify all declared artifacts have been uploaded and exist in BlobStore (§20.8).
	verifiedArts, err := m.verifyResultArtifacts(ctx, aj, res.GetArtifacts())
	if err != nil {
		m.logger.Warn("nodes: rejecting JobResult with missing/unverified artifact",
			"job_id", jobID, "node_id", nodeID, "err", err)
		return
	}

	// Persist streamed log output into BlobStore (`Class: blob.ClassLog`).
	logBlobSHA := m.persistJobLogBlob(ctx, aj)

	// Cleanup temporary bundle & ref, and release the node's single slot.
	CleanupBundle(context.Background(), aj.getBundle())

	m.mu.Lock()
	if !late {
		delete(m.activeJobs, jobID)
		if m.nodeRunningJob[nodeID] == jobID {
			delete(m.nodeRunningJob, nodeID)
		}
	} else {
		delete(m.interruptedJobs, jobID)
	}
	m.mu.Unlock()

	if !late {
		m.RecordJobOutcome(ctx, nodeID, res.GetOutcome(), res.GetEndReason())
	}

	comp := JobCompletion{
		JobID:         jobID,
		NodeID:        nodeID,
		ExitCode:      res.GetExitCode(),
		Outcome:       res.GetOutcome(),
		Summary:       res.GetSummary(),
		EndReason:     res.GetEndReason(),
		LogBlobSHA256: logBlobSHA,
		Artifacts:     verifiedArts,
		Late:          late,
	}
	aj.finishOnce(comp)

	if err := m.jobs.OnJobResult(ctx, jobID, nodeID, res, logBlobSHA, late); err != nil {
		m.logger.Warn("nodes: OnJobResult callback error", "job_id", jobID, "node_id", nodeID, "err", err)
	}
}

func (m *Manager) interruptNodeJob(ctx context.Context, nodeID, reason string) {
	m.mu.Lock()
	jobID := m.nodeRunningJob[nodeID]
	var aj *activeNodeJob
	if jobID != "" {
		aj = m.activeJobs[jobID]
		delete(m.nodeRunningJob, nodeID)
		delete(m.activeJobs, jobID)
		if aj != nil {
			aj.mu.Lock()
			aj.lateOnly = true
			aj.mu.Unlock()
			m.interruptedJobs[jobID] = aj
		}
	}
	m.mu.Unlock()

	if jobID == "" || aj == nil {
		return
	}

	logBlobSHA := m.persistJobLogBlob(ctx, aj)
	CleanupBundle(context.Background(), aj.getBundle())

	aj.finishOnce(JobCompletion{
		JobID:         jobID,
		NodeID:        nodeID,
		ExitCode:      1,
		EndReason:     reason,
		Summary:       "job interrupted: " + reason,
		LogBlobSHA256: logBlobSHA,
		Interrupted:   true,
	})

	// Never auto-replay interrupted jobs (AGENTS.md §3, WP-115 Scope 3).
	if err := m.jobs.OnJobInterrupted(ctx, jobID, nodeID, reason); err != nil {
		m.logger.Warn("nodes: OnJobInterrupted callback error", "job_id", jobID, "node_id", nodeID, "err", err)
	}
}

func (m *Manager) verifyResultArtifacts(ctx context.Context, aj *activeNodeJob, declared []*v1.Artifact) ([]buildq.Artifact, error) {
	if len(declared) == 0 {
		// Return any artifacts uploaded via side channel even if JobResult omitted the list.
		aj.mu.Lock()
		defer aj.mu.Unlock()
		if len(aj.uploadedArtifacts) == 0 {
			return nil, nil
		}
		out := make([]buildq.Artifact, 0, len(aj.uploadedArtifacts))
		for _, a := range aj.uploadedArtifacts {
			out = append(out, a)
		}
		return out, nil
	}

	aj.mu.Lock()
	uploaded := make(map[string]buildq.Artifact, len(aj.uploadedArtifacts))
	for k, v := range aj.uploadedArtifacts {
		uploaded[k] = v
	}
	aj.mu.Unlock()

	out := make([]buildq.Artifact, 0, len(declared))
	for _, decl := range declared {
		name := strings.TrimSpace(decl.GetName())
		sha := strings.ToLower(strings.TrimSpace(decl.GetSha256()))
		if art, ok := uploaded[name]; ok {
			if sha != "" && art.SHA256 != sha {
				return nil, fmt.Errorf("%w: artifact %q sha mismatch (uploaded %s, declared %s)", ErrArtifactMissing, name, art.SHA256, sha)
			}
			out = append(out, art)
			continue
		}
		if sha != "" && m.blobs != nil {
			if meta, err := m.blobs.Stat(ctx, sha); err == nil {
				out = append(out, buildq.Artifact{
					Name:           name,
					SHA256:         meta.SHA256,
					SizeBytes:      meta.Size,
					RetentionClass: meta.Class,
				})
				continue
			}
		}
		return nil, fmt.Errorf("%w: artifact %q (%s) not uploaded", ErrArtifactMissing, name, sha)
	}
	return out, nil
}

func (m *Manager) persistJobLogBlob(ctx context.Context, aj *activeNodeJob) string {
	if m.blobs == nil || aj == nil {
		return ""
	}
	data := aj.logBytesCopy()
	if len(data) == 0 {
		return ""
	}
	meta, err := m.blobs.Put(ctx, bytes.NewReader(data), blob.PutOptions{
		Class: blob.ClassLog,
	})
	if err != nil {
		m.logger.Warn("nodes: store job log blob failed", "job_id", aj.jobID, "err", err)
		return ""
	}
	return meta.SHA256
}

func (m *Manager) resolveRepoBarePath(ctx context.Context, repoID, override string) (string, error) {
	if p := strings.TrimSpace(override); p != "" {
		return p, nil
	}
	repoID = strings.TrimSpace(repoID)
	if repoID == "" {
		return "", nil
	}
	if m.repos != nil {
		return m.repos.BarePath(ctx, repoID)
	}
	var barePath string
	err := m.store.Read(ctx, func(r *store.Reader) error {
		qerr := r.QueryRowContext(ctx, `SELECT COALESCE(bare_path, '') FROM repository WHERE id = ?`, repoID).Scan(&barePath)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		return qerr
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(barePath), nil
}

func (m *Manager) updateNodeHealthFlag(ctx context.Context, nodeID string, busyLocal, diskLow bool) {
	_ = m.store.Tx(ctx, func(w *store.Writer) error {
		row := w.QueryRowContext(ctx, selectBuildNodeSQL+` WHERE n.id = ?`, nodeID)
		cur, err := scanBuildNodeRow(row)
		if err != nil || cur.State == StateRevoked {
			return nil
		}
		if busyLocal {
			cur.Meta.BusyLocal = true
		}
		if diskLow {
			cur.Meta.DiskLow = true
		}
		cur.Meta.Health = computeHealthReasons(cur.Meta)
		if _, err := w.ExecContext(ctx, `UPDATE build_nodes SET health_json = ? WHERE id = ?`,
			marshalNodeHealthMeta(cur.Meta), nodeID); err != nil {
			return err
		}
		m.enrichLiveState(&cur)
		return appendNodeStateEventTx(ctx, w, cur.ToProto(), "")
	})
}

func sanitizeFilePart(s string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, s)
}
