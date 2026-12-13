package policy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Options configures a policy Engine. All ports are optional and default to safe no-ops or embedded
// defaults so unit tests and callers without SQLite can evaluate policies purely in memory.
type Options struct {
	Store              *store.Store   // optional; enables LoadActor, SQLite solo-mode detection, and policy_version persistence
	PolicyDir          string         // optional; directory holding policy YAML files (e.g. guildhall-ops/policies/)
	FileName           string         // optional; defaults to "default.yaml"
	InitialYAML        []byte         // optional; overrides embedded default_policy.yaml when PolicyDir file is absent
	Audit              AuditSink      // optional; receives policy.updated and policy.reload_failed
	Settings           SettingsReader // optional; overrides typed policy defaults without policy reading hub_setting
	Publisher          Publisher      // optional; receives policy.updated stream events
	Metrics            MetricsRecorder
	DepartmentProjects DepartmentProjectsResolver // optional; resolves department_id -> project_ids for dept_lead expansion
	Now                func() time.Time
}

// Engine evaluates Guild Hall authorization, red-line, two-person, and nullable-budget policies
// over an immutable copy-on-write snapshot swapped atomically on reload (Master Plan C7).
type Engine struct {
	store        *store.Store
	policyDir    string
	fileName     string
	audit        AuditSink
	settings     SettingsReader
	pub          Publisher
	metrics      MetricsRecorder
	deptProjects DepartmentProjectsResolver
	now          func() time.Time

	snap     atomic.Pointer[Snapshot]
	updateMu sync.Mutex
}

// New constructs and initializes a policy Engine.
// Load precedence: <PolicyDir>/<FileName> (if present) → InitialYAML → embedded default_policy.yaml.
// When Store is provided, policy_version is read (or seeded at version 1 on first boot).
func New(ctx context.Context, opts Options) (*Engine, error) {
	fileName := strings.TrimSpace(opts.FileName)
	if fileName == "" {
		fileName = DefaultFileName
	}
	if err := validatePolicyFileName(fileName); err != nil {
		return nil, err
	}
	if opts.Audit == nil {
		opts.Audit = nopAuditSink{}
	}
	if opts.Settings == nil {
		opts.Settings = nopSettingsReader{}
	}
	if opts.Publisher == nil {
		opts.Publisher = nopPublisher{}
	}
	if opts.Metrics == nil {
		opts.Metrics = nopMetricsRecorder{}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}

	var raw []byte
	loadedFromDisk := false
	if opts.PolicyDir != "" {
		diskPath := filepath.Join(opts.PolicyDir, fileName)
		data, err := os.ReadFile(diskPath)
		if err == nil {
			raw = data
			loadedFromDisk = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("policy: read %s: %w", diskPath, err)
		}
	}
	if !loadedFromDisk {
		if len(opts.InitialYAML) > 0 {
			raw = opts.InitialYAML
		} else {
			raw = defaultPolicyYAML
		}
	}

	compiled, err := ParseAndCompile(raw)
	if err != nil {
		return nil, err
	}

	nowMs := opts.Now().UTC().UnixMilli()
	snap := &Snapshot{
		File:      fileName,
		Version:   1,
		LoadedAt:  nowMs,
		UpdatedBy: "system:default",
		Compiled:  compiled,
	}

	if opts.Store != nil {
		if err := syncInitialPolicyVersion(ctx, opts.Store, snap); err != nil {
			return nil, err
		}
	}

	e := &Engine{
		store:        opts.Store,
		policyDir:    opts.PolicyDir,
		fileName:     fileName,
		audit:        opts.Audit,
		settings:     opts.Settings,
		pub:          opts.Publisher,
		metrics:      opts.Metrics,
		deptProjects: opts.DepartmentProjects,
		now:          opts.Now,
	}
	e.snap.Store(snap)
	return e, nil
}

func syncInitialPolicyVersion(ctx context.Context, st *store.Store, snap *Snapshot) error {
	return st.Tx(ctx, func(w *store.Writer) error {
		var (
			ver       int64
			sha       string
			loadedAt  int64
			updatedBy sql.NullString
		)
		err := w.QueryRowContext(ctx,
			`SELECT version, sha256, loaded_at, updated_by FROM policy_version WHERE file = ?`,
			snap.File).Scan(&ver, &sha, &loadedAt, &updatedBy)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = w.ExecContext(ctx,
				`INSERT INTO policy_version (file, version, sha256, loaded_at, updated_by) VALUES (?, ?, ?, ?, ?)`,
				snap.File, snap.Version, snap.Compiled.SHA256, snap.LoadedAt, snap.UpdatedBy)
			return err
		case err != nil:
			return fmt.Errorf("policy: read policy_version: %w", err)
		default:
			if sha == snap.Compiled.SHA256 {
				snap.Version = ver
				snap.LoadedAt = loadedAt
				if updatedBy.Valid {
					snap.UpdatedBy = updatedBy.String
				}
				return nil
			}
			// On-disk policy file changed while hub was stopped: bump version cleanly.
			snap.Version = ver + 1
			snap.UpdatedBy = "system:boot"
			_, err = w.ExecContext(ctx, `
				UPDATE policy_version SET version = ?, sha256 = ?, loaded_at = ?, updated_by = ?
				WHERE file = ?`,
				snap.Version, snap.Compiled.SHA256, snap.LoadedAt, snap.UpdatedBy, snap.File)
			return err
		}
	})
}

