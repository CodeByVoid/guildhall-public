package mcp

import (
	"context"
	"fmt"
	"strings"
	"time"

	connect "connectrpc.com/connect/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
)

// Compile-time verification that *buildq.Queue directly satisfies BuildQueuePort.
var _ BuildQueuePort = (*buildq.Queue)(nil)

func (s *Server) registerBuildTools() {
	s.registry.register(&ToolDef{
		Name:        "build.submit",
		Description: "Submit a build, test, package, release, or upload job to the Guild Hall build queue (coders/executors/automations only; P0 forbidden).",
		InputSchema: objSchema(map[string]any{
			"kind": strEnumProp(
				"Build job kind",
				string(buildq.KindCompile),
				string(buildq.KindTest),
				string(buildq.KindUITest),
				string(buildq.KindPackage),
				string(buildq.KindPackagePreview),
				string(buildq.KindRelease),
				string(buildq.KindUpload),
				string(buildq.KindWindows),
			),
			"cmd":       strProp("Build command (optional when target is specified)"),
			"target":    strEnumProp("Optional platform target", "ios", "macos", "tvos", "android", "windows", "web"),
			"priority":  strProp("Queue priority: normal or background (P0 is never accepted from an agent)"),
			"cwd_rel":   strProp("Optional working directory relative to repo root"),
			"toolchain": strProp("Optional toolchain identifier"),
			"title":     strProp("Optional short job label"),
			"signing":   objProp("Optional v5/v6 signing configuration {app, mode, export_method, environment, upload_to}"),
		}, "kind"),
		AllowedCallers:     callersDXA, // C (coordinator) and R (reporter) strictly refused per Master Plan C6
		Effect:             EffectQueue,
		RequiredPermission: "build.request",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleBuildSubmit,
	})

	s.registry.register(&ToolDef{
		Name:        "build.wait",
		Description: "Wait for a build job belonging to this thread to reach a terminal state or timeout.",
		InputSchema: objSchema(map[string]any{
			"job_id":    strProp("Build job ID (job_...)"),
			"timeout_s": intProp("Maximum wait seconds (1..60, default 30)"),
		}, "job_id"),
		AllowedCallers:     callersDXA,
		Effect:             EffectQueue,
		RequiredPermission: "build.request",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleBuildWait,
	})

	s.registry.register(&ToolDef{
		Name:        "build.status",
		Description: "Read the status, queue position, routing, and ETA of a build job belonging to this thread.",
		InputSchema: objSchema(map[string]any{
			"job_id": strProp("Build job ID (job_...)"),
		}, "job_id"),
		AllowedCallers:     callersDXA,
		Effect:             EffectRead,
		RequiredPermission: "build.request",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleBuildStatus,
	})

	s.registry.register(&ToolDef{
		Name:        "build.cancel",
		Description: "Cancel a queued, held, or running build job belonging to this thread.",
		InputSchema: objSchema(map[string]any{
			"job_id": strProp("Build job ID (job_...)"),
			"reason": strProp("Optional cancellation reason"),
		}, "job_id"),
		AllowedCallers:     callersDXA,
		Effect:             EffectQueue,
		RequiredPermission: "build.request",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleBuildCancel,
	})

	s.registry.register(&ToolDef{
		Name:        "build.logs",
		Description: "Read tail or ranged log output for a build job belonging to this thread (max 2000 tail lines).",
		InputSchema: objSchema(map[string]any{
			"job_id": strProp("Build job ID (job_...)"),
			"tail":   intProp("Number of trailing lines to return (1..2000, default 200)"),
			"offset": intProp("Optional byte offset for ranged reads"),
		}, "job_id"),
		AllowedCallers:     callersDXA,
		Effect:             EffectRead,
		RequiredPermission: "build.request",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleBuildLogs,
	})
}

