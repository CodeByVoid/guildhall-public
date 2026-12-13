package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
)

func (s *Server) registerGitTools() {
	s.registry.register(&ToolDef{
		Name:               "git.status",
		Description:        "Inspect git working tree status for the current thread branch.",
		InputSchema:        objSchema(map[string]any{}),
		AllowedCallers:     callersDX,
		Effect:             EffectRead,
		RequiredPermission: "turn.build_mode",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleGitStatus,
	})

	s.registry.register(&ToolDef{
		Name:        "git.diff",
		Description: "Inspect git diff for the current thread worktree.",
		InputSchema: objSchema(map[string]any{
			"base":      strProp("Optional base ref to diff against"),
			"stat_only": boolProp("If true, return diffstat summary only"),
			"paths":     strArrProp("Optional path filters"),
		}),
		AllowedCallers:     callersDX,
		Effect:             EffectRead,
		RequiredPermission: "turn.build_mode",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleGitDiff,
	})

	s.registry.register(&ToolDef{
		Name:        "git.branch",
		Description: "Inspect the current thread's git branch metadata.",
		InputSchema: objSchema(map[string]any{
			"action": strEnumProp("Branch inspection mode", "info", "list"),
		}),
		AllowedCallers:     callersDX,
		Effect:             EffectRead,
		RequiredPermission: "turn.build_mode",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleGitBranch,
	})

	// Mutating remote Git/GitHub operations are strictly outbox-backed (Master Plan 3.6, 11.3, C6).
	s.registry.register(&ToolDef{
		Name:        "git.push",
		Description: "Push verified commits on the current thread branch via the durable outbox.",
		InputSchema: objSchema(map[string]any{
			"branch": strProp("Branch to push (must equal the bound thread branch; defaults to bound branch)"),
		}),
		AllowedCallers:     callersDX,
		Effect:             EffectOutbox,
		RequiredPermission: "turn.build_mode",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleGitPush,
	})

	s.registry.register(&ToolDef{
		Name:        "git.open_pr",
		Description: "Open a GitHub pull request for the current thread branch via the durable outbox.",
		InputSchema: objSchema(map[string]any{
			"base":       strProp("Target base branch (defaults to repository default branch)"),
			"title":      strProp("Pull request title"),
			"body_extra": strProp("Additional markdown description appended to the Guild Hall PR template"),
			"draft":      boolProp("Open PR as draft"),
		}, "title"),
		AllowedCallers:     callersDX,
		Effect:             EffectOutbox,
		RequiredPermission: "turn.build_mode",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleGitOpenPR,
	})

	s.registry.register(&ToolDef{
		Name:        "git.comment_pr",
		Description: "Post a comment on this thread's GitHub pull request via the durable outbox.",
		InputSchema: objSchema(map[string]any{
			"pr":   intProp("Pull request number belonging to this thread"),
			"text": strProp("Comment body"),
		}, "pr", "text"),
		AllowedCallers:     callersDX,
		Effect:             EffectOutbox,
		RequiredPermission: "turn.build_mode",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleGitCommentPR,
	})

	s.registry.register(&ToolDef{
		Name:        "git.merge_pr",
		Description: "Merge this thread's GitHub pull request via the durable outbox (requires human merge request in current turn and green required checks).",
		InputSchema: objSchema(map[string]any{
			"pr":     intProp("Pull request number belonging to this thread"),
			"method": strEnumProp("GitHub merge strategy", "merge", "squash", "rebase"),
		}, "pr"),
		AllowedCallers:     callersDX,
		Effect:             EffectOutbox,
		RequiredPermission: "turn.build_mode",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleGitMergePR,
	})
}

func (s *Server) handleGitStatus(ctx context.Context, call ToolCallContext, _ map[string]any) (any, error) {
	if s.deps.Git == nil {
		return nil, errPortUnavailable("git.status")
	}
	return s.deps.Git.Status(ctx, call.Binding.RepositoryID, call.Binding.WorkDir, call.Binding.Branch)
}

func (s *Server) handleGitDiff(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.Git == nil {
		return nil, errPortUnavailable("git.diff")
	}
	diff, err := s.deps.Git.Diff(ctx, GitDiffInput{
		RepositoryID: call.Binding.RepositoryID,
		WorkDir:      call.Binding.WorkDir,
		Branch:       call.Binding.Branch,
		Base:         argString(args, "base"),
		StatOnly:     argBool(args, "stat_only"),
		Paths:        argStringSlice(args, "paths"),
	})
	if err != nil {
		return nil, FromError(err)
	}
	return map[string]any{
		"branch": call.Binding.Branch,
		"diff":   scrubText(diff, call.RawToken),
	}, nil
}