// Evaluate runs the full Guild Hall policy pipeline (Master Plan C7) against the current snapshot.
// For a multi-actor set (initiator + co-senders), each actor is evaluated and the most restrictive
// decision wins (narrowest permission).
func (e *Engine) Evaluate(ctx context.Context, req Request) Decision {
	snap := e.snap.Load()
	cp := snap.Compiled
	nowMs := e.now().UTC().UnixMilli()
	canonAction := CanonicalAction(req.Action)

	actors, err := e.resolveActors(ctx, req)
	if err != nil {
		dec := Decision{
			Effect:        EffectDeny,
			Allowed:       false,
			Code:          CodePermissionDenied,
			Reason:        ReasonRole,
			Rule:          "actor:load_failed",
			Message:       err.Error(),
			PolicyVersion: snap.Version,
		}
		if pe, ok := errors.AsType[*Error](err); ok {
			dec.Code = pe.Code
			if pe.Reason != "" {
				dec.Reason = pe.Reason
			}
		}
		e.metrics.IncDecision(canonAction, string(dec.Effect))
		return dec
	}
	if len(actors) == 0 {
		dec := Decision{
			Effect:        EffectDeny,
			Allowed:       false,
			Code:          CodePermissionDenied,
			Reason:        ReasonRole,
			Rule:          "hard:actor_required",
			Message:       "at least one actor is required",
			PolicyVersion: snap.Version,
		}
		e.metrics.IncDecision(canonAction, string(dec.Effect))
		return dec
	}

	var combined Decision
	for i, actor := range actors {
		d := e.evaluateSingleActor(ctx, cp, snap.Version, actor, canonAction, req, nowMs)
		if i == 0 {
			combined = d
		} else {
			combined = pickMoreRestrictive(combined, d)
		}
	}
	e.metrics.IncDecision(canonAction, string(combined.Effect))
	return combined
}

