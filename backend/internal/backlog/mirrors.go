package backlog

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// MirrorTableNumber identifies one of Feishu Base Tables 9–14 mirrored through the outbox
// (Dev Plan §13, Master Plan Part 20 C25 & C34, WP-126).
type MirrorTableNumber int

const (
	// Table9Backlog mirrors backlog items and board cards (Backlog / Tasks).
	Table9Backlog MirrorTableNumber = 9
	// Table10RunsThreads mirrors shared runs/threads and C11 audit summaries (never private threads).
	Table10RunsThreads MirrorTableNumber = 10
	// Table11BuildsReleases mirrors build jobs, test summaries, and signed releases.
	Table11BuildsReleases MirrorTableNumber = 11
	// Table12Decisions mirrors pinned architectural and product decisions.
	Table12Decisions MirrorTableNumber = 12
	// Table13DailyLogReports mirrors daily log entries, morning briefs, and scheduled reports.
	Table13DailyLogReports MirrorTableNumber = 13
	// Table14RisksApprovals mirrors risks and Feishu red-line approval references.
	Table14RisksApprovals MirrorTableNumber = 14
)

// Default table identifiers inside a project's Feishu Base app when custom table IDs are not
// explicitly configured via BaseTableMap.
const (
	DefaultTable9ID  = "tbl_9_backlog"
	DefaultTable10ID = "tbl_10_runs_threads"
	DefaultTable11ID = "tbl_11_builds_releases"
	DefaultTable12ID = "tbl_12_decisions"
	DefaultTable13ID = "tbl_13_daily_log_reports"
	DefaultTable14ID = "tbl_14_risks_approvals"
)

// DefaultTableID returns the canonical default table ID for tbl (9..14).
func DefaultTableID(tbl MirrorTableNumber) string {
	switch tbl {
	case Table9Backlog:
		return DefaultTable9ID
	case Table10RunsThreads:
		return DefaultTable10ID
	case Table11BuildsReleases:
		return DefaultTable11ID
	case Table12Decisions:
		return DefaultTable12ID
	case Table13DailyLogReports:
		return DefaultTable13ID
	case Table14RisksApprovals:
		return DefaultTable14ID
	default:
		return ""
	}
}

// Valid reports whether tbl is one of Feishu Base tables 9..14.
func (t MirrorTableNumber) Valid() bool {
	return t >= Table9Backlog && t <= Table14RisksApprovals
}

// BaseTableMap configures the Feishu Base app token and Tables 9–14 table IDs for a project.
type BaseTableMap struct {
	AppToken            string
	BacklogTableID      string // Table 9: Backlog / Tasks
	RunsThreadsTableID  string // Table 10: Runs / Threads & Audit Summaries
	BuildsTableID       string // Table 11: Builds / Releases
	DecisionsTableID    string // Table 12: Decisions
	DailyLogTableID     string // Table 13: Daily Log / Reports
	RisksApprovalsTable string // Table 14: Risks / Approvals
}

// TableIDFor resolves the configured table ID for tbl, falling back to DefaultTableID(tbl).
func (m BaseTableMap) TableIDFor(tbl MirrorTableNumber) string {
	switch tbl {
	case Table9Backlog:
		if m.BacklogTableID != "" {
			return m.BacklogTableID
		}
	case Table10RunsThreads:
		if m.RunsThreadsTableID != "" {
			return m.RunsThreadsTableID
		}
	case Table11BuildsReleases:
		if m.BuildsTableID != "" {
			return m.BuildsTableID
		}
	case Table12Decisions:
		if m.DecisionsTableID != "" {
			return m.DecisionsTableID
		}
	case Table13DailyLogReports:
		if m.DailyLogTableID != "" {
			return m.DailyLogTableID
		}
	case Table14RisksApprovals:
		if m.RisksApprovalsTable != "" {
			return m.RisksApprovalsTable
		}
	}
	return DefaultTableID(tbl)
}

// MirrorSchema describes a Base mirror table's canonical schema metadata (Tables 9–14).
type MirrorSchema struct {
	TableNumber    MirrorTableNumber
	Name           string
	DefaultTableID string
	PrimaryKeyCol  string
	RequiredCols   []string
	BotOwnedCols   []string
}

