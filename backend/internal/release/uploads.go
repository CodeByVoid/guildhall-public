package release

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// ---------- Non-Secret Store Upload Outbox Payloads ----------

// AppleUploadPayload is the strictly non-secret JSON payload stored in SQLite `side_effect` for
// `store.upload.testflight` and `store.upload.appstore` intents (Master Plan 11.3, Part 22.8).
type AppleUploadPayload struct {
	JobID          string `json:"job_id"`
	AppKey         string `json:"app_key"`
	BundleID       string `json:"bundle_id"`
	Platform       string `json:"platform"` // "ios" | "macos" | "tvos"
	Channel        string `json:"channel"`  // "testflight" | "app-store"
	Version        string `json:"version"`
	BuildNumber    int64  `json:"build_number"`
	ArtifactPath   string `json:"artifact_path"`
	ArtifactSHA256 string `json:"artifact_sha256,omitempty"`
	DevinfoCommit  string `json:"devinfo_commit,omitempty"`
	ASCKeyPath     string `json:"asc_key_path,omitempty"` // devinfo path ONLY, never key bytes!
}

// NotarizePayload is the strictly non-secret JSON payload for `notarize.macos` / `store.upload.notarize`.
type NotarizePayload struct {
	JobID          string `json:"job_id"`
	AppKey         string `json:"app_key"`
	BundleID       string `json:"bundle_id"`
	Version        string `json:"version"`
	BuildNumber    int64  `json:"build_number"`
	ArtifactPath   string `json:"artifact_path"`
	ArtifactSHA256 string `json:"artifact_sha256,omitempty"`
	DevinfoCommit  string `json:"devinfo_commit,omitempty"`
	ASCKeyPath     string `json:"asc_key_path,omitempty"` // devinfo path ONLY, never key bytes!
	Staple         bool   `json:"staple"`
}

// PlayUploadPayload is the strictly non-secret JSON payload for `store.upload.play` (`fastlane supply`).
type PlayUploadPayload struct {
	JobID              string `json:"job_id"`
	AppKey             string `json:"app_key"`
	PackageName        string `json:"package_name"`
	Version            string `json:"version"`
	VersionCode        int64  `json:"version_code"`
	Track              string `json:"track"` // default "internal"
	AABPath            string `json:"aab_path"`
	AABSHA256          string `json:"aab_sha256,omitempty"`
	ReleaseStatus      string `json:"release_status,omitempty"` // default "draft"
	DevinfoCommit      string `json:"devinfo_commit,omitempty"`
	ServiceAccountPath string `json:"service_account_path,omitempty"` // devinfo path ONLY, never JSON key!
}

// MaintenanceOutboxPayload is the strictly non-secret payload for `apple.signing_maintenance`.
type MaintenanceOutboxPayload struct {
	JobID           string   `json:"job_id"`
	TwoPersonReqID  string   `json:"two_person_req_id"`
	MaintenanceKind string   `json:"maintenance_kind"`
	AppKey          string   `json:"app_key"`
	Platform        string   `json:"platform"`
	TeamID          string   `json:"team_id,omitempty"`
	MatchType       string   `json:"match_type,omitempty"`
	MatchBranch     string   `json:"match_branch,omitempty"`
	ASCKeyPath      string   `json:"asc_key_path,omitempty"`
	Recipient       string   `json:"recipient,omitempty"`
	Reason          string   `json:"reason,omitempty"`
	Approvers       []string `json:"approvers,omitempty"`
	SoloMode        bool     `json:"solo_mode,omitempty"`
}

// secretContentMarkers guards against accidentally embedding raw PEM/key/age material in outbox JSON.
var secretContentMarkers = []string{
	"-----BEGIN ",
	"AGE-SECRET-KEY-1",
	"\"private_key\":",
	"MATCH_PASSWORD=",
	"storePassword=",
	"keyPassword=",
}

// ValidateUploadPayloadNoSecrets verifies that serialized outbox payload bytes contain no raw secret markers.
func ValidateUploadPayloadNoSecrets(raw []byte) error {
	s := string(raw)
	for _, marker := range secretContentMarkers {
		if strings.Contains(s, marker) {
			return wrapWireError(ErrInvalidArgument, "upload payload must never contain decrypted secret material", nil)
		}
	}
	return nil
}

// ---------- PlanStoreUpload (WP-121 Steps 3–4 + V6 Q39/R23 Android Hub Download Page) ----------

