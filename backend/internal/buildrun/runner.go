package buildrun

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
)

// RunnerConfig configures the guild-buildd daemon loop.
type RunnerConfig struct {
	SocketPath        string
	RunnerID          string
	Version           string
	PollTimeout       time.Duration
	HeartbeatInterval time.Duration
	Executor          ExecutorConfig
	Logger            *slog.Logger
}

// Runner long-polls guildd over $GH/run/buildd.sock and executes strictly one build job at a time.
type Runner struct {
	cfg      RunnerConfig
	client   *Client
	executor *Executor
	log      *slog.Logger
}

// NewRunner constructs a guild-buildd Runner.
func NewRunner(cfg RunnerConfig) (*Runner, error) {
	if cfg.SocketPath == "" {
		return nil, errors.New("buildrun: SocketPath is required")
	}
	if cfg.RunnerID == "" {
		cfg.RunnerID = "hub-buildd"
	}
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	if cfg.PollTimeout <= 0 {
		cfg.PollTimeout = buildq.DefaultClaimPollTimeout
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 5 * time.Second
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Executor.Logger == nil {
		cfg.Executor.Logger = logger
	}
	exec, err := NewExecutor(cfg.Executor)
	if err != nil {
		return nil, err
	}
	return &Runner{
		cfg:      cfg,
		client:   NewClient(cfg.SocketPath),
		executor: exec,
		log:      logger,
	}, nil
}

// Run connects to guildd, long-polls for jobs one at a time, and exits cleanly when ctx is cancelled.
func (r *Runner) Run(ctx context.Context) error {
	defer r.client.Close()

	backoff := 100 * time.Millisecond
	const maxBackoff = 2 * time.Second
	helloSent := false

	for {
		if ctx.Err() != nil {
			return nil
		}

		if !helloSent {
			if _, err := r.client.Hello(ctx, buildq.RunnerHelloRequest{
				RunnerID: r.cfg.RunnerID,
				Version:  r.cfg.Version,
			}); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				r.log.Debug("buildrun: waiting for guildd socket", "socket", r.cfg.SocketPath, "err", err)
				if !sleepContext(ctx, backoff) {
					return nil
				}
				backoff = min(backoff*2, maxBackoff)
				continue
			}
			helloSent = true
			backoff = 100 * time.Millisecond
		}

		claimed, err := r.client.ClaimNext(ctx, r.cfg.RunnerID, r.cfg.PollTimeout)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			r.log.Warn("buildrun: claim failed; reconnecting", "err", err)
			helloSent = false
			if !sleepContext(ctx, backoff) {
				return nil
			}
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		if claimed == nil {
			continue
		}

		backoff = 100 * time.Millisecond
		r.runClaimedJob(ctx, claimed)
	}
}

func (r *Runner) runClaimedJob(ctx context.Context, job *buildq.ClaimedJob) {
	r.log.Info("buildrun: starting job",
		"job_id", job.JobID,
		"kind", job.Kind,
		"resource_class", job.ResourceClass,
	)

	jobCtx, cancelJobWatch := context.WithCancel(ctx)
	defer cancelJobWatch()

	cancelCh := make(chan struct{})
	var closeOnce sync.Once
	triggerCancel := func() {
		closeOnce.Do(func() { close(cancelCh) })
	}

	// Watch cancel endpoint + periodic heartbeat concurrently while job runs.
	var watchWG sync.WaitGroup
	watchWG.Add(2)
	go func() {
		defer watchWG.Done()
		if cancelled, err := r.client.WatchCancel(jobCtx, job.JobID); err == nil && cancelled {
			triggerCancel()
		}
	}()
	go func() {
		defer watchWG.Done()
		t := time.NewTicker(r.cfg.HeartbeatInterval)
		defer t.Stop()
		for {
			select {
			case <-jobCtx.Done():
				return
			case <-t.C:
				if cancelled, err := r.client.Heartbeat(jobCtx, job.JobID, r.cfg.RunnerID, "running"); err == nil && cancelled {
					triggerCancel()
					return
				}
			}
		}
	}()

	report := r.executor.Execute(ctx, job, ExecutionHooks{
		OnRunning: func(c context.Context) error {
			return r.client.ReportState(c, job.JobID, buildq.StateRunning, "running")
		},
		OnLogChunk: func(c context.Context, chunk buildq.LogChunk) error {
			return r.client.AppendLog(c, chunk)
		},
		CancelCh: cancelCh,
	})

	cancelJobWatch()
	watchWG.Wait()

	// Report completion with short retry in case guildd briefly reloaded.
	finCtx, finCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer finCancel()
	if err := r.finishWithRetry(finCtx, job.JobID, report); err != nil {
		r.log.Error("buildrun: failed to report job finish", "job_id", job.JobID, "err", err)
	}
}

func (r *Runner) finishWithRetry(ctx context.Context, jobID string, rep buildq.FinishReport) error {
	delay := 100 * time.Millisecond
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if err := r.client.Finish(ctx, jobID, rep); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if !sleepContext(ctx, delay) {
			break
		}
		delay = min(delay*2, time.Second)
	}
	return fmt.Errorf("finish %s: %w", jobID, lastErr)
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
