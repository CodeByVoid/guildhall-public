package signer

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// LocalSessionStore persists non-secret session recovery files (`<stateDir>/sessions/<job>.json`,
// mode 0600) so `cleanup --all-interrupted` / `recover` can tear down RAM disks, temp keychains,
// and installed provisioning profiles even after a hard crash.
type LocalSessionStore struct {
	dir string
	mu  sync.Mutex
}

// NewLocalSessionStore initializes a LocalSessionStore under stateDir/sessions.
func NewLocalSessionStore(stateDir string) (*LocalSessionStore, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, wrapWireError(ErrInvalidArgument, "session stateDir is required", nil)
	}
	dir := filepath.Join(filepath.Clean(stateDir), "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("signer: create session state dir %s: %w", dir, err)
	}
	return &LocalSessionStore{dir: dir}, nil
}

func (s *LocalSessionStore) pathFor(jobID string) string {
	return filepath.Join(s.dir, jobID+".json")
}

// Save atomically writes a non-secret LocalSessionRecord with mode 0600.
func (s *LocalSessionStore) Save(rec LocalSessionRecord) error {
	if err := ValidateJobID(rec.JobID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("signer: encode local session %s: %w", rec.JobID, err)
	}
	raw = append(raw, '\n')
	dst := s.pathFor(rec.JobID)
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("signer: write local session temp %s: %w", rec.JobID, err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("signer: commit local session %s: %w", rec.JobID, err)
	}
	return nil
}

// Load reads a LocalSessionRecord for jobID, returning (nil, nil) if absent.
func (s *LocalSessionStore) Load(jobID string) (*LocalSessionRecord, error) {
	if err := ValidateJobID(jobID); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := os.ReadFile(s.pathFor(jobID))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("signer: read local session %s: %w", jobID, err)
	}
	var rec LocalSessionRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("signer: parse local session %s: %w", jobID, err)
	}
	return &rec, nil
}