// AllMirrorSchemas returns the canonical schemas for Feishu Base Tables 9–14.
func AllMirrorSchemas() []MirrorSchema {
	return []MirrorSchema{
		{
			TableNumber:    Table9Backlog,
			Name:           "backlog_tasks",
			DefaultTableID: DefaultTable9ID,
			PrimaryKeyCol:  FieldGHItemID,
			RequiredCols:   []string{FieldGHItemID, FieldGHKey, FieldTitle, FieldColumn, FieldSortKey},
			BotOwnedCols:   []string{FieldGHItemID, FieldGHProjectID, FieldGHKey, FieldGHVersion, FieldGHSyncState, FieldGHProgress, FieldGHThreadStatus, FieldGHBuildStatus, FieldGHRunCount, FieldGHPRURL, FieldGHUpdatedAt},
		},
		{
			TableNumber:    Table10RunsThreads,
			Name:           "runs_threads",
			DefaultTableID: DefaultTable10ID,
			PrimaryKeyCol:  "gh_entity_id",
			RequiredCols:   []string{"gh_entity_id", "record_kind", "project_id", "title", "status"},
			BotOwnedCols:   []string{"gh_entity_id", "record_kind", "project_id", "status", "backend", "turns_count", "updated_at"},
		},
		{
			TableNumber:    Table11BuildsReleases,
			Name:           "builds_releases",
			DefaultTableID: DefaultTable11ID,
			PrimaryKeyCol:  "gh_job_id",
			RequiredCols:   []string{"gh_job_id", "project_id", "kind", "state", "route"},
			BotOwnedCols:   []string{"gh_job_id", "project_id", "thread_id", "kind", "state", "route", "ran_on", "build_number", "signing_summary", "tests_passed", "tests_failed", "duration_ms", "completed_at"},
		},
		{
			TableNumber:    Table12Decisions,
			Name:           "decisions",
			DefaultTableID: DefaultTable12ID,
			PrimaryKeyCol:  "gh_decision_id",
			RequiredCols:   []string{"gh_decision_id", "project_id", "title", "summary", "decided_by"},
			BotOwnedCols:   []string{"gh_decision_id", "project_id", "thread_id", "decided_at"},
		},
		{
			TableNumber:    Table13DailyLogReports,
			Name:           "daily_log_reports",
			DefaultTableID: DefaultTable13ID,
			PrimaryKeyCol:  "gh_entry_id",
			RequiredCols:   []string{"gh_entry_id", "project_id", "day", "kind", "summary"},
			BotOwnedCols:   []string{"gh_entry_id", "project_id", "day", "kind", "ref", "doc_url", "created_at"},
		},
		{
			TableNumber:    Table14RisksApprovals,
			Name:           "risks_approvals",
			DefaultTableID: DefaultTable14ID,
			PrimaryKeyCol:  "gh_approval_id",
			RequiredCols:   []string{"gh_approval_id", "project_id", "category", "state", "title"},
			BotOwnedCols:   []string{"gh_approval_id", "project_id", "origin_id", "feishu_instance", "state", "deadline", "updated_at"},
		},
	}
}

// ---------- Typed Row Schemas for Feishu Base Tables 9–14 ----------

// Table 9: Backlog / Tasks mirror row.
type BacklogMirrorRow struct {
	ItemID         string
	ProjectID      string
	Key            string
	Title          string
	Column         string
	SortKey        string
	Version        int64
	SyncState      SyncState
	Fields         map[string]any
	FeishuRecordID string
	UpdatedBy      string
	UpdatedAt      int64
}

// ToBaseFields converts a BacklogMirrorRow into a Feishu Base Table 9 field map.
func (r BacklogMirrorRow) ToBaseFields() map[string]any {
	out := cloneMap(r.Fields)
	if r.Title != "" {
		out[FieldTitle] = r.Title
	}
	if r.Column != "" {
		out[FieldColumn] = r.Column
	}
	if r.SortKey != "" {
		out[FieldSortKey] = r.SortKey
	}
	out[FieldGHItemID] = r.ItemID
	out[FieldGHProjectID] = r.ProjectID
	if r.Key != "" {
		out[FieldGHKey] = r.Key
	}
	out[FieldGHVersion] = r.Version
	out[FieldGHSyncState] = string(r.SyncState)
	if r.UpdatedBy != "" {
		out["updated_by"] = r.UpdatedBy
	}
	if r.UpdatedAt > 0 {
		out[FieldGHUpdatedAt] = r.UpdatedAt
	}
	return out
}

