package cloudrunner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

// Compile-time contract verification: Service implements buildq.CloudRunnerDirectory directly.
var _ buildq.CloudRunnerDirectory = (*Service)(nil)

type activeTestState struct {
	testID string
	done   chan struct{}
	res    TestJobResult
	err    error
}

// Service owns SQLite table `cloud_runner`, write-only token storage via internal/secrets,
// monthly spend tracking via the usage ledger, smoke tests, and WP-503 CLOUD job dispatch.
type Service struct {
	store  *store.Store
	cfg    Config
	deps   Deps
	now    func() time.Time
	logger *slog.Logger

	mu            sync.Mutex
	drivers       map[Provider]ProviderDriver
	backoffUntil  map[string]int64               // runnerID -> ms UTC
	capAlerted    map[string]string              // runnerID -> YYYY-MM already alerted
	activeJobs    map[string]map[string]struct{} // runnerID -> set of active jobIDs
	activeTests   map[string]*activeTestState    // runnerID -> active test
	testsByID     map[string]*activeTestState    // testID -> state (for WaitTest)
	baseCtx       context.Context
	baseCancel    context.CancelFunc
	workerStarted bool
	workerCancel  context.CancelFunc
	workerDone    chan struct{}
	testWG        sync.WaitGroup
}

// New constructs a cloudrunner.Service backed by deps.Store and installs the built-in
// GitHub Actions driver plus any custom provider drivers passed in cfg.Drivers.
func New(cfg Config, deps Deps) (*Service, error) {
	if deps.Store == nil {
		return nil, newError(ErrInvalidArgument, "store is required", nil)
	}
	cfg = cfg.withDefaults()
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if deps.Metrics == nil {
		deps.Metrics = nopMetrics{}
	}
	if deps.Reconcile == nil && deps.Queue != nil {
		deps.Reconcile = deps.Queue
	}

	drivers := make(map[Provider]ProviderDriver)
	drivers[ProviderGitHubActions] = NewGitHubActionsDriver(GitHubDriverOptions{
		APIBase:          cfg.GitHubAPIBase,
		WorkflowID:       cfg.WorkflowID,
		WorkflowRef:      cfg.WorkflowRef,
		MaxArtifactBytes: cfg.MaxArtifactBytes,
		HTTPClient:       cfg.HTTPClient,
		Now:              nowFn,
	})
	for p, drv := range cfg.Drivers {
		if drv != nil && p.Valid() {
			drivers[p] = drv
		}
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())
	return &Service{
		store:        deps.Store,
		cfg:          cfg,
		deps:         deps,
		now:          nowFn,
		logger:       logger,
		drivers:      drivers,
		backoffUntil: make(map[string]int64),
		capAlerted:   make(map[string]string),
		activeJobs:   make(map[string]map[string]struct{}),
		activeTests:  make(map[string]*activeTestState),
		testsByID:    make(map[string]*activeTestState),
		baseCtx:      baseCtx,
		baseCancel:   baseCancel,
	}, nil
}

// RegisterDriver registers or replaces a ProviderDriver (e.g. a custom `other` provider).
func (s *Service) RegisterDriver(driver ProviderDriver) error {
	if driver == nil || !driver.Provider().Valid() {
		return newError(ErrInvalidArgument, "valid provider driver is required", nil)
	}
	s.mu.Lock()
	s.drivers[driver.Provider()] = driver
	s.mu.Unlock()
	return nil
}

func (s *Service) driverFor(p Provider) (ProviderDriver, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	drv, ok := s.drivers[p]
	return drv, ok
}

// CloudEnabled returns true when at least one cloud runner is enabled, backed by a registered
// driver, and NOT currently stopped by a configured spend cap.
// Its signature matches settings.CloudRunnerChecker for derived `buildq.cloud.enabled` (R42).
func (s *Service) CloudEnabled(ctx context.Context) (bool, error) {
	runners, err := s.listAllRunners(ctx)
	if err != nil {
		return false, err
	}
	for _, r := range runners {
		if !r.Enabled {
			continue
		}
		if _, hasDrv := s.driverFor(r.Provider); !hasDrv {
			continue
		}
		if r.CapReached {
			continue
		}
		return true, nil
	}
	return false, nil
}

// ListCloudRunners implements buildq.CloudRunnerDirectory so *cloudrunner.Service plugs directly
// into buildq.Queue and buildq.ExclusiveWindowController.
// For any enabled runner with an explicit spend cap that has been reached, it raises a single
// deduplicated `cloud_runner_failed` warning alert via AlertRaiser and marks CapReached on the
// returned CloudRunnerInfo so buildq skips it immediately.
func (s *Service) ListCloudRunners(ctx context.Context) ([]buildq.CloudRunnerInfo, error) {
	runners, err := s.listAllRunners(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]buildq.CloudRunnerInfo, 0, len(runners))
	for _, r := range runners {
		if r.Enabled && r.CapReached {
			s.maybeRaiseSpendCapAlert(ctx, r)
		}
		providerStr := string(r.Provider)
		if r.Provider == ProviderOther {
			// buildq.CloudRunnerInfo.IsDispatchable allows Provider == "" or "github_actions";
			// when a custom ProviderOther driver is registered, expose "" so buildq dispatches it.
			if _, ok := s.driverFor(ProviderOther); ok {
				providerStr = ""
			}
		}
		var capCopy *int64
		if r.SpendCapMicro != nil {
			v := *r.SpendCapMicro
			capCopy = &v
		}
		out = append(out, buildq.CloudRunnerInfo{
			ID:               r.ID,
			Name:             r.Name,
			Provider:         providerStr,
			Labels:           append([]string(nil), r.Labels...),
			Capabilities:     append([]string(nil), r.Capabilities...),
			Enabled:          r.Enabled,
			SpendCapMicro:    capCopy,
			SpendMonthMicro:  r.SpendMonthMicro,
			MaxConcurrent:    s.cfg.MaxConcurrent,
			UnavailableUntil: s.getBackoffUntil(r.ID),
		})
	}
	return out, nil
}

// ListRunners returns all configured cloud runners with current-month spend for an admin caller.
// Read-only access is allowed on desktop, mobile, and H5 for admin / super_admin (Master Plan 23.3).
func (s *Service) ListRunners(ctx context.Context, actor ActorContext) ([]Runner, error) {
	if err := s.requireAdmin(ctx, actor, false); err != nil {
		return nil, err
	}
	return s.listAllRunners(ctx)
}

// GetRunner loads one cloud runner with live secret_set metadata and current-month spend.
func (s *Service) GetRunner(ctx context.Context, id string) (Runner, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Runner{}, fieldError("id", "required", "cloud runner id is required")
	}
	var (
		row   runnerRow
		found bool
	)
	err := s.store.Read(ctx, func(rd *store.Reader) error {
		var qerr error
		row, found, qerr = queryRunnerByIDSQL(ctx, rd, id)
		return qerr
	})
	if err != nil {
		return Runner{}, err
	}
	if !found {
		return Runner{}, newError(ErrNotFound, fmt.Sprintf("cloud runner %q not found", id), nil)
	}
	return s.hydrateRunner(ctx, row)
}

