package backlog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/larkcli"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// RegisterOutbox attaches the WP-126 Feishu Base write executor and read-only checker onto reg
// for `outbox.KindFeishuBaseWrite`.
func (s *Service) RegisterOutbox(reg *outbox.Registry) error {
	if reg == nil {
		return newError(ErrInvalidArgument, "outbox registry must not be nil", nil)
	}
	if err := reg.RegisterExecutor(outbox.KindFeishuBaseWrite, outbox.ExecutorFunc(s.executeBaseWrite)); err != nil {
		return err
	}
	return reg.RegisterChecker(outbox.KindFeishuBaseWrite, outbox.CheckerFunc(s.checkBaseWrite))
}

// executeBaseWrite executes an outbox `feishu.base.write` intent via `internal/larkcli`.
// Handles:
//  1. Backlog item sync (`BacklogItemID != ""`) with pre-push 3-way conflict check so concurrent
//     Feishu Base edits are NEVER overwritten (Master Plan 4.4 step 5).
//  2. Feishu Base Tables 9–14 mirrors (scrubbed via OutputFilter, `--as bot` / `--as user`).
//  3. Direct MCP `feishu.base.write` intents.
func (s *Service) executeBaseWrite(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
	if s.larkcli == nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: newError(ErrFeishuUnreachable, "larkcli client not configured", nil)}
	}
	var p BaseWritePayload
	if err := json.Unmarshal(req.Payload, &p); err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("backlog: decode feishu.base.write payload: %w", err)}
	}

	appToken := strings.TrimSpace(p.effectiveAppToken())
	tableID := strings.TrimSpace(p.TableID)
	if tableID == "" && p.TableNumber.Valid() {
		tableID = DefaultTableID(p.TableNumber)
	}
	if tableID == "" && p.BacklogItemID != "" {
		tableID = DefaultTable9ID
	}
	if appToken == "" || tableID == "" {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: newError(ErrInvalidArgument, "app_token and table_id are required for feishu.base.write", nil)}
	}

	mode := larkcli.IdentityBot
	memberID := ""
	if p.AsUser {
		mode = larkcli.IdentityUser
		memberID = p.InitiatorID
		if memberID == "" {
			memberID = req.SideEffect.InitiatorID
		}
	}

	// Dedicated path for backlog items: reload latest local state, verify no concurrent remote
	// conflict before writing, and persist feishu_record_id + sync_base + sync_state atomically.
	if p.BacklogItemID != "" {
		return s.executeBacklogItemSync(ctx, req, p, appToken, tableID, mode, memberID)
	}

	// Generic Table 9–14 mirror or direct MCP feishu.base.write execution.
	scrubbedFields, _ := s.filter.FilterMap(normalizeMap(cloneMap(p.Fields)))
	recID := p.effectiveRecordID()
	op := strings.ToLower(strings.TrimSpace(p.Operation))
	if op == "" {
		if recID == "" {
			op = "create"
		} else {
			op = "update"
		}
	}

	var (
		rec larkcli.BaseRecord
		err error
	)
	switch op {
	case "create":
		rec, err = s.larkcli.CreateBaseRecord(ctx, larkcli.BaseWriteInput{
			AppToken:       appToken,
			TableID:        tableID,
			Fields:         scrubbedFields,
			Mode:           mode,
			MemberID:       memberID,
			IdempotencyKey: req.IdempotencyKey,
		})
	case "update", "upsert":
		if recID == "" {
			rec, err = s.larkcli.CreateBaseRecord(ctx, larkcli.BaseWriteInput{
				AppToken:       appToken,
				TableID:        tableID,
				Fields:         scrubbedFields,
				Mode:           mode,
				MemberID:       memberID,
				IdempotencyKey: req.IdempotencyKey,
			})
		} else {
			rec, err = s.larkcli.UpdateBaseRecord(ctx, larkcli.BaseWriteInput{
				AppToken:       appToken,
				TableID:        tableID,
				RecordID:       recID,
				Fields:         scrubbedFields,
				Mode:           mode,
				MemberID:       memberID,
				IdempotencyKey: req.IdempotencyKey,
			})
		}
	case "delete":
		err = s.larkcli.DeleteBaseRecord(ctx, larkcli.BaseWriteInput{
			AppToken:       appToken,
			TableID:        tableID,
			RecordID:       recID,
			Mode:           mode,
			MemberID:       memberID,
			IdempotencyKey: req.IdempotencyKey,
		})
		if err != nil {
			return outbox.ExecResult{}, classifyLarkCLIErr(err)
		}
		return outbox.ExecResult{Summary: "deleted:" + recID}, nil
	default:
		return outbox.ExecResult{}, &outbox.PermanentError{Err: newError(ErrInvalidArgument, fmt.Sprintf("unsupported base write operation %q", op), nil)}
	}
	if err != nil {
		return outbox.ExecResult{}, classifyLarkCLIErr(err)
	}
	return outbox.ExecResult{Summary: "record_id:" + rec.RecordID}, nil
}