// Table 10a: Runs / Threads mirror row. Private threads (`Visibility == "private"`) are strictly
// refused before planning (AGENTS.md §3, Master Plan C34).
type RunThreadMirrorRow struct {
	EntityID       string // thr_... or run_...
	RecordKind     string // "thread" | "run"
	ProjectID      string
	Visibility     string // must NOT be "private"
	Title          string
	Status         string
	Backend        string
	InitiatorID    string
	TurnsCount     int
	Summary        string
	DeepLink       string
	UpdatedAt      int64
	FeishuRecordID string
}

// Table 10b: Audit summary mirror row (Master Plan C11, C34: hourly audit summaries to Base table 10;
// never includes secret values or private-thread text).
type AuditSummaryMirrorRow struct {
	BatchID        string
	ProjectID      string
	FromSeq        int64
	ToSeq          int64
	RecordCount    int
	ChainHeadHex   string
	Summary        string
	GeneratedAt    int64
	FeishuRecordID string
}

// Table 11: Builds / Releases mirror row.
type BuildReleaseMirrorRow struct {
	JobID          string
	ProjectID      string
	ThreadID       string
	Visibility     string // must NOT be "private"
	Kind           string
	State          string
	Route          string
	RanOn          string
	BuildNumber    int64
	AppVersion     string
	SigningSummary string
	TestsPassed    int
	TestsFailed    int
	DurationMs     int64
	ArtifactURL    string
	CompletedAt    int64
	FeishuRecordID string
}

// Table 12: Decisions mirror row.
type DecisionMirrorRow struct {
	DecisionID     string
	ProjectID      string
	ThreadID       string
	Visibility     string // must NOT be "private"
	Title          string
	Summary        string
	DecidedBy      string
	DecidedAt      int64
	Stage          string
	Status         string
	DeepLink       string
	FeishuRecordID string
}

// Table 13: Daily Log / Reports mirror row.
type DailyLogReportMirrorRow struct {
	EntryID        string
	ProjectID      string
	Day            string // YYYY-MM-DD
	Kind           string // "daily_log" | "morning_brief" | "evening_handoff" | "weekly_report"
	Ref            string
	Title          string
	Summary        string
	DocURL         string
	CreatedAt      int64
	FeishuRecordID string
}

// Table 14: Risks / Approvals mirror row.
type RiskApprovalMirrorRow struct {
	ApprovalID     string
	ProjectID      string
	OriginID       string
	Category       string // red-line category or risk category
	FeishuInstance string
	Severity       string
	State          string // requested | approved | rejected | expired | open | mitigated
	Title          string
	Summary        string
	RequesterID    string
	Deadline       int64
	UpdatedAt      int64
	FeishuRecordID string
}

// BaseWritePayload is the JSON payload stored in `side_effect.payload_blob` for
// `outbox.KindFeishuBaseWrite`. It supports BacklogService sync, Base Tables 9–14 mirrors, and
// direct MCP `feishu.base.write` intents under one unified executor.
type BaseWritePayload struct {
	AppToken       string            `json:"app_token,omitempty"`
	TableID        string            `json:"table_id,omitempty"`
	TableNumber    MirrorTableNumber `json:"table_number,omitempty"`
	Operation      string            `json:"operation"` // create | update | upsert | delete | move
	RecordID       string            `json:"record_id,omitempty"`
	AsUser         bool              `json:"as_user,omitempty"`
	InitiatorID    string            `json:"initiator_id,omitempty"`
	BacklogItemID  string            `json:"backlog_item_id,omitempty"`
	ProjectID      string            `json:"project_id,omitempty"`
	ItemKey        string            `json:"item_key,omitempty"`
	ItemVersion    int64             `json:"version,omitempty"`
	CardVersion    int64             `json:"card_version,omitempty"`
	ColumnKey      string            `json:"column_key,omitempty"`
	SortKey        string            `json:"sort_key,omitempty"`
	FeishuBaseApp  string            `json:"feishu_base_app,omitempty"`
	FeishuRecordID string            `json:"feishu_record_id,omitempty"`
	Fields         map[string]any    `json:"fields,omitempty"`
}

func (p BaseWritePayload) effectiveAppToken() string {
	if p.AppToken != "" {
		return p.AppToken
	}
	return p.FeishuBaseApp
}