// SaveCloudRunner creates (when in.ID == "") or updates (when in.ID != "") a cloud runner.
// Tokens are write-only, encrypted via internal/secrets, and never returned, logged, or audited.
func (s *Service) SaveCloudRunner(ctx context.Context, in SaveRunnerInput) (Runner, error) {
	if in.Token != nil {
		defer in.Token.Zero()
	}
	if err := s.requireAdmin(ctx, in.Actor, true); err != nil {
		return Runner{}, err
	}

	name, err := validateRunnerName(in.Name)
	if err != nil {
		return Runner{}, err
	}
	if !in.Provider.Valid() {
		return Runner{}, fieldError("provider", "invalid_provider", fmt.Sprintf("unsupported provider %q", in.Provider))
	}
	repo := strings.TrimSpace(in.Repository)
	if repo == "" || utf8.RuneCountInString(repo) > MaxRepositoryRunes {
		return Runner{}, urlInvalidFieldError("repository", "repository is required")
	}
	if in.Provider == ProviderGitHubActions {
		owner, namePart, verr := ValidateGitHubRepository(repo)
		if verr != nil {
			return Runner{}, verr
		}
		repo = owner + "/" + namePart
	}

	costNote := strings.TrimSpace(in.CostPerMinuteNote)
	if utf8.RuneCountInString(costNote) > MaxCostNoteRunes {
		return Runner{}, fieldError("cost_per_minute_note", "too_long", fmt.Sprintf("cost_per_minute_note must be at most %d characters", MaxCostNoteRunes))
	}
	if in.SpendCapMicro != nil && *in.SpendCapMicro <= 0 {
		return Runner{}, fieldError("spend_cap_micro", "must_be_positive", "spend_cap_micro must be positive when set (omit for No cap)")
	}

	id := strings.TrimSpace(in.ID)
	isCreate := id == ""
	labels := normalizeLabels(in.Labels, isCreate)
	labelsJSONBytes, err := json.Marshal(labels)
	if err != nil {
		return Runner{}, fmt.Errorf("cloudrunner: encode labels: %w", err)
	}
	labelsJSON := string(labelsJSONBytes)

	hasNewToken := in.Token != nil && !in.Token.IsEmpty()
	if isCreate && in.Provider == ProviderGitHubActions && !hasNewToken {
		return Runner{}, secretRequiredFieldError("token", "a runner token is required for GitHub Actions")
	}

	var (
		existing       Runner
		secretRef      string
		createdNewFile bool
	)
	if isCreate {
		id = IDPrefix + ulid.Make().String()
		if hasNewToken {
			secretRef = SecretRefPrefix + id
		}
	} else {
		var err error
		existing, err = s.GetRunner(ctx, id)
		if err != nil {
			return Runner{}, err
		}
		if in.ExpectedVersion > 0 && in.ExpectedVersion != existing.Version {
			return Runner{}, versionConflictError(existing)
		}
		secretRef = existing.SecretRef
		if secretRef == "" && hasNewToken {
			secretRef = SecretRefPrefix + id
		}
		if in.Provider == ProviderGitHubActions && !hasNewToken && !existing.SecretSet {
			return Runner{}, secretRequiredFieldError("token", "a runner token is required for GitHub Actions")
		}
	}

	if hasNewToken {
		if s.deps.Secrets == nil {
			return Runner{}, newError(ErrInvalidArgument, "secrets store is not configured", nil)
		}
		if err := s.deps.Secrets.Put(ctx, secretRef, *in.Token); err != nil {
			if errors.Is(err, secrets.ErrLocked) {
				return Runner{}, newError(ErrSecretsLocked, "hub secrets store is locked", err)
			}
			return Runner{}, fmt.Errorf("cloudrunner: store runner token: %w", err)
		}
		if isCreate {
			createdNewFile = true
		}
	}

	nowMs := s.now().UTC().UnixMilli()
	var savedRow runnerRow
	txErr := s.store.Tx(ctx, func(w *store.Writer) error {
		var dupID string
		qerr := w.QueryRowContext(ctx, `SELECT id FROM cloud_runner WHERE name = ?`, name).Scan(&dupID)
		if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
			return fmt.Errorf("cloudrunner: check unique name: %w", qerr)
		}
		if qerr == nil && dupID != id {
			return newError(ErrAlreadyExists, fmt.Sprintf("cloud runner %q already exists", name), nil)
		}

		if isCreate {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO cloud_runner (
					id, name, provider, repository, labels_json, secret_ref,
					cost_per_minute_note, spend_cap_micro, enabled,
					created_by, created_at, version, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, 1, ?)`,
				id, name, string(in.Provider), repo, labelsJSON, nullStr(secretRef),
				nullStr(costNote), nullInt64Ptr(in.SpendCapMicro),
				in.Actor.MemberID, nowMs, nowMs,
			); err != nil {
				return fmt.Errorf("cloudrunner: insert %s: %w", id, err)
			}
		} else {
			curRow, found, err := queryRunnerByIDSQL(ctx, w, id)
			if err != nil {
				return err
			}
			if !found {
				return newError(ErrNotFound, fmt.Sprintf("cloud runner %q not found", id), nil)
			}
			if in.ExpectedVersion > 0 && in.ExpectedVersion != curRow.version {
				hydrated, herr := s.hydrateRunnerFromSQL(ctx, w, curRow)
				if herr != nil {
					return herr
				}
				return versionConflictError(hydrated)
			}
			nextEnabled := curRow.enabled
			if curRow.enabled != 0 {
				if _, ok := s.driverFor(in.Provider); !ok {
					nextEnabled = 0
				}
			}
			if _, err := w.ExecContext(ctx, `
				UPDATE cloud_runner
				SET name = ?, provider = ?, repository = ?, labels_json = ?,
				    secret_ref = ?, cost_per_minute_note = ?, spend_cap_micro = ?,
				    enabled = ?, version = version + 1, updated_at = ?
				WHERE id = ?`,
				name, string(in.Provider), repo, labelsJSON,
				nullStr(secretRef), nullStr(costNote), nullInt64Ptr(in.SpendCapMicro),
				nextEnabled, nowMs, id,
			); err != nil {
				return fmt.Errorf("cloudrunner: update %s: %w", id, err)
			}
		}

		row, found, err := queryRunnerByIDSQL(ctx, w, id)
		if err != nil {
			return err
		}
		if !found {
			return newError(ErrNotFound, fmt.Sprintf("cloud runner %q missing after save", id), nil)
		}
		savedRow = row

		newSnap := nonSecretAuditSnapshot(row, hasNewToken || existing.SecretSet)
		var oldSnap map[string]any
		action := AuditActionCreated
		if !isCreate {
			action = AuditActionUpdated
			oldSnap = nonSecretRunnerSnapshot(existing)
		}

		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  in.Actor.MemberID,
			Action: action,
			Target: id,
			Details: map[string]any{
				"old":            oldSnap,
				"new":            newSnap,
				"secret_changed": hasNewToken,
				"client_kind":    string(in.Actor.ClientKind),
				"device_id":      in.Actor.DeviceID,
			},
		}); err != nil {
			return err
		}
		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  in.Actor.MemberID,
			Action: AuditActionSettingChanged,
			Target: "cloud_runner:" + id,
			Details: map[string]any{
				"setting_key":    "cloud_runner",
				"runner_id":      id,
				"old":            oldSnap,
				"new":            newSnap,
				"secret_changed": hasNewToken,
			},
		}); err != nil {
			return err
		}

		hydrated, err := s.hydrateRunnerFromSQL(ctx, w, savedRow)
		if err != nil {
			return err
		}
		return s.appendHubEventTx(ctx, w, EventCloudRunnerChanged, &v1.CloudRunnerPayload{
			Runner: RunnerToProto(hydrated),
		}, in.Actor.IdempotencyKey)
	})
	if txErr != nil {
		if createdNewFile && s.deps.Secrets != nil && secretRef != "" {
			_ = s.deps.Secrets.Delete(ctx, secretRef)
		}
		return Runner{}, txErr
	}

	runner, err := s.hydrateRunner(ctx, savedRow)
	if err != nil {
		return Runner{}, err
	}

	// Reset monthly spend-cap alert suppression if the admin raised or removed the cap.
	if !runner.CapReached {
		s.clearCapAlerted(runner.ID)
	}
	s.publishHubAsync(ctx, EventCloudRunnerChanged, &v1.CloudRunnerPayload{Runner: RunnerToProto(runner)})
	s.reconcileQueueAsync(ctx)
	return runner, nil
}

// SetCloudRunnerEnabled enables or disables a cloud runner.
// Enabling requires a registered driver and a passing smoke test (contracts/errors.md `runner_untested`).
func (s *Service) SetCloudRunnerEnabled(ctx context.Context, in SetEnabledInput) (Runner, error) {
	if err := s.requireAdmin(ctx, in.Actor, true); err != nil {
		return Runner{}, err
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return Runner{}, fieldError("id", "required", "cloud runner id is required")
	}

	cloudBefore, _ := s.CloudEnabled(ctx)
	nowMs := s.now().UTC().UnixMilli()
	var savedRow runnerRow

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		curRow, found, err := queryRunnerByIDSQL(ctx, w, id)
		if err != nil {
			return err
		}
		if !found {
			return newError(ErrNotFound, fmt.Sprintf("cloud runner %q not found", id), nil)
		}
		cur, err := s.hydrateRunnerFromSQL(ctx, w, curRow)
		if err != nil {
			return err
		}

		if in.Enabled {
			if _, ok := s.driverFor(cur.Provider); !ok {
				return newError(ErrRunnerUntested, fmt.Sprintf("no driver registered for provider %q; cannot enable runner", cur.Provider), nil)
			}
			if cur.Provider == ProviderGitHubActions && !cur.SecretSet {
				return secretRequiredFieldError("token", "runner token must be saved before enabling")
			}
			if cur.LastTestAt == nil || !cur.LastTestResult.Passed() {
				return newError(ErrRunnerUntested, "run a passing test job before enabling this cloud runner", nil)
			}
		}

		enabledInt := 0
		if in.Enabled {
			enabledInt = 1
		}
		if _, err := w.ExecContext(ctx, `
			UPDATE cloud_runner
			SET enabled = ?, version = version + 1, updated_at = ?
			WHERE id = ?`,
			enabledInt, nowMs, id,
		); err != nil {
			return fmt.Errorf("cloudrunner: set enabled %s: %w", id, err)
		}

		updatedRow, found, err := queryRunnerByIDSQL(ctx, w, id)
		if err != nil {
			return err
		}
		if !found {
			return newError(ErrNotFound, fmt.Sprintf("cloud runner %q missing after update", id), nil)
		}
		savedRow = updatedRow

		action := AuditActionDisabled
		if in.Enabled {
			action = AuditActionEnabled
		}
		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  in.Actor.MemberID,
			Action: action,
			Target: id,
			Details: map[string]any{
				"runner_id":   id,
				"runner_name": cur.Name,
				"old_enabled": cur.Enabled,
				"new_enabled": in.Enabled,
				"client_kind": string(in.Actor.ClientKind),
				"device_id":   in.Actor.DeviceID,
			},
		}); err != nil {
			return err
		}
		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  in.Actor.MemberID,
			Action: AuditActionSettingChanged,
			Target: "buildq.cloud.enabled",
			Details: map[string]any{
				"setting_key": "buildq.cloud.enabled",
				"runner_id":   id,
				"runner_name": cur.Name,
				"old":         map[string]any{"enabled": cur.Enabled, "cloud_enabled": cloudBefore},
				"new":         map[string]any{"enabled": in.Enabled},
			},
		}); err != nil {
			return err
		}

		hydrated, err := s.hydrateRunnerFromSQL(ctx, w, updatedRow)
		if err != nil {
			return err
		}
		return s.appendHubEventTx(ctx, w, EventCloudRunnerChanged, &v1.CloudRunnerPayload{
			Runner: RunnerToProto(hydrated),
		}, in.Actor.IdempotencyKey)
	})
	if err != nil {
		return Runner{}, err
	}

	if in.Enabled {
		s.clearBackoff(id)
	}
	runner, err := s.hydrateRunner(ctx, savedRow)
	if err != nil {
		return Runner{}, err
	}
	s.publishHubAsync(ctx, EventCloudRunnerChanged, &v1.CloudRunnerPayload{Runner: RunnerToProto(runner)})
	s.reconcileQueueAsync(ctx)
	return runner, nil
}

// DeleteCloudRunner removes a cloud runner. Deletion is refused if any job is actively
// Preparing or Running on that runner (WP-191 step 4, Acceptance (f)) or a test is in progress.
func (s *Service) DeleteCloudRunner(ctx context.Context, in DeleteRunnerInput) error {
	if err := s.requireAdmin(ctx, in.Actor, true); err != nil {
		return err
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return fieldError("id", "required", "cloud runner id is required")
	}

	if s.hasActiveJobInMemory(id) {
		return newError(ErrRunnerBusy, fmt.Sprintf("cloud runner %q has an active job running", id), nil)
	}
	if s.hasActiveTest(id) {
		return newError(ErrTestRunning, fmt.Sprintf("cloud runner %q has a test job running", id), nil)
	}

	var deletedSecretRef string
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		curRow, found, err := queryRunnerByIDSQL(ctx, w, id)
		if err != nil {
			return err
		}
		if !found {
			return newError(ErrNotFound, fmt.Sprintf("cloud runner %q not found", id), nil)
		}
		if confirm := strings.TrimSpace(in.ConfirmName); confirm != "" && confirm != curRow.name {
			return fieldError("confirm_name", "mismatch", "confirm_name does not match cloud runner name")
		}

		var activeCount int
		routeTarget := buildq.RouteCloudPrefix + id
		if err := w.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM build_job
			WHERE (ran_on = ? OR route = ?) AND state IN ('Preparing', 'Running')`,
			routeTarget, routeTarget,
		).Scan(&activeCount); err != nil {
			return fmt.Errorf("cloudrunner: check active jobs for %s: %w", id, err)
		}
		if activeCount > 0 {
			return newError(ErrRunnerBusy, fmt.Sprintf("cannot delete cloud runner %q while %d job(s) are running on it", curRow.name, activeCount), nil)
		}

		cur, err := s.hydrateRunnerFromSQL(ctx, w, curRow)
		if err != nil {
			return err
		}
		oldSnap := nonSecretRunnerSnapshot(cur)
		deletedSecretRef = cur.SecretRef

		if _, err := w.ExecContext(ctx, `DELETE FROM cloud_runner WHERE id = ?`, id); err != nil {
			return fmt.Errorf("cloudrunner: delete %s: %w", id, err)
		}

		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  in.Actor.MemberID,
			Action: AuditActionDeleted,
			Target: id,
			Details: map[string]any{
				"old":         oldSnap,
				"client_kind": string(in.Actor.ClientKind),
				"device_id":   in.Actor.DeviceID,
			},
		}); err != nil {
			return err
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  in.Actor.MemberID,
			Action: AuditActionSettingChanged,
			Target: "cloud_runner:" + id,
			Details: map[string]any{
				"setting_key": "cloud_runner",
				"runner_id":   id,
				"old":         oldSnap,
				"new":         nil,
			},
		})
	})
	if err != nil {
		return err
	}

	if deletedSecretRef != "" && s.deps.Secrets != nil {
		if derr := s.deps.Secrets.Delete(ctx, deletedSecretRef); derr != nil {
			s.logger.Warn("cloudrunner: failed to remove deleted runner secret", "runner_id", id, "err", derr)
		}
	}
	s.clearBackoff(id)
	s.clearCapAlerted(id)
	s.reconcileQueueAsync(ctx)
	return nil
}