func (s *Service) executeBacklogItemSync(
	ctx context.Context,
	req outbox.ExecRequest,
	p BaseWritePayload,
	appToken, tableID string,
	mode larkcli.IdentityMode,
	memberID string,
) (outbox.ExecResult, error) {
	// Reload latest local item and sync_base so rapid create+move+update intents reuse the
	// already-created feishu_record_id and never create duplicate remote rows.
	var (
		cur     Item
		baseEnv syncBaseEnvelope
	)
	if err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		cur, baseEnv, err = loadItemWithBaseQuery(ctx, r, p.BacklogItemID)
		return err
	}); err != nil {
		if errors.Is(err, ErrNotFound) {
			return outbox.ExecResult{}, &outbox.PermanentError{Err: err}
		}
		return outbox.ExecResult{}, err
	}

	// Never push over an unresolved Conflict state!
	if cur.SyncState == SyncStateConflict {
		return outbox.ExecResult{Summary: "skipped_conflict:" + cur.ID}, nil
	}

	recID := cur.FeishuRecordID
	if recID == "" {
		recID = p.effectiveRecordID()
	}

	col := ""
	sortKey := ""
	if cur.Card != nil {
		col = cur.Card.Column
		sortKey = cur.Card.SortKey
	}

	// Pre-push 3-way conflict check when updating an existing remote Feishu record (Master Plan 4.4
	// step 5: "If Feishu changed the same field since the last sync, the item shows 'Changed in
	// Feishu, review' and nothing is overwritten").
	localComparable := buildComparableFieldMap(cur.Fields, cur.Card)
	var remoteFastForward []string
	if recID != "" {
		remoteRec, err := s.larkcli.GetBaseRecord(ctx, larkcli.BaseGetInput{
			AppToken: appToken,
			TableID:  tableID,
			RecordID: recID,
			Mode:     larkcli.IdentityBot, // read-only pre-flight check uses bot token
		})
		if err != nil {
			s.recordSyncFailure(ctx, cur.ID, err)
			return outbox.ExecResult{}, classifyLarkCLIErr(err)
		}

		remoteComparable := extractRemoteComparableFields(remoteRec.Fields)
		baseComparable := buildBaseFieldMap(baseEnv)
		diff := ComputeThreeWayDiff(baseComparable, localComparable, remoteComparable)

		if len(diff.Conflicts) > 0 {
			// Concurrent remote edit detected! Abort remote overwrite and transition to Conflict.
			if err := s.markItemConflict(ctx, cur.ID, diff); err != nil {
				return outbox.ExecResult{}, err
			}
			return outbox.ExecResult{Summary: "conflict_detected:" + cur.ID}, nil
		}

		// Merge any non-conflicting remote-only field changes into the local snapshot we push so
		// we never clobber concurrent remote edits on disjoint fields!
		if len(diff.RemoteChangedFields) > 0 {
			localComparable = diff.Merged
			remoteFastForward = diff.RemoteChangedFields
			if cStr, ok := localComparable[FieldColumn].(string); ok && cStr != "" {
				col = cStr
			}
			if sStr, ok := localComparable[FieldSortKey].(string); ok && sStr != "" {
				sortKey = sStr
			}
		}
	}

	// Build outbound fields from the merged local state + Guild Hall mirror metadata and scrub via OutputFilter.
	outboundFields := buildOutboundBacklogFields(cur, localComparable, col, sortKey)
	scrubbedOutbound, _ := s.filter.FilterMap(outboundFields)

	var (
		remoteRec larkcli.BaseRecord
		err       error
	)
	if recID == "" {
		remoteRec, err = s.larkcli.CreateBaseRecord(ctx, larkcli.BaseWriteInput{
			AppToken:       appToken,
			TableID:        tableID,
			Fields:         scrubbedOutbound,
			Mode:           mode,
			MemberID:       memberID,
			IdempotencyKey: req.IdempotencyKey,
		})
	} else {
		remoteRec, err = s.larkcli.UpdateBaseRecord(ctx, larkcli.BaseWriteInput{
			AppToken:       appToken,
			TableID:        tableID,
			RecordID:       recID,
			Fields:         scrubbedOutbound,
			Mode:           mode,
			MemberID:       memberID,
			IdempotencyKey: req.IdempotencyKey,
		})
	}
	if err != nil {
		s.recordSyncFailure(ctx, cur.ID, err)
		return outbox.ExecResult{}, classifyLarkCLIErr(err)
	}

	// Persist confirmed feishu_record_id, updated 3-way merge base, and SyncStateSynced atomically.
	syncedAt := s.now().UTC().UnixMilli()
	var finalItem Item
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		latest, env, err := loadItemWithBaseTx(ctx, w, cur.ID)
		if err != nil {
			return err
		}

		// Update base fields to the exact scrubbed values now stored in Feishu Base.
		pushedComparable := extractRemoteComparableFields(scrubbedOutbound)
		env.BaseFields = make(map[string]any, len(pushedComparable))
		for k, v := range pushedComparable {
			switch k {
			case FieldColumn:
				if cs, ok := v.(string); ok {
					env.BaseColumn = cs
				}
			case FieldSortKey:
				if ss, ok := v.(string); ok {
					env.BaseSortKey = ss
				}
			default:
				env.BaseFields[k] = v
			}
		}
		env.Conflicts = nil
		env.LastSyncedAt = syncedAt
		env.LastError = ""
		env.ConsecFails = 0
		env.ChangedInFeishu = false

		// Apply any non-conflicting remote-only field changes pulled during pre-push check when no
		// newer local mutation moved ahead of cur.Version.
		mergedFields := cloneMap(latest.Fields)
		mergedChanged := false
		card := latest.Card
		cardChanged := false
		if len(remoteFastForward) > 0 && latest.Version == cur.Version {
			for _, k := range remoteFastForward {
				v, present := localComparable[k]
				switch k {
				case FieldColumn:
					if cs, ok := v.(string); ok && cs != "" && card != nil && card.Column != cs {
						card.Column = cs
						cardChanged = true
					}
				case FieldSortKey:
					if ss, ok := v.(string); ok && ss != "" && card != nil && card.SortKey != ss {
						card.SortKey = ss
						cardChanged = true
					}
				default:
					if !present || v == nil {
						delete(mergedFields, k)
					} else {
						mergedFields[k] = deepCloneAny(v)
					}
					mergedChanged = true
				}
			}
		}
		origCardVer := int64(0)
		if latest.Card != nil {
			origCardVer = latest.Card.Version
		}
		if cardChanged && card != nil {
			card.Version++
			if _, err := w.ExecContext(ctx, `UPDATE board_card SET column_key = ?, sort_key = ?, version = ? WHERE backlog_item_id = ?`,
				card.Column, card.SortKey, card.Version, cur.ID); err != nil {
				return fmt.Errorf("backlog: fast-forward board_card %q: %w", cur.ID, err)
			}
		}

		// Only transition to SyncStateSynced if no newer local mutation moved ahead of this sync
		// and no conflict arrived in the meantime.
		nextState := SyncStateSynced
		if latest.SyncState == SyncStateConflict {
			nextState = SyncStateConflict
		} else if latest.Version > cur.Version || (cur.Card != nil && origCardVer > cur.Card.Version) {
			nextState = SyncStatePending
		}

		baseJSON, err := encodeSyncBase(env)
		if err != nil {
			return err
		}
		rawFields := latest.FieldsJSON
		if mergedChanged {
			b, merr := CanonicalJSONBytes(mergedFields)
			if merr != nil {
				return merr
			}
			rawFields = string(b)
		}

		if _, err := w.ExecContext(ctx, `
			UPDATE backlog_item
			SET feishu_record_id = ?, fields = ?, sync_state = ?, sync_base = ?
			WHERE id = ?`,
			remoteRec.RecordID, rawFields, string(nextState), baseJSON, cur.ID,
		); err != nil {
			return fmt.Errorf("backlog: mark synced %q: %w", cur.ID, err)
		}

		finalItem = latest
		finalItem.FeishuRecordID = remoteRec.RecordID
		finalItem.Fields = mergedFields
		finalItem.FieldsJSON = rawFields
		finalItem.Title, _ = mergedFields[FieldTitle].(string)
		finalItem.Card = card
		finalItem.SyncState = nextState
		finalItem.Conflicts = nil
		finalItem.LastSyncError = ""
		finalItem.ChangedInFeishu = false

		if err := s.appendItemEventTx(ctx, w, EventItemUpdated, finalItem, req.IdempotencyKey); err != nil {
			return err
		}
		return s.appendAuditTx(ctx, w, req.SideEffect.InitiatorID, AuditSyncPushed, cur.ID, map[string]any{
			"project_id":       finalItem.ProjectID,
			"feishu_record_id": remoteRec.RecordID,
			"mode":             string(mode),
			"sync_state":       string(nextState),
		})
	})
	if err != nil {
		return outbox.ExecResult{}, err
	}
	if s.onSyncState != nil {
		s.onSyncState(finalItem)
	}
	return outbox.ExecResult{Summary: "record_id:" + remoteRec.RecordID}, nil
}