func (s *Server) handleGitBranch(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.Git == nil {
		return nil, errPortUnavailable("git.branch")
	}
	action := argString(args, "action")
	if action == "" {
		action = "info"
	}
	return s.deps.Git.Branch(ctx, GitBranchInput{
		RepositoryID: call.Binding.RepositoryID,
		WorkDir:      call.Binding.WorkDir,
		ThreadBranch: call.Binding.Branch,
		Action:       action,
	})
}

func (s *Server) handleGitPush(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	branch := argString(args, "branch")
	if branch == "" {
		branch = call.Binding.Branch
	}
	if branch == "" {
		return nil, errInvalidArg("thread has no bound branch to push")
	}
	// Master Plan C6: branch MUST be the thread branch.
	if call.Binding.Branch != "" && branch != call.Binding.Branch {
		return nil, errPermissionDenied(
			ReasonRole,
			"git:branch_mismatch",
			fmt.Sprintf("git.push may only push the bound thread branch %q, not %q", call.Binding.Branch, branch),
		)
	}

	var check GitPushCheckResult
	if s.deps.Git != nil {
		var err error
		check, err = s.deps.Git.VerifyPush(ctx, GitPushCheckInput{
			RepositoryID: call.Binding.RepositoryID,
			ThreadID:     call.Binding.ThreadID,
			TurnID:       call.Binding.TurnID,
			Branch:       branch,
		})
		if err != nil {
			return nil, FromError(err)
		}
	}

	repoID := call.Binding.RepositoryID
	if repoID == "" {
		repoID = call.Binding.ProjectID
	}
	payloadBytes, err := json.Marshal(map[string]any{
		"repository_id": repoID,
		"branch":        branch,
		"thread_id":     call.Binding.ThreadID,
		"turn_id":       call.Binding.TurnID,
		"initiator_id":  call.Binding.InitiatorID,
		"cosender_ids":  call.Binding.CosenderIDs,
		"commit_shas":   check.CommitSHAs,
	})
	if err != nil {
		return nil, fmt.Errorf("mcp: marshal git.push payload: %w", err)
	}
	return s.planAndWaitOutbox(ctx, outbox.PlanRequest{
		OriginKind:   "turn",
		OriginID:     bindingKeyID(call.Binding),
		ThreadID:     call.Binding.ThreadID,
		InitiatorID:  call.Binding.InitiatorID,
		Kind:         outbox.KindGitPush,
		Target:       "repo:" + repoID,
		Payload:      payloadBytes,
		LockResource: check.LockResource,
		FencingToken: check.FencingToken,
	})
}

func (s *Server) handleGitOpenPR(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if call.Binding.Branch == "" {
		return nil, errInvalidArg("thread has no bound branch for opening a pull request")
	}
	title := argString(args, "title")
	bodyExtra := argRawString(args, "body_extra")
	if rlErr := s.checkRedLineText(call.Binding.ProjectID, title, bodyExtra); rlErr != nil {
		return nil, rlErr
	}

	repoID := call.Binding.RepositoryID
	if repoID == "" {
		repoID = call.Binding.ProjectID
	}
	if s.deps.Git != nil {
		if prNum, prURL, found, err := s.deps.Git.FindOpenPRForBranch(ctx, repoID, call.Binding.Branch); err == nil && found {
			return map[string]any{
				"already_open": true,
				"pr_number":    prNum,
				"pr_url":       prURL,
			}, nil
		}
	}

	payloadBytes, err := json.Marshal(map[string]any{
		"repository_id": repoID,
		"head_branch":   call.Binding.Branch,
		"base_branch":   argString(args, "base"),
		"title":         s.filter.FilterText(title),
		"body_extra":    s.filter.FilterText(bodyExtra),
		"draft":         argBool(args, "draft"),
		"thread_id":     call.Binding.ThreadID,
		"turn_id":       call.Binding.TurnID,
		"initiator_id":  call.Binding.InitiatorID,
		"cosender_ids":  call.Binding.CosenderIDs,
		"labels":        []string{"guild-hall"},
	})
	if err != nil {
		return nil, fmt.Errorf("mcp: marshal git.open_pr payload: %w", err)
	}
	return s.planAndWaitOutbox(ctx, outbox.PlanRequest{
		OriginKind:  "turn",
		OriginID:    bindingKeyID(call.Binding),
		ThreadID:    call.Binding.ThreadID,
		InitiatorID: call.Binding.InitiatorID,
		Kind:        outbox.KindGitOpenPR,
		Target:      "repo:" + repoID,
		Payload:     payloadBytes,
	})
}