// PlanUploadInput describes a store upload or hub download publication for a signed release job.
type PlanUploadInput struct {
	JobID              string
	ThreadID           string
	InitiatorID        string
	AppKey             string
	Platform           string // "apple" | "ios" | "macos" | "tvos" | "android" | "windows"
	Channel            string // "testflight" | "app-store" | "notarize" | "play-internal" | "apk" | "sideload"
	BundleID           string // Apple bundle ID
	PackageName        string // Android applicationId
	Version            string
	BuildNumber        int64
	Track              string // Google Play track (default "internal")
	ArtifactPath       string // IPA / DMG / PKG / AAB / APK / MSIX path
	ArtifactData       []byte // optional direct bytes (for hub download publishing)
	ArtifactFilename   string // filename on hub download page
	ArtifactSHA256     string
	APKPath            string // optional secondary APK path when also uploading AAB to Play
	APKData            []byte // optional secondary APK bytes
	APKFilename        string
	DevinfoCommit      string
	ASCKeyPath         string
	ServiceAccountPath string
	WindowsProvider    string
	Staple             bool
	ManualDispatch     bool // if true, caller drives outbox Execute explicitly (useful in crash tests)
	SkipSignOffCheck   bool // false in production; job must have left Held via release_manager sign-off
}

// PlanUploadResult describes the planned outbox intent and/or published hub download artifact.
type PlanUploadResult struct {
	SideEffect       *outbox.SideEffect
	DownloadArtifact *DownloadArtifact
	PlaySkipped      bool // true when Android default published APK to hub downloads with 0 Play API calls
}

// PlanStoreUpload plans a crash-safe store upload outbox intent (Apple TestFlight, App Store,
// macOS notarization, or Google Play `supply`) OR publishes the artifact to the hub download page
// per V6 Q39 / R23 (Android default `distribution.android.play_internal == false`).
func (s *Service) PlanStoreUpload(ctx context.Context, in PlanUploadInput) (*PlanUploadResult, error) {
	if s.outbox == nil {
		return nil, wrapWireError(ErrInvalidArgument, "outbox engine is required", nil)
	}
	if strings.TrimSpace(in.AppKey) == "" {
		return nil, wrapWireError(ErrInvalidArgument, "app_key is required", nil)
	}

	// Enforce that Held release/upload jobs NEVER execute store uploads before release_manager sign-off!
	if !in.SkipSignOffCheck && s.buildq != nil && strings.TrimSpace(in.JobID) != "" {
		job, err := s.buildq.GetJob(ctx, in.JobID)
		if err != nil {
			return nil, err
		}
		if job.State == buildq.StateHeld {
			return nil, wrapWireError(ErrSignOffRequired,
				fmt.Sprintf("job %s is still Held awaiting release_manager sign-off; upload refused", job.ID), nil)
		}
	}

	normPlat := normalizeReleasePlatform(in.Platform, in.Channel)
	channel := strings.ToLower(strings.TrimSpace(in.Channel))

	switch normPlat {
	case "android":
		return s.planAndroidDistribution(ctx, in, channel)

	case "windows":
		// Windows builds are published to the hub download page with V6 provider label & SmartScreen note.
		winProv := signer.NormalizeWindowsProvider(in.WindowsProvider)
		if winProv == "" {
			var err error
			winProv, err = s.currentWindowsProvider(ctx)
			if err != nil {
				return nil, err
			}
		}
		if winProv == signer.WindowsProviderExternal {
			return nil, wrapWireError(ErrProviderNotImplemented, signer.WindowsExternalNotImplMsg, nil)
		}
		filename := nonEmpty(in.ArtifactFilename, filepath.Base(in.ArtifactPath), fmt.Sprintf("%s-%s.msix", in.AppKey, in.Version))
		art, err := s.downloads.Publish(ctx, PublishDownloadInput{
			AppKey:          in.AppKey,
			Version:         nonEmpty(in.Version, fmt.Sprintf("b%d", in.BuildNumber)),
			BuildNumber:     in.BuildNumber,
			Platform:        "windows",
			Channel:         nonEmpty(channel, "sideload"),
			Filename:        filename,
			Data:            in.ArtifactData,
			SourcePath:      in.ArtifactPath,
			ExpectedSHA256:  in.ArtifactSHA256,
			JobID:           in.JobID,
			PublishedBy:     in.InitiatorID,
			WindowsProvider: winProv,
		})
		if err != nil {
			return nil, err
		}
		return &PlanUploadResult{DownloadArtifact: &art}, nil

	case "apple":
		return s.planAppleUpload(ctx, in, channel)

	default:
		return nil, wrapWireError(ErrInvalidArgument, fmt.Sprintf("unsupported upload platform %q (channel %q)", in.Platform, in.Channel), nil)
	}
}