// checkBaseWrite implements outbox.Checker (strictly read-only remote verification for C19
// ResolveSideEffect CHECKED_DONE).
func (s *Service) checkBaseWrite(ctx context.Context, req outbox.ExecRequest) (outbox.CheckResult, error) {
	checkedAt := s.now().UTC().UnixMilli()
	if s.larkcli == nil {
		return outbox.CheckResult{SideEffectID: req.SideEffect.ID, Found: false, Summary: "larkcli unavailable", CheckedAt: checkedAt}, nil
	}
	var p BaseWritePayload
	if err := json.Unmarshal(req.Payload, &p); err != nil {
		return outbox.CheckResult{SideEffectID: req.SideEffect.ID, Found: false, Summary: "invalid payload", CheckedAt: checkedAt}, nil
	}
	appToken := p.effectiveAppToken()
	tableID := p.TableID
	if tableID == "" && p.TableNumber.Valid() {
		tableID = DefaultTableID(p.TableNumber)
	}
	if recID := p.effectiveRecordID(); recID != "" {
		rec, err := s.larkcli.GetBaseRecord(ctx, larkcli.BaseGetInput{
			AppToken: appToken,
			TableID:  tableID,
			RecordID: recID,
			Mode:     larkcli.IdentityBot,
		})
		if err == nil && rec.RecordID != "" {
			return outbox.CheckResult{
				SideEffectID: req.SideEffect.ID,
				Found:        true,
				Summary:      fmt.Sprintf("Feishu Base record %s exists (rev %d)", rec.RecordID, rec.Revision),
				CheckedAt:    checkedAt,
			}, nil
		}
	}
	// Fallback read-only scan for newly created backlog items matched by gh_item_id.
	if p.BacklogItemID != "" && appToken != "" && tableID != "" {
		pageToken := ""
		for {
			listRes, err := s.larkcli.ListBaseRecords(ctx, larkcli.BaseListInput{
				AppToken:  appToken,
				TableID:   tableID,
				PageToken: pageToken,
				PageSize:  200,
				Mode:      larkcli.IdentityBot,
			})
			if err != nil {
				return outbox.CheckResult{SideEffectID: req.SideEffect.ID, Found: false, Summary: s.filter.FilterText(err.Error()), CheckedAt: checkedAt}, nil
			}
			for _, rec := range listRes.Records {
				if idVal, _ := rec.Fields[FieldGHItemID].(string); idVal == p.BacklogItemID {
					return outbox.CheckResult{
						SideEffectID: req.SideEffect.ID,
						Found:        true,
						Summary:      fmt.Sprintf("Feishu Base record %s found for %s", rec.RecordID, p.BacklogItemID),
						CheckedAt:    checkedAt,
					}, nil
				}
			}
			if !listRes.HasMore || listRes.NextPageToken == "" {
				break
			}
			pageToken = listRes.NextPageToken
		}
	}
	return outbox.CheckResult{
		SideEffectID: req.SideEffect.ID,
		Found:        false,
		Summary:      "remote record not found in Feishu Base",
		CheckedAt:    checkedAt,
	}, nil
}