func (p BaseWritePayload) effectiveRecordID() string {
	if p.RecordID != "" {
		return p.RecordID
	}
	return p.FeishuRecordID
}

// MirrorWriteInput plans a scrubbed Feishu Base Tables 9–14 mirror write atomically through outbox.
type MirrorWriteInput struct {
	ProjectID      string
	Table          MirrorTableNumber
	RecordKey      string // logical key for per-record outbox ordering (e.g. job_id, decision_id)
	FeishuRecordID string // existing record_id for update; empty creates a new record
	Fields         map[string]any
	AsUser         bool   // false (default) => --as bot; true => --as user (human-authored)
	InitiatorID    string // member_id (required when AsUser == true) or "system"
	OriginKind     string // e.g. "backlog", "run", "build_job", "decision", "report", "approval", "audit"
	OriginID       string
	ThreadID       string
	IdempotencyKey string
}

// PlanMirrorWrite scrubs fields with feishu.OutputFilter and plans a `KindFeishuBaseWrite` intent
// into the outbox inside its own store transaction (returning ErrPrivateThread if visibility is private).
func (s *Service) PlanMirrorWrite(ctx context.Context, in MirrorWriteInput) (outbox.SideEffect, error) {
	var se outbox.SideEffect
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var err error
		se, err = s.PlanMirrorWriteTx(ctx, w, in)
		return err
	})
	return se, err
}