// StartTestCloudRunner validates the request and starts an asynchronous smoke test job
// (for the async AdminService.TestCloudRunner Connect RPC). Use WaitTest to await completion.
func (s *Service) StartTestCloudRunner(ctx context.Context, in TestRunnerInput) (string, error) {
	if err := s.requireAdmin(ctx, in.Actor, true); err != nil {
		return "", err
	}
	runner, err := s.GetRunner(ctx, in.ID)
	if err != nil {
		return "", err
	}

	testID := strings.TrimSpace(in.TestID)
	if testID == "" {
		testID = TestIDPrefix + ulid.Make().String()
	}

	state, err := s.acquireTestSlot(runner.ID, testID)
	if err != nil {
		return "", err
	}

	startedAt := s.now().UTC().UnixMilli()
	runningRes := TestResult{
		TestID:    testID,
		State:     "running",
		StartedAt: startedAt,
	}
	s.emitTestEvent(ctx, EventTestProgress, testID, runner.ID, runningRes, in.Actor.IdempotencyKey)

	s.testWG.Add(1)
	go func() {
		defer s.testWG.Done()
		runCtx, cancel := context.WithTimeout(s.baseCtx, s.cfg.RunTimeout)
		defer cancel()

		res, runErr := s.runSmokeTestLockedSlot(runCtx, runner, in.Actor, testID, startedAt)
		state.res = res
		state.err = runErr
		s.releaseTestSlot(runner.ID, state)
	}()

	return testID, nil
}