func (s *Service) planAndroidDistribution(ctx context.Context, in PlanUploadInput, channel string) (*PlanUploadResult, error) {
	playOn, err := s.isPlayInternalEnabled(ctx)
	if err != nil {
		return nil, fmt.Errorf("release: read %s setting: %w", settings.KeyAndroidPlayInternal, err)
	}

	// V6 Q39 / R23: when distribution.android.play_internal is false (default):
	//   - Explicit Play targets fail early with `channel_disabled` (0 Play API calls).
	//   - Default APK distribution publishes the signed APK + SHA-256 to the hub download page (0 Play API calls!).
	if !playOn {
		if isPlayUploadChannel(channel) {
			return nil, wrapWireError(ErrChannelDisabled,
				"Google Play internal testing is off (distribution.android.play_internal=false); cannot plan Play upload", nil)
		}
		filename := nonEmpty(in.APKFilename, in.ArtifactFilename, filepath.Base(nonEmpty(in.APKPath, in.ArtifactPath)), fmt.Sprintf("%s-%s.apk", in.AppKey, in.Version))
		data := in.APKData
		if len(data) == 0 {
			data = in.ArtifactData
		}
		srcPath := nonEmpty(in.APKPath, in.ArtifactPath)
		art, perr := s.downloads.Publish(ctx, PublishDownloadInput{
			AppKey:         in.AppKey,
			Version:        nonEmpty(in.Version, fmt.Sprintf("b%d", in.BuildNumber)),
			BuildNumber:    in.BuildNumber,
			Platform:       "android",
			Channel:        "apk",
			Filename:       filename,
			Data:           data,
			SourcePath:     srcPath,
			ExpectedSHA256: in.ArtifactSHA256,
			JobID:          in.JobID,
			PublishedBy:    in.InitiatorID,
		})
		if perr != nil {
			return nil, perr
		}
		if s.audit != nil {
			_, _ = s.audit.Append(ctx, audit.Entry{
				Actor:  nonEmpty(in.InitiatorID, "system"),
				Action: AuditActionAPKPublished,
				Target: nonEmpty(in.JobID, art.ID),
				Details: map[string]any{
					"app_key":      art.AppKey,
					"version":      art.Version,
					"build_number": art.BuildNumber,
					"filename":     art.Filename,
					"sha256":       art.SHA256,
					"download_url": art.DownloadURL,
					"play_enabled": false,
				},
				At: s.now().UTC().UnixMilli(),
			})
		}
		return &PlanUploadResult{
			DownloadArtifact: &art,
			PlaySkipped:      true,
		}, nil
	}

	// Play internal testing is ON: enforce Google Play developer_account == confirmed!
	st, err := s.devAccounts.CheckDeveloperAccount(ctx, "google_play", "")
	if err != nil {
		return nil, fmt.Errorf("release: check google_play developer account: %w", err)
	}
	if !st.IsConfirmed() {
		return nil, wrapWireError(ErrDeveloperAccountUnconfirmed,
			fmt.Sprintf("Google Play developer account is %q; confirm it in Admin › Developer info and signing first", st.Status), nil)
	}

	// Optionally also publish APK to hub downloads if APK bytes/path were provided (Dev Plan §21.21).
	var publishedAPK *DownloadArtifact
	if len(in.APKData) > 0 || strings.TrimSpace(in.APKPath) != "" {
		apkName := nonEmpty(in.APKFilename, filepath.Base(in.APKPath), fmt.Sprintf("%s-%s.apk", in.AppKey, in.Version))
		art, aerr := s.downloads.Publish(ctx, PublishDownloadInput{
			AppKey:      in.AppKey,
			Version:     nonEmpty(in.Version, fmt.Sprintf("b%d", in.BuildNumber)),
			BuildNumber: in.BuildNumber,
			Platform:    "android",
			Channel:     "apk",
			Filename:    apkName,
			Data:        in.APKData,
			SourcePath:  in.APKPath,
			JobID:       in.JobID,
			PublishedBy: in.InitiatorID,
		})
		if aerr != nil {
			return nil, aerr
		}
		publishedAPK = &art
	}

	track := nonEmpty(in.Track, "internal")
	payloadObj := PlayUploadPayload{
		JobID:              in.JobID,
		AppKey:             in.AppKey,
		PackageName:        nonEmpty(in.PackageName, in.BundleID),
		Version:            in.Version,
		VersionCode:        in.BuildNumber,
		Track:              track,
		AABPath:            in.ArtifactPath,
		AABSHA256:          in.ArtifactSHA256,
		ReleaseStatus:      "draft",
		DevinfoCommit:      in.DevinfoCommit,
		ServiceAccountPath: in.ServiceAccountPath,
	}
	raw, err := json.Marshal(payloadObj)
	if err != nil {
		return nil, fmt.Errorf("release: marshal play upload payload: %w", err)
	}
	if err := ValidateUploadPayloadNoSecrets(raw); err != nil {
		return nil, err
	}

	var se outbox.SideEffect
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		se, perr = s.outbox.Plan(ctx, w, outbox.PlanRequest{
			OriginKind:     "build_job",
			OriginID:       in.JobID,
			ThreadID:       in.ThreadID,
			InitiatorID:    nonEmpty(in.InitiatorID, "system"),
			Kind:           outbox.KindStoreUploadPlay,
			Target:         fmt.Sprintf("play:%s:%s", payloadObj.PackageName, track),
			IdemKey:        fmt.Sprintf("store.upload.play:%s:%d:%s", payloadObj.PackageName, payloadObj.VersionCode, track),
			Payload:        raw,
			ManualDispatch: in.ManualDispatch,
		})
		return perr
	})
	if err != nil {
		return nil, err
	}
	return &PlanUploadResult{
		SideEffect:       &se,
		DownloadArtifact: publishedAPK,
	}, nil
}