func (s *Server) handleBuildSubmit(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.BuildQueue == nil {
		return nil, errPortUnavailable("build.submit")
	}

	kind := buildq.NormalizeKind(buildq.Kind(argString(args, "kind")))
	cmd := argString(args, "cmd")
	target := argString(args, "target")
	if cmd == "" && target == "" {
		return nil, errInvalidArg("either cmd or target is required")
	}
	if cmd == "" {
		cmd = fmt.Sprintf("guild-build %s --target %s", kind, target)
	}

	// Master Plan C6: P0 is NEVER accepted from an agent.
	prioStr := strings.TrimSpace(argString(args, "priority"))
	prio := buildq.PriorityNormal
	if prioStr != "" {
		switch strings.ToLower(prioStr) {
		case "normal":
			prio = buildq.PriorityNormal
		case "background":
			prio = buildq.PriorityBackground
		case "p0":
			return nil, errInvalidArg("priority P0 is reserved for human operators and cannot be requested by an agent")
		default:
			return nil, errInvalidArg(fmt.Sprintf("priority must be normal or background, got %q", prioStr))
		}
	}

	spec := buildq.SubmitSpec{
		Kind:         kind,
		ProjectID:    call.Binding.ProjectID,
		ThreadID:     call.Binding.ThreadID,
		TurnID:       call.Binding.TurnID,
		InitiatorID:  call.Binding.InitiatorID,
		RepositoryID: call.Binding.RepositoryID,
		WorkDir:      call.Binding.WorkDir,
		Branch:       call.Binding.Branch,
		Cmd:          cmd,
		CwdRel:       argString(args, "cwd_rel"),
		Toolchain:    argString(args, "toolchain"),
		Priority:     prio,
		Title:        argString(args, "title"),
	}

	signingMap := argMap(args, "signing")
	var signingMode, windowsSigning, uploadTo string
	if signingMap != nil || kind == buildq.KindRelease || kind == buildq.KindUpload {
		if kind != buildq.KindPackage && kind != buildq.KindRelease && kind != buildq.KindUpload {
			return nil, errInvalidArg("signing is only permitted on package, release, or upload build jobs")
		}
		appKey := argString(signingMap, "app")
		signingMode = argString(signingMap, "mode")
		exportMethod := argString(signingMap, "export_method")
		uploadTo = argString(signingMap, "upload_to")

		if signingMap != nil {
			if signingMode != "" {
				switch signingMode {
				case "development", "adhoc", "appstore", "developer-id", "play-upload", "msix":
				default:
					return nil, errInvalidArg(fmt.Sprintf("unsupported signing.mode %q", signingMode))
				}
			}
			if uploadTo != "" {
				switch uploadTo {
				case "none", "testflight", "app-store", "play-internal", "play-production":
				default:
					return nil, errInvalidArg(fmt.Sprintf("unsupported signing.upload_to %q", uploadTo))
				}
			}
		}

		// Determine signing platform from mode or upload_to.
		platform := signingPlatformForMode(signingMode, uploadTo)

		// v5/v6 signing preconditions (Master Plan C6, R23, R44, R45).
		if s.deps.BuildSigning != nil {
			if appKey != "" && call.Binding.RepositoryID != "" {
				expectedApp, err := s.deps.BuildSigning.AppKeyForRepo(ctx, call.Binding.RepositoryID, call.Binding.Branch)
				if err != nil {
					return nil, FromError(err)
				}
				if expectedApp != "" && expectedApp != appKey {
					return nil, errInvalidArg(fmt.Sprintf("signing.app %q does not match guild.yaml devinfo.app %q", appKey, expectedApp))
				}
			}

			// Master Plan C6: signed jobs must run on a protected branch or release tag (not an agent thread branch).
			protected, err := s.deps.BuildSigning.IsProtectedOrReleaseRef(ctx, call.Binding.RepositoryID, call.Binding.Branch)
			if err != nil {
				return nil, FromError(err)
			}
			if !protected {
				return nil, errFailedPrecondition(
					ReasonSigningNotAllowed,
					"build:signing_ref",
					fmt.Sprintf("signed build refused on branch %q: signing is only allowed on protected branches or release tags; open a pull request first", call.Binding.Branch),
				)
			}

			// V6-11 (R44): Apple and Google Play developer accounts must be in status `confirmed`.
			if platform == "apple" || platform == "google_play" {
				confirmed, err := s.deps.BuildSigning.DeveloperAccountConfirmed(ctx, platform)
				if err != nil {
					return nil, FromError(err)
				}
				if !confirmed {
					return nil, errFailedPrecondition(
						ReasonDeveloperAccountUnconfirmed,
						"build:developer_account",
						fmt.Sprintf("%s developer account is not confirmed; a release manager must confirm it in P19 › Developer info and signing", platform),
					).WithDetails(map[string]any{
						"platform": platform,
						"link":     "P19 › Developer info and signing",
					})
				}
			}

			// Q39 (R23): play-internal requires distribution.android.play_internal toggle on.
			if uploadTo == "play-internal" {
				enabled, err := s.deps.BuildSigning.PlayInternalEnabled(ctx)
				if err != nil {
					return nil, FromError(err)
				}
				if !enabled {
					return nil, errFailedPrecondition(
						ReasonChannelDisabled,
						"build:play_internal_disabled",
						"Google Play internal testing channel is disabled in P19 › Developer info and signing",
					)
				}
			}

			// V6-12 (R45): Windows MSIX signing provider checks.
			if signingMode == "msix" {
				provider, err := s.deps.BuildSigning.WindowsSigningProvider(ctx)
				if err != nil {
					return nil, FromError(err)
				}
				if provider == "" {
					provider = "none"
				}
				if provider == "external" {
					return nil, NewError(
						connect.CodeUnimplemented,
						ReasonProviderNotImplemented,
						"Windows signing provider 'external' is an extension point and not implemented in v6",
					).WithRule("build:windows_provider")
				}
				windowsSigning = provider
			}
		} else if strings.HasPrefix(call.Binding.Branch, "gh/") {
			// Safe default when no custom BuildSigningPolicyChecker is wired: `gh/*` thread branches
			// are never protected branches (Master Plan C6).
			return nil, errFailedPrecondition(
				ReasonSigningNotAllowed,
				"build:signing_ref",
				fmt.Sprintf("signed build refused on thread branch %q; open a pull request to a protected branch first", call.Binding.Branch),
			)
		}

		// Configure BuildQueue signing metadata.
		spec.AppKey = appKey
		spec.Platform = platform
		spec.Channel = uploadTo
		if signingMode == "msix" && windowsSigning == "none" {
			// V6-12 (R45): `none` runs unsigned and labels the artifact "Unsigned".
			spec.NeedsSigning = false
			spec.Signing = &buildq.SigningInfo{
				AppKey:   appKey,
				Platform: "windows",
				Method:   "none",
				Label:    "Unsigned",
			}
		} else {
			spec.NeedsSigning = true
			label := "signed"
			method := signingMode
			if exportMethod != "" && method == "" {
				method = exportMethod
			}
			if signingMode == "msix" && windowsSigning == "self_signed_test" {
				label = "Test-signed, internal only"
				method = "self_signed_test"
			}
			spec.Signing = &buildq.SigningInfo{
				AppKey:   appKey,
				Platform: platform,
				Channel:  uploadTo,
				Method:   method,
				Label:    label,
			}
		}
		if uploadTo != "" && uploadTo != "none" && spec.Kind == buildq.KindPackage {
			spec.Kind = buildq.KindUpload
		}
	}

	job, err := s.deps.BuildQueue.Submit(ctx, spec)
	if err != nil {
		return nil, FromError(err)
	}

	// Master Plan C6 Observability: audit `build.submitted` with routing, signing.mode, windows_signing.
	auditDetails := map[string]any{
		"job_id":  job.ID,
		"kind":    string(job.Kind),
		"routing": jobRouteString(job),
		"state":   string(job.State),
	}
	if signingMode != "" {
		auditDetails["signing_mode"] = signingMode
	}
	if windowsSigning != "" {
		auditDetails["windows_signing"] = windowsSigning
	}
	s.auditExtra(ctx, call.Binding, "build.submitted", job.ID, auditDetails, call.RawToken)

	resp := map[string]any{
		"job_id":   job.ID,
		"state":    strings.ToLower(string(job.State)),
		"position": job.Position,
		"routing":  jobRouteString(job),
		"eta_at":   job.EtaAt,
	}
	if job.EtaAt != nil {
		remMin := (*job.EtaAt - s.clock.Now().UTC().UnixMilli()) / 60000
		if remMin < 0 {
			remMin = 0
		}
		resp["eta_min"] = remMin
	}
	if job.State == buildq.StateHeld {
		resp["waiting_for"] = "release_manager"
	}
	if windowsSigning != "" {
		resp["windows_signing"] = windowsSigning
		if job.Signing != nil && job.Signing.Label != "" {
			resp["signing_label"] = job.Signing.Label
		}
	}
	return resp, nil
}