// Delete removes the local session record for jobID via os.Remove.
func (s *LocalSessionStore) Delete(jobID string) error {
	if err := ValidateJobID(jobID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(s.pathFor(jobID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ListAll returns every saved LocalSessionRecord sorted by OpenedAt then JobID.
func (s *LocalSessionStore) ListAll() ([]LocalSessionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("signer: list session dir %s: %w", s.dir, err)
	}
	var out []LocalSessionRecord
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, rErr := os.ReadFile(filepath.Join(s.dir, e.Name()))
		if rErr != nil {
			continue
		}
		var rec LocalSessionRecord
		if jErr := json.Unmarshal(raw, &rec); jErr == nil && rec.JobID != "" {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].OpenedAt != out[j].OpenedAt {
			return out[i].OpenedAt < out[j].OpenedAt
		}
		return out[i].JobID < out[j].JobID
	})
	return out, nil
}

// EngineDeps holds injectable dependencies for the guild-signer Engine.
type EngineDeps struct {
	Hub             HubBackend
	Fetcher         RepoFetcher
	Identity        IdentityProvider
	Decryptor       Decryptor
	RAMDisk         RAMDiskManager
	Keychain        KeychainCleaner
	Sessions        *LocalSessionStore
	TicketPublicKey ed25519.PublicKey // optional local Ed25519 signature check before hub redeem
	RequireTicket   bool              // when true, Prepare refuses requests without a valid single-use ticket
	CleanupRetries  int               // default DefaultCleanupRetries (3)
	MinHashLen      int               // default DefaultMinHashLen (8)
	Alerts          AlertRaiser       // optional fallback alert hook when Hub is nil
	Logger          *slog.Logger
	Now             func() time.Time
}

// Engine orchestrates `guild-signer prepare`, `cleanup --job`, and `cleanup --all-interrupted` / `recover`.
// Decrypted secret bytes live ONLY in memory (wiped immediately) and inside the ephemeral
// 64 MiB RAM disk, NEVER on regular disk, in logs, in errors, or in audit details.
type Engine struct {
	hub            HubBackend
	fetcher        RepoFetcher
	identity       IdentityProvider
	decryptor      Decryptor
	ramDisk        RAMDiskManager
	keychain       KeychainCleaner
	sessions       *LocalSessionStore
	ticketPub      ed25519.PublicKey
	requireTicket  bool
	cleanupRetries int
	minHashLen     int
	alerts         AlertRaiser
	logger         *slog.Logger
	now            func() time.Time
}

// NewEngine constructs a signer Engine with safe defaults.
func NewEngine(deps EngineDeps) (*Engine, error) {
	if deps.RAMDisk == nil {
		deps.RAMDisk = NewDarwinRAMDiskManager()
	}
	if deps.Decryptor == nil {
		deps.Decryptor = NewSOPSAGECodec()
	}
	if deps.Keychain == nil {
		deps.Keychain = NewMacOSKeychainCleaner("")
	}
	if deps.Identity == nil {
		deps.Identity = NewMacOSAgeIdentityProvider()
	}
	retries := deps.CleanupRetries
	if retries <= 0 {
		retries = DefaultCleanupRetries
	}
	minHashLen := deps.MinHashLen
	if minHashLen <= 0 {
		minHashLen = DefaultMinHashLen
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &Engine{
		hub:            deps.Hub,
		fetcher:        deps.Fetcher,
		identity:       deps.Identity,
		decryptor:      deps.Decryptor,
		ramDisk:        deps.RAMDisk,
		keychain:       deps.Keychain,
		sessions:       deps.Sessions,
		ticketPub:      deps.TicketPublicKey,
		requireTicket:  deps.RequireTicket,
		cleanupRetries: retries,
		minHashLen:     minHashLen,
		alerts:         deps.Alerts,
		logger:         logger,
		now:            nowFn,
	}, nil
}

// Prepare executes the WP-031 signing prepare sequence:
//  1. Verify & redeem single-use signing ticket (when supplied or required) and fetch job spec + pin from guildd.
//  2. Fetch the exact pinned commit using a narrowed `guildhall-devinfo` `contents: read` token (R10).
//  3. Derive and enforce the exact file allowlist from `registry/apps/<app>.yaml` + kind + platform.
//  4. Open `signing_session` (`open`), create a 64 MiB mode-0700 RAM disk (`guildsign-<job>`), persist local recovery metadata.
//  5. Read hub age identity, decrypt ONLY allowlisted files in memory, write to RAM disk (mode 0600), wipe memory immediately.
//  6. Compute one-way (sha256, byte_length, rk64) fingerprints and transmit over the private mode-0600 redactor socket.
//  7. Mark `signing_session` as `ready` and record `signing.decrypt` audit + `signing_events` with file paths ONLY.
func (e *Engine) Prepare(ctx context.Context, req PrepareRequest) (*PrepareResult, error) {
	if err := ValidateJobID(req.JobID); err != nil {
		return nil, err
	}
	if e.hub == nil {
		return nil, wrapWireError(ErrInvalidArgument, "hub backend is required for prepare", nil)
	}
	if e.fetcher == nil {
		return nil, wrapWireError(ErrInvalidArgument, "devinfo repo fetcher is required for prepare", nil)
	}

	// Step 1a: Validate and redeem single-use signing ticket if supplied or mandatory.
	var ticketClaims *TicketClaims
	if e.requireTicket || strings.TrimSpace(req.Ticket) != "" {
		if strings.TrimSpace(req.Ticket) == "" {
			return nil, wrapWireError(ErrSigningTicketInvalid, "signing ticket is required", nil)
		}
		if len(e.ticketPub) == ed25519.PublicKeySize {
			if _, _, err := VerifyTicketToken(req.Ticket, e.ticketPub, e.now()); err != nil {
				return nil, err
			}
		}
		claims, err := e.hub.RedeemTicket(ctx, req.Ticket, req.JobID)
		if err != nil {
			return nil, err
		}
		ticketClaims = &claims
	}

	// Step 1b: Query guildd InternalSignerService.GetSigningJob (verifies active signing job + placement + pin).
	spec, err := e.hub.GetSigningJobSpec(ctx, req.JobID)
	if err != nil {
		return nil, err
	}

	appKey := strings.TrimSpace(req.AppKey)
	if appKey == "" {
		appKey = spec.AppKey
	} else if spec.AppKey != "" && spec.AppKey != appKey {
		return nil, wrapWireError(ErrSigningNotAllowed, fmt.Sprintf("requested app %q does not match job app %q", appKey, spec.AppKey), nil)
	}
	if appKey == "" {
		return nil, wrapWireError(ErrDevinfoAppUnknown, "app key is required", nil)
	}

	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind == "" {
		kind = spec.Kind
	} else if spec.Kind != "" && spec.Kind != kind {
		return nil, wrapWireError(ErrSigningNotAllowed, fmt.Sprintf("requested kind %q does not match job kind %q", kind, spec.Kind), nil)
	}
	if !IsSigningJobKind(kind) {
		return nil, wrapWireError(ErrSigningNotAllowed, fmt.Sprintf("job kind %q is not a signing kind", kind), nil)
	}

	platform := strings.ToLower(strings.TrimSpace(req.Platform))
	if platform == "" {
		platform = spec.Platform
	}
	exportMethod := strings.TrimSpace(req.ExportMethod)
	if exportMethod == "" {
		exportMethod = spec.ExportMethod
	}
	devinfoCommit := strings.TrimSpace(spec.DevinfoCommit)
	if devinfoCommit == "" {
		pin, pinErr := e.hub.GetDevinfoPin(ctx, DefaultTeamID)
		if pinErr != nil {
			return nil, pinErr
		}
		devinfoCommit = pin.CommitSHA
	}
	if ticketClaims != nil && ticketClaims.DevinfoCommit != "" && !strings.EqualFold(ticketClaims.DevinfoCommit, devinfoCommit) {
		return nil, wrapWireError(ErrSigningTicketInvalid, "signing ticket devinfo commit does not match pinned commit", nil)
	}

	// Step 2: Request narrowed read-only devinfo token (R10) and fetch exact pinned commit.
	readTok, err := e.hub.MintDevinfoReadToken(ctx, "guildsign")
	if err != nil {
		return nil, err
	}
	defer readTok.Zero()

	snap, err := e.fetcher.FetchCommit(ctx, devinfoCommit, readTok)
	if err != nil {
		return nil, err
	}

	// Step 3: Load registry/apps/<appKey>.yaml & registry/team.yaml and derive exact allowlist.
	appReg, err := LoadAppRegistry(snap, appKey)
	if err != nil {
		return nil, err
	}
	teamReg, err := LoadTeamRegistry(snap)
	if err != nil {
		return nil, err
	}

	allowlist, err := DeriveAllowlist(AllowlistInput{
		App:             appReg,
		Team:            teamReg,
		Kind:            kind,
		Platform:        platform,
		ExportMethod:    exportMethod,
		WindowsProvider: spec.WindowsProvider,
		FileExists:      snap.Exists,
	})
	if err != nil {
		return nil, err
	}

	// Enforce hub-authorized and ticket-authorized allowlists if populated.
	if len(spec.Files) > 0 {
		if err := EnsureAllowlisted(allowlist, spec.Files); err != nil {
			// Narrow to the hub-authorized list after verifying it is a subset of registry allowlist.
			if err2 := EnsureAllowlisted(spec.Files, allowlist); err2 != nil {
				return nil, err2
			}
			allowlist = append([]string(nil), spec.Files...)
		}
	}
	if ticketClaims != nil && len(ticketClaims.Files) > 0 {
		if err := EnsureAllowlisted(allowlist, ticketClaims.Files); err != nil {
			if err2 := EnsureAllowlisted(ticketClaims.Files, allowlist); err2 != nil {
				return nil, err2
			}
			allowlist = append([]string(nil), ticketClaims.Files...)
		}
	}

	targetFiles := allowlist
	if len(req.RequestedFiles) > 0 {
		if err := EnsureAllowlisted(req.RequestedFiles, allowlist); err != nil {
			return nil, err
		}
		targetFiles = append([]string(nil), req.RequestedFiles...)
	}

	// Step 4: Open signing_session and provision the 64 MiB RAM disk.
	if _, err := e.hub.OpenSession(ctx, req.JobID, spec.NodeID); err != nil {
		return nil, err
	}

	sectors := req.RAMDiskSectors
	if sectors <= 0 {
		sectors = DefaultRAMDiskSectors
	}
	disk, err := e.ramDisk.Create(ctx, req.JobID, sectors)
	if err != nil {
		_ = e.hub.CloseSession(ctx, CloseSessionInput{
			JobID:       req.JobID,
			State:       SessionStateCleaned,
			InitiatorID: spec.InitiatorID,
			CommitSHA:   devinfoCommit,
			Purpose:     kind,
			ErrorDetail: "ramdisk create failed",
		})
		return nil, err
	}

	localRec := LocalSessionRecord{
		JobID:         req.JobID,
		AppKey:        appKey,
		Kind:          kind,
		Purpose:       kind,
		InitiatorID:   spec.InitiatorID,
		DevinfoCommit: devinfoCommit,
		RAMDevice:     disk.Device,
		VolumeName:    disk.VolumeName,
		MountPoint:    disk.MountPoint,
		Files:         append([]string(nil), targetFiles...),
		OpenedAt:      e.now().UTC().UnixMilli(),
	}
	if e.sessions != nil {
		if sErr := e.sessions.Save(localRec); sErr != nil {
			e.rollbackFailedPrepare(ctx, req.JobID, disk, spec.InitiatorID, devinfoCommit, kind)
			return nil, sErr
		}
	}

	// Step 5: Read hub age identity and decrypt ONLY allowlisted files into the RAM disk.
	var fingerprints []SecretFingerprint
	rkKey, err := NewRabinKarpKey()
	if err != nil {
		e.rollbackFailedPrepare(ctx, req.JobID, disk, spec.InitiatorID, devinfoCommit, kind)
		return nil, err
	}

	if len(targetFiles) > 0 {
		ageID, idErr := e.identity.LoadAgeIdentity(ctx)
		if idErr != nil {
			e.rollbackFailedPrepare(ctx, req.JobID, disk, spec.InitiatorID, devinfoCommit, kind)
			return nil, idErr
		}
		defer ageID.Zero()

		for _, relPath := range targetFiles {
			if err := ValidateDevinfoPath(relPath); err != nil {
				e.rollbackFailedPrepare(ctx, req.JobID, disk, spec.InitiatorID, devinfoCommit, kind)
				return nil, err
			}
			ct, rErr := snap.ReadFile(relPath)
			if rErr != nil {
				e.rollbackFailedPrepare(ctx, req.JobID, disk, spec.InitiatorID, devinfoCommit, kind)
				return nil, fmt.Errorf("signer: read encrypted file %s at %s: %w", relPath, devinfoCommit, rErr)
			}
			dec, dErr := e.decryptor.Decrypt(ctx, relPath, ct, ageID)
			if dErr != nil {
				e.rollbackFailedPrepare(ctx, req.JobID, disk, spec.InitiatorID, devinfoCommit, kind)
				return nil, fmt.Errorf("signer: decrypt %s failed", relPath)
			}

			// Compute one-way redactor fingerprints for every decrypted leaf value AND full plaintext.
			for _, v := range dec.Values {
				fingerprints = append(fingerprints, ComputeFingerprints(relPath, v, e.minHashLen, rkKey)...)
			}
			fingerprints = append(fingerprints, ComputeFingerprints(relPath, dec.Plaintext, e.minHashLen, rkKey)...)

			// Write decrypted bytes ONLY inside the RAM disk mountpoint with mode 0600 (dirs 0700).
			wErr := writeSecretIntoRAMDisk(disk.MountPoint, relPath, dec.Plaintext)
			dec.Zero()
			if wErr != nil {
				e.rollbackFailedPrepare(ctx, req.JobID, disk, spec.InitiatorID, devinfoCommit, kind)
				return nil, wErr
			}
		}
	}

	// Step 6: Deliver one-way fingerprints over the job's private mode-0600 redactor socket.
	redactorDelivered := false
	if strings.TrimSpace(req.RedactorSocketPath) != "" {
		if err := SendRedactorFingerprints(ctx, req.RedactorSocketPath, req.JobID, rkKey, fingerprints); err != nil {
			e.rollbackFailedPrepare(ctx, req.JobID, disk, spec.InitiatorID, devinfoCommit, kind)
			return nil, err
		}
		redactorDelivered = true
	}

	// Step 7: Mark signing_session ready and record signing.decrypt audit + signing_events (paths ONLY!).
	if err := e.hub.MarkSessionReady(ctx, req.JobID); err != nil {
		e.rollbackFailedPrepare(ctx, req.JobID, disk, spec.InitiatorID, devinfoCommit, kind)
		return nil, err
	}

	initiator := spec.InitiatorID
	if initiator == "" && ticketClaims != nil {
		initiator = ticketClaims.InitiatorID
	}
	if _, err := e.hub.RecordSigningEvent(ctx, RecordEventInput{
		JobID:       req.JobID,
		InitiatorID: initiator,
		CommitSHA:   devinfoCommit,
		Files:       targetFiles,
		Purpose:     kind,
		Result:      "ok",
		Action:      AuditActionDecrypt,
	}); err != nil {
		e.rollbackFailedPrepare(ctx, req.JobID, disk, initiator, devinfoCommit, kind)
		return nil, err
	}

	e.logger.Info("signing prepare completed",
		"job_id", req.JobID,
		"app_key", appKey,
		"kind", kind,
		"devinfo_commit", devinfoCommit,
		"file_count", len(targetFiles),
		"fingerprint_count", len(fingerprints),
		"redactor_delivered", redactorDelivered,
	)

	return &PrepareResult{
		JobID:             req.JobID,
		AppKey:            appKey,
		Kind:              kind,
		DevinfoCommit:     devinfoCommit,
		RAMDevice:         disk.Device,
		VolumeName:        disk.VolumeName,
		MountPoint:        disk.MountPoint,
		Files:             targetFiles,
		FingerprintCount:  len(fingerprints),
		RedactorDelivered: redactorDelivered,
		SessionState:      SessionStateReady,
	}, nil
}

func (e *Engine) rollbackFailedPrepare(ctx context.Context, jobID string, disk MountedRAMDisk, initiator, commitSHA, purpose string) {
	detachErr := e.detachWithRetry(ctx, disk)
	if detachErr == nil && e.sessions != nil {
		_ = e.sessions.Delete(jobID)
	}
	state := SessionStateCleaned
	errDetail := "prepare rolled back"
	if detachErr != nil {
		state = SessionStateCleanupIncomplete
		errDetail = "prepare rollback detach failed: " + detachErr.Error()
	}
	if e.hub != nil {
		_ = e.hub.CloseSession(ctx, CloseSessionInput{
			JobID:        jobID,
			State:        state,
			InitiatorID:  initiator,
			CommitSHA:    commitSHA,
			Purpose:      purpose,
			ItemsRemoved: []string{"ramdisk:" + disk.VolumeName},
			ErrorDetail:  errDetail,
		})
	}
}

func writeSecretIntoRAMDisk(mountPoint, relPath string, plaintext []byte) error {
	cleanRel := filepath.FromSlash(relPath)
	rootAbs, err := filepath.Abs(mountPoint)
	if err != nil {
		return fmt.Errorf("signer: resolve ramdisk root: %w", err)
	}
	targetAbs, err := filepath.Abs(filepath.Join(rootAbs, cleanRel))
	if err != nil {
		return fmt.Errorf("signer: resolve target secret path: %w", err)
	}
	relCheck, err := filepath.Rel(rootAbs, targetAbs)
	if err != nil || relCheck == "." || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(os.PathSeparator)) {
		return wrapWireError(ErrDevinfoPathNotAllowed, fmt.Sprintf("decrypted target %q escapes RAM disk", relPath), nil)
	}

	parentDir := filepath.Dir(targetAbs)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return fmt.Errorf("signer: create directory in RAM disk for %s: %w", relPath, err)
	}
	if err := os.Chmod(parentDir, 0o700); err != nil {
		return fmt.Errorf("signer: chmod 0700 directory in RAM disk: %w", err)
	}
	if err := os.WriteFile(targetAbs, plaintext, 0o600); err != nil {
		return fmt.Errorf("signer: write decrypted file %s into RAM disk: %w", relPath, err)
	}
	if err := os.Chmod(targetAbs, 0o600); err != nil {
		return fmt.Errorf("signer: chmod 0600 %s in RAM disk: %w", relPath, err)
	}
	return nil
}