// WaitTest blocks until the asynchronous test identified by testID finishes or ctx expires.
func (s *Service) WaitTest(ctx context.Context, testID string) (TestJobResult, error) {
	s.mu.Lock()
	st, ok := s.testsByID[testID]
	s.mu.Unlock()
	if !ok {
		return TestJobResult{}, newError(ErrNotFound, fmt.Sprintf("cloud runner test %q not found", testID), nil)
	}
	select {
	case <-st.done:
		return st.res, st.err
	case <-ctx.Done():
		return TestJobResult{}, ctx.Err()
	}
}

// TestCloudRunner executes the smoke test job synchronously (checkout + echo smoke workflow),
// measures queue-to-start latency in seconds, persists `last_test_at` and `last_test_result`,
// writes `cloud_runner.tested` audit row, raises `cloud_runner_failed` on failure, and returns
// `{StartedAfterSeconds, Result, Passed, ...}`.
func (s *Service) TestCloudRunner(ctx context.Context, in TestRunnerInput) (TestJobResult, error) {
	if err := s.requireAdmin(ctx, in.Actor, true); err != nil {
		return TestJobResult{}, err
	}
	runner, err := s.GetRunner(ctx, in.ID)
	if err != nil {
		return TestJobResult{}, err
	}
	testID := strings.TrimSpace(in.TestID)
	if testID == "" {
		testID = TestIDPrefix + ulid.Make().String()
	}
	state, err := s.acquireTestSlot(runner.ID, testID)
	if err != nil {
		return TestJobResult{}, err
	}
	startedAt := s.now().UTC().UnixMilli()
	res, runErr := s.runSmokeTestLockedSlot(ctx, runner, in.Actor, testID, startedAt)
	state.res = res
	state.err = runErr
	s.releaseTestSlot(runner.ID, state)
	return res, runErr
}