// ---------- Inbound Feishu Base Pull & 3-Way Reconciliation Engine ----------

// PullSummary summarizes one inbound Feishu Base pull/reconcile pass for a project.
type PullSummary struct {
	ProjectID     string
	Imported      int
	FastForwarded int
	PushedQueued  int
	Conflicts     int
	Unchanged     int
	ConflictIDs   []string
}

// PullProject pulls all records from a project's Feishu Base Table 9 (Backlog) and reconciles each
// record against SQLite using 3-way field-level diffing:
//   - Remote-only record -> imported locally as SyncStateSynced (preserving title, fields, column, sort_key, feishu_record_id)
//   - Remote-only edit -> fast-forwarded locally with ChangedInFeishu metadata
//   - Local-only edit -> kept locally and queued via outbox (`pending` -> `synced`)
//   - Both-sides edit on the same field (different values) -> SyncStateConflict with full
//     SyncConflict{Field, LocalJSON, RemoteJSON, BaseJSON} without losing either edit!
func (s *Service) PullProject(ctx context.Context, projectID, actorID string) (PullSummary, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return PullSummary{}, newError(ErrInvalidArgument, "project_id is required", nil)
	}
	if s.larkcli == nil {
		return PullSummary{}, newError(ErrFeishuUnreachable, "larkcli client not configured", nil)
	}
	var tblMap BaseTableMap
	if err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		tblMap, err = s.resolveProjectTablesTx(ctx, r, projectID)
		return err
	}); err != nil {
		return PullSummary{}, err
	}
	if tblMap.AppToken == "" {
		return PullSummary{}, newError(ErrInvalidArgument, fmt.Sprintf("project %q has no feishu_base_app configured", projectID), nil)
	}

	tableID := tblMap.TableIDFor(Table9Backlog)
	var allRecords []larkcli.BaseRecord
	pageToken := ""
	for {
		page, err := s.larkcli.ListBaseRecords(ctx, larkcli.BaseListInput{
			AppToken:  tblMap.AppToken,
			TableID:   tableID,
			PageToken: pageToken,
			PageSize:  200,
			Mode:      larkcli.IdentityBot,
		})
		if err != nil {
			return PullSummary{}, err
		}
		allRecords = append(allRecords, page.Records...)
		if !page.HasMore || page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}

	summary := PullSummary{ProjectID: projectID}
	for _, rec := range allRecords {
		outcome, item, err := s.ReconcileRemoteRecord(ctx, projectID, rec, actorID)
		if err != nil {
			return summary, err
		}
		switch outcome {
		case ReconcileImported:
			summary.Imported++
		case ReconcileFastForwarded:
			summary.FastForwarded++
		case ReconcileLocalPushQueued:
			summary.PushedQueued++
		case ReconcileConflict:
			summary.Conflicts++
			summary.ConflictIDs = append(summary.ConflictIDs, item.ID)
		default:
			summary.Unchanged++
		}
	}
	return summary, nil
}

// ReconcileOutcome classifies the result of reconciling one remote Feishu Base record.
type ReconcileOutcome string

const (
	ReconcileUnchanged       ReconcileOutcome = "unchanged"
	ReconcileImported        ReconcileOutcome = "imported"
	ReconcileFastForwarded   ReconcileOutcome = "fast_forwarded"
	ReconcileLocalPushQueued ReconcileOutcome = "local_push_queued"
	ReconcileConflict        ReconcileOutcome = "conflict"
)