func (s *Server) handleGitCommentPR(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	prNum := argInt(args, "pr", 0)
	if prNum <= 0 {
		return nil, errInvalidArg("pr must be a positive integer")
	}
	text := argRawString(args, "text")
	if strings.TrimSpace(text) == "" {
		return nil, errInvalidArg("text must not be empty")
	}
	if rlErr := s.checkRedLineText(call.Binding.ProjectID, text); rlErr != nil {
		return nil, rlErr
	}

	repoID := call.Binding.RepositoryID
	if repoID == "" {
		repoID = call.Binding.ProjectID
	}
	if s.deps.Git != nil {
		check, err := s.deps.Git.VerifyPR(ctx, repoID, call.Binding.ThreadID, call.Binding.TurnID, prNum, false)
		if err != nil {
			return nil, FromError(err)
		}
		if !check.BelongsToThread {
			return nil, errPermissionDenied(ReasonRole, "git:pr_thread_ownership", fmt.Sprintf("PR #%d does not belong to this thread", prNum))
		}
	}

	payloadBytes, err := json.Marshal(map[string]any{
		"repository_id": repoID,
		"pr_number":     prNum,
		"text":          s.filter.FilterText(text),
		"thread_id":     call.Binding.ThreadID,
		"initiator_id":  call.Binding.InitiatorID,
	})
	if err != nil {
		return nil, fmt.Errorf("mcp: marshal git.comment_pr payload: %w", err)
	}
	return s.planAndWaitOutbox(ctx, outbox.PlanRequest{
		OriginKind:  "turn",
		OriginID:    bindingKeyID(call.Binding),
		ThreadID:    call.Binding.ThreadID,
		InitiatorID: call.Binding.InitiatorID,
		Kind:        outbox.KindGitCommentPR,
		Target:      fmt.Sprintf("repo:%s:pr:%d", repoID, prNum),
		Payload:     payloadBytes,
	})
}

func (s *Server) handleGitMergePR(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	prNum := argInt(args, "pr", 0)
	if prNum <= 0 {
		return nil, errInvalidArg("pr must be a positive integer")
	}
	method := argString(args, "method")
	if method == "" {
		method = "squash"
	}

	repoID := call.Binding.RepositoryID
	if repoID == "" {
		repoID = call.Binding.ProjectID
	}
	var lockRes string
	var fence int64
	if s.deps.Git != nil {
		check, err := s.deps.Git.VerifyPR(ctx, repoID, call.Binding.ThreadID, call.Binding.TurnID, prNum, true)
		if err != nil {
			return nil, FromError(err)
		}
		if !check.BelongsToThread {
			return nil, errPermissionDenied(ReasonRole, "git:pr_thread_ownership", fmt.Sprintf("PR #%d does not belong to this thread", prNum))
		}
		if !check.HumanRequested {
			return nil, errFailedPrecondition(
				"policy:human_merge_request_required",
				"git:merge_human_request",
				"git.merge_pr requires an explicit human request to merge in this turn's messages",
			)
		}
		if !check.RequiredChecksOK {
			return nil, errFailedPrecondition(
				"policy:required_checks_not_green",
				"git:merge_checks",
				fmt.Sprintf("required PR checks are not green (status: %s)", check.ReviewCheckStatus),
			)
		}
		lockRes = check.LockResource
		fence = check.FencingToken
	}

	payloadBytes, err := json.Marshal(map[string]any{
		"repository_id": repoID,
		"pr_number":     prNum,
		"method":        method,
		"thread_id":     call.Binding.ThreadID,
		"turn_id":       call.Binding.TurnID,
		"initiator_id":  call.Binding.InitiatorID,
		"cosender_ids":  call.Binding.CosenderIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("mcp: marshal git.merge_pr payload: %w", err)
	}
	return s.planAndWaitOutbox(ctx, outbox.PlanRequest{
		OriginKind:   "turn",
		OriginID:     bindingKeyID(call.Binding),
		ThreadID:     call.Binding.ThreadID,
		InitiatorID:  call.Binding.InitiatorID,
		Kind:         outbox.KindGitMergePR,
		Target:       fmt.Sprintf("repo:%s:pr:%d", repoID, prNum),
		Payload:      payloadBytes,
		LockResource: lockRes,
		FencingToken: fence,
	})
}