func (s *Service) runSmokeTestLockedSlot(
	ctx context.Context,
	runner Runner,
	actor ActorContext,
	testID string,
	startedAt int64,
) (TestJobResult, error) {
	var checks []TestCheck
	var (
		startedAfterSec int64
		runSec          int64
		exitCode        = 1
		logTail         string
		capabilities    = CapabilitiesFromLabels(runner.Labels)
		failReason      string
		rawToken        string
	)

	addCheck := func(c TestCheck) {
		checks = append(checks, c)
	}

	finalize := func(passed bool) (TestJobResult, error) {
		endedAt := s.now().UTC().UnixMilli()
		stateStr := "failed"
		resultLabel := "failed"
		if passed {
			stateStr = "passed"
			resultLabel = "passed"
		} else if failReason != "" {
			resultLabel = "failed: " + scrubSecret(failReason, rawToken)
		}
		summary := fmt.Sprintf("Started after %d s · %s", startedAfterSec, resultLabel)
		ec := exitCode
		tr := TestResult{
			TestID:              testID,
			State:               stateStr,
			Checks:              checks,
			StartedAt:           startedAt,
			EndedAt:             &endedAt,
			Summary:             summary,
			StartedAfterSeconds: startedAfterSec,
			RunSeconds:          runSec,
			ExitCode:            &ec,
			LogTail:             scrubSecret(logTail, rawToken),
			Capabilities:        capabilities,
		}
		rawJSON, merr := json.Marshal(tr)
		if merr != nil {
			return TestJobResult{}, fmt.Errorf("cloudrunner: encode test result: %w", merr)
		}

		var updatedRow runnerRow
		if err := s.store.Tx(ctx, func(w *store.Writer) error {
			if _, err := w.ExecContext(ctx, `
				UPDATE cloud_runner
				SET last_test_at = ?, last_test_result = ?, updated_at = ?
				WHERE id = ?`,
				endedAt, string(rawJSON), endedAt, runner.ID,
			); err != nil {
				return fmt.Errorf("cloudrunner: persist last_test for %s: %w", runner.ID, err)
			}
			row, found, err := queryRunnerByIDSQL(ctx, w, runner.ID)
			if err != nil {
				return err
			}
			if found {
				updatedRow = row
			}
			if err := s.recordAuditTx(ctx, w, AuditEvent{
				Actor:  actor.MemberID,
				Action: AuditActionTested,
				Target: runner.ID,
				Details: map[string]any{
					"test_id":               testID,
					"runner_id":             runner.ID,
					"runner_name":           runner.Name,
					"provider":              string(runner.Provider),
					"state":                 stateStr,
					"passed":                passed,
					"started_after_seconds": startedAfterSec,
					"run_seconds":           runSec,
					"exit_code":             exitCode,
					"client_kind":           string(actor.ClientKind),
					"device_id":             actor.DeviceID,
				},
			}); err != nil {
				return err
			}
			if err := s.appendHubEventTx(ctx, w, EventTestCompleted, &v1.TestPayload{
				TestId:    testID,
				Kind:      TestKindCloudRunner,
				SubjectId: runner.ID,
				Result:    TestResultToProto(tr),
			}, actor.IdempotencyKey); err != nil {
				return err
			}
			if found {
				hydrated, herr := s.hydrateRunnerFromSQL(ctx, w, updatedRow)
				if herr == nil {
					if err := s.appendHubEventTx(ctx, w, EventCloudRunnerChanged, &v1.CloudRunnerPayload{
						Runner: RunnerToProto(hydrated),
					}, ""); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			return TestJobResult{}, err
		}

		s.publishHubAsync(ctx, EventTestCompleted, &v1.TestPayload{
			TestId:    testID,
			Kind:      TestKindCloudRunner,
			SubjectId: runner.ID,
			Result:    TestResultToProto(tr),
		})
		if updatedRow.id != "" {
			if hydrated, herr := s.hydrateRunner(ctx, updatedRow); herr == nil {
				s.publishHubAsync(ctx, EventCloudRunnerChanged, &v1.CloudRunnerPayload{
					Runner: RunnerToProto(hydrated),
				})
			}
		}

		if !passed {
			s.raiseFailureAlert(ctx, runner, "test_failed", scrubSecret(failReason, rawToken), "")
		}

		return TestJobResult{
			TestID:              testID,
			RunnerID:            runner.ID,
			RunnerName:          runner.Name,
			Passed:              passed,
			StartedAfterSeconds: startedAfterSec,
			RunSeconds:          runSec,
			ExitCode:            exitCode,
			LogTail:             tr.LogTail,
			Capabilities:        capabilities,
			Result:              tr,
		}, nil
	}

	// Step 1: Verify provider driver exists.
	stepStart := s.now()
	drv, ok := s.driverFor(runner.Provider)
	if !ok {
		failReason = "No driver for this provider yet"
		addCheck(TestCheck{
			Key:        "driver",
			State:      "fail",
			ErrorText:  failReason,
			DurationMs: s.now().Sub(stepStart).Milliseconds(),
			Facts:      map[string]string{"i18n_key": "admin.cloud.noDriver", "provider": string(runner.Provider)},
		})
		return finalize(false)
	}
	addCheck(TestCheck{
		Key:        "driver",
		State:      "pass",
		DurationMs: s.now().Sub(stepStart).Milliseconds(),
		Facts:      map[string]string{"provider": string(runner.Provider)},
	})

	// Step 2: Load runner token from encrypted secrets store.
	stepStart = s.now()
	if runner.SecretRef != "" {
		if s.deps.Secrets == nil {
			failReason = "secrets store not configured"
			addCheck(TestCheck{Key: "token", State: "fail", ErrorText: failReason, DurationMs: s.now().Sub(stepStart).Milliseconds()})
			return finalize(false)
		}
		sec, err := s.deps.Secrets.Get(ctx, runner.SecretRef)
		if err != nil {
			failReason = scrubSecret(err.Error(), "")
			addCheck(TestCheck{Key: "token", State: "fail", ErrorText: failReason, DurationMs: s.now().Sub(stepStart).Milliseconds()})
			return finalize(false)
		}
		rawToken = sec.Value()
		defer sec.Zero()
		addCheck(TestCheck{Key: "token", State: "pass", DurationMs: s.now().Sub(stepStart).Milliseconds()})
	} else if runner.Provider == ProviderGitHubActions {
		failReason = "runner token is not set"
		addCheck(TestCheck{Key: "token", State: "fail", ErrorText: failReason, DurationMs: s.now().Sub(stepStart).Milliseconds()})
		return finalize(false)
	} else {
		addCheck(TestCheck{Key: "token", State: "skipped", DurationMs: s.now().Sub(stepStart).Milliseconds()})
	}

	drvCfg := DriverConfig{
		RunnerID:   runner.ID,
		RunnerName: runner.Name,
		Provider:   runner.Provider,
		Repository: runner.Repository,
		Labels:     append([]string(nil), runner.Labels...),
		Token:      rawToken,
		WorkflowID: s.cfg.WorkflowID,
	}

	// Step 3: Check repository access.
	stepStart = s.now()
	repoCheck, err := drv.CheckAccess(ctx, drvCfg)
	if err != nil {
		failReason = scrubSecret(err.Error(), rawToken)
		addCheck(TestCheck{Key: "repository", State: "fail", ErrorText: failReason, DurationMs: s.now().Sub(stepStart).Milliseconds()})
		return finalize(false)
	}
	addCheck(TestCheck{
		Key:        "repository",
		State:      "pass",
		DurationMs: s.now().Sub(stepStart).Milliseconds(),
		Facts: map[string]string{
			"repository":     repoCheck.Repository,
			"default_branch": repoCheck.DefaultBranch,
		},
	})

	// Step 4: Dispatch tiny checkout + echo smoke workflow.
	stepStart = s.now()
	wfRef := repoCheck.DefaultBranch
	if wfRef == "" {
		wfRef = s.cfg.WorkflowRef
	}
	runRef, err := drv.Dispatch(ctx, drvCfg, DispatchRequest{
		JobID:       testID,
		IsTest:      true,
		SourceRepo:  runner.Repository,
		Ref:         wfRef,
		Command:     "echo guildhall-cloud-smoke",
		Labels:      append([]string(nil), runner.Labels...),
		WorkflowRef: wfRef,
	})
	if err != nil {
		failReason = scrubSecret(err.Error(), rawToken)
		addCheck(TestCheck{Key: "dispatch", State: "fail", ErrorText: failReason, DurationMs: s.now().Sub(stepStart).Milliseconds()})
		return finalize(false)
	}
	addCheck(TestCheck{
		Key:        "dispatch",
		State:      "pass",
		DurationMs: s.now().Sub(stepStart).Milliseconds(),
		Facts:      map[string]string{"run_id": runRef.RunID},
	})

	// Step 5 & 6: Poll until run starts and finishes, capturing queue-to-start latency.
	pollStart := s.now()
	var (
		startedObserved bool
		observedStartAt time.Time
		finalStatus     RunStatus
	)
	for {
		st, perr := drv.Poll(ctx, drvCfg, runRef)
		if perr != nil {
			failReason = scrubSecret(perr.Error(), rawToken)
			addCheck(TestCheck{Key: "run_started", State: "fail", ErrorText: failReason, DurationMs: s.now().Sub(pollStart).Milliseconds()})
			return finalize(false)
		}
		if !startedObserved && (st.Status == "in_progress" || st.Status == "completed") {
			startedObserved = true
			observedStartAt = s.now()
			if st.QueueSeconds > 0 {
				startedAfterSec = st.QueueSeconds
			} else if d := int64(observedStartAt.Sub(pollStart).Seconds()); d >= 0 {
				startedAfterSec = d
			}
			s.deps.Metrics.ObserveQueueToStart(float64(startedAfterSec))
		}
		if st.IsTerminal() {
			finalStatus = st
			if st.RunSeconds > 0 {
				runSec = st.RunSeconds
			} else if startedObserved {
				if d := int64(s.now().Sub(observedStartAt).Seconds()); d >= 0 {
					runSec = d
				}
			}
			break
		}
		if !startedObserved && s.now().Sub(pollStart) >= s.cfg.StartTimeout {
			_ = drv.Cancel(ctx, drvCfg, runRef)
			failReason = fmt.Sprintf("test job did not start within %s", s.cfg.StartTimeout)
			addCheck(TestCheck{Key: "run_started", State: "fail", ErrorText: failReason, DurationMs: s.now().Sub(pollStart).Milliseconds()})
			return finalize(false)
		}
		select {
		case <-ctx.Done():
			_ = drv.Cancel(context.Background(), drvCfg, runRef)
			failReason = ctx.Err().Error()
			addCheck(TestCheck{Key: "run_finished", State: "fail", ErrorText: failReason, DurationMs: s.now().Sub(pollStart).Milliseconds()})
			return finalize(false)
		case <-time.After(s.cfg.PollInterval):
		}
	}

	addCheck(TestCheck{
		Key:        "run_started",
		State:      "pass",
		DurationMs: startedAfterSec * 1000,
		Facts: map[string]string{
			"started_after_seconds":  strconv.FormatInt(startedAfterSec, 10),
			"queue_to_start_seconds": strconv.FormatInt(startedAfterSec, 10),
		},
	})

	runPassed := finalStatus.Conclusion == "success"
	if runPassed {
		exitCode = 0
		addCheck(TestCheck{
			Key:        "run_finished",
			State:      "pass",
			DurationMs: runSec * 1000,
			Facts: map[string]string{
				"conclusion":  finalStatus.Conclusion,
				"run_seconds": strconv.FormatInt(runSec, 10),
				"exit_code":   "0",
			},
		})
	} else {
		exitCode = 1
		failReason = fmt.Sprintf("smoke workflow ended with conclusion %q", finalStatus.Conclusion)
		addCheck(TestCheck{
			Key:        "run_finished",
			State:      "fail",
			ErrorText:  failReason,
			DurationMs: runSec * 1000,
			Facts: map[string]string{
				"conclusion":  finalStatus.Conclusion,
				"run_seconds": strconv.FormatInt(runSec, 10),
				"exit_code":   "1",
			},
		})
	}

	// Step 7: Fetch and scrub smoke job logs.
	stepStart = s.now()
	logBytes, lerr := drv.Logs(ctx, drvCfg, runRef)
	if lerr != nil {
		addCheck(TestCheck{
			Key:        "logs",
			State:      "warn",
			ErrorText:  scrubSecret(lerr.Error(), rawToken),
			DurationMs: s.now().Sub(stepStart).Milliseconds(),
		})
	} else {
		scrubbed := scrubSecretBytes(logBytes, rawToken)
		if len(scrubbed) > DefaultLogTailMaxByte {
			scrubbed = scrubbed[len(scrubbed)-DefaultLogTailMaxByte:]
		}
		logTail = string(scrubbed)
		addCheck(TestCheck{
			Key:        "logs",
			State:      "pass",
			DurationMs: s.now().Sub(stepStart).Milliseconds(),
			Facts: map[string]string{
				"bytes":    strconv.Itoa(len(logBytes)),
				"log_tail": logTail,
			},
		})
	}

	// Step 8: Capability report.
	allLabels := append([]string(nil), runner.Labels...)
	allLabels = append(allLabels, repoCheck.RunnerLabels...)
	capabilities = CapabilitiesFromLabels(allLabels)
	addCheck(TestCheck{
		Key:   "capabilities",
		State: "pass",
		Facts: map[string]string{
			"capabilities": strings.Join(capabilities, ","),
		},
	})

	return finalize(runPassed)
}

// MonthlySpend calculates current UTC calendar month minutes and spend for runner from table `usage`.
// When cost_per_minute_note parses as a plain numeric rate, SpendMonthMicro = minutes * rate
// (or recorded cost_micro when positive); otherwise SpendMonthMicro = minutes (minutes-only mode).
func (s *Service) MonthlySpend(ctx context.Context, runnerID, costPerMinuteNote string) (MonthlySpend, error) {
	var out MonthlySpend
	err := s.store.Read(ctx, func(rd *store.Reader) error {
		var qerr error
		out, qerr = s.monthlySpendSQL(ctx, rd, runnerID, costPerMinuteNote)
		return qerr
	})
	return out, err
}

// RecordRunnerMinutes records billed cloud runner minutes in the usage ledger and checks
// whether an explicitly configured spend cap has been reached.
// If SpendCapMicro == nil (Unlimited), NEVER stops or alerts regardless of minutes recorded.
func (s *Service) RecordRunnerMinutes(ctx context.Context, runnerID, jobID, orgID string, minutes int64) (Runner, error) {
	if minutes < 0 {
		return Runner{}, fieldError("minutes", "must_be_non_negative", "minutes must be non-negative")
	}
	runner, err := s.GetRunner(ctx, runnerID)
	if err != nil {
		return Runner{}, err
	}
	if minutes > 0 {
		at := s.now().UTC()
		if s.deps.Ledger != nil {
			if err := s.deps.Ledger.RecordCloudRunnerUsage(ctx, UsageRecord{
				JobID:               jobID,
				RunnerID:            runner.ID,
				OrgID:               orgID,
				Minutes:             minutes,
				CostRatePerMinMicro: runner.CostRatePerMinMicro,
				At:                  at,
			}); err != nil {
				return Runner{}, fmt.Errorf("cloudrunner: record usage minutes: %w", err)
			}
		} else {
			if err := s.insertUsageRowFallback(ctx, runner, jobID, orgID, minutes, at); err != nil {
				return Runner{}, err
			}
		}
		s.deps.Metrics.AddMinutes(runner.Name, minutes)
	}

	updated, err := s.GetRunner(ctx, runner.ID)
	if err != nil {
		return Runner{}, err
	}
	if updated.Enabled && updated.CapReached {
		s.maybeRaiseSpendCapAlert(ctx, updated)
		s.reconcileQueueAsync(ctx)
	}
	return updated, nil
}

// CheckSpendCaps inspects all enabled runners and raises a deduplicated `cloud_runner_failed`
// warning alert for any runner whose explicit SpendCapMicro has been reached.
// Runners with SpendCapMicro == nil are NEVER stopped and NEVER raise alerts.
func (s *Service) CheckSpendCaps(ctx context.Context) error {
	runners, err := s.listAllRunners(ctx)
	if err != nil {
		return err
	}
	anyCapped := false
	for _, r := range runners {
		if r.Enabled && r.CapReached {
			anyCapped = true
			s.maybeRaiseSpendCapAlert(ctx, r)
		}
	}
	if anyCapped {
		s.reconcileQueueAsync(ctx)
	}
	return nil
}

func (s *Service) insertUsageRowFallback(ctx context.Context, runner Runner, jobID, orgID string, minutes int64, at time.Time) error {
	var costMicro int64
	if runner.CostRatePerMinMicro != nil && *runner.CostRatePerMinMicro > 0 {
		costMicro = minutes * (*runner.CostRatePerMinMicro)
	}
	id := "usg_" + ulid.Make().String()
	return s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO usage (id, run_id, org_id, model, tokens_in, tokens_out, cost_micro, at)
			VALUES (?, ?, ?, ?, ?, 0, ?, ?)`,
			id, nullStr(jobID), nullStr(orgID), UsageModelPrefix+runner.ID, minutes, costMicro, at.UTC().UnixMilli(),
		)
		if err != nil {
			return fmt.Errorf("cloudrunner: insert fallback usage row: %w", err)
		}
		return nil
	})
}

// ---------- Internal SQL, hydration, auth, audit & alert helpers ----------

type sqlQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

type runnerRow struct {
	id                string
	name              string
	provider          string
	repository        string
	labelsJSON        string
	secretRef         sql.NullString
	costPerMinuteNote sql.NullString
	spendCapMicro     sql.NullInt64
	enabled           int
	lastTestAt        sql.NullInt64
	lastTestResult    sql.NullString
	createdBy         string
	createdAt         int64
	version           int64
	updatedAt         sql.NullInt64
}

const selectRunnerColumns = `
	SELECT id, name, provider, repository, labels_json, secret_ref,
	       cost_per_minute_note, spend_cap_micro, enabled,
	       last_test_at, last_test_result, created_by, created_at, version, updated_at
	FROM cloud_runner`

func scanRunnerRow(scanner interface{ Scan(dest ...any) error }) (runnerRow, error) {
	var r runnerRow
	err := scanner.Scan(
		&r.id, &r.name, &r.provider, &r.repository, &r.labelsJSON, &r.secretRef,
		&r.costPerMinuteNote, &r.spendCapMicro, &r.enabled,
		&r.lastTestAt, &r.lastTestResult, &r.createdBy, &r.createdAt, &r.version, &r.updatedAt,
	)
	return r, err
}

func queryRunnerByIDSQL(ctx context.Context, q sqlQuerier, id string) (runnerRow, bool, error) {
	row, err := scanRunnerRow(q.QueryRowContext(ctx, selectRunnerColumns+` WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return runnerRow{}, false, nil
	}
	if err != nil {
		return runnerRow{}, false, fmt.Errorf("cloudrunner: query %s: %w", id, err)
	}
	return row, true, nil
}

func (s *Service) listAllRunners(ctx context.Context) ([]Runner, error) {
	var rows []runnerRow
	err := s.store.Read(ctx, func(rd *store.Reader) error {
		qRows, qerr := rd.QueryContext(ctx, selectRunnerColumns+` ORDER BY name ASC, id ASC`)
		if qerr != nil {
			return fmt.Errorf("cloudrunner: list runners: %w", qerr)
		}
		defer func() { _ = qRows.Close() }()
		for qRows.Next() {
			rr, serr := scanRunnerRow(qRows)
			if serr != nil {
				return fmt.Errorf("cloudrunner: scan runner: %w", serr)
			}
			rows = append(rows, rr)
		}
		return qRows.Err()
	})
	if err != nil {
		return nil, err
	}
	out := make([]Runner, 0, len(rows))
	for _, rr := range rows {
		hydrated, herr := s.hydrateRunner(ctx, rr)
		if herr != nil {
			return nil, herr
		}
		out = append(out, hydrated)
	}
	return out, nil
}

func (s *Service) hydrateRunner(ctx context.Context, rr runnerRow) (Runner, error) {
	var out Runner
	err := s.store.Read(ctx, func(rd *store.Reader) error {
		var herr error
		out, herr = s.hydrateRunnerFromSQL(ctx, rd, rr)
		return herr
	})
	return out, err
}

func (s *Service) hydrateRunnerFromSQL(ctx context.Context, q sqlQuerier, rr runnerRow) (Runner, error) {
	var labels []string
	if strings.TrimSpace(rr.labelsJSON) != "" {
		_ = json.Unmarshal([]byte(rr.labelsJSON), &labels)
	}
	labels = normalizeLabels(labels, false)

	var lastTest *TestResult
	if rr.lastTestResult.Valid && strings.TrimSpace(rr.lastTestResult.String) != "" {
		var tr TestResult
		if json.Unmarshal([]byte(rr.lastTestResult.String), &tr) == nil {
			lastTest = &tr
		}
	}

	caps := CapabilitiesFromLabels(labels)
	if lastTest != nil && len(lastTest.Capabilities) > 0 {
		seen := make(map[string]bool, len(caps))
		for _, c := range caps {
			seen[strings.ToLower(c)] = true
		}
		for _, c := range lastTest.Capabilities {
			if c != "" && !seen[strings.ToLower(c)] {
				seen[strings.ToLower(c)] = true
				caps = append(caps, c)
			}
		}
	}

	costNote := ""
	if rr.costPerMinuteNote.Valid {
		costNote = rr.costPerMinuteNote.String
	}
	spend, err := s.monthlySpendSQL(ctx, q, rr.id, costNote)
	if err != nil {
		return Runner{}, err
	}

	var capPtr *int64
	capReached := false
	if rr.spendCapMicro.Valid {
		v := rr.spendCapMicro.Int64
		capPtr = &v
		capReached = spend.SpendMonthMicro >= v
	}

	secretRef := ""
	secretSet := false
	if rr.secretRef.Valid && strings.TrimSpace(rr.secretRef.String) != "" {
		secretRef = rr.secretRef.String
		if s.deps.Secrets != nil {
			if exists, serr := s.deps.Secrets.Exists(secretRef); serr == nil {
				secretSet = exists
			}
		}
	}

	var lastTestAt *int64
	if rr.lastTestAt.Valid {
		v := rr.lastTestAt.Int64
		lastTestAt = &v
	}
	var updatedAt *int64
	if rr.updatedAt.Valid {
		v := rr.updatedAt.Int64
		updatedAt = &v
	}

	return Runner{
		ID:                  rr.id,
		Name:                rr.name,
		Provider:            Provider(rr.provider),
		Repository:          rr.repository,
		Labels:              labels,
		Capabilities:        caps,
		SecretRef:           secretRef,
		SecretSet:           secretSet,
		CostPerMinuteNote:   costNote,
		CostRatePerMinMicro: spend.CostRatePerMinMicro,
		SpendCapMicro:       capPtr,
		SpendMonthMicro:     spend.SpendMonthMicro,
		MonthMinutes:        spend.Minutes,
		CapReached:          capReached,
		Enabled:             rr.enabled != 0,
		LastTestAt:          lastTestAt,
		LastTestResult:      lastTest,
		CreatedBy:           rr.createdBy,
		CreatedAt:           rr.createdAt,
		Version:             rr.version,
		UpdatedAt:           updatedAt,
	}, nil
}

func (s *Service) monthlySpendSQL(ctx context.Context, q sqlQuerier, runnerID, costPerMinuteNote string) (MonthlySpend, error) {
	startMs, endMs, monthKey := monthWindowUTC(s.now())
	rate, hasRate := ParseCostPerMinuteMicro(costPerMinuteNote)

	var (
		minutes   int64
		costMicro int64
	)
	var err error
	if hasRate {
		err = q.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(COALESCE(tokens_in, 0)), 0),
			       COALESCE(SUM(CASE WHEN COALESCE(cost_micro, 0) > 0 THEN cost_micro ELSE COALESCE(tokens_in, 0) * ? END), 0)
			FROM usage
			WHERE model = ? AND at >= ? AND at < ?`,
			rate, UsageModelPrefix+runnerID, startMs, endMs,
		).Scan(&minutes, &costMicro)
	} else {
		err = q.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(COALESCE(tokens_in, 0)), 0),
			       COALESCE(SUM(COALESCE(cost_micro, 0)), 0)
			FROM usage
			WHERE model = ? AND at >= ? AND at < ?`,
			UsageModelPrefix+runnerID, startMs, endMs,
		).Scan(&minutes, &costMicro)
	}
	if err != nil {
		return MonthlySpend{}, fmt.Errorf("cloudrunner: query monthly usage for %s: %w", runnerID, err)
	}

	out := MonthlySpend{
		MonthKey: monthKey,
		Minutes:  minutes,
	}
	if hasRate {
		r := rate
		out.CostRatePerMinMicro = &r
		out.SpendMonthMicro = costMicro
	} else {
		// Minutes-only mode (Master Plan C12, C26, WP-191): spend and cap are expressed in minutes.
		out.SpendMonthMicro = minutes
	}
	return out, nil
}