func (s *Server) loadThreadOwnedJob(ctx context.Context, call ToolCallContext, jobID string) (*buildq.Job, error) {
	job, err := s.deps.BuildQueue.GetJob(ctx, jobID)
	if err != nil {
		return nil, FromError(err)
	}
	if call.Binding.ThreadID != "" && job.ThreadID != "" && job.ThreadID != call.Binding.ThreadID {
		return nil, errPermissionDenied(ReasonRole, "build:thread_ownership", fmt.Sprintf("build job %q does not belong to this thread", jobID))
	}
	return job, nil
}

func (s *Server) handleBuildStatus(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.BuildQueue == nil {
		return nil, errPortUnavailable("build.status")
	}
	job, err := s.loadThreadOwnedJob(ctx, call, argString(args, "job_id"))
	if err != nil {
		return nil, err
	}
	return formatBuildJobView(job), nil
}

func (s *Server) handleBuildWait(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.BuildQueue == nil {
		return nil, errPortUnavailable("build.wait")
	}
	jobID := argString(args, "job_id")
	job, err := s.loadThreadOwnedJob(ctx, call, jobID)
	if err != nil {
		return nil, err
	}
	if job.State.IsTerminal() {
		return formatBuildJobView(job), nil
	}

	timeoutS := argInt(args, "timeout_s", 30)
	if timeoutS <= 0 {
		timeoutS = 30
	}
	if timeoutS > 60 {
		timeoutS = 60
	}
	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutS)*time.Second)
	defer cancel()

	ch, unsub, err := s.deps.BuildQueue.SubscribeJob(waitCtx, jobID, 0)
	if err != nil {
		return nil, FromError(err)
	}
	defer unsub()

	for {
		select {
		case upd, ok := <-ch:
			if !ok {
				latest, gerr := s.deps.BuildQueue.GetJob(ctx, jobID)
				if gerr != nil {
					return formatBuildJobView(job), nil
				}
				return formatBuildJobView(latest), nil
			}
			if upd.State != "" {
				job.State = upd.State
			}
			if upd.Position > 0 {
				job.Position = upd.Position
			}
			if upd.EtaAt != nil {
				job.EtaAt = upd.EtaAt
			}
			if upd.Route != "" {
				job.Route = upd.Route
			}
			if upd.RouteLabel != "" {
				job.RouteLabel = upd.RouteLabel
			}
			if upd.WaitReason != "" {
				job.WaitReason = upd.WaitReason
			}
			if upd.ExitCode != nil {
				job.ExitCode = upd.ExitCode
			}
			if upd.EndReason != "" {
				job.EndReason = upd.EndReason
			}
			if upd.Summary != "" {
				job.Summary = upd.Summary
			}
			if upd.Type == "ended" || upd.Type == "replaced" || job.State.IsTerminal() {
				if latest, gerr := s.deps.BuildQueue.GetJob(ctx, jobID); gerr == nil {
					job = latest
				}
				return formatBuildJobView(job), nil
			}
		case <-waitCtx.Done():
			latest, gerr := s.deps.BuildQueue.GetJob(ctx, jobID)
			if gerr == nil {
				job = latest
			}
			out := formatBuildJobView(job)
			out["timed_out"] = !job.State.IsTerminal()
			return out, nil
		}
	}
}