// ReconcileRemoteRecord reconciles a single Feishu Base Table 9 record against SQLite using 3-way
// field-level diffing against `sync_base`.
func (s *Service) ReconcileRemoteRecord(ctx context.Context, projectID string, rec larkcli.BaseRecord, actorID string) (ReconcileOutcome, Item, error) {
	if strings.TrimSpace(projectID) == "" {
		return "", Item{}, newError(ErrInvalidArgument, "project_id is required", nil)
	}
	if strings.TrimSpace(rec.RecordID) == "" {
		return "", Item{}, newError(ErrInvalidArgument, "remote record_id is required", nil)
	}
	nowMs := s.now().UTC().UnixMilli()
	actor := strings.TrimSpace(actorID)
	if actor == "" {
		actor = "system"
	}

	var (
		outcome ReconcileOutcome
		result  Item
	)
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		existingID, found, err := findLocalItemForRemoteTx(ctx, w, projectID, rec)
		if err != nil {
			return err
		}

		remoteComparable := extractRemoteComparableFields(rec.Fields)

		// Case 1: New remote record not yet present locally -> import cleanly as SyncStateSynced.
		if !found {
			imported, err := s.importRemoteRecordTx(ctx, w, projectID, rec, remoteComparable, nowMs)
			if err != nil {
				return err
			}
			outcome = ReconcileImported
			result = imported
			return nil
		}

		cur, baseEnv, err := loadItemWithBaseTx(ctx, w, existingID)
		if err != nil {
			return err
		}

		localComparable := buildComparableFieldMap(cur.Fields, cur.Card)
		baseComparable := buildBaseFieldMap(baseEnv)
		diff := ComputeThreeWayDiff(baseComparable, localComparable, remoteComparable)

		// Preserve bot-owned progress fields from local (or remote if absent locally).
		mergedFields := make(map[string]any, len(diff.Merged)+4)
		for k, v := range cur.Fields {
			if IsBotProgressField(k) {
				mergedFields[k] = v
			}
		}
		for k, v := range diff.Merged {
			if k == FieldColumn || k == FieldSortKey {
				continue
			}
			mergedFields[k] = v
		}

		// Extract card column and sort_key from merged diff.
		card := cur.Card
		if card == nil {
			card = &BoardCard{BacklogItemID: cur.ID, Column: DefaultColumn, SortKey: SortKeyInitial(), Version: 1}
		}
		cardChanged := false
		if colStr, ok := diff.Merged[FieldColumn].(string); ok && colStr != "" && colStr != card.Column {
			card.Column = colStr
			cardChanged = true
		}
		if skStr, ok := diff.Merged[FieldSortKey].(string); ok && skStr != "" && skStr != card.SortKey {
			card.SortKey = skStr
			cardChanged = true
		}
		if cardChanged {
			card.Version++
		}

		// Rebuild baseEnv from diff.NewBase.
		baseEnv.BaseFields = make(map[string]any, len(diff.NewBase))
		for k, v := range diff.NewBase {
			switch k {
			case FieldColumn:
				if cs, ok := v.(string); ok {
					baseEnv.BaseColumn = cs
				}
			case FieldSortKey:
				if ss, ok := v.(string); ok {
					baseEnv.BaseSortKey = ss
				}
			default:
				baseEnv.BaseFields[k] = v
			}
		}
		baseEnv.Conflicts = slices.Clone(diff.Conflicts)

		switch {
		case len(diff.Conflicts) > 0:
			// Both-sides conflict: preserve both local & remote edits without overwriting either!
			baseEnv.ChangedInFeishu = true
			rawFields, err := CanonicalJSONBytes(mergedFields)
			if err != nil {
				return err
			}
			baseJSON, err := encodeSyncBase(baseEnv)
			if err != nil {
				return err
			}
			if _, err := w.ExecContext(ctx, `
				UPDATE backlog_item
				SET feishu_record_id = ?, fields = ?, sync_state = 'conflict', sync_base = ?, updated_at = ?
				WHERE id = ?`,
				rec.RecordID, string(rawFields), baseJSON, nowMs, cur.ID,
			); err != nil {
				return fmt.Errorf("backlog: mark conflict on pull: %w", err)
			}
			if cardChanged {
				if _, err := w.ExecContext(ctx, `
					INSERT INTO board_card (backlog_item_id, column_key, sort_key, version) VALUES (?, ?, ?, ?)
					ON CONFLICT(backlog_item_id) DO UPDATE SET column_key = excluded.column_key, sort_key = excluded.sort_key, version = excluded.version`,
					cur.ID, card.Column, card.SortKey, card.Version,
				); err != nil {
					return err
				}
			}

			result = cur
			result.FeishuRecordID = rec.RecordID
			result.Fields = mergedFields
			result.FieldsJSON = string(rawFields)
			result.Title, _ = mergedFields[FieldTitle].(string)
			result.SyncState = SyncStateConflict
			result.Conflicts = slices.Clone(diff.Conflicts)
			result.ChangedInFeishu = true
			result.UpdatedAt = nowMs
			result.Card = card
			outcome = ReconcileConflict

			if err := s.appendItemEventTx(ctx, w, EventSyncConflict, result, ""); err != nil {
				return err
			}
			return s.appendAuditTx(ctx, w, "system", AuditSyncConflict, cur.ID, map[string]any{
				"project_id":       projectID,
				"feishu_record_id": rec.RecordID,
				"conflict_fields":  conflictFieldNames(diff.Conflicts),
			})

		case len(diff.LocalOnlyFields) > 0:
			// Local-only changes (possibly combined with non-conflicting remote edits on other fields):
			// persist merged remote-only fields and ensure outbound push is queued via outbox!
			if len(diff.RemoteChangedFields) > 0 {
				baseEnv.ChangedInFeishu = true
			}
			rawFields, err := CanonicalJSONBytes(mergedFields)
			if err != nil {
				return err
			}
			baseJSON, err := encodeSyncBase(baseEnv)
			if err != nil {
				return err
			}
			newVer := cur.Version
			if len(diff.RemoteChangedFields) > 0 {
				newVer++
			}
			if _, err := w.ExecContext(ctx, `
				UPDATE backlog_item
				SET feishu_record_id = ?, version = ?, fields = ?, sync_state = 'pending', sync_base = ?, updated_at = ?
				WHERE id = ?`,
				rec.RecordID, newVer, string(rawFields), baseJSON, nowMs, cur.ID,
			); err != nil {
				return err
			}
			if cardChanged {
				if _, err := w.ExecContext(ctx, `
					INSERT INTO board_card (backlog_item_id, column_key, sort_key, version) VALUES (?, ?, ?, ?)
					ON CONFLICT(backlog_item_id) DO UPDATE SET column_key = excluded.column_key, sort_key = excluded.sort_key, version = excluded.version`,
					cur.ID, card.Column, card.SortKey, card.Version,
				); err != nil {
					return err
				}
			}

			result = cur
			result.FeishuRecordID = rec.RecordID
			result.Version = newVer
			result.Fields = mergedFields
			result.FieldsJSON = string(rawFields)
			result.Title, _ = mergedFields[FieldTitle].(string)
			result.SyncState = SyncStatePending
			result.Conflicts = nil
			result.ChangedInFeishu = baseEnv.ChangedInFeishu
			result.UpdatedAt = nowMs
			result.Card = card
			outcome = ReconcileLocalPushQueued

			tblMap, err := s.resolveProjectTablesTx(ctx, w, projectID)
			if err != nil {
				return err
			}
			if tblMap.AppToken != "" && s.outbox != nil {
				pushActor := cur.UpdatedBy
				if pushActor == "" {
					pushActor = actor
				}
				asUser := pushActor != "system"
				idemKey := fmt.Sprintf("bkl_reconcile_push_%s_v%d_cv%d", cur.ID, newVer, card.Version)
				if _, err := s.planBacklogOutboxTx(ctx, w, tblMap, result, "update", asUser, pushActor, idemKey); err != nil {
					return err
				}
			}
			return s.appendItemEventTx(ctx, w, EventItemUpdated, result, "")

		case len(diff.RemoteChangedFields) > 0 || len(diff.ConvergentFields) > 0 || cur.SyncState != SyncStateSynced || cur.FeishuRecordID != rec.RecordID:
			// Remote-only change (or convergent edit): cleanly fast-forward local item and mark Synced!
			if len(diff.RemoteChangedFields) > 0 {
				baseEnv.ChangedInFeishu = true
			}
			baseEnv.LastSyncedAt = nowMs
			baseEnv.LastError = ""
			baseEnv.ConsecFails = 0
			rawFields, err := CanonicalJSONBytes(mergedFields)
			if err != nil {
				return err
			}
			baseJSON, err := encodeSyncBase(baseEnv)
			if err != nil {
				return err
			}
			newVer := cur.Version
			if len(diff.RemoteChangedFields) > 0 {
				newVer++
			}
			if _, err := w.ExecContext(ctx, `
				UPDATE backlog_item
				SET feishu_record_id = ?, version = ?, fields = ?, sync_state = 'synced', sync_base = ?, updated_at = ?
				WHERE id = ?`,
				rec.RecordID, newVer, string(rawFields), baseJSON, nowMs, cur.ID,
			); err != nil {
				return err
			}
			if cardChanged {
				if _, err := w.ExecContext(ctx, `
					INSERT INTO board_card (backlog_item_id, column_key, sort_key, version) VALUES (?, ?, ?, ?)
					ON CONFLICT(backlog_item_id) DO UPDATE SET column_key = excluded.column_key, sort_key = excluded.sort_key, version = excluded.version`,
					cur.ID, card.Column, card.SortKey, card.Version,
				); err != nil {
					return err
				}
			}

			result = cur
			result.FeishuRecordID = rec.RecordID
			result.Version = newVer
			result.Fields = mergedFields
			result.FieldsJSON = string(rawFields)
			result.Title, _ = mergedFields[FieldTitle].(string)
			result.SyncState = SyncStateSynced
			result.Conflicts = nil
			result.ChangedInFeishu = baseEnv.ChangedInFeishu
			result.UpdatedAt = nowMs
			result.Card = card
			if len(diff.RemoteChangedFields) > 0 {
				outcome = ReconcileFastForwarded
			} else {
				outcome = ReconcileUnchanged
			}

			if len(diff.RemoteChangedFields) > 0 {
				if err := s.appendItemEventTx(ctx, w, EventItemUpdated, result, ""); err != nil {
					return err
				}
				return s.appendAuditTx(ctx, w, "system", AuditSyncPulled, cur.ID, map[string]any{
					"project_id":       projectID,
					"feishu_record_id": rec.RecordID,
					"changed_fields":   diff.RemoteChangedFields,
				})
			}
			return nil

		default:
			result = cur
			outcome = ReconcileUnchanged
			return nil
		}
	})
	if err != nil {
		return "", Item{}, err
	}
	if s.onSyncState != nil && outcome != ReconcileUnchanged {
		s.onSyncState(result)
	}
	return outcome, result, nil
}