func (s *Service) requireAdmin(ctx context.Context, actor ActorContext, isMutation bool) error {
	memberID := strings.TrimSpace(actor.MemberID)
	if memberID == "" {
		return newError(ErrUnauthenticated, "authentication required", nil)
	}
	if isMutation && api.IsMobileOrH5Client(actor.ClientKind) {
		return newError(ErrDesktopRequired, "Continue on desktop", nil)
	}
	if s.deps.Roles == nil {
		return nil
	}
	ok, err := s.deps.Roles.IsAdmin(ctx, memberID)
	if err != nil {
		var ce *Error
		if errors.As(err, &ce) {
			return ce
		}
		return fmt.Errorf("cloudrunner: check admin role for %s: %w", memberID, err)
	}
	if !ok {
		return newError(ErrRoleDenied, "admin or super_admin role is required for cloud runners", nil)
	}
	return nil
}

func (s *Service) recordAuditTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	if s.deps.Audit == nil {
		return nil
	}
	return s.deps.Audit.RecordTx(ctx, w, ev)
}

func (s *Service) appendHubEventTx(ctx context.Context, w *store.Writer, eventType string, payload any, idemKey string) error {
	var raw []byte
	var err error
	switch p := payload.(type) {
	case *v1.CloudRunnerPayload:
		raw, err = stream.EncodePayload(eventType, p, idemKey)
	case *v1.TestPayload:
		raw, err = stream.EncodePayload(eventType, p, idemKey)
	default:
		return nil
	}
	if err != nil {
		return fmt.Errorf("cloudrunner: encode %s event: %w", eventType, err)
	}
	if _, err := w.AppendEvent(ctx, TopicHub, eventType, raw); err != nil {
		return fmt.Errorf("cloudrunner: append %s event: %w", eventType, err)
	}
	return nil
}