func (e *Engine) resolveActors(ctx context.Context, req Request) ([]Actor, error) {
	if len(req.Actors) > 0 {
		return req.Actors, nil
	}
	if len(req.ActorIDs) == 0 {
		return nil, nil
	}
	out := make([]Actor, 0, len(req.ActorIDs))
	for _, id := range req.ActorIDs {
		a, err := e.LoadActor(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func (e *Engine) evaluateSingleActor(
	ctx context.Context,
	cp *CompiledPolicy,
	version int64,
	actor Actor,
	canonAction string,
	req Request,
	nowMs int64,
) Decision {
	target := req.Target
	finish := func(d Decision, warnings []BudgetWarning) Decision {
		d.PolicyVersion = version
		if len(warnings) > 0 {
			d.BudgetWarnings = warnings
		}
		return d
	}

	// =========================================================================
	// Step 1: Compiled hard rules (Master Plan 8.6, C7 — never overridable)
	// =========================================================================
	status := actor.EffectiveStatus()
	if status == MemberStatusDeactivated {
		return finish(Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonMemberDeactivated,
			Rule:    "hard:member_deactivated",
			Message: "deactivated accounts cannot perform actions",
		}, nil)
	}
	if status != MemberStatusActive {
		return finish(Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonRole,
			Rule:    "hard:member_not_active",
			Message: fmt.Sprintf("member status %q is not active", status),
		}, nil)
	}

	switch canonAction {
	case "private.read_others":
		return finish(Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonPrivateThread,
			Rule:    "hard:private_thread",
			Message: "nobody, including owner and super_admin, can read another member's private thread",
		}, nil)
	case "audit.disable", "audit.delete":
		return finish(Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonPolicyPrefix + "audit_immutable",
			Rule:    "hard:audit_immutable",
			Message: "audit logging cannot be disabled and audit rows cannot be deleted or edited",
		}, nil)
	case "two_person.self_confirm":
		return finish(Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonSelfConfirm,
			Rule:    "hard:self_confirm",
			Message: "nobody can confirm their own two-person action",
		}, nil)
	}

	// Private-thread isolation [D2] (Master Plan 8.1, 8.6, C7): creator-only for EVERY role,
	// owner and super_admin included.
	if target.ThreadVisibility == "private" && actor.MemberID != target.ThreadCreatorID {
		return finish(Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonPrivateThread,
			Rule:    "hard:private_thread",
			Message: "private threads are accessible only to their creator",
		}, nil)
	}

	// Self-confirmation block (R30, ADR 0013).
	if canonAction == "two_person.confirm" && target.InitiatorID != "" && actor.MemberID == target.InitiatorID {
		return finish(Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonSelfConfirm,
			Rule:    "hard:self_confirm",
			Message: "initiator cannot confirm their own two-person action",
		}, nil)
	}

	// Agents never receive decrypted signing/devinfo secrets or restricted data (R4, C7).
	if req.IsAgent && (req.DataClass == DataClassRestricted || canonAction == "devinfo.decrypt" || canonAction == "secrets.read") {
		return finish(Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonPolicyPrefix + "agent_secret_denied",
			Rule:    "hard:agent_secret_denied",
			Message: "agents may never read signing secrets or restricted data",
		}, nil)
	}

	// Kill switch hard rule (C7).
	if req.KillSwitchOn && !isAllowedDuringKillSwitch(canonAction) {
		return finish(Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodeFailedPrecondition,
			Reason:  ReasonKillSwitch,
			Rule:    "hard:kill_switch",
			Message: "kill switch is active for this scope",
		}, nil)
	}

	// Nullable budget evaluation [V6] (R50, Q6): nil caps ALWAYS allow with ZERO warnings.
	budgetDec := EvaluateBudget(req.Budget)
	if !budgetDec.Allowed {
		return finish(Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    budgetDec.Code,
			Reason:  budgetDec.Reason,
			Rule:    "budget:cap_exceeded",
			Message: budgetDec.Message,
		}, budgetDec.Warnings)
	}

	// =========================================================================
	// Step 2: Two-person confirmation validation (when confirming an action)
	// =========================================================================
	if canonAction == "two_person.confirm" && target.TwoPersonAction != "" && target.InitiatorID != "" {
		dec := ValidateTwoPersonConfirmation(cp, target.TwoPersonAction, Actor{MemberID: target.InitiatorID}, actor, target, nowMs)
		return finish(dec, budgetDec.Warnings)
	}

	// =========================================================================
	// Step 3: Release-manager gates (R6: release / upload / release.sign_off)
	// =========================================================================
	if canonAction == "release" || canonAction == "upload" || canonAction == "release.sign_off" {
		if !hasActiveRoleAtScope(actor, RoleReleaseManager, ScopeAll, nowMs) {
			return finish(Decision{
				Effect:  EffectDeny,
				Allowed: false,
				Code:    CodePermissionDenied,
				Reason:  ReasonReleaseManagerRequired,
				Rule:    "release_gate:release_manager_required",
				Message: fmt.Sprintf("action %q requires the release_manager role", canonAction),
			}, budgetDec.Warnings)
		}
		rmGrants := matchingGrantsForRole(actor, RoleReleaseManager, ScopeAll, nowMs)
		storePublishRL := cp.StorePublishRedLine(target.ProjectID)
		if storePublishRL && !target.RedLineApproved {
			return finish(Decision{
				Effect:          EffectRequireApproval,
				Allowed:         false,
				Code:            CodePermissionDenied,
				Reason:          ReasonRedLine,
				Rule:            "release_gate:store_publish_red_line",
				Message:         "project policy marks store publishing as a red line; Chairman Feishu approval required",
				RedLineCategory: RedLineStorePublish,
				FeishuOnly:      true,
				ApproverRole:    RoleExecutive,
				MatchedGrants:   rmGrants,
			}, budgetDec.Warnings)
		}
		if (canonAction == "release" || canonAction == "upload") && !target.SignedOff {
			return finish(Decision{
				Effect:        EffectRequireCard,
				Allowed:       false,
				Code:          CodeFailedPrecondition,
				Reason:        ReasonSignoffRequired,
				Rule:          "release_gate:signoff_required",
				Message:       "store release/upload job waits in Held until a release manager presses Sign off release",
				CardKind:      "release_signoff",
				CardLabel:     "Sign off release",
				ApproverRole:  RoleReleaseManager,
				MatchedGrants: rmGrants,
			}, budgetDec.Warnings)
		}
	}

	// =========================================================================
	// Step 4: Red-line rules (Master Plan Part 14, §0.2 item 13)
	// =========================================================================
	if !target.RedLineApproved {
		if req.RedLineCategory != RedLineNone {
			return finish(Decision{
				Effect:          EffectRequireApproval,
				Allowed:         false,
				Code:            CodePermissionDenied,
				Reason:          ReasonRedLine,
				Rule:            "red_line:" + string(req.RedLineCategory),
				Message:         fmt.Sprintf("red-line category %q requires Chairman approval in Feishu", req.RedLineCategory),
				RedLineCategory: req.RedLineCategory,
				FeishuOnly:      true,
				ApproverRole:    RoleExecutive,
			}, budgetDec.Warnings)
		}
		if req.MessageText != "" {
			rlRes := ClassifyRedLine(cp, req.MessageText, WithProject(target.ProjectID))
			if rlRes.Matched {
				return finish(Decision{
					Effect:          EffectRequireApproval,
					Allowed:         false,
					Code:            CodePermissionDenied,
					Reason:          ReasonRedLine,
					Rule:            "red_line:" + rlRes.Matches[0].RuleID,
					Message:         fmt.Sprintf("message matched red-line category %q; Chairman Feishu approval required", rlRes.HighestCategory),
					RedLineCategory: rlRes.HighestCategory,
					RedLineMatches:  rlRes.Matches,
					FeishuOnly:      true,
					ApproverRole:    RoleExecutive,
				}, budgetDec.Warnings)
			}
		}
	}

	// =========================================================================
	// Step 5: Two-person action initiation rules (R30, Master Plan 8.7 & C7)
	// =========================================================================
	if tpAction, isTP := NormalizeTwoPersonAction(req.Action, target); isTP {
		if rule, ok := cp.TwoPersonRules[tpAction]; ok {
			okInit, denyReason, denyMsg := checkTwoPersonInitiator(rule, actor, nowMs)
			if !okInit {
				return finish(Decision{
					Effect:          EffectDeny,
					Allowed:         false,
					Code:            CodePermissionDenied,
					Reason:          denyReason,
					Rule:            "two_person:" + tpAction,
					Message:         denyMsg,
					TwoPersonAction: tpAction,
					SecondRule:      rule.SecondRule,
				}, budgetDec.Warnings)
			}
			solo := false
			if rule.SoloFallback {
				switch {
				case target.SoloMode:
					solo = true
				case target.ActiveSecondCount != nil:
					solo = (*target.ActiveSecondCount == 0)
				case e.store != nil:
					if cnt, err := e.countEligibleSecondPersons(ctx, rule, actor.MemberID, nowMs); err == nil {
						solo = (cnt == 0)
					}
				}
			}
			var soloDelay time.Duration
			if solo {
				soloDelay = rule.SoloDelay
			}
			var grants []RoleGrant
			for _, ir := range rule.InitiatorRoles {
				grants = append(grants, matchingGrantsForRole(actor, ir, ScopeAll, nowMs)...)
			}
			return finish(Decision{
				Effect:          EffectRequireTwoPerson,
				Allowed:         false,
				Rule:            "two_person:" + tpAction,
				Message:         fmt.Sprintf("action %s requires second-person confirmation (%s)", tpAction, rule.SecondRule),
				TwoPersonAction: tpAction,
				SecondRule:      rule.SecondRule,
				SoloFallback:    solo,
				SoloDelay:       soloDelay,
				MatchedGrants:   grants,
			}, budgetDec.Warnings)
		}
	}

	// =========================================================================
	// Step 6: Role matrix evaluation (V6-1 9 roles, includes, scopes, owner)
	// =========================================================================
	roleDec := evaluateRoleMatrix(cp, actor, canonAction, target, nowMs)
	if roleDec.Effect == EffectDeny {
		return finish(roleDec, budgetDec.Warnings)
	}

	// =========================================================================
	// Step 7: Data class (Q4), autonomy level (Q5), and custom YAML rules (C7 #5)
	// =========================================================================
	if req.DataClass != "" {
		if dcDec, blocked := evaluateDataClass(cp, req.DataClass, req.Vendor, target.ProjectID); blocked {
			return finish(dcDec, budgetDec.Warnings)
		}
	}
	if req.AutonomyLevel != "" {
		if autoDec, blocked := evaluateAutonomy(cp, actor, req.AutonomyLevel, target, nowMs); blocked {
			return finish(autoDec, budgetDec.Warnings)
		}
	}
	if customDec, matched := evaluateCustomRules(cp, actor, canonAction, req, nowMs); matched {
		if customDec.Effect == EffectAllow && len(customDec.MatchedGrants) == 0 {
			customDec.MatchedGrants = roleDec.MatchedGrants
		}
		return finish(customDec, budgetDec.Warnings)
	}

	return finish(roleDec, budgetDec.Warnings)
}