func (s *Server) handleBuildCancel(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.BuildQueue == nil {
		return nil, errPortUnavailable("build.cancel")
	}
	jobID := argString(args, "job_id")
	if _, err := s.loadThreadOwnedJob(ctx, call, jobID); err != nil {
		return nil, err
	}
	job, err := s.deps.BuildQueue.Cancel(ctx, jobID, call.Binding.InitiatorID, argString(args, "reason"), "")
	if err != nil {
		return nil, FromError(err)
	}
	return formatBuildJobView(job), nil
}

func (s *Server) handleBuildLogs(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.BuildQueue == nil {
		return nil, errPortUnavailable("build.logs")
	}
	jobID := argString(args, "job_id")
	if _, err := s.loadThreadOwnedJob(ctx, call, jobID); err != nil {
		return nil, err
	}
	tail := argInt(args, "tail", 200)
	if tail <= 0 || tail > 2000 {
		return nil, errInvalidArg("tail must be between 1 and 2000 lines")
	}
	offset := argInt64(args, "offset", 0)
	if offset < 0 {
		return nil, errInvalidArg("offset must be >= 0")
	}

	data, total, complete, err := s.deps.BuildQueue.GetJobLog(ctx, jobID, offset, 512*1024)
	if err != nil {
		return nil, FromError(err)
	}
	text := scrubText(string(data), call.RawToken)
	if offset == 0 && tail > 0 {
		text = tailLines(text, tail)
	}
	return map[string]any{
		"job_id":      jobID,
		"total_bytes": total,
		"complete":    complete,
		"logs":        text,
	}, nil
}