func (s *Service) importRemoteRecordTx(
	ctx context.Context,
	w *store.Writer,
	projectID string,
	rec larkcli.BaseRecord,
	remoteComparable map[string]any,
	nowMs int64,
) (Item, error) {
	// Reuse gh_item_id if present and not taken; otherwise mint a fresh bkl_ ULID.
	id, _ := rec.Fields[FieldGHItemID].(string)
	if id == "" {
		id = "bkl_" + ulid.Make().String()
	} else {
		var exists int
		if err := w.QueryRowContext(ctx, `SELECT 1 FROM backlog_item WHERE id = ?`, id).Scan(&exists); err == nil {
			id = "bkl_" + ulid.Make().String()
		}
	}

	key, _ := rec.Fields[FieldGHKey].(string)
	if key == "" {
		var err error
		key, err = s.nextProjectKeyTx(ctx, w, projectID)
		if err != nil {
			return Item{}, err
		}
	}

	col, _ := remoteComparable[FieldColumn].(string)
	if col == "" {
		col = DefaultColumn
	}
	sortKey, _ := remoteComparable[FieldSortKey].(string)
	if sortKey == "" {
		lastKey, err := lastSortKeyInColumnTx(ctx, w, projectID, col)
		if err != nil {
			return Item{}, err
		}
		sortKey = SortKeyAfter(lastKey)
	}

	fields := make(map[string]any, len(remoteComparable))
	baseFields := make(map[string]any, len(remoteComparable))
	for k, v := range remoteComparable {
		if k == FieldColumn || k == FieldSortKey {
			continue
		}
		fields[k] = deepCloneAny(v)
		baseFields[k] = deepCloneAny(v)
	}
	rawFields, err := CanonicalJSONBytes(fields)
	if err != nil {
		return Item{}, err
	}

	env := syncBaseEnvelope{
		SchemaVersion:   1,
		BaseFields:      baseFields,
		BaseColumn:      col,
		BaseSortKey:     sortKey,
		LastSyncedAt:    nowMs,
		ChangedInFeishu: true,
	}
	baseJSON, err := encodeSyncBase(env)
	if err != nil {
		return Item{}, err
	}

	updatedBy, _ := rec.Fields["updated_by"].(string)
	if updatedBy == "" {
		updatedBy = "feishu"
	}

	if _, err := w.ExecContext(ctx, `
		INSERT INTO backlog_item (id, project_id, key, version, fields, feishu_record_id, sync_state, sync_base, updated_by, updated_at)
		VALUES (?, ?, ?, 1, ?, ?, 'synced', ?, ?, ?)`,
		id, projectID, key, string(rawFields), rec.RecordID, baseJSON, updatedBy, nowMs,
	); err != nil {
		return Item{}, fmt.Errorf("backlog: import remote item %s: %w", rec.RecordID, err)
	}
	if _, err := w.ExecContext(ctx, `
		INSERT INTO board_card (backlog_item_id, column_key, sort_key, version)
		VALUES (?, ?, ?, 1)`,
		id, col, sortKey,
	); err != nil {
		return Item{}, fmt.Errorf("backlog: import remote board_card %s: %w", rec.RecordID, err)
	}

	title, _ := fields[FieldTitle].(string)
	imported := Item{
		ID:              id,
		ProjectID:       projectID,
		Key:             key,
		Title:           title,
		Fields:          fields,
		FieldsJSON:      string(rawFields),
		Version:         1,
		FeishuRecordID:  rec.RecordID,
		SyncState:       SyncStateSynced,
		UpdatedBy:       updatedBy,
		UpdatedAt:       nowMs,
		ChangedInFeishu: true,
		Card: &BoardCard{
			BacklogItemID: id,
			Column:        col,
			SortKey:       sortKey,
			Version:       1,
		},
	}

	if err := s.appendItemEventTx(ctx, w, EventItemCreated, imported, ""); err != nil {
		return Item{}, err
	}
	if err := s.appendAuditTx(ctx, w, "system", AuditSyncPulled, id, map[string]any{
		"project_id":       projectID,
		"feishu_record_id": rec.RecordID,
		"imported":         true,
	}); err != nil {
		return Item{}, err
	}
	return imported, nil
}