func isAllowedDuringKillSwitch(canonAction string) bool {
	switch canonAction {
	case "killswitch.toggle", "killswitch.release_all", "hub.view", "alert.manage", "audit.read", "self.settings":
		return true
	default:
		return false
	}
}

func evaluateDataClass(cp *CompiledPolicy, dc DataClass, vendor, projectID string) (Decision, bool) {
	if !ValidDataClass(dc) {
		return Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodeInvalidArgument,
			Reason:  ReasonPolicyPrefix + "invalid_data_class",
			Rule:    "data_class:invalid",
			Message: fmt.Sprintf("unknown data class %q", dc),
		}, true
	}
	if dc == DataClassRestricted && vendor != "" {
		return Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonPolicyPrefix + "data_class_restricted",
			Rule:    "data_class:restricted",
			Message: "restricted data cannot be sent to external vendors",
		}, true
	}
	if projectID != "" {
		if ov, ok := cp.ProjectOverride[projectID]; ok && len(ov.AllowedDataClasses) > 0 {
			if _, ok := ov.AllowedDataClasses[dc]; !ok {
				return Decision{
					Effect:  EffectDeny,
					Allowed: false,
					Code:    CodePermissionDenied,
					Reason:  ReasonPolicyPrefix + "project_data_class_denied",
					Rule:    "data_class:project_override",
					Message: fmt.Sprintf("data class %q is not allowed for project %s", dc, projectID),
				}, true
			}
		}
	}
	if vendor != "" {
		rule, ok := cp.DataClassRules[dc]
		if !ok || !rule.AllowExternalVendors {
			return Decision{
				Effect:  EffectDeny,
				Allowed: false,
				Code:    CodePermissionDenied,
				Reason:  ReasonPolicyPrefix + "vendor_data_class_denied",
				Rule:    "data_class:" + string(dc),
				Message: fmt.Sprintf("data class %q may not be sent to external vendor %q", dc, vendor),
			}, true
		}
		if !rule.AllowAllVendors {
			if _, allowed := rule.AllowedVendors[strings.ToLower(strings.TrimSpace(vendor))]; !allowed {
				return Decision{
					Effect:  EffectDeny,
					Allowed: false,
					Code:    CodePermissionDenied,
					Reason:  ReasonPolicyPrefix + "vendor_not_allowed",
					Rule:    "data_class:" + string(dc),
					Message: fmt.Sprintf("vendor %q is not allowed for data class %q", vendor, dc),
				}, true
			}
		}
	}
	return Decision{}, false
}