func (s *Service) planAppleUpload(ctx context.Context, in PlanUploadInput, channel string) (*PlanUploadResult, error) {
	st, err := s.devAccounts.CheckDeveloperAccount(ctx, "apple", "")
	if err != nil {
		return nil, fmt.Errorf("release: check apple developer account: %w", err)
	}
	if !st.IsConfirmed() {
		return nil, wrapWireError(ErrDeveloperAccountUnconfirmed,
			fmt.Sprintf("Apple developer account is %q; confirm it in Admin › Developer info and signing first", st.Status), nil)
	}

	var (
		outboxKind outbox.Kind
		target     string
		idemKey    string
		raw        []byte
	)

	if channel == "notarize" || channel == "developer-id" || channel == "macos-notarize" {
		outboxKind = outbox.KindNotarizeMacOS
		payloadObj := NotarizePayload{
			JobID:          in.JobID,
			AppKey:         in.AppKey,
			BundleID:       in.BundleID,
			Version:        in.Version,
			BuildNumber:    in.BuildNumber,
			ArtifactPath:   in.ArtifactPath,
			ArtifactSHA256: in.ArtifactSHA256,
			DevinfoCommit:  in.DevinfoCommit,
			ASCKeyPath:     in.ASCKeyPath,
			Staple:         in.Staple,
		}
		raw, err = json.Marshal(payloadObj)
		if err != nil {
			return nil, fmt.Errorf("release: marshal notarize payload: %w", err)
		}
		target = fmt.Sprintf("notary:%s:%d", nonEmpty(in.BundleID, in.AppKey), in.BuildNumber)
		idemKey = fmt.Sprintf("notarize.macos:%s:%d", nonEmpty(in.BundleID, in.AppKey), in.BuildNumber)
	} else {
		outboxKind = outbox.KindStoreUploadTestFlight
		switch channel {
		case "app-store", "appstore":
			outboxKind = outbox.KindStoreUploadAppStore
		case "":
			channel = "testflight"
		}
		plat := strings.ToLower(strings.TrimSpace(in.Platform))
		if plat == "" || plat == "apple" {
			plat = "ios"
		}
		payloadObj := AppleUploadPayload{
			JobID:          in.JobID,
			AppKey:         in.AppKey,
			BundleID:       in.BundleID,
			Platform:       plat,
			Channel:        channel,
			Version:        in.Version,
			BuildNumber:    in.BuildNumber,
			ArtifactPath:   in.ArtifactPath,
			ArtifactSHA256: in.ArtifactSHA256,
			DevinfoCommit:  in.DevinfoCommit,
			ASCKeyPath:     in.ASCKeyPath,
		}
		raw, err = json.Marshal(payloadObj)
		if err != nil {
			return nil, fmt.Errorf("release: marshal apple upload payload: %w", err)
		}
		target = fmt.Sprintf("asc:%s:%s", nonEmpty(in.BundleID, in.AppKey), channel)
		idemKey = fmt.Sprintf("%s:%s:%d", outboxKind, nonEmpty(in.BundleID, in.AppKey), in.BuildNumber)
	}

	if err := ValidateUploadPayloadNoSecrets(raw); err != nil {
		return nil, err
	}

	var se outbox.SideEffect
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		se, perr = s.outbox.Plan(ctx, w, outbox.PlanRequest{
			OriginKind:     "build_job",
			OriginID:       in.JobID,
			ThreadID:       in.ThreadID,
			InitiatorID:    nonEmpty(in.InitiatorID, "system"),
			Kind:           outboxKind,
			Target:         target,
			IdemKey:        idemKey,
			Payload:        raw,
			ManualDispatch: in.ManualDispatch,
		})
		return perr
	})
	if err != nil {
		return nil, err
	}
	return &PlanUploadResult{SideEffect: &se}, nil
}

