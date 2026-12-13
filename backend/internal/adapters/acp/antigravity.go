package acp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	connect "connectrpc.com/connect/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
)

// ErrTermsNotAccepted is returned when an Antigravity (or other terms-gated ACP) provider account
// has not passed the Q22 pre-launch vendor terms check via `providers.Service.RecordTermsCheck`.
var ErrTermsNotAccepted = errors.New("acp: vendor terms check not accepted")

// ReasonTermsNotAccepted is the canonical lower_snake wire reason for Q22 terms-gate refusals.
const ReasonTermsNotAccepted = "terms_not_accepted"

// AgentProfile describes a concrete ACP-speaking coding agent binary and its operational gates
// (Master Plan 3.5, C5.4, WP-303).
type AgentProfile struct {
	Name              string   // e.g. "antigravity", "opencode", "goose", "qwen-code", "copilot-cli"
	Binary            string   // executable name or path (e.g. "agy")
	Args              []string // arguments to start ACP stdio mode (e.g. ["acp"])
	RequireTermsCheck bool     // true for Antigravity (Q22 pre-launch vendor terms check)
	Needs16GB         bool     // Master Plan C5.4: true only when measured peak RSS exceeds lean shared-slot line (~0.45 GB)
}

// AntigravityProfile returns the canonical ACP profile for Antigravity (`agy acp`), enforcing
// the Q22 vendor terms check pre-launch checklist gate before any session can start.
func AntigravityProfile() AgentProfile {
	return AgentProfile{
		Name:              "antigravity",
		Binary:            "agy",
		Args:              []string{"acp"},
		RequireTermsCheck: true,
		Needs16GB:         false,
	}
}

// OpenCodeProfile returns the ACP profile for OpenCode.
func OpenCodeProfile() AgentProfile {
	return AgentProfile{
		Name:   "opencode",
		Binary: "opencode",
		Args:   []string{"acp"},
	}
}

// GooseProfile returns the ACP profile for Goose.
func GooseProfile() AgentProfile {
	return AgentProfile{
		Name:   "goose",
		Binary: "goose",
		Args:   []string{"acp"},
	}
}

// QwenCodeProfile returns the ACP profile for Qwen Code.
func QwenCodeProfile() AgentProfile {
	return AgentProfile{
		Name:   "qwen-code",
		Binary: "qwen",
		Args:   []string{"--acp"},
	}
}

// CopilotCLIProfile returns the ACP profile for GitHub Copilot CLI ACP mode.
func CopilotCLIProfile() AgentProfile {
	return AgentProfile{
		Name:   "copilot-cli",
		Binary: "copilot",
		Args:   []string{"--acp"},
	}
}

// IsAntigravity reports whether the agent profile, vendor, or binary identifies Antigravity.
func IsAntigravity(agentName, vendor, binary string, args []string) bool {
	for _, s := range []string{agentName, vendor} {
		n := strings.ToLower(strings.TrimSpace(s))
		if n == "antigravity" || n == "agy" || strings.Contains(n, "antigravity") {
			return true
		}
	}
	bin := strings.ToLower(strings.TrimSpace(binary))
	if bin == "agy" || strings.HasSuffix(bin, "/agy") {
		return true
	}
	if strings.Contains(bin, "antigravity") {
		return true
	}
	_ = args
	return false
}

// ProvidersTermsGate adapts `*providers.Service` into a `TermsCheckGate` that enforces the Q22
// pre-launch checklist rule for Antigravity provider accounts (Master Plan 10.5, WP-303):
// an account passes ONLY after `RecordTermsCheck` has been recorded (and is not past an expired
// re-check deadline) in the pre-launch checklist.
func ProvidersTermsGate(svc *providers.Service) TermsCheckGate {
	return &providersTermsGate{
		svc: svc,
		now: time.Now,
	}
}

type providersTermsGate struct {
	svc *providers.Service
	now func() time.Time
}

func (g *providersTermsGate) VerifyTermsChecked(ctx context.Context, accountID string) error {
	if g.svc == nil {
		return adapters.NewError(
			ErrTermsNotAccepted,
			connect.CodeFailedPrecondition,
			ReasonTermsNotAccepted,
			"Antigravity vendor terms check service is not configured",
			nil,
		)
	}
	id := strings.TrimSpace(accountID)
	if id == "" {
		return adapters.NewError(
			ErrTermsNotAccepted,
			connect.CodeFailedPrecondition,
			ReasonTermsNotAccepted,
			"Antigravity requires a provider account with a recorded vendor terms check (RecordTermsCheck)",
			nil,
		)
	}

	acc, err := g.svc.GetProviderAccount(ctx, id)
	if err != nil {
		return adapters.NewError(
			ErrTermsNotAccepted,
			connect.CodeFailedPrecondition,
			ReasonTermsNotAccepted,
			fmt.Sprintf("Antigravity provider account %q could not be verified for vendor terms check", id),
			err,
		)
	}

	if !termsCheckRecordedAndValid(acc, g.now().UTC().UnixMilli()) {
		return adapters.NewError(
			ErrTermsNotAccepted,
			connect.CodeFailedPrecondition,
			ReasonTermsNotAccepted,
			fmt.Sprintf("Antigravity provider account %q cannot run until vendor terms check passes via RecordTermsCheck (Q22 pre-launch checklist)", id),
			nil,
		)
	}

	// Cross-check the Q22 pre-launch checklist entry to ensure the account is recorded there too.
	items, err := g.svc.PrelaunchTermsChecklist(ctx)
	if err != nil {
		return adapters.NewError(
			ErrTermsNotAccepted,
			connect.CodeFailedPrecondition,
			ReasonTermsNotAccepted,
			"failed to verify pre-launch vendor terms checklist",
			err,
		)
	}
	for _, item := range items {
		if item.AccountID == id {
			if item.State == providers.TermsRecorded && item.Check != nil {
				return nil
			}
			break
		}
	}
	return adapters.NewError(
		ErrTermsNotAccepted,
		connect.CodeFailedPrecondition,
		ReasonTermsNotAccepted,
		fmt.Sprintf("Antigravity provider account %q is not marked recorded in the Q22 pre-launch terms checklist", id),
		nil,
	)
}

func termsCheckRecordedAndValid(acc providers.ProviderAccount, nowMs int64) bool {
	if acc.TermsCheckState != providers.TermsRecorded || acc.TermsCheck == nil {
		return false
	}
	tc := acc.TermsCheck
	if strings.TrimSpace(tc.Vendor) == "" ||
		strings.TrimSpace(tc.Plan) == "" ||
		strings.TrimSpace(tc.Use) == "" ||
		strings.TrimSpace(tc.CheckedOn) == "" ||
		strings.TrimSpace(tc.Link) == "" {
		return false
	}
	if tc.NeedsRecheckBy != nil && nowMs > *tc.NeedsRecheckBy {
		return false
	}
	return true
}

// NewAntigravityAdapter constructs an ACP Adapter pre-configured for Antigravity (`agy acp`)
// with the Q22 vendor terms check gate mandatory.
func NewAntigravityAdapter(cfg Config) *Adapter {
	prof := AntigravityProfile()
	if strings.TrimSpace(cfg.Binary) != "" {
		prof.Binary = strings.TrimSpace(cfg.Binary)
	}
	if len(cfg.Args) > 0 {
		prof.Args = append([]string(nil), cfg.Args...)
	}
	if cfg.Agent.Name != "" {
		prof.Name = cfg.Agent.Name
	}
	prof.RequireTermsCheck = true
	prof.Needs16GB = cfg.Agent.Needs16GB
	cfg.Agent = prof
	return NewAdapter(cfg)
}