func (s *Service) markItemConflict(ctx context.Context, itemID string, diff ThreeWayDiffResult) error {
	nowMs := s.now().UTC().UnixMilli()
	var conflicted Item
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		cur, baseEnv, err := loadItemWithBaseTx(ctx, w, itemID)
		if err != nil {
			return err
		}
		baseEnv.Conflicts = slices.Clone(diff.Conflicts)
		baseEnv.ChangedInFeishu = true
		baseJSON, err := encodeSyncBase(baseEnv)
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			UPDATE backlog_item SET sync_state = 'conflict', sync_base = ?, updated_at = ?
			WHERE id = ?`,
			baseJSON, nowMs, itemID,
		); err != nil {
			return err
		}
		conflicted = cur
		conflicted.SyncState = SyncStateConflict
		conflicted.Conflicts = slices.Clone(diff.Conflicts)
		conflicted.ChangedInFeishu = true
		conflicted.UpdatedAt = nowMs

		if err := s.appendItemEventTx(ctx, w, EventSyncConflict, conflicted, ""); err != nil {
			return err
		}
		return s.appendAuditTx(ctx, w, "system", AuditSyncConflict, itemID, map[string]any{
			"project_id":      cur.ProjectID,
			"conflict_fields": conflictFieldNames(diff.Conflicts),
		})
	})
	if err == nil && s.onSyncState != nil {
		s.onSyncState(conflicted)
	}
	return err
}

func (s *Service) recordSyncFailure(ctx context.Context, itemID string, syncErr error) {
	scrubbedErr := s.filter.FilterText(syncErr.Error())
	var (
		failCount int
		projectID string
	)
	_ = s.store.Tx(ctx, func(w *store.Writer) error {
		cur, env, err := loadItemWithBaseTx(ctx, w, itemID)
		if err != nil {
			return err
		}
		projectID = cur.ProjectID
		env.ConsecFails++
		env.LastError = scrubbedErr
		failCount = env.ConsecFails
		baseJSON, err := encodeSyncBase(env)
		if err != nil {
			return err
		}
		_, err = w.ExecContext(ctx, `UPDATE backlog_item SET sync_base = ? WHERE id = ?`, baseJSON, itemID)
		return err
	})
	// Master Plan C25 Failure Modes: "Sync item fails 3 times -> feishu_sync_failed (warning) routed to on-duty".
	if failCount >= SyncFailureAlertThreshold && s.alerts != nil {
		dedupe := fmt.Sprintf("feishu_sync_failed:%s", itemID)
		subject := fmt.Sprintf("backlog_item:%s (project %s)", itemID, projectID)
		if err := s.alerts.RaiseFeishuSyncFailed(ctx, subject, dedupe, scrubbedErr); err != nil {
			s.logger.Warn("failed to raise feishu_sync_failed alert", "item_id", itemID, "err", err)
		}
	}
}

func findLocalItemForRemoteTx(ctx context.Context, w *store.Writer, projectID string, rec larkcli.BaseRecord) (string, bool, error) {
	var id string
	err := w.QueryRowContext(ctx, `
		SELECT id FROM backlog_item WHERE project_id = ? AND feishu_record_id = ? LIMIT 1`,
		projectID, rec.RecordID).Scan(&id)
	if err == nil {
		return id, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	if ghID, ok := rec.Fields[FieldGHItemID].(string); ok && ghID != "" {
		err = w.QueryRowContext(ctx, `
			SELECT id FROM backlog_item WHERE project_id = ? AND id = ? LIMIT 1`,
			projectID, ghID).Scan(&id)
		if err == nil {
			return id, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	}
	return "", false, nil
}

func extractRemoteComparableFields(fields map[string]any) map[string]any {
	out := make(map[string]any, len(fields))
	for k, v := range fields {
		if IsBotProgressField(k) || k == "updated_by" {
			continue
		}
		if v == nil {
			continue
		}
		out[k] = normalizeValue(deepCloneAny(v))
	}
	return out
}

func buildOutboundBacklogFields(cur Item, mergedComparable map[string]any, col, sortKey string) map[string]any {
	out := make(map[string]any, len(cur.Fields)+len(mergedComparable)+8)
	// Preserve any bot-owned progress fields already on the item.
	for k, v := range cur.Fields {
		if IsBotProgressField(k) {
			out[k] = deepCloneAny(v)
		}
	}
	for k, v := range mergedComparable {
		out[k] = deepCloneAny(v)
	}
	if col != "" {
		out[FieldColumn] = col
	}
	if sortKey != "" {
		out[FieldSortKey] = sortKey
	}
	out[FieldGHItemID] = cur.ID
	out[FieldGHProjectID] = cur.ProjectID
	if cur.Key != "" {
		out[FieldGHKey] = cur.Key
	}
	out[FieldGHVersion] = cur.Version
	out[FieldGHSyncState] = string(SyncStateSynced)
	if cur.UpdatedBy != "" {
		out["updated_by"] = cur.UpdatedBy
	}
	if cur.UpdatedAt > 0 {
		out[FieldGHUpdatedAt] = cur.UpdatedAt
	}
	return out
}

func conflictFieldNames(conflicts []SyncConflict) []string {
	names := make([]string, 0, len(conflicts))
	for _, c := range conflicts {
		names = append(names, c.Field)
	}
	return names
}

func classifyLarkCLIErr(err error) error {
	if err == nil {
		return nil
	}
	var le *larkcli.Error
	if errors.As(err, &le) {
		if le.Uncertain {
			return &outbox.UncertainError{Err: le}
		}
		if le.Retryable {
			return &outbox.RetryableError{Err: le, NoEffect: true, RetryAfter: le.RetryAfter}
		}
		if le.HTTPStatus >= 400 && le.HTTPStatus < 500 && le.HTTPStatus != 429 {
			return &outbox.PermanentError{Err: le}
		}
	}
	return err
}