// ---------- Outbox Executors & Read-Only Checkers Registration ----------

// RegisterOutboxHandlers binds store upload, macOS notarization, and signing maintenance
// executors + read-only checkers onto reg (WP-121 step 3–4, WP-122 step 1).
func (s *Service) RegisterOutboxHandlers(reg *outbox.Registry) error {
	if reg == nil {
		return wrapWireError(ErrInvalidArgument, "outbox registry is required", nil)
	}
	// Register custom apple.signing_maintenance kind if not already present.
	if _, exists := reg.Lookup(KindAppleSigningMaintenance); !exists {
		if err := reg.Register(outbox.KindSpec{
			Kind:                  KindAppleSigningMaintenance,
			Description:           "Run two-person non-readonly fastlane match signing maintenance",
			SupportsRemoteIdemKey: true,
			DefaultTimeout:        outbox.DefaultUploadTimeout,
		}); err != nil {
			return err
		}
	}

	bindings := []struct {
		kind    outbox.Kind
		exec    outbox.Executor
		checker outbox.Checker
	}{
		{
			kind:    outbox.KindStoreUploadTestFlight,
			exec:    outbox.ExecutorFunc(s.executeAppleUpload),
			checker: outbox.CheckerFunc(s.checkAppleUpload),
		},
		{
			kind:    outbox.KindStoreUploadAppStore,
			exec:    outbox.ExecutorFunc(s.executeAppleUpload),
			checker: outbox.CheckerFunc(s.checkAppleUpload),
		},
		{
			kind:    outbox.KindNotarizeMacOS,
			exec:    outbox.ExecutorFunc(s.executeMacOSNotarize),
			checker: outbox.CheckerFunc(s.checkMacOSNotarize),
		},
		{
			kind:    outbox.KindStoreUploadNotarize,
			exec:    outbox.ExecutorFunc(s.executeMacOSNotarize),
			checker: outbox.CheckerFunc(s.checkMacOSNotarize),
		},
		{
			kind:    outbox.KindStoreUploadPlay,
			exec:    outbox.ExecutorFunc(s.executePlayUpload),
			checker: outbox.CheckerFunc(s.checkPlayUpload),
		},
		{
			kind: KindAppleSigningMaintenance,
			exec: outbox.ExecutorFunc(s.executeSigningMaintenanceOutbox),
		},
	}

	for _, b := range bindings {
		if err := reg.RegisterExecutor(b.kind, b.exec); err != nil {
			return fmt.Errorf("release: register executor %s: %w", b.kind, err)
		}
		if b.checker != nil {
			if err := reg.RegisterChecker(b.kind, b.checker); err != nil {
				return fmt.Errorf("release: register checker %s: %w", b.kind, err)
			}
		}
	}
	return nil
}

func (s *Service) executeAppleUpload(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
	if s.asc == nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: errors.New("release: ASC client is not configured")}
	}
	var p AppleUploadPayload
	if err := json.Unmarshal(req.Payload, &p); err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("release: decode apple upload payload: %w", err)}
	}
	var cred *EphemeralCredential
	if s.creds != nil {
		var err error
		cred, err = s.creds.LoadAppleASC(ctx, p.DevinfoCommit, p.ASCKeyPath)
		if err != nil {
			return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("release: load ASC credential: %v", scrubCredentialErr(err, nil))}
		}
		defer cred.Zero()
	}

	res, err := s.asc.UploadBuild(ctx, AppleUploadRequest{
		AppKey:         p.AppKey,
		BundleID:       p.BundleID,
		Platform:       p.Platform,
		Channel:        p.Channel,
		Version:        p.Version,
		BuildNumber:    p.BuildNumber,
		ArtifactPath:   p.ArtifactPath,
		ArtifactSHA256: p.ArtifactSHA256,
		IdempotencyKey: req.IdempotencyKey,
		Credential:     cred,
	})
	if err != nil {
		return outbox.ExecResult{}, scrubCredentialErr(err, cred)
	}
	summary := nonEmpty(res.Summary, fmt.Sprintf("asc %s build %d uploaded (delivery=%s)", p.Channel, p.BuildNumber, res.DeliveryID))
	return outbox.ExecResult{Summary: scrubCredentialText(summary, cred)}, nil
}

