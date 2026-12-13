package ledger

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// GetKillSwitch loads the current P13 kill switch state from internal/settings (never querying
// `hub_setting` directly), refreshes the atomic cache, and returns the exact active scope.
func (s *Service) GetKillSwitch(ctx context.Context) (KillSwitchStatus, error) {
	cfg, err := settings.Get[settings.KillSwitchConfig](ctx, s.settings, settings.KeyKillSwitch)
	if err != nil {
		return KillSwitchStatus{}, fmt.Errorf("ledger: read kill_switch: %w", err)
	}
	st := killSwitchFromConfig(cfg)
	s.ksCache.Store(&st)
	return st, nil
}

// SetKillSwitch toggles the P13 kill switch through internal/settings (audited `setting.changed` +
// `kill_switch.changed`, plus `emergency.action` on mobile/H5 per §3.15).
//
// Role & re-auth rules (Master Plan 2.1 P13, R29, R36, admin.proto):
//   - Enabling, or disabling a project/member scope: requires admin or super_admin.
//   - Disabling scope `all`: requires super_admin (`permission_denied/super_admin_only`).
//   - From mobile/H5: requires fresh re-authentication (`unauthenticated/reauth_required`).
func (s *Service) SetKillSwitch(ctx context.Context, in SetKillSwitchInput) (KillSwitchStatus, error) {
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" {
		return KillSwitchStatus{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}

	reauthMethod := strings.TrimSpace(in.ReauthMethod)
	if api.IsMobileOrH5Client(in.ClientKind) {
		if reauthMethod == "" {
			if proof, ok := api.ReauthProofFromContext(ctx); ok && proof.Method != "" {
				reauthMethod = proof.Method
			}
		}
		if reauthMethod == "" {
			return KillSwitchStatus{}, newError(ErrReauthRequired, "mobile or H5 kill switch action requires fresh re-authentication", nil)
		}
	}

	grants, err := s.resolveGrants(ctx, actorID, in.Roles)
	if err != nil {
		return KillSwitchStatus{}, fmt.Errorf("ledger: resolve roles for %s: %w", actorID, err)
	}
	hubRoles := hubRolesFromGrants(grants)

	scope := strings.TrimSpace(in.Scope)
	if in.On && scope == "" {
		scope = "all"
	}

	cfg := settings.KillSwitchConfig{
		On:                 in.On,
		Scope:              scope,
		IncludeBuildIntake: in.On && in.IncludeBuildIntake,
		Reason:             strings.TrimSpace(in.Reason),
	}
	rawJSON, err := json.Marshal(cfg)
	if err != nil {
		return KillSwitchStatus{}, fmt.Errorf("ledger: marshal kill switch: %w", err)
	}

	res, err := s.settings.Set(ctx, settings.SetInput{
		Key:       settings.KeyKillSwitch,
		ValueJSON: string(rawJSON),
		ActorID:   actorID,
		Roles:     hubRoles,
		Confirm:   true,
	})
	if err != nil {
		return KillSwitchStatus{}, err
	}

	var saved settings.KillSwitchConfig
	if err := json.Unmarshal([]byte(res.Entry.ValueJSON), &saved); err != nil {
		return KillSwitchStatus{}, fmt.Errorf("ledger: decode saved kill switch: %w", err)
	}
	st := killSwitchFromConfig(saved)
	s.ksCache.Store(&st)

	// Per Dev Plan §3.15: every mobile/H5 emergency action writes an additional `emergency.action` audit row.
	if api.IsMobileOrH5Client(in.ClientKind) && s.audit != nil {
		if err := s.store.Tx(ctx, func(w *store.Writer) error {
			return s.audit.AppendTx(ctx, w, AuditEvent{
				Actor:  actorID,
				Action: "emergency.action",
				Target: "AdminService.KillSwitch",
				Details: map[string]any{
					"method":               "AdminService.KillSwitch",
					"platform":             string(in.ClientKind),
					"device":               in.DeviceID,
					"reauth_kind":          reauthMethod,
					"on":                   st.On,
					"scope":                st.Scope,
					"include_build_intake": st.IncludeBuildIntake,
				},
			})
		}); err != nil {
			return KillSwitchStatus{}, fmt.Errorf("ledger: audit emergency.action: %w", err)
		}
	}

	if s.onKS != nil {
		s.onKS(ctx, st)
	}
	return st, nil
}

// IsAutomationIntakePaused reports whether P13 kill switch currently pauses automation intake.
// Call with no arguments for hub-wide/any-active check, or pass a project/member scope
// (e.g. "project:prj_1", "prj_1", or "member:mem_1").
func (s *Service) IsAutomationIntakePaused(scope ...string) bool {
	return s.matchesKillSwitch(false, scope...)
}

// IsUnattendedPaused reports whether P13 kill switch currently pauses unattended runs.
func (s *Service) IsUnattendedPaused(scope ...string) bool {
	return s.matchesKillSwitch(false, scope...)
}

// IsOptionalBuildPaused reports whether P13 kill switch currently pauses optional build intake
// (true ONLY when kill switch is ON AND IncludeBuildIntake is true for the matching scope).
func (s *Service) IsOptionalBuildPaused(scope ...string) bool {
	return s.matchesKillSwitch(true, scope...)
}

// KillSwitchChecker returns a scope-aware callback compatible with turns.KillSwitchChecker
// and relay.KillSwitchChecker (`func(ctx context.Context, projectID string) bool`).
func (s *Service) KillSwitchChecker() func(ctx context.Context, projectID string) bool {
	return func(_ context.Context, projectID string) bool {
		if projectID == "" {
			return s.IsUnattendedPaused()
		}
		return s.IsUnattendedPaused("project:" + projectID)
	}
}

func (s *Service) matchesKillSwitch(requireBuildIntake bool, scope ...string) bool {
	p := s.ksCache.Load()
	if p == nil || !p.On {
		return false
	}
	if requireBuildIntake && !p.IncludeBuildIntake {
		return false
	}
	if len(scope) == 0 || strings.TrimSpace(scope[0]) == "" {
		return true
	}
	want := strings.TrimSpace(scope[0])
	if p.Scope == "all" || p.Scope == want {
		return true
	}
	if id, ok := strings.CutPrefix(p.Scope, "project:"); ok && id == want {
		return true
	}
	if id, ok := strings.CutPrefix(p.Scope, "member:"); ok && id == want {
		return true
	}
	return false
}

func killSwitchFromConfig(cfg settings.KillSwitchConfig) KillSwitchStatus {
	return KillSwitchStatus{
		On:                 cfg.On,
		Scope:              cfg.Scope,
		IncludeBuildIntake: cfg.IncludeBuildIntake,
		Reason:             cfg.Reason,
		UpdatedBy:          cfg.UpdatedBy,
		UpdatedAt:          cfg.UpdatedAt,
	}
}