func (s *Service) emitTestEvent(ctx context.Context, eventType, testID, runnerID string, tr TestResult, idemKey string) {
	payload := &v1.TestPayload{
		TestId:    testID,
		Kind:      TestKindCloudRunner,
		SubjectId: runnerID,
		Result:    TestResultToProto(tr),
	}
	_ = s.store.Tx(ctx, func(w *store.Writer) error {
		return s.appendHubEventTx(ctx, w, eventType, payload, idemKey)
	})
	s.publishHubAsync(ctx, eventType, payload)
}

func (s *Service) publishHubAsync(ctx context.Context, eventType string, payload any) {
	if s.deps.Publisher == nil {
		return
	}
	if err := s.deps.Publisher.Publish(ctx, TopicHub, eventType, payload); err != nil {
		s.logger.Warn("cloudrunner: publish hub event failed", "event", eventType, "err", err)
	}
}

func (s *Service) reconcileQueueAsync(ctx context.Context) {
	if s.deps.Reconcile == nil {
		return
	}
	if err := s.deps.Reconcile.Reconcile(ctx); err != nil {
		s.logger.Warn("cloudrunner: reconcile build queue failed", "err", err)
	}
}

func (s *Service) maybeRaiseSpendCapAlert(ctx context.Context, r Runner) {
	if r.SpendCapMicro == nil || !r.CapReached {
		return
	}
	_, _, monthKey := monthWindowUTC(s.now())

	s.mu.Lock()
	if s.capAlerted[r.ID] == monthKey {
		s.mu.Unlock()
		return
	}
	s.capAlerted[r.ID] = monthKey
	s.mu.Unlock()

	if s.deps.Alerts == nil {
		return
	}
	dedupeKey := fmt.Sprintf("%s:spend_cap:%s:%s", AlertKindCloudRunnerFailed, r.ID, monthKey)
	err := s.deps.Alerts.Raise(ctx, Alert{
		Kind:       AlertKindCloudRunnerFailed,
		Severity:   "warning",
		Source:     "cloudrunner",
		SubjectRef: "cloud_runner:" + r.ID,
		DedupeKey:  dedupeKey,
		Params: map[string]string{
			"runner_id":         r.ID,
			"runner_name":       r.Name,
			"reason":            "spend_cap_reached",
			"month":             monthKey,
			"month_minutes":     strconv.FormatInt(r.MonthMinutes, 10),
			"spend_month_micro": strconv.FormatInt(r.SpendMonthMicro, 10),
			"spend_cap_micro":   strconv.FormatInt(*r.SpendCapMicro, 10),
		},
		Detail: map[string]any{
			"runner_id":         r.ID,
			"runner_name":       r.Name,
			"reason":            "spend_cap_reached",
			"month":             monthKey,
			"month_minutes":     r.MonthMinutes,
			"spend_month_micro": r.SpendMonthMicro,
			"spend_cap_micro":   *r.SpendCapMicro,
		},
	})
	if err != nil {
		s.logger.Warn("cloudrunner: raise spend cap alert failed", "runner_id", r.ID, "err", err)
		s.clearCapAlerted(r.ID)
	}
}