func (s *Service) checkAppleUpload(ctx context.Context, req outbox.ExecRequest) (outbox.CheckResult, error) {
	if s.asc == nil {
		return outbox.CheckResult{}, errors.New("release: ASC client is not configured")
	}
	var p AppleUploadPayload
	if err := json.Unmarshal(req.Payload, &p); err != nil {
		return outbox.CheckResult{}, fmt.Errorf("release: decode apple upload payload: %w", err)
	}
	var cred *EphemeralCredential
	if s.creds != nil {
		var err error
		cred, err = s.creds.LoadAppleASC(ctx, p.DevinfoCommit, p.ASCKeyPath)
		if err != nil {
			return outbox.CheckResult{}, scrubCredentialErr(err, nil)
		}
		defer cred.Zero()
	}
	res, err := s.asc.LookupBuild(ctx, AppleBuildLookupRequest{
		AppKey:      p.AppKey,
		BundleID:    p.BundleID,
		Platform:    p.Platform,
		Version:     p.Version,
		BuildNumber: p.BuildNumber,
		Credential:  cred,
	})
	if err != nil {
		return outbox.CheckResult{}, scrubCredentialErr(err, cred)
	}
	return outbox.CheckResult{
		SideEffectID: req.SideEffect.ID,
		Found:        res.Found,
		Summary:      scrubCredentialText(res.Summary, cred),
		CheckedAt:    s.now().UTC().UnixMilli(),
	}, nil
}

func (s *Service) executeMacOSNotarize(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
	if s.notary == nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: errors.New("release: macOS notarytool runner is not configured")}
	}
	var p NotarizePayload
	if err := json.Unmarshal(req.Payload, &p); err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("release: decode notarize payload: %w", err)}
	}
	var cred *EphemeralCredential
	if s.creds != nil {
		var err error
		cred, err = s.creds.LoadAppleASC(ctx, p.DevinfoCommit, p.ASCKeyPath)
		if err != nil {
			return outbox.ExecResult{}, &outbox.PermanentError{Err: scrubCredentialErr(err, nil)}
		}
		defer cred.Zero()
	}
	res, err := s.notary.SubmitAndStaple(ctx, NotaryRequest{
		AppKey:         p.AppKey,
		BundleID:       p.BundleID,
		Version:        p.Version,
		BuildNumber:    p.BuildNumber,
		ArtifactPath:   p.ArtifactPath,
		ArtifactSHA256: p.ArtifactSHA256,
		Staple:         p.Staple,
		IdempotencyKey: req.IdempotencyKey,
		Credential:     cred,
	})
	if err != nil {
		return outbox.ExecResult{}, scrubCredentialErr(err, cred)
	}
	summary := nonEmpty(res.Summary, fmt.Sprintf("notarytool submission %s status=%s stapled=%t", res.SubmissionID, res.Status, res.Stapled))
	return outbox.ExecResult{Summary: scrubCredentialText(summary, cred)}, nil
}

func (s *Service) checkMacOSNotarize(ctx context.Context, req outbox.ExecRequest) (outbox.CheckResult, error) {
	if s.notary == nil {
		return outbox.CheckResult{}, errors.New("release: macOS notarytool runner is not configured")
	}
	var p NotarizePayload
	if err := json.Unmarshal(req.Payload, &p); err != nil {
		return outbox.CheckResult{}, fmt.Errorf("release: decode notarize payload: %w", err)
	}
	var cred *EphemeralCredential
	if s.creds != nil {
		var err error
		cred, err = s.creds.LoadAppleASC(ctx, p.DevinfoCommit, p.ASCKeyPath)
		if err != nil {
			return outbox.CheckResult{}, scrubCredentialErr(err, nil)
		}
		defer cred.Zero()
	}
	res, err := s.notary.CheckSubmission(ctx, NotaryRequest{
		AppKey:         p.AppKey,
		BundleID:       p.BundleID,
		Version:        p.Version,
		BuildNumber:    p.BuildNumber,
		ArtifactPath:   p.ArtifactPath,
		ArtifactSHA256: p.ArtifactSHA256,
		Staple:         p.Staple,
		Credential:     cred,
	})
	if err != nil {
		return outbox.CheckResult{}, scrubCredentialErr(err, cred)
	}
	res.SideEffectID = req.SideEffect.ID
	res.Summary = scrubCredentialText(res.Summary, cred)
	return res, nil
}