func formatBuildJobView(job *buildq.Job) map[string]any {
	out := map[string]any{
		"job_id":   job.ID,
		"kind":     string(job.Kind),
		"state":    strings.ToLower(string(job.State)),
		"position": job.Position,
		"routing":  jobRouteString(job),
		"eta_at":   job.EtaAt,
	}
	if job.WaitReason != "" {
		out["wait_reason"] = job.WaitReason
	}
	if job.EndReason != "" {
		out["end_reason"] = job.EndReason
	}
	if job.ExitCode != nil {
		out["exit_code"] = *job.ExitCode
	}
	if job.Summary != "" {
		out["summary"] = scrubText(job.Summary)
	}
	if job.SigningSummary != "" {
		out["signing_summary"] = job.SigningSummary
	}
	if job.State == buildq.StateHeld {
		out["waiting_for"] = "release_manager"
	}
	return out
}

func jobRouteString(job *buildq.Job) string {
	if job.RouteLabel != "" {
		return job.RouteLabel
	}
	if job.Route != "" {
		return job.Route
	}
	return buildq.RouteHub
}

func signingPlatformForMode(mode, uploadTo string) string {
	switch mode {
	case "development", "adhoc", "appstore", "developer-id":
		return "apple"
	case "play-upload":
		return "google_play"
	case "msix":
		return "windows"
	}
	switch uploadTo {
	case "testflight", "app-store":
		return "apple"
	case "play-internal", "play-production":
		return "google_play"
	}
	return ""
}

func tailLines(s string, maxLines int) string {
	if s == "" || maxLines <= 0 {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= maxLines {
		return s
	}
	return strings.Join(lines[len(lines)-maxLines:], "\n")
}