// Cleanup tears down one signing job's RAM disk, temporary keychain, and installed
// provisioning profiles (Dev Plan §21.7.7). It is idempotent and executes every cleanup
// step even if an earlier step returns an error.
func (e *Engine) Cleanup(ctx context.Context, req CleanupRequest) (*CleanupResult, error) {
	if err := ValidateJobID(req.JobID); err != nil {
		return nil, err
	}
	return e.cleanupJob(ctx, req.JobID, req.RedactorSocketPath, false)
}

func (e *Engine) cleanupJob(ctx context.Context, jobID, redactorSocket string, recovered bool) (*CleanupResult, error) {
	res := &CleanupResult{
		JobID:        jobID,
		State:        SessionStateCleaned,
		ItemsRemoved: []string{},
	}

	var localRec *LocalSessionRecord
	if e.sessions != nil {
		loaded, err := e.sessions.Load(jobID)
		if err != nil {
			res.Errors = append(res.Errors, err.Error())
		} else {
			localRec = loaded
		}
	}

	// Discover mounted RAM disk matching jobID (from local record and/or live ListMounted).
	var disk MountedRAMDisk
	disk.JobID = jobID
	if localRec != nil {
		disk.Device = localRec.RAMDevice
		disk.VolumeName = localRec.VolumeName
		disk.MountPoint = localRec.MountPoint
	}
	if mounted, err := e.ramDisk.ListMounted(ctx); err == nil {
		for _, m := range mounted {
			if m.JobID == jobID {
				disk = m
				break
			}
		}
	} else {
		res.Errors = append(res.Errors, "list mounted ramdisks: "+err.Error())
	}

	var errs []error

	// 1. Delete temporary keychain and restore search list.
	if e.keychain != nil {
		var kcPath string
		var searchList []string
		if localRec != nil {
			kcPath = localRec.KeychainPath
			searchList = localRec.SearchListBefore
		}
		if err := e.keychain.DeleteTempKeychain(ctx, jobID, kcPath, searchList); err != nil {
			errs = append(errs, err)
			res.Errors = append(res.Errors, "keychain: "+err.Error())
		} else {
			res.KeychainDeleted = true
			if kcPath != "" {
				res.ItemsRemoved = append(res.ItemsRemoved, "keychain:"+filepath.Base(kcPath))
			} else {
				res.ItemsRemoved = append(res.ItemsRemoved, fmt.Sprintf("keychain:guild-job-%s.keychain-db", jobID))
			}
		}

		// 2. Remove job-installed provisioning profiles.
		if localRec != nil && len(localRec.ProfileUUIDs) > 0 {
			removed, pErr := e.keychain.RemoveProvisioningProfiles(ctx, localRec.ProfileUUIDs)
			res.ProfilesRemoved = removed
			for _, p := range removed {
				res.ItemsRemoved = append(res.ItemsRemoved, "profile:"+filepath.Base(p))
			}
			if pErr != nil {
				errs = append(errs, pErr)
				res.Errors = append(res.Errors, "profiles: "+pErr.Error())
			}
		}
	}

	// 3. Detach & destroy the RAM disk (with retries per Master Plan C17).
	if err := e.detachWithRetry(ctx, disk); err != nil {
		errs = append(errs, err)
		res.Errors = append(res.Errors, "ramdisk detach: "+err.Error())
	} else {
		res.RAMDiskDetached = true
		vol := disk.VolumeName
		if vol == "" {
			vol = DefaultRAMDiskPrefix + jobID
		}
		res.ItemsRemoved = append(res.ItemsRemoved, "ramdisk:"+vol)
	}

	// 4. Notify build log redactor to clear job fingerprints (best effort).
	if strings.TrimSpace(redactorSocket) != "" {
		_ = SendRedactorClear(ctx, redactorSocket, jobID)
	}

	// 5. Remove local session metadata only when teardown succeeded cleanly.
	if len(errs) == 0 && e.sessions != nil {
		if err := e.sessions.Delete(jobID); err != nil {
			errs = append(errs, err)
			res.Errors = append(res.Errors, "delete session file: "+err.Error())
		} else if localRec != nil {
			res.ItemsRemoved = append(res.ItemsRemoved, "session:"+jobID+".json")
		}
	}

	var errSummary string
	if len(errs) > 0 {
		res.State = SessionStateCleanupIncomplete
		errSummary = strings.Join(res.Errors, "; ")
	}

	var initiator, commitSHA, purpose string
	if localRec != nil {
		initiator = localRec.InitiatorID
		commitSHA = localRec.DevinfoCommit
		purpose = localRec.Purpose
	}

	// 6. Update signing_session state + write signing.cleanup audit + raise alert on failure.
	if e.hub != nil {
		if err := e.hub.CloseSession(ctx, CloseSessionInput{
			JobID:        jobID,
			State:        res.State,
			InitiatorID:  initiator,
			CommitSHA:    commitSHA,
			Purpose:      purpose,
			ItemsRemoved: res.ItemsRemoved,
			ErrorDetail:  errSummary,
			Recovered:    recovered,
		}); err != nil {
			errs = append(errs, err)
			res.Errors = append(res.Errors, "hub close session: "+err.Error())
			res.State = SessionStateCleanupIncomplete
		}
	} else if res.State == SessionStateCleanupIncomplete && e.alerts != nil {
		_ = e.alerts.RaiseAlert(ctx, AlertEvent{
			Kind:       AlertKindCleanupFailed,
			Severity:   "critical",
			Source:     "signer",
			SubjectRef: jobID,
			TitleKey:   "alert.signing.cleanupFailed",
			Params: map[string]any{
				"job_id": jobID,
				"error":  errSummary,
			},
			DedupeKey: "signing_cleanup_failed:" + jobID,
		})
	}

	if res.State == SessionStateCleanupIncomplete {
		return res, wrapWireError(ErrSignerCleanupFailed, fmt.Sprintf("cleanup incomplete for job %s: %s", jobID, errSummary), errors.Join(errs...))
	}
	return res, nil
}