func (s *Service) executePlayUpload(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
	// Defense-in-depth V6 Q39/R23 check: NEVER call Google Play when toggle is off or account unconfirmed!
	playOn, err := s.isPlayInternalEnabled(ctx)
	if err != nil {
		return outbox.ExecResult{}, err
	}
	if !playOn {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: ErrChannelDisabled}
	}
	st, err := s.devAccounts.CheckDeveloperAccount(ctx, "google_play", "")
	if err != nil {
		return outbox.ExecResult{}, err
	}
	if !st.IsConfirmed() {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: ErrDeveloperAccountUnconfirmed}
	}
	if s.play == nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: errors.New("release: Google Play supply client is not configured")}
	}

	var p PlayUploadPayload
	if err := json.Unmarshal(req.Payload, &p); err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("release: decode play upload payload: %w", err)}
	}
	var cred *EphemeralCredential
	if s.creds != nil {
		cred, err = s.creds.LoadPlayServiceAccount(ctx, p.DevinfoCommit, p.ServiceAccountPath)
		if err != nil {
			return outbox.ExecResult{}, &outbox.PermanentError{Err: scrubCredentialErr(err, nil)}
		}
		defer cred.Zero()
	}

	res, err := s.play.Upload(ctx, PlayUploadRequest{
		AppKey:         p.AppKey,
		PackageName:    p.PackageName,
		Version:        p.Version,
		VersionCode:    p.VersionCode,
		Track:          nonEmpty(p.Track, "internal"),
		AABPath:        p.AABPath,
		AABSHA256:      p.AABSHA256,
		ReleaseStatus:  nonEmpty(p.ReleaseStatus, "draft"),
		IdempotencyKey: req.IdempotencyKey,
		Credential:     cred,
	})
	if err != nil {
		return outbox.ExecResult{}, scrubCredentialErr(err, cred)
	}
	summary := nonEmpty(res.Summary, fmt.Sprintf("play supply %s track=%s versionCode=%d edit=%s", p.PackageName, res.Track, res.VersionCode, res.EditID))
	return outbox.ExecResult{Summary: scrubCredentialText(summary, cred)}, nil
}

func (s *Service) checkPlayUpload(ctx context.Context, req outbox.ExecRequest) (outbox.CheckResult, error) {
	if s.play == nil {
		return outbox.CheckResult{}, errors.New("release: Google Play supply client is not configured")
	}
	var p PlayUploadPayload
	if err := json.Unmarshal(req.Payload, &p); err != nil {
		return outbox.CheckResult{}, fmt.Errorf("release: decode play upload payload: %w", err)
	}
	var cred *EphemeralCredential
	if s.creds != nil {
		var err error
		cred, err = s.creds.LoadPlayServiceAccount(ctx, p.DevinfoCommit, p.ServiceAccountPath)
		if err != nil {
			return outbox.CheckResult{}, scrubCredentialErr(err, nil)
		}
		defer cred.Zero()
	}
	res, err := s.play.LookupVersion(ctx, PlayLookupRequest{
		PackageName: p.PackageName,
		Track:       nonEmpty(p.Track, "internal"),
		VersionCode: p.VersionCode,
		Credential:  cred,
	})
	if err != nil {
		return outbox.CheckResult{}, scrubCredentialErr(err, cred)
	}
	return outbox.CheckResult{
		SideEffectID: req.SideEffect.ID,
		Found:        res.Found,
		Summary:      scrubCredentialText(res.Summary, cred),
		CheckedAt:    s.now().UTC().UnixMilli(),
	}, nil
}

func (s *Service) executeSigningMaintenanceOutbox(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
	var p MaintenanceOutboxPayload
	if err := json.Unmarshal(req.Payload, &p); err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("release: decode maintenance payload: %w", err)}
	}
	if s.maintenanceRunner == nil {
		return outbox.ExecResult{Summary: fmt.Sprintf("signing_maintenance %s queued (job=%s)", p.MaintenanceKind, p.JobID)}, nil
	}
	res, err := s.maintenanceRunner.RunMaintenance(ctx, MaintenanceExecRequest(p))
	if err != nil {
		return outbox.ExecResult{}, scrubCredentialErr(err, nil)
	}
	return outbox.ExecResult{Summary: nonEmpty(res.Summary, fmt.Sprintf("signing_maintenance %s completed", p.MaintenanceKind))}, nil
}