// PlanMirrorWriteTx scrubs fields with feishu.OutputFilter and plans a `KindFeishuBaseWrite` intent
// inside the caller's existing store.Writer transaction.
func (s *Service) PlanMirrorWriteTx(ctx context.Context, w *store.Writer, in MirrorWriteInput) (outbox.SideEffect, error) {
	if s.outbox == nil {
		return outbox.SideEffect{}, newError(ErrFeishuUnreachable, "outbox engine not configured", nil)
	}
	if !in.Table.Valid() {
		return outbox.SideEffect{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid Base mirror table %d (want 9..14)", in.Table), nil)
	}
	if strings.TrimSpace(in.ProjectID) == "" {
		return outbox.SideEffect{}, newError(ErrInvalidArgument, "project_id is required for Base mirror write", nil)
	}
	if strings.TrimSpace(in.RecordKey) == "" {
		return outbox.SideEffect{}, newError(ErrInvalidArgument, "record_key is required for Base mirror write", nil)
	}
	if in.AsUser && (strings.TrimSpace(in.InitiatorID) == "" || in.InitiatorID == "system") {
		return outbox.SideEffect{}, newError(ErrInvalidArgument, "as_user mirror write requires a non-system initiator_id", nil)
	}

	tblMap, err := s.resolveProjectTablesTx(ctx, w, in.ProjectID)
	if err != nil {
		return outbox.SideEffect{}, err
	}
	if tblMap.AppToken == "" {
		return outbox.SideEffect{}, newError(ErrInvalidArgument, fmt.Sprintf("project %q has no feishu_base_app configured", in.ProjectID), nil)
	}

	// Scrub every field string value through feishu.OutputFilter before storing in the outbox.
	scrubbedFields, _ := s.filter.FilterMap(normalizeMap(cloneMap(in.Fields)))
	tableID := tblMap.TableIDFor(in.Table)

	op := "create"
	if in.FeishuRecordID != "" {
		op = "update"
	}
	initiator := in.InitiatorID
	if initiator == "" {
		initiator = "system"
	}
	originKind := in.OriginKind
	if originKind == "" {
		originKind = "mirror"
	}
	originID := in.OriginID
	if originID == "" {
		originID = in.RecordKey
	}

	payloadBytes, err := json.Marshal(BaseWritePayload{
		AppToken:    tblMap.AppToken,
		TableID:     tableID,
		TableNumber: in.Table,
		Operation:   op,
		RecordID:    in.FeishuRecordID,
		AsUser:      in.AsUser,
		InitiatorID: initiator,
		ProjectID:   in.ProjectID,
		Fields:      scrubbedFields,
	})
	if err != nil {
		return outbox.SideEffect{}, fmt.Errorf("backlog: marshal mirror payload: %w", err)
	}

	target := fmt.Sprintf("base:%s:t%d:%s", tblMap.AppToken, in.Table, in.RecordKey)
	return s.outbox.Plan(ctx, w, outbox.PlanRequest{
		OriginKind:  originKind,
		OriginID:    originID,
		ThreadID:    in.ThreadID,
		InitiatorID: initiator,
		Kind:        outbox.KindFeishuBaseWrite,
		Target:      target,
		IdemKey:     in.IdempotencyKey,
		Payload:     payloadBytes,
	})
}

// PlanTable10RunThreadMirror plans a scrubbed Table 10 mirror write for a shared thread or run
// (`--as bot`). Private threads are strictly refused (AGENTS.md §3, Master Plan C34).
func (s *Service) PlanTable10RunThreadMirror(ctx context.Context, row RunThreadMirrorRow, idemKey string) (outbox.SideEffect, error) {
	if strings.EqualFold(strings.TrimSpace(row.Visibility), "private") {
		return outbox.SideEffect{}, newError(ErrPrivateThread, "private threads are never mirrored to Feishu Base", nil)
	}
	kind := row.RecordKind
	if kind == "" {
		kind = "thread"
	}
	fields := map[string]any{
		"gh_entity_id": row.EntityID,
		"record_kind":  kind,
		"project_id":   row.ProjectID,
		"title":        row.Title,
		"status":       row.Status,
		"backend":      row.Backend,
		"initiator_id": row.InitiatorID,
		"turns_count":  row.TurnsCount,
		"summary":      row.Summary,
		"deep_link":    row.DeepLink,
		"updated_at":   row.UpdatedAt,
	}
	return s.PlanMirrorWrite(ctx, MirrorWriteInput{
		ProjectID:      row.ProjectID,
		Table:          Table10RunsThreads,
		RecordKey:      row.EntityID,
		FeishuRecordID: row.FeishuRecordID,
		Fields:         fields,
		AsUser:         false, // Guild Hall progress/status mirror uses --as bot
		InitiatorID:    "system",
		OriginKind:     kind,
		OriginID:       row.EntityID,
		IdempotencyKey: idemKey,
	})
}

// PlanTable10AuditSummaryMirror plans a scrubbed Table 10 audit summary mirror write (`--as bot`, C11).
func (s *Service) PlanTable10AuditSummaryMirror(ctx context.Context, row AuditSummaryMirrorRow, idemKey string) (outbox.SideEffect, error) {
	fields := map[string]any{
		"gh_entity_id":   row.BatchID,
		"record_kind":    "audit_summary",
		"project_id":     row.ProjectID,
		"from_seq":       row.FromSeq,
		"to_seq":         row.ToSeq,
		"record_count":   row.RecordCount,
		"chain_head_hex": row.ChainHeadHex,
		"summary":        row.Summary,
		"generated_at":   row.GeneratedAt,
	}
	return s.PlanMirrorWrite(ctx, MirrorWriteInput{
		ProjectID:      row.ProjectID,
		Table:          Table10RunsThreads,
		RecordKey:      row.BatchID,
		FeishuRecordID: row.FeishuRecordID,
		Fields:         fields,
		AsUser:         false,
		InitiatorID:    "system",
		OriginKind:     "audit",
		OriginID:       row.BatchID,
		IdempotencyKey: idemKey,
	})
}

// PlanTable11BuildReleaseMirror plans a scrubbed Table 11 build/release mirror write (`--as bot`).
func (s *Service) PlanTable11BuildReleaseMirror(ctx context.Context, row BuildReleaseMirrorRow, idemKey string) (outbox.SideEffect, error) {
	if strings.EqualFold(strings.TrimSpace(row.Visibility), "private") {
		return outbox.SideEffect{}, newError(ErrPrivateThread, "private thread builds are never mirrored to Feishu Base", nil)
	}
	fields := map[string]any{
		"gh_job_id":       row.JobID,
		"project_id":      row.ProjectID,
		"thread_id":       row.ThreadID,
		"kind":            row.Kind,
		"state":           row.State,
		"route":           row.Route,
		"ran_on":          row.RanOn,
		"build_number":    row.BuildNumber,
		"app_version":     row.AppVersion,
		"signing_summary": row.SigningSummary,
		"tests_passed":    row.TestsPassed,
		"tests_failed":    row.TestsFailed,
		"duration_ms":     row.DurationMs,
		"artifact_url":    row.ArtifactURL,
		"completed_at":    row.CompletedAt,
	}
	return s.PlanMirrorWrite(ctx, MirrorWriteInput{
		ProjectID:      row.ProjectID,
		Table:          Table11BuildsReleases,
		RecordKey:      row.JobID,
		FeishuRecordID: row.FeishuRecordID,
		Fields:         fields,
		AsUser:         false,
		InitiatorID:    "system",
		OriginKind:     "build_job",
		OriginID:       row.JobID,
		ThreadID:       row.ThreadID,
		IdempotencyKey: idemKey,
	})
}

// PlanTable12DecisionMirror plans a scrubbed Table 12 decision mirror write (`--as user` when
// decided by a human member, `--as bot` otherwise).
func (s *Service) PlanTable12DecisionMirror(ctx context.Context, row DecisionMirrorRow, idemKey string) (outbox.SideEffect, error) {
	if strings.EqualFold(strings.TrimSpace(row.Visibility), "private") {
		return outbox.SideEffect{}, newError(ErrPrivateThread, "private thread decisions are never mirrored to Feishu Base", nil)
	}
	asUser := row.DecidedBy != "" && row.DecidedBy != "system"
	initiator := row.DecidedBy
	if initiator == "" {
		initiator = "system"
	}
	fields := map[string]any{
		"gh_decision_id": row.DecisionID,
		"project_id":     row.ProjectID,
		"thread_id":      row.ThreadID,
		"title":          row.Title,
		"summary":        row.Summary,
		"decided_by":     row.DecidedBy,
		"decided_at":     row.DecidedAt,
		"stage":          row.Stage,
		"status":         row.Status,
		"deep_link":      row.DeepLink,
	}
	return s.PlanMirrorWrite(ctx, MirrorWriteInput{
		ProjectID:      row.ProjectID,
		Table:          Table12Decisions,
		RecordKey:      row.DecisionID,
		FeishuRecordID: row.FeishuRecordID,
		Fields:         fields,
		AsUser:         asUser,
		InitiatorID:    initiator,
		OriginKind:     "decision",
		OriginID:       row.DecisionID,
		ThreadID:       row.ThreadID,
		IdempotencyKey: idemKey,
	})
}

// PlanTable13DailyLogReportMirror plans a scrubbed Table 13 daily log / report mirror write (`--as bot`).
func (s *Service) PlanTable13DailyLogReportMirror(ctx context.Context, row DailyLogReportMirrorRow, idemKey string) (outbox.SideEffect, error) {
	fields := map[string]any{
		"gh_entry_id": row.EntryID,
		"project_id":  row.ProjectID,
		"day":         row.Day,
		"kind":        row.Kind,
		"ref":         row.Ref,
		"title":       row.Title,
		"summary":     row.Summary,
		"doc_url":     row.DocURL,
		"created_at":  row.CreatedAt,
	}
	return s.PlanMirrorWrite(ctx, MirrorWriteInput{
		ProjectID:      row.ProjectID,
		Table:          Table13DailyLogReports,
		RecordKey:      row.EntryID,
		FeishuRecordID: row.FeishuRecordID,
		Fields:         fields,
		AsUser:         false,
		InitiatorID:    "system",
		OriginKind:     "report",
		OriginID:       row.EntryID,
		IdempotencyKey: idemKey,
	})
}

// PlanTable14RiskApprovalMirror plans a scrubbed Table 14 risk / approval mirror write (`--as bot`).
func (s *Service) PlanTable14RiskApprovalMirror(ctx context.Context, row RiskApprovalMirrorRow, idemKey string) (outbox.SideEffect, error) {
	fields := map[string]any{
		"gh_approval_id":  row.ApprovalID,
		"project_id":      row.ProjectID,
		"origin_id":       row.OriginID,
		"category":        row.Category,
		"feishu_instance": row.FeishuInstance,
		"severity":        row.Severity,
		"state":           row.State,
		"title":           row.Title,
		"summary":         row.Summary,
		"requester_id":    row.RequesterID,
		"deadline":        row.Deadline,
		"updated_at":      row.UpdatedAt,
	}
	return s.PlanMirrorWrite(ctx, MirrorWriteInput{
		ProjectID:      row.ProjectID,
		Table:          Table14RisksApprovals,
		RecordKey:      row.ApprovalID,
		FeishuRecordID: row.FeishuRecordID,
		Fields:         fields,
		AsUser:         false,
		InitiatorID:    "system",
		OriginKind:     "approval",
		OriginID:       row.ApprovalID,
		IdempotencyKey: idemKey,
	})
}
