package reports

import (
	"context"
	"fmt"
	"strings"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// HermesProviderBinding supplies the resolved Hermes `reporter` provider credentials and model.
type HermesProviderBinding struct {
	OrgID     string
	AccountID string
	Model     string
	Effort    string
	Creds     adapters.ProviderCreds
}

// HermesProviderResolver resolves the `reporter` model binding for a project/thread without
// ever receiving sender identity (Dev Plan §0.2 item 5).
type HermesProviderResolver interface {
	ResolveReporter(ctx context.Context, projectID, threadID string) (HermesProviderBinding, error)
}

// HermesMCPTokenIssuer optionally mints an opaque per-run MCP bearer token for the `reporter` profile.
type HermesMCPTokenIssuer interface {
	IssueReporterToken(ctx context.Context, runID, projectID, threadID string) (token secrets.Secret, revoke func(), err error)
}

// HermesAdapterRunner adapts an `adapters.Adapter` (specifically `*hermes.Adapter`) onto
// `reports.ReporterRunner`, ensuring every control-plane report executes strictly as a Hermes
// `reporter`-profile run and guildd never calls a model vendor API directly (Dev Plan §0.2 item 2).
type HermesAdapterRunner struct {
	Adapter      adapters.Adapter
	Providers    HermesProviderResolver // optional
	MCPTokens    HermesMCPTokenIssuer   // optional
	MCPURL       string                 // default http://127.0.0.1:8481/mcp
	DefaultOrgID string
	DefaultModel string
}

var _ ReporterRunner = (*HermesAdapterRunner)(nil)

// Run dispatches one `reporter`-profile Hermes run and collects its text output and usage metrics.
func (r *HermesAdapterRunner) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	if r == nil || r.Adapter == nil {
		return RunResult{}, ErrRunnerUnavailable
	}

	var binding HermesProviderBinding
	if r.Providers != nil {
		b, err := r.Providers.ResolveReporter(ctx, req.ProjectID, req.ThreadID)
		if err != nil {
			return RunResult{}, fmt.Errorf("reports: resolve reporter provider binding: %w", err)
		}
		binding = b
	}
	orgID := firstNonEmpty(binding.OrgID, req.OrgID, r.DefaultOrgID, "org_default")
	model := firstNonEmpty(binding.Model, r.DefaultModel)
	effort := firstNonEmpty(binding.Effort, "low")
	mcpURL := firstNonEmpty(r.MCPURL, "http://127.0.0.1:8481/mcp")

	var (
		mcpTok    secrets.Secret
		revokeTok func()
	)
	if r.MCPTokens != nil {
		tok, rev, err := r.MCPTokens.IssueReporterToken(ctx, req.RunID, req.ProjectID, req.ThreadID)
		if err != nil {
			return RunResult{}, fmt.Errorf("reports: issue reporter MCP token: %w", err)
		}
		mcpTok = tok
		revokeTok = rev
	}
	if revokeTok != nil {
		defer revokeTok()
	}

	sessionThreadID := firstNonEmpty(req.ThreadID, req.Scope, req.RunID)
	spec := adapters.SessionSpec{
		ThreadID:        sessionThreadID,
		ProjectID:       req.ProjectID,
		OrgID:           orgID,
		Role:            DefaultReporterProfileName,
		Profile:         DefaultReporterProfileName,
		Model:           model,
		Effort:          effort,
		ProviderAccount: binding.Creds,
		MCPURL:          mcpURL,
		MCPToken:        mcpTok,
		SystemPrompt:    req.SystemPrompt,
	}

	sessRef, err := r.Adapter.EnsureSession(ctx, spec)
	if err != nil {
		return RunResult{}, fmt.Errorf("reports: ensure hermes reporter session: %w", err)
	}

	turnText := buildReporterTurnPrompt(req)
	turnID := fmt.Sprintf("%s_a%d", req.RunID, req.Attempt)
	handle, err := r.Adapter.StartTurn(ctx, sessRef, adapters.TurnInput{
		TurnID:        turnID,
		Text:          turnText,
		SystemContext: fmt.Sprintf("report_kind=%s schema_id=%s token_cap=%d attempt=%d", req.Kind, req.SchemaID, req.TokenCap, req.Attempt),
		MCPURL:        mcpURL,
		MCPToken:      mcpTok,
		Model:         model,
		Effort:        effort,
	})
	if err != nil {
		return RunResult{}, fmt.Errorf("reports: start hermes reporter run: %w", err)
	}

	var (
		deltaBuf strings.Builder
		finalTxt string
		res      = RunResult{
			ProviderAccountID: firstNonEmpty(binding.AccountID, sessRef.ProviderAccountID),
			Model:             firstNonEmpty(model, sessRef.Model),
			HermesRunID:       handle.RunID,
		}
	)

	events := r.Adapter.Events(handle)
	for {
		select {
		case <-ctx.Done():
			_ = r.Adapter.Interrupt(context.Background(), handle)
			return res, ctx.Err()
		case ev, ok := <-events:
			if !ok {
				if finalTxt != "" {
					res.RawOutput = finalTxt
				} else {
					res.RawOutput = deltaBuf.String()
				}
				return res, nil
			}
			if ev.Usage != nil {
				res.TokensIn += ev.Usage.TokensIn
				res.TokensOut += ev.Usage.TokensOut
				res.CostMicro += ev.Usage.CostMicro
				if ev.Usage.Model != "" {
					res.Model = ev.Usage.Model
				}
				if ev.Usage.AccountID != "" {
					res.ProviderAccountID = ev.Usage.AccountID
				}
			}
			switch ev.Kind {
			case "agent.text.delta":
				if t, ok := ev.Payload.(*v1.AgentText); ok && t != nil {
					deltaBuf.WriteString(t.GetText())
				}
			case "agent.text.final":
				if t, ok := ev.Payload.(*v1.AgentText); ok && t != nil {
					finalTxt = t.GetText()
				}
			case "turn.ended":
				if finalTxt != "" {
					res.RawOutput = finalTxt
				} else {
					res.RawOutput = deltaBuf.String()
				}
				if ev.Outcome != nil && strings.EqualFold(ev.Outcome.State, "failed") {
					msg := firstNonEmpty(ev.Outcome.ErrorMessage, ev.Outcome.EndReason, "hermes reporter run failed")
					return res, fmt.Errorf("reports: hermes reporter run ended failed: %s", msg)
				}
				return res, nil
			}
		}
	}
}

func buildReporterTurnPrompt(req RunRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Report kind: %s\nSchema ID: %s\nOutput token cap: %d\n\n", req.Kind, req.SchemaID, req.TokenCap)
	b.WriteString("Deterministic input JSON (computed by guildd without a model):\n")
	b.Write(req.InputJSON)
	b.WriteString("\n\nRespond with ONLY one raw JSON object matching the required output schema.")
	if strings.TrimSpace(req.ValidationFeedback) != "" {
		b.WriteString("\n\nRETRY FEEDBACK (attempt 2 of 2):\n")
		b.WriteString(req.ValidationFeedback)
	}
	return b.String()
}