func (s *Service) raiseFailureAlert(ctx context.Context, r Runner, reason, errText, jobID string) {
	if s.deps.Alerts == nil {
		return
	}
	dedupeKey := fmt.Sprintf("%s:%s:%s", AlertKindCloudRunnerFailed, r.ID, reason)
	params := map[string]string{
		"runner_id":   r.ID,
		"runner_name": r.Name,
		"reason":      reason,
	}
	detail := map[string]any{
		"runner_id":   r.ID,
		"runner_name": r.Name,
		"reason":      reason,
	}
	if errText != "" {
		params["error"] = errText
		detail["error"] = errText
	}
	if jobID != "" {
		params["job_id"] = jobID
		detail["job_id"] = jobID
	}
	if err := s.deps.Alerts.Raise(ctx, Alert{
		Kind:       AlertKindCloudRunnerFailed,
		Severity:   "warning",
		Source:     "cloudrunner",
		SubjectRef: "cloud_runner:" + r.ID,
		DedupeKey:  dedupeKey,
		Params:     params,
		Detail:     detail,
	}); err != nil {
		s.logger.Warn("cloudrunner: raise failure alert failed", "runner_id", r.ID, "reason", reason, "err", err)
	}
}

func (s *Service) acquireTestSlot(runnerID, testID string) (*activeTestState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, busy := s.activeTests[runnerID]; busy {
		return nil, newError(ErrTestRunning, fmt.Sprintf("a test job is already running for cloud runner %q", runnerID), nil)
	}
	st := &activeTestState{
		testID: testID,
		done:   make(chan struct{}),
	}
	s.activeTests[runnerID] = st
	s.testsByID[testID] = st
	return st, nil
}

func (s *Service) releaseTestSlot(runnerID string, st *activeTestState) {
	s.mu.Lock()
	if cur, ok := s.activeTests[runnerID]; ok && cur == st {
		delete(s.activeTests, runnerID)
	}
	close(st.done)
	s.mu.Unlock()
}

func (s *Service) hasActiveTest(runnerID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.activeTests[runnerID]
	return ok
}

func (s *Service) setBackoff(runnerID string) {
	until := s.now().UTC().Add(s.cfg.BackoffPeriod).UnixMilli()
	s.mu.Lock()
	s.backoffUntil[runnerID] = until
	s.mu.Unlock()
}

func (s *Service) clearBackoff(runnerID string) {
	s.mu.Lock()
	delete(s.backoffUntil, runnerID)
	s.mu.Unlock()
}

func (s *Service) getBackoffUntil(runnerID string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.backoffUntil[runnerID]
}

func (s *Service) clearCapAlerted(runnerID string) {
	s.mu.Lock()
	delete(s.capAlerted, runnerID)
	s.mu.Unlock()
}

func (s *Service) registerActiveJob(runnerID, jobID string) {
	s.mu.Lock()
	if s.activeJobs[runnerID] == nil {
		s.activeJobs[runnerID] = make(map[string]struct{})
	}
	s.activeJobs[runnerID][jobID] = struct{}{}
	s.mu.Unlock()
}

func (s *Service) unregisterActiveJob(runnerID, jobID string) {
	s.mu.Lock()
	if set := s.activeJobs[runnerID]; set != nil {
		delete(set, jobID)
		if len(set) == 0 {
			delete(s.activeJobs, runnerID)
		}
	}
	s.mu.Unlock()
}

func (s *Service) hasActiveJobInMemory(runnerID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.activeJobs[runnerID]) > 0
}

func nonSecretAuditSnapshot(rr runnerRow, secretSet bool) map[string]any {
	var labels []string
	_ = json.Unmarshal([]byte(rr.labelsJSON), &labels)
	m := map[string]any{
		"id":                   rr.id,
		"name":                 rr.name,
		"provider":             rr.provider,
		"repository":           rr.repository,
		"labels":               labels,
		"secret_ref":           rr.secretRef.String,
		"secret_set":           secretSet,
		"cost_per_minute_note": rr.costPerMinuteNote.String,
		"enabled":              rr.enabled != 0,
		"version":              rr.version,
	}
	if rr.spendCapMicro.Valid {
		m["spend_cap_micro"] = rr.spendCapMicro.Int64
	} else {
		m["spend_cap_micro"] = nil
	}
	return m
}

func nonSecretRunnerSnapshot(r Runner) map[string]any {
	m := map[string]any{
		"id":                   r.ID,
		"name":                 r.Name,
		"provider":             string(r.Provider),
		"repository":           r.Repository,
		"labels":               append([]string(nil), r.Labels...),
		"secret_ref":           r.SecretRef,
		"secret_set":           r.SecretSet,
		"cost_per_minute_note": r.CostPerMinuteNote,
		"enabled":              r.Enabled,
		"version":              r.Version,
	}
	if r.SpendCapMicro != nil {
		m["spend_cap_micro"] = *r.SpendCapMicro
	} else {
		m["spend_cap_micro"] = nil
	}
	return m
}

func nullStr(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func nullInt64Ptr(p *int64) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *p, Valid: true}
}