func autonomyRank(lvl AutonomyLevel) int {
	switch lvl {
	case AutonomyL0:
		return 0
	case AutonomyL1:
		return 1
	case AutonomyL2:
		return 2
	case AutonomyL3:
		return 3
	default:
		return 99
	}
}

func evaluateAutonomy(cp *CompiledPolicy, actor Actor, lvl AutonomyLevel, target Target, nowMs int64) (Decision, bool) {
	if !ValidAutonomyLevel(lvl) {
		return Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodeInvalidArgument,
			Reason:  ReasonPolicyPrefix + "invalid_autonomy",
			Rule:    "autonomy:invalid",
			Message: fmt.Sprintf("unknown autonomy level %q", lvl),
		}, true
	}
	if target.ProjectID != "" {
		if ov, ok := cp.ProjectOverride[target.ProjectID]; ok && ov.MaxAutonomy != "" {
			if autonomyRank(lvl) > autonomyRank(ov.MaxAutonomy) {
				return Decision{
					Effect:  EffectDeny,
					Allowed: false,
					Code:    CodePermissionDenied,
					Reason:  ReasonPolicyPrefix + "autonomy_exceeds_project_max",
					Rule:    "autonomy:project_max",
					Message: fmt.Sprintf("autonomy %s exceeds project max %s", lvl, ov.MaxAutonomy),
				}, true
			}
		}
	}
	rule, ok := cp.AutonomyRules[lvl]
	if !ok {
		return Decision{}, false
	}
	if rule.MinRole != "" && !roleHierarchySatisfies(cp, actor, rule.MinRole, target, nowMs) {
		return Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonRole,
			Rule:    "autonomy:" + string(lvl),
			Message: fmt.Sprintf("autonomy %s requires at least role %s", lvl, rule.MinRole),
		}, true
	}
	if rule.RedLineCategory != RedLineNone && !target.RedLineApproved {
		return Decision{
			Effect:          EffectRequireApproval,
			Allowed:         false,
			Code:            CodePermissionDenied,
			Reason:          ReasonRedLine,
			Rule:            "autonomy:" + string(lvl),
			Message:         fmt.Sprintf("autonomy %s requires Chairman Feishu approval (%s)", lvl, rule.RedLineCategory),
			RedLineCategory: rule.RedLineCategory,
			FeishuOnly:      true,
			ApproverRole:    RoleExecutive,
		}, true
	}
	return Decision{}, false
}