func (e *Engine) detachWithRetry(ctx context.Context, disk MountedRAMDisk) error {
	var lastErr error
	for attempt := 0; attempt < e.cleanupRetries; attempt++ {
		if err := e.ramDisk.Detach(ctx, disk); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return lastErr
}

// CleanupAllInterrupted implements `guild-signer cleanup --all-interrupted` and `recover`
// (Dev Plan §21.7.7, WP-031): tears down every open/ready/cleanup_incomplete `signing_session`,
// every leftover local session file, every orphaned `guildsign-*` RAM disk mount, and every
// stale `guild-job-*.keychain-db`.
func (e *Engine) CleanupAllInterrupted(ctx context.Context) (*RecoveryResult, error) {
	res := &RecoveryResult{
		CleanedJobs:        []CleanupResult{},
		RecoveredTimestamp: e.now().UTC().UnixMilli(),
	}

	jobSet := make(map[string]struct{})
	var hubSessions []SigningSession
	if e.hub != nil {
		var err error
		hubSessions, err = e.hub.ListInterruptedSessions(ctx)
		if err != nil {
			res.Errors = append(res.Errors, "list hub interrupted sessions: "+err.Error())
		}
		for _, s := range hubSessions {
			jobSet[s.JobID] = struct{}{}
		}
	}

	if e.sessions != nil {
		localRecs, err := e.sessions.ListAll()
		if err != nil {
			res.Errors = append(res.Errors, "list local sessions: "+err.Error())
		}
		for _, r := range localRecs {
			jobSet[r.JobID] = struct{}{}
		}
	}

	mounted, err := e.ramDisk.ListMounted(ctx)
	if err != nil {
		res.Errors = append(res.Errors, "list mounted ramdisks: "+err.Error())
	}
	orphanMounts := make(map[string]MountedRAMDisk)
	for _, m := range mounted {
		if m.JobID != "" {
			if _, known := jobSet[m.JobID]; !known {
				orphanMounts[m.JobID] = m
			}
			jobSet[m.JobID] = struct{}{}
		}
	}

	jobIDs := make([]string, 0, len(jobSet))
	for id := range jobSet {
		jobIDs = append(jobIDs, id)
	}
	sort.Strings(jobIDs)

	for _, id := range jobIDs {
		cr, cerr := e.cleanupJob(ctx, id, "", true)
		if cr != nil {
			res.CleanedJobs = append(res.CleanedJobs, *cr)
			if _, isOrphan := orphanMounts[id]; isOrphan && cr.RAMDiskDetached {
				res.OrphanMounts = append(res.OrphanMounts, orphanMounts[id].VolumeName)
			}
		}
		if cerr != nil {
			res.IncompleteCount++
			res.Errors = append(res.Errors, cerr.Error())
		}
	}

	// Detach any remaining mounts that had no parseable job ID.
	if remMounts, lerr := e.ramDisk.ListMounted(ctx); lerr == nil {
		for _, m := range remMounts {
			if _, alreadyTried := jobSet[m.JobID]; alreadyTried {
				continue
			}
			if derr := e.detachWithRetry(ctx, m); derr != nil {
				res.IncompleteCount++
				res.Errors = append(res.Errors, fmt.Sprintf("orphan ramdisk %s: %v", m.VolumeName, derr))
			} else {
				res.OrphanMounts = append(res.OrphanMounts, m.VolumeName)
			}
		}
	}

	// Clean any stale guild-job-*.keychain-db files not associated with a known session.
	if e.keychain != nil {
		stale, kerr := e.keychain.ListStaleKeychains(ctx)
		if kerr != nil {
			res.Errors = append(res.Errors, "list stale keychains: "+kerr.Error())
		}
		for _, kc := range stale {
			if derr := e.keychain.DeleteTempKeychain(ctx, "", kc, nil); derr != nil {
				res.IncompleteCount++
				res.Errors = append(res.Errors, fmt.Sprintf("stale keychain %s: %v", kc, derr))
			} else {
				res.StaleKeychains = append(res.StaleKeychains, kc)
			}
		}
	}

	res.AllClean = res.IncompleteCount == 0 && len(res.Errors) == 0
	if !res.AllClean {
		return res, wrapWireError(ErrSignerCleanupFailed, fmt.Sprintf("recovery finished with %d incomplete cleanups", res.IncompleteCount), nil)
	}
	return res, nil
}