// ---------- Crash Recovery & Human Resolution Helpers (WP-121 Step 4) ----------

// CheckUploadSideEffect invokes the read-only remote checker for an Uncertain store upload intent
// (strictly requires `release_manager` role; NEVER modifies side_effect.state).
func (s *Service) CheckUploadSideEffect(ctx context.Context, actorID, sideEffectID string) (outbox.CheckResult, error) {
	if s.outbox == nil {
		return outbox.CheckResult{}, wrapWireError(ErrInvalidArgument, "outbox engine is required", nil)
	}
	dec := s.roles.Evaluate(ctx, policy.Request{
		ActorIDs: []string{actorID},
		Action:   "release.sign_off",
		Target:   policy.Target{Kind: "side_effect", ID: sideEffectID},
	})
	if !dec.Allowed {
		return outbox.CheckResult{}, mapPolicyDecisionError(dec)
	}
	return s.outbox.CheckSideEffect(ctx, sideEffectID)
}

// ResolveUploadSideEffect applies an explicit human resolution (`checked_done`, `run_again`, or
// `discard`) to an Uncertain store upload intent (strictly requires `release_manager` role).
func (s *Service) ResolveUploadSideEffect(ctx context.Context, actorID, sideEffectID string, action outbox.Action, note string) (outbox.Resolution, error) {
	if s.outbox == nil {
		return outbox.Resolution{}, wrapWireError(ErrInvalidArgument, "outbox engine is required", nil)
	}
	dec := s.roles.Evaluate(ctx, policy.Request{
		ActorIDs: []string{actorID},
		Action:   "release.sign_off",
		Target:   policy.Target{Kind: "side_effect", ID: sideEffectID},
	})
	if !dec.Allowed {
		return outbox.Resolution{}, mapPolicyDecisionError(dec)
	}
	return s.outbox.ResolveSideEffect(ctx, sideEffectID, action, actorID, note)
}

// ---------- Secret Scrubbing Helpers ----------

func scrubCredentialText(text string, cred *EphemeralCredential) string {
	scrubber := signer.NewLogScrubber()
	defer scrubber.ClearJob("upload")
	if cred != nil {
		rkKey, err := signer.NewRabinKarpKey()
		if err == nil {
			var allFPs []signer.SecretFingerprint
			add := func(id string, b []byte) {
				if len(b) == 0 {
					return
				}
				allFPs = append(allFPs, signer.ComputeFingerprints(id, b, 6, rkKey)...)
				for i := range b {
					b[i] = 0
				}
			}
			if !cred.ASCPrivateKey.IsEmpty() {
				add("asc_key", cred.ASCPrivateKey.Bytes())
			}
			if !cred.PlayServiceJSON.IsEmpty() {
				add("play_json", cred.PlayServiceJSON.Bytes())
			}
			if !cred.MatchPassword.IsEmpty() {
				add("match_pw", cred.MatchPassword.Bytes())
			}
			if len(allFPs) > 0 {
				scrubber.RegisterFingerprints("upload", rkKey, allFPs)
			}
		}
	}
	return string(scrubber.Scrub("upload", []byte(text)))
}

func scrubCredentialErr(err error, cred *EphemeralCredential) error {
	if err == nil {
		return nil
	}
	// Preserve typed outbox control errors (UncertainError, PermanentError, HTTPStatusError, RetryableError)
	// while scrubbing any leaked secret bytes from their messages.
	var unc *outbox.UncertainError
	if errors.As(err, &unc) {
		return &outbox.UncertainError{Err: errors.New(scrubCredentialText(err.Error(), cred))}
	}
	var perm *outbox.PermanentError
	if errors.As(err, &perm) {
		return &outbox.PermanentError{Err: errors.New(scrubCredentialText(err.Error(), cred))}
	}
	var httpErr *outbox.HTTPStatusError
	if errors.As(err, &httpErr) {
		return &outbox.HTTPStatusError{
			StatusCode: httpErr.StatusCode,
			Body:       scrubCredentialText(httpErr.Body, cred),
			RetryAfter: httpErr.RetryAfter,
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, outbox.ErrUncertain) {
		return err
	}
	return errors.New(scrubCredentialText(err.Error(), cred))
}