func evaluateCustomRules(cp *CompiledPolicy, actor Actor, canonAction string, req Request, nowMs int64) (Decision, bool) {
	for _, r := range cp.CustomRules {
		if !customRuleMatches(r, actor, canonAction, req, nowMs) {
			continue
		}
		eff := Effect(r.Effect)
		switch eff {
		case EffectDeny:
			msg := r.Reason
			if msg == "" {
				msg = fmt.Sprintf("denied by policy rule %q", r.Name)
			}
			return Decision{
				Effect:  EffectDeny,
				Allowed: false,
				Code:    CodePermissionDenied,
				Reason:  ReasonPolicyPrefix + r.Name,
				Rule:    "policy:" + r.Name,
				Message: msg,
			}, true
		case EffectRequireApproval:
			cat := RedLineCategory(r.RedLineCategory)
			if cat == RedLineNone {
				cat = RedLineOrgPolicyChange
			}
			return Decision{
				Effect:          EffectRequireApproval,
				Allowed:         false,
				Code:            CodePermissionDenied,
				Reason:          ReasonRedLine,
				Rule:            "policy:" + r.Name,
				Message:         r.Reason,
				RedLineCategory: cat,
				FeishuOnly:      true,
				ApproverRole:    RoleExecutive,
			}, true
		case EffectAllow:
			return Decision{
				Effect:  EffectAllow,
				Allowed: true,
				Rule:    "policy:" + r.Name,
				Message: r.Reason,
			}, true
		}
	}
	return Decision{}, false
}

func customRuleMatches(r CustomRuleYAML, actor Actor, canonAction string, req Request, nowMs int64) bool {
	if len(r.Actions) > 0 && !slices.Contains(r.Actions, canonAction) && !slices.Contains(r.Actions, req.Action) {
		return false
	}
	if len(r.Projects) > 0 && !slices.Contains(r.Projects, req.Target.ProjectID) {
		return false
	}
	if len(r.DataClasses) > 0 && !slices.Contains(r.DataClasses, string(req.DataClass)) {
		return false
	}
	if len(r.AutonomyLevels) > 0 && !slices.Contains(r.AutonomyLevels, string(req.AutonomyLevel)) {
		return false
	}
	if len(r.HubProfiles) > 0 && !slices.Contains(r.HubProfiles, req.HubProfile) {
		return false
	}
	if len(r.Roles) > 0 {
		matchedRole := false
		for _, g := range actor.Roles {
			if IsExpiredGrant(g, nowMs) {
				continue
			}
			if slices.Contains(r.Roles, string(g.Role)) {
				matchedRole = true
				break
			}
		}
		if !matchedRole {
			return false
		}
	}
	return true
}

// =========================================================================
// C7 convenience wrappers (Master Plan Part 20 C7 Interfaces)
// =========================================================================

// Can is a concise wrapper around Evaluate for actor sets on an action and target (C7).
func (e *Engine) Can(ctx context.Context, actors []Actor, action string, target Target) Decision {
	return e.Evaluate(ctx, Request{
		Actors: actors,
		Action: action,
		Target: target,
	})
}

// CanReadThread implements the single shared-vs-private visibility rule [D2] (Master Plan C7).
// Private threads are creator-only for EVERY role, including owner and super_admin.
func (e *Engine) CanReadThread(ctx context.Context, actor Actor, target Target) Decision {
	action := "thread.ask_shared"
	if target.ThreadVisibility == "private" {
		action = "thread.private"
	}
	return e.Evaluate(ctx, Request{
		Actors: []Actor{actor},
		Action: action,
		Target: target,
	})
}

// CheckMessage evaluates sending a message in a thread (thread role, private rule, bilingual
// red-line text classifier, and nullable budgets — Dev Plan §3.4 relay).
func (e *Engine) CheckMessage(ctx context.Context, actors []Actor, target Target, text string, budget *BudgetState) Decision {
	action := "thread.ask_shared"
	if target.ThreadVisibility == "private" {
		action = "thread.private"
	}
	return e.Evaluate(ctx, Request{
		Actors:      actors,
		Action:      action,
		Target:      target,
		MessageText: text,
		Budget:      budget,
	})
}

// CheckTool evaluates an executor/MCP tool call on behalf of an actor set (C6, C7).
func (e *Engine) CheckTool(
	ctx context.Context,
	actors []Actor,
	toolAction string,
	target Target,
	dataClass DataClass,
	vendor string,
	autonomy AutonomyLevel,
	budget *BudgetState,
) Decision {
	return e.Evaluate(ctx, Request{
		Actors:        actors,
		Action:        toolAction,
		Target:        target,
		DataClass:     dataClass,
		Vendor:        vendor,
		AutonomyLevel: autonomy,
		Budget:        budget,
		IsAgent:       true,
	})
}

// ClassifyRedLine runs the currently loaded bilingual red-line classifier against text.
func (e *Engine) ClassifyRedLine(text string, opts ...ClassifyOption) RedLineResult {
	return ClassifyRedLine(e.snap.Load().Compiled, text, opts...)
}

// ConfirmTwoPerson validates whether confirmer may confirm a two-person request initiated by
// initiator under the currently loaded policy snapshot (R6, R30, ADR 0013).
func (e *Engine) ConfirmTwoPerson(action string, initiator, confirmer Actor, target Target) Decision {
	snap := e.snap.Load()
	dec := ValidateTwoPersonConfirmation(snap.Compiled, action, initiator, confirmer, target, e.now().UTC().UnixMilli())
	dec.PolicyVersion = snap.Version
	return dec
}

