package policy

import "fmt"

// BudgetWarnThresholdPercent is the warning level when an explicit non-null budget cap is set
// (Master Plan C8, WP-199). Never fires when a cap is nil (Unlimited, R50).
const BudgetWarnThresholdPercent = 80

// BudgetDecision is the outcome of evaluating nullable budgets across all scopes (R50, Q6).
type BudgetDecision struct {
	Allowed       bool
	Unlimited     bool // true when every checked scope cap is nil
	Code          ErrorCode
	Reason        string
	Message       string
	BreachedScope *BudgetScope
	Warnings      []BudgetWarning // guaranteed nil/empty when Unlimited is true
}

// EvaluateBudget evaluates nullable budget caps across thread, member, project, organization, and
// any extra scopes (R50, Q6, Dev Plan §0.2 item 26, §16.11).
//
// Invariant: when b is nil or every CapMicro pointer is nil, EvaluateBudget ALWAYS returns
// Allowed=true, Unlimited=true, Warnings=nil, and Reason="" regardless of SpentMicro.
func EvaluateBudget(b *BudgetState) BudgetDecision {
	if b == nil {
		return BudgetDecision{Allowed: true, Unlimited: true}
	}

	scopes := make([]BudgetScope, 0, 4+len(b.ExtraScopes))
	scopes = append(scopes,
		BudgetScope{ScopeKind: "thread", CapMicro: b.ThreadCapMicro, SpentMicro: b.ThreadSpentMicro},
		BudgetScope{ScopeKind: "member", CapMicro: b.MemberCapMicro, SpentMicro: b.MemberSpentMicro},
		BudgetScope{ScopeKind: "project", CapMicro: b.ProjectCapMicro, SpentMicro: b.ProjectSpentMicro},
		BudgetScope{ScopeKind: "organization", CapMicro: b.OrgCapMicro, SpentMicro: b.OrgSpentMicro},
	)
	scopes = append(scopes, b.ExtraScopes...)

	unlimited := true
	var warnings []BudgetWarning

	for i := range scopes {
		sc := scopes[i]
		// R50 / Q6: nil means Unlimited — never compare, never warn, never block.
		if sc.CapMicro == nil {
			continue
		}
		unlimited = false
		capVal := *sc.CapMicro
		if sc.SpentMicro >= capVal {
			breached := sc
			return BudgetDecision{
				Allowed:       false,
				Unlimited:     false,
				Code:          CodeResourceExhausted,
				Reason:        ReasonBudgetCap,
				Message:       fmt.Sprintf("%s budget cap reached (spent %d >= cap %d micro)", sc.ScopeKind, sc.SpentMicro, capVal),
				BreachedScope: &breached,
				Warnings:      warnings,
			}
		}
		if capVal > 0 {
			pct := (float64(sc.SpentMicro) * 100.0) / float64(capVal)
			if pct >= float64(BudgetWarnThresholdPercent) {
				warnings = append(warnings, BudgetWarning{
					ScopeKind:  sc.ScopeKind,
					ScopeID:    sc.ScopeID,
					CapMicro:   capVal,
					SpentMicro: sc.SpentMicro,
					Percent:    int(pct),
				})
			}
		}
	}

	if unlimited {
		return BudgetDecision{Allowed: true, Unlimited: true}
	}
	return BudgetDecision{
		Allowed:   true,
		Unlimited: false,
		Warnings:  warnings,
	}
}