// OnDutyEligible reports whether actor may hold an on-duty slot (R56, Master Plan 8.8 & C7:
// active member holding admin or super_admin).
func (e *Engine) OnDutyEligible(actor Actor) bool {
	if actor.EffectiveStatus() != MemberStatusActive {
		return false
	}
	nowMs := e.now().UTC().UnixMilli()
	return hasActiveRoleAtScope(actor, RoleAdmin, ScopeAll, nowMs) ||
		hasActiveRoleAtScope(actor, RoleSuperAdmin, ScopeAll, nowMs)
}

// Allow checks whether memberID holds permission at scope (Dev Plan §3.4 policy).
// Uses the same evaluation pipeline as EffectivePermissions so enforcement and P19 never disagree.
func (e *Engine) Allow(ctx context.Context, memberID, permission, scope string) (bool, error) {
	actor, err := e.LoadActor(ctx, memberID)
	if err != nil {
		return false, err
	}
	target := targetForScope(scope)
	target.ThreadCreatorID = actor.MemberID
	dec := e.Evaluate(ctx, Request{
		Actors: []Actor{actor},
		Action: permission,
		Target: target,
	})
	return dec.Allowed, nil
}

// EffectivePermissions computes every row of the C7 "Who can do what" matrix for actor at scope
// (empty = all scopes including every project covered by project/department grants, "all",
// "project:<id>", or "department:<id>"), naming the grant or hard rule behind each entry
// (Dev Plan §3.4 policy, Master Plan C7, WP-180, ADR 0125).
func (e *Engine) EffectivePermissions(ctx context.Context, actor Actor, scope string) []EffectivePermission {
	rawScope := strings.TrimSpace(scope)
	if rawScope == "" {
		// Unfiltered matrix: hub-wide catalog plus per-project expansion for every project
		// belonging to the member via direct project grant, project membership, or dept_lead.
		out := e.effectivePermissionsAtScope(ctx, actor, ScopeAll, canonicalPermissionCatalog)
		for _, pid := range collectActorProjects(actor, e.now().UTC().UnixMilli()) {
			out = append(out, e.effectivePermissionsAtScope(ctx, actor, "project:"+pid, projectScopedCatalog())...)
		}
		return out
	}

	if deptID, ok := strings.CutPrefix(rawScope, "department:"); ok && deptID != "" {
		out := e.effectivePermissionsAtScope(ctx, actor, rawScope, canonicalPermissionCatalog)
		pids := append([]string(nil), actor.DeptProjectIDs[deptID]...)
		slices.Sort(pids)
		for _, pid := range slices.Compact(pids) {
			out = append(out, e.effectivePermissionsAtScope(ctx, actor, "project:"+pid, projectScopedCatalog())...)
		}
		return out
	}

	return e.effectivePermissionsAtScope(ctx, actor, rawScope, canonicalPermissionCatalog)
}

// GetEffectivePermissions enforces C7 / WP-180 access control and returns targetMemberID's
// effective permissions (admins/super_admins for any member; every member for themselves;
// leads/dept_leads for members of their projects limited to those projects).
func (e *Engine) GetEffectivePermissions(ctx context.Context, callerID, targetMemberID, scope string) (string, []EffectivePermission, error) {
	if callerID == "" {
		return "", nil, newError(ErrInvalidArgument, "caller_id is required", nil)
	}
	caller, err := e.LoadActor(ctx, callerID)
	if err != nil {
		return "", nil, err
	}
	if caller.EffectiveStatus() != MemberStatusActive {
		return "", nil, newError(ErrMemberDeactivated, "caller account is not active", nil)
	}

	targetMemberID = strings.TrimSpace(targetMemberID)
	if targetMemberID == "" {
		targetMemberID = callerID
	}
	scope = strings.TrimSpace(scope)
	nowMs := e.now().UTC().UnixMilli()

	isSelf := callerID == targetMemberID
	isAdmin := hasActiveRoleAtScope(caller, RoleAdmin, ScopeAll, nowMs) ||
		hasActiveRoleAtScope(caller, RoleSuperAdmin, ScopeAll, nowMs)

	var target Actor
	if isSelf {
		target = caller
	} else {
		target, err = e.LoadActor(ctx, targetMemberID)
		if err != nil {
			return "", nil, err
		}
	}

	if isSelf || isAdmin {
		return target.MemberID, e.EffectivePermissions(ctx, target, scope), nil
	}

	// Master Plan C7: a lead (or dept_lead) may view effective permissions for members of their
	// projects, limited strictly to those projects.
	if pid, ok := strings.CutPrefix(scope, "project:"); ok && pid != "" {
		if actorLeadsProject(caller, pid, nowMs) && isProjectMember(target, pid, nowMs) {
			return target.MemberID, e.effectivePermissionsAtScope(ctx, target, scope, canonicalPermissionCatalog), nil
		}
		return "", nil, newError(ErrRoleDenied, "viewing another member's effective permissions requires admin or lead of their project", nil)
	}

	if scope == "" {
		var sharedProjects []string
		for _, pid := range collectActorProjects(target, nowMs) {
			if actorLeadsProject(caller, pid, nowMs) {
				sharedProjects = append(sharedProjects, pid)
			}
		}
		if len(sharedProjects) > 0 {
			var out []EffectivePermission
			for _, pid := range sharedProjects {
				out = append(out, e.effectivePermissionsAtScope(ctx, target, "project:"+pid, projectScopedCatalog())...)
			}
			return target.MemberID, out, nil
		}
	}

	return "", nil, newError(ErrRoleDenied, "viewing another member's effective permissions requires admin or lead of their project", nil)
}

func (e *Engine) effectivePermissionsAtScope(ctx context.Context, actor Actor, scope string, perms []string) []EffectivePermission {
	target := targetForScope(scope)
	target.ThreadCreatorID = actor.MemberID

	out := make([]EffectivePermission, 0, len(perms))
	for _, perm := range perms {
		t := target
		if perm == "thread.private" {
			t.ThreadVisibility = "private"
		}
		if perm == "release" || perm == "upload" {
			// Show whether the actor holds the role capability, noting sign-off condition separately.
			t.SignedOff = false
		}
		dec := e.Evaluate(ctx, Request{
			Actors: []Actor{actor},
			Action: perm,
			Target: t,
		})
		row := EffectivePermission{
			Permission: perm,
			Scope:      scope,
			Effect:     dec.Effect,
			Allowed:    dec.Effect == EffectAllow || dec.Effect == EffectReadOnly || dec.Effect == EffectMetadataOnly || dec.Effect == EffectRequireCard || dec.Effect == EffectRequireTwoPerson,
			NotGranted: dec.Effect == EffectDeny,
			ViaRule:    dec.Rule,
		}
		if dec.Effect == EffectRequireApproval && dec.FeishuOnly && perm == "redline.approve" {
			row.Allowed = true
			row.NotGranted = false
			row.Conditions = "feishu_only"
		}
		switch dec.Effect {
		case EffectReadOnly:
			row.Conditions = "read_only"
		case EffectMetadataOnly:
			row.Conditions = "metadata_only"
		case EffectRequireCard:
			row.Conditions = "card:" + dec.CardKind
		case EffectRequireTwoPerson:
			row.Conditions = "two_person:" + string(dec.SecondRule)
			if dec.SoloFallback {
				row.Conditions += "+solo_10m"
			}
		}
		if len(dec.MatchedGrants) > 0 {
			g := dec.MatchedGrants[0]
			row.SourceGrant = &g
		}
		out = append(out, row)
	}
	return out
}

func targetForScope(scope string) Target {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = ScopeAll
	}
	t := Target{Scope: scope}
	if pid, ok := strings.CutPrefix(scope, "project:"); ok {
		t.ProjectID = pid
	} else if did, ok := strings.CutPrefix(scope, "department:"); ok {
		t.DepartmentID = did
	}
	return t
}

func collectActorProjects(actor Actor, nowMs int64) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(pid string) {
		if pid == "" {
			return
		}
		if _, ok := seen[pid]; ok {
			return
		}
		seen[pid] = struct{}{}
		out = append(out, pid)
	}
	for _, pid := range actor.ProjectIDs {
		add(pid)
	}
	for _, g := range actor.Roles {
		if IsExpiredGrant(g, nowMs) {
			continue
		}
		if pid, ok := strings.CutPrefix(g.Scope, "project:"); ok {
			add(pid)
		}
		if deptID, ok := strings.CutPrefix(g.Scope, "department:"); ok {
			for _, pid := range actor.DeptProjectIDs[deptID] {
				add(pid)
			}
		}
	}
	slices.Sort(out)
	return out
}

func actorLeadsProject(actor Actor, projectID string, nowMs int64) bool {
	for _, g := range actor.Roles {
		if IsExpiredGrant(g, nowMs) {
			continue
		}
		if g.Role == RoleLead && (g.Scope == ScopeAll || g.Scope == "project:"+projectID) {
			return true
		}
		if g.Role == RoleDeptLead {
			if deptID, ok := strings.CutPrefix(g.Scope, "department:"); ok {
				if slices.Contains(actor.DeptProjectIDs[deptID], projectID) {
					return true
				}
			}
		}
	}
	return false
}

func projectScopedCatalog() []string {
	out := make([]string, 0, len(projectScopedActions))
	for _, perm := range canonicalPermissionCatalog {
		if _, ok := projectScopedActions[perm]; ok {
			out = append(out, perm)
		}
	}
	return out
}
