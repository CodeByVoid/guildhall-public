package backlog

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/larkcli"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Stream event type constants emitted on topic `project:<project_id>`.
// Each event carries a canonical slim `v1.Event` protobuf payload (`Event_BacklogUpdated` or
// `Event_BoardCardMoved`) with `IdempotencyKey` (C35 mutation echo) so Go/Swift/TypeScript
// reducers apply them cleanly (ADR 0215).
const (
	EventItemCreated  = "backlog.item.created"
	EventItemUpdated  = "backlog.item.updated"
	EventCardMoved    = "backlog.card.moved"
	EventSyncConflict = "backlog.sync.conflict"
	EventSyncResolved = "backlog.sync.resolved"
)

// Audit action names written via *audit.Log inside the store write transaction.
const (
	AuditItemCreated  = "backlog.item.created"
	AuditItemUpdated  = "backlog.item.updated"
	AuditCardMoved    = "backlog.card.moved"
	AuditSyncConflict = "backlog.sync.conflict"
	AuditSyncResolved = "backlog.sync.resolved"
	AuditSyncPushed   = "backlog.sync.pushed"
	AuditSyncPulled   = "backlog.sync.pulled"
)

// SyncFailureAlertThreshold is Master Plan C25's threshold: "Sync item fails 3 times ->
// feishu_sync_failed (warning) routed to on-duty".
const SyncFailureAlertThreshold = 3

// Authorizer optionally enforces per-project access control on BacklogService calls.
type Authorizer interface {
	CanReadProject(ctx context.Context, actorID, projectID string) error
	CanWriteProject(ctx context.Context, actorID, projectID string) error
}

// AlertSink receives C25 `feishu_sync_failed` warning alerts when a sync item fails 3 consecutive times.
type AlertSink interface {
	RaiseFeishuSyncFailed(ctx context.Context, subjectRef, dedupeKey, detail string) error
}

// AlertSinkFunc adapts a function to AlertSink.
type AlertSinkFunc func(ctx context.Context, subjectRef, dedupeKey, detail string) error

// RaiseFeishuSyncFailed calls f.
func (f AlertSinkFunc) RaiseFeishuSyncFailed(ctx context.Context, subjectRef, dedupeKey, detail string) error {
	return f(ctx, subjectRef, dedupeKey, detail)
}

// TableConfigResolver optionally resolves custom Feishu Base Table 9–14 IDs for a project.
type TableConfigResolver interface {
	ResolveProjectTables(ctx context.Context, projectID string) (BaseTableMap, bool)
}

// Deps holds collaborators for backlog.Service.
type Deps struct {
	Store       *store.Store
	Outbox      *outbox.Engine
	LarkCLI     *larkcli.Client
	Audit       *audit.Log
	Filter      *feishu.OutputFilter
	Authorizer  Authorizer
	Alerts      AlertSink
	Tables      TableConfigResolver
	Logger      *slog.Logger
	Now         func() time.Time
	KeyPrefix   string // human-readable key prefix (default "REQ")
	OnSyncState func(item Item)
}

// Service manages versioned backlog items, fractional-ordered board cards, 3-way Feishu Base sync,
// and Tables 9–14 outbox mirrors.
type Service struct {
	store       *store.Store
	outbox      *outbox.Engine
	larkcli     *larkcli.Client
	audit       *audit.Log
	filter      *feishu.OutputFilter
	authz       Authorizer
	alerts      AlertSink
	tables      TableConfigResolver
	logger      *slog.Logger
	now         func() time.Time
	keyPrefix   string
	onSyncState func(item Item)

	tablesMu      sync.RWMutex
	projectTables map[string]BaseTableMap
}

// NewService constructs a backlog.Service.
func NewService(deps Deps) (*Service, error) {
	if deps.Store == nil {
		return nil, newError(ErrInvalidArgument, "store is required", nil)
	}
	flt := deps.Filter
	if flt == nil {
		flt = feishu.NewOutputFilter(nil)
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	prefix := strings.TrimSpace(deps.KeyPrefix)
	if prefix == "" {
		prefix = "REQ"
	}
	return &Service{
		store:         deps.Store,
		outbox:        deps.Outbox,
		larkcli:       deps.LarkCLI,
		audit:         deps.Audit,
		filter:        flt,
		authz:         deps.Authorizer,
		alerts:        deps.Alerts,
		tables:        deps.Tables,
		logger:        logger,
		now:           nowFn,
		keyPrefix:     prefix,
		onSyncState:   deps.OnSyncState,
		projectTables: make(map[string]BaseTableMap),
	}, nil
}

// SetProjectTables configures explicit Feishu Base app and Tables 9–14 IDs for projectID.
func (s *Service) SetProjectTables(projectID string, cfg BaseTableMap) {
	s.tablesMu.Lock()
	s.projectTables[projectID] = cfg
	s.tablesMu.Unlock()
}

// ListItems lists backlog items (and their board cards) matching filter in deterministic column +
// sort_key order with opaque offset pagination.
func (s *Service) ListItems(ctx context.Context, actorID string, filter ListItemsFilter) (ListItemsResult, error) {
	if filter.ProjectID != "" && s.authz != nil {
		if err := s.authz.CanReadProject(ctx, actorID, filter.ProjectID); err != nil {
			return ListItemsResult{}, err
		}
	}
	pageSize := filter.PageSize
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	if pageSize > MaxPageSize {
		pageSize = MaxPageSize
	}
	offset := 0
	if filter.PageToken != "" {
		off, err := decodePageToken(filter.PageToken)
		if err != nil {
			return ListItemsResult{}, err
		}
		offset = off
	}
	queryLower := strings.ToLower(strings.TrimSpace(filter.Query))

	var all []Item
	err := s.store.Read(ctx, func(r *store.Reader) error {
		q := `SELECT b.id, COALESCE(b.project_id,''), COALESCE(b.key,''), b.version, b.fields,
		             COALESCE(b.feishu_record_id,''), COALESCE(b.sync_state,''), COALESCE(b.sync_base,''),
		             COALESCE(b.updated_by,''), COALESCE(b.updated_at,0),
		             bc.column_key, bc.sort_key, bc.version
		      FROM backlog_item b
		      LEFT JOIN board_card bc ON bc.backlog_item_id = b.id
		      WHERE 1=1`
		var args []any
		if filter.ProjectID != "" {
			q += ` AND b.project_id = ?`
			args = append(args, filter.ProjectID)
		}
		if filter.Column != "" {
			q += ` AND bc.column_key = ?`
			args = append(args, filter.Column)
		}
		q += ` ORDER BY COALESCE(bc.column_key,'') ASC, COALESCE(bc.sort_key,'') ASC, COALESCE(b.key,'') ASC, b.id ASC`

		rows, err := r.QueryContext(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("backlog: list items: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			it, err := scanItemRow(rows)
			if err != nil {
				return err
			}
			if queryLower != "" && !matchesQuery(it, queryLower) {
				continue
			}
			all = append(all, it)
		}
		return rows.Err()
	})
	if err != nil {
		return ListItemsResult{}, err
	}
	if offset >= len(all) {
		return ListItemsResult{Items: []Item{}}, nil
	}
	end := min(offset+pageSize, len(all))
	res := ListItemsResult{
		Items: all[offset:end],
	}
	if end < len(all) {
		res.NextPageToken = encodePageToken(end)
	}
	return res, nil
}

// GetItem fetches one backlog item and its board card by ID.
func (s *Service) GetItem(ctx context.Context, actorID, id string) (Item, error) {
	if strings.TrimSpace(id) == "" {
		return Item{}, newError(ErrInvalidArgument, "id is required", nil)
	}
	var it Item
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		it, err = loadItemQuery(ctx, r, id)
		return err
	})
	if err != nil {
		return Item{}, err
	}
	if it.ProjectID != "" && s.authz != nil {
		if err := s.authz.CanReadProject(ctx, actorID, it.ProjectID); err != nil {
			return Item{}, err
		}
	}
	return it, nil
}

// BuildProjectBacklog returns all backlog items of projectID as protobuf messages for stream
// `ProjectSnapshot` builders.
func (s *Service) BuildProjectBacklog(ctx context.Context, projectID string) ([]*v1.BacklogItem, error) {
	res, err := s.ListItems(ctx, "", ListItemsFilter{
		ProjectID: projectID,
		PageSize:  MaxPageSize,
	})
	if err != nil {
		return nil, err
	}
	out := make([]*v1.BacklogItem, 0, len(res.Items))
	for _, it := range res.Items {
		out = append(out, it.ToProto())
	}
	return out, nil
}

// CreateItem creates a versioned backlog_item + board_card, appends a project stream event, writes
// an audit record, and plans an outbox Feishu Base write when the project has a Base app configured.
func (s *Service) CreateItem(ctx context.Context, in CreateItemInput) (Item, error) {
	projectID := strings.TrimSpace(in.ProjectID)
	title := strings.TrimSpace(in.Title)
	if projectID == "" {
		return Item{}, newError(ErrInvalidArgument, "project_id is required", nil)
	}
	if title == "" {
		return Item{}, newError(ErrInvalidArgument, "title is required", nil)
	}
	if s.authz != nil {
		if err := s.authz.CanWriteProject(ctx, in.ActorID, projectID); err != nil {
			return Item{}, err
		}
	}
	col := strings.TrimSpace(in.Column)
	if col == "" {
		col = DefaultColumn
	}
	fields := normalizeMap(cloneMap(in.Fields))
	fields[FieldTitle] = title
	rawFields, err := CanonicalJSONBytes(fields)
	if err != nil {
		return Item{}, newError(ErrInvalidArgument, "invalid fields JSON", err)
	}

	nowMs := s.now().UTC().UnixMilli()
	id := "bkl_" + ulid.Make().String()
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" {
		actor = "system"
	}

	var created Item
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		key := strings.TrimSpace(in.Key)
		if key == "" {
			var kerr error
			key, kerr = s.nextProjectKeyTx(ctx, w, projectID)
			if kerr != nil {
				return kerr
			}
		}

		// Place new card at the end of col using fractional lexicographic sort_key.
		lastSortKey, err := lastSortKeyInColumnTx(ctx, w, projectID, col)
		if err != nil {
			return err
		}
		sortKey := SortKeyAfter(lastSortKey)

		tblMap, err := s.resolveProjectTablesTx(ctx, w, projectID)
		if err != nil {
			return err
		}
		syncState := SyncStateLocalOnly
		if tblMap.AppToken != "" && s.outbox != nil {
			syncState = SyncStatePending
		}

		baseEnv := newSyncBaseEnvelope()
		baseJSON, err := encodeSyncBase(baseEnv)
		if err != nil {
			return err
		}

		if _, err := w.ExecContext(ctx, `
			INSERT INTO backlog_item (id, project_id, key, version, fields, feishu_record_id, sync_state, sync_base, updated_by, updated_at)
			VALUES (?, ?, ?, 1, ?, '', ?, ?, ?, ?)`,
			id, projectID, key, string(rawFields), string(syncState), baseJSON, actor, nowMs,
		); err != nil {
			return fmt.Errorf("backlog: insert backlog_item: %w", err)
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO board_card (backlog_item_id, column_key, sort_key, version)
			VALUES (?, ?, ?, 1)`,
			id, col, sortKey,
		); err != nil {
			return fmt.Errorf("backlog: insert board_card: %w", err)
		}

		created = Item{
			ID:         id,
			ProjectID:  projectID,
			Key:        key,
			Title:      title,
			Fields:     fields,
			FieldsJSON: string(rawFields),
			Version:    1,
			SyncState:  syncState,
			UpdatedBy:  actor,
			UpdatedAt:  nowMs,
			Card: &BoardCard{
				BacklogItemID: id,
				Column:        col,
				SortKey:       sortKey,
				Version:       1,
			},
		}

		if syncState == SyncStatePending {
			asUser := actor != "system"
			idemKey := in.IdempotencyKey
			if idemKey == "" {
				idemKey = fmt.Sprintf("bkl_create_%s_v1", id)
			}
			if _, err := s.planBacklogOutboxTx(ctx, w, tblMap, created, "create", asUser, actor, idemKey); err != nil {
				return err
			}
		}

		if err := s.appendItemEventTx(ctx, w, EventItemCreated, created, in.IdempotencyKey); err != nil {
			return err
		}
		return s.appendAuditTx(ctx, w, actor, AuditItemCreated, id, map[string]any{
			"project_id": projectID,
			"key":        key,
			"column":     col,
			"version":    1,
			"sync_state": string(syncState),
		})
	})
	if err != nil {
		return Item{}, err
	}
	return created, nil
}

// UpdateItem applies an RFC 7396 JSON Merge Patch to an existing item after verifying
// `ExpectedVersion`. On stale `ExpectedVersion`, returns canonical `aborted/version_conflict`
// carrying the serialized current `guildhall.v1.BacklogItem`.
func (s *Service) UpdateItem(ctx context.Context, in UpdateItemInput) (Item, error) {
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return Item{}, newError(ErrInvalidArgument, "id is required", nil)
	}
	if in.ExpectedVersion <= 0 {
		return Item{}, newError(ErrInvalidArgument, "expected_version must be positive", nil)
	}
	if len(in.Patch) == 0 {
		return Item{}, newError(ErrInvalidArgument, "patch must not be empty", nil)
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" {
		actor = "system"
	}
	nowMs := s.now().UTC().UnixMilli()

	var updated Item
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		cur, baseEnv, err := loadItemWithBaseTx(ctx, w, id)
		if err != nil {
			return err
		}
		if cur.ProjectID != "" && s.authz != nil {
			if err := s.authz.CanWriteProject(ctx, actor, cur.ProjectID); err != nil {
				return err
			}
		}
		if cur.Version != in.ExpectedVersion {
			return itemVersionConflictError(cur, in.ExpectedVersion)
		}

		merged := ApplyMergePatch(cur.Fields, in.Patch)
		rawFields, err := CanonicalJSONBytes(merged)
		if err != nil {
			return newError(ErrInvalidArgument, "encode merged fields", err)
		}
		newVer := cur.Version + 1

		tblMap, err := s.resolveProjectTablesTx(ctx, w, cur.ProjectID)
		if err != nil {
			return err
		}
		nextSyncState := cur.SyncState
		planOutbox := false
		if tblMap.AppToken != "" && s.outbox != nil {
			if cur.SyncState != SyncStateConflict {
				nextSyncState = SyncStatePending
				planOutbox = true
			}
		} else {
			nextSyncState = SyncStateLocalOnly
		}

		// Local edit clears the amber "Changed in Feishu" marker once acknowledged by an edit.
		baseEnv.ChangedInFeishu = false
		baseJSON, err := encodeSyncBase(baseEnv)
		if err != nil {
			return err
		}

		if _, err := w.ExecContext(ctx, `
			UPDATE backlog_item
			SET version = ?, fields = ?, sync_state = ?, sync_base = ?, updated_by = ?, updated_at = ?
			WHERE id = ?`,
			newVer, string(rawFields), string(nextSyncState), baseJSON, actor, nowMs, id,
		); err != nil {
			return fmt.Errorf("backlog: update backlog_item: %w", err)
		}

		title, _ := merged[FieldTitle].(string)
		updated = cur
		updated.Title = title
		updated.Fields = merged
		updated.FieldsJSON = string(rawFields)
		updated.Version = newVer
		updated.SyncState = nextSyncState
		updated.UpdatedBy = actor
		updated.UpdatedAt = nowMs
		updated.ChangedInFeishu = false

		if planOutbox {
			// Dev Plan §13: `--as bot` for Guild Hall progress fields, `--as user` for human edits.
			asUser := actor != "system" && !PatchIsBotOnly(in.Patch)
			idemKey := in.IdempotencyKey
			if idemKey == "" {
				idemKey = fmt.Sprintf("bkl_upd_%s_v%d", id, newVer)
			}
			op := "update"
			if updated.FeishuRecordID == "" {
				op = "create"
			}
			if _, err := s.planBacklogOutboxTx(ctx, w, tblMap, updated, op, asUser, actor, idemKey); err != nil {
				return err
			}
		}

		if err := s.appendItemEventTx(ctx, w, EventItemUpdated, updated, in.IdempotencyKey); err != nil {
			return err
		}
		return s.appendAuditTx(ctx, w, actor, AuditItemUpdated, id, map[string]any{
			"project_id": cur.ProjectID,
			"version":    newVer,
			"sync_state": string(nextSyncState),
		})
	})
	if err != nil {
		return Item{}, err
	}
	return updated, nil
}

// UpdateProgressFields updates Guild Hall bot-owned progress/status mirror fields (prefix `gh_`)
// on itemID and pushes them via outbox with `--as bot` (Dev Plan §13, WP-126).
func (s *Service) UpdateProgressFields(ctx context.Context, itemID string, progressFields map[string]any, idemKey string) (Item, error) {
	if strings.TrimSpace(itemID) == "" {
		return Item{}, newError(ErrInvalidArgument, "item_id is required", nil)
	}
	if len(progressFields) == 0 {
		return Item{}, newError(ErrInvalidArgument, "progress fields must not be empty", nil)
	}
	botPatch := make(map[string]any, len(progressFields))
	for k, v := range progressFields {
		if !IsBotProgressField(k) {
			return Item{}, newError(ErrInvalidArgument, fmt.Sprintf("field %q is not a bot-owned progress field (must start with gh_)", k), nil)
		}
		botPatch[k] = v
	}
	cur, err := s.GetItem(ctx, "system", itemID)
	if err != nil {
		return Item{}, err
	}
	return s.UpdateItem(ctx, UpdateItemInput{
		ActorID:         "system",
		ID:              itemID,
		ExpectedVersion: cur.Version,
		Patch:           botPatch,
		IdempotencyKey:  idemKey,
	})
}

// MoveCard moves a board card to in.Column positioned before in.BeforeID (or end of column when
// BeforeID is empty), checking optimistic lock `in.ExpectedVersion` against `board_card.version`.
// On version mismatch, returns `aborted/version_conflict` carrying the current `BoardCard`.
func (s *Service) MoveCard(ctx context.Context, in MoveCardInput) (BoardCard, error) {
	id := strings.TrimSpace(in.ID)
	col := strings.TrimSpace(in.Column)
	beforeID := strings.TrimSpace(in.BeforeID)
	if id == "" {
		return BoardCard{}, newError(ErrInvalidArgument, "id is required", nil)
	}
	if col == "" {
		return BoardCard{}, newError(ErrInvalidArgument, "column is required", nil)
	}
	if in.ExpectedVersion <= 0 {
		return BoardCard{}, newError(ErrInvalidArgument, "expected_version must be positive", nil)
	}
	if beforeID == id {
		return BoardCard{}, newError(ErrInvalidArgument, "before_id cannot equal id", nil)
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" {
		actor = "system"
	}
	nowMs := s.now().UTC().UnixMilli()

	var moved BoardCard
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		cur, _, err := loadItemWithBaseTx(ctx, w, id)
		if err != nil {
			return err
		}
		if cur.ProjectID != "" && s.authz != nil {
			if err := s.authz.CanWriteProject(ctx, actor, cur.ProjectID); err != nil {
				return err
			}
		}
		if cur.Card == nil {
			return newError(ErrNotFound, fmt.Sprintf("board card for item %q not found", id), nil)
		}
		if cur.Card.Version != in.ExpectedVersion {
			return cardVersionConflictError(*cur.Card, in.ExpectedVersion)
		}

		// Load existing cards in the target column (excluding the moving card) in strict sort order.
		colCards, err := listColumnCardsTx(ctx, w, cur.ProjectID, col, id)
		if err != nil {
			return err
		}

		var prevKey, nextKey string
		insertIdx := len(colCards)
		if beforeID != "" {
			found := false
			for i, c := range colCards {
				if c.BacklogItemID == beforeID {
					insertIdx = i
					nextKey = c.SortKey
					if i > 0 {
						prevKey = colCards[i-1].SortKey
					}
					found = true
					break
				}
			}
			if !found {
				return newError(ErrNotFound, fmt.Sprintf("before_id %q not found in column %q", beforeID, col), nil)
			}
		} else if len(colCards) > 0 {
			prevKey = colCards[len(colCards)-1].SortKey
		}

		newSortKey, ok := SortKeyBetween(prevKey, nextKey)
		if !ok {
			// Legacy collision or non-canonical keys: rebalance the column cleanly in the same tx.
			ordered := make([]BoardCard, 0, len(colCards)+1)
			ordered = append(ordered, colCards[:insertIdx]...)
			ordered = append(ordered, BoardCard{BacklogItemID: id, Column: col, Version: cur.Card.Version + 1})
			ordered = append(ordered, colCards[insertIdx:]...)
			freshKeys := RebalanceSortKeys(len(ordered))
			for i, card := range ordered {
				if card.BacklogItemID == id {
					newSortKey = freshKeys[i]
					continue
				}
				if _, err := w.ExecContext(ctx, `UPDATE board_card SET sort_key = ? WHERE backlog_item_id = ?`,
					freshKeys[i], card.BacklogItemID); err != nil {
					return fmt.Errorf("backlog: rebalance column %q: %w", col, err)
				}
			}
		}

		newCardVer := cur.Card.Version + 1
		if _, err := w.ExecContext(ctx, `
			UPDATE board_card SET column_key = ?, sort_key = ?, version = ?
			WHERE backlog_item_id = ?`,
			col, newSortKey, newCardVer, id,
		); err != nil {
			return fmt.Errorf("backlog: update board_card: %w", err)
		}

		tblMap, err := s.resolveProjectTablesTx(ctx, w, cur.ProjectID)
		if err != nil {
			return err
		}
		nextSyncState := cur.SyncState
		planOutbox := false
		if tblMap.AppToken != "" && s.outbox != nil {
			if cur.SyncState != SyncStateConflict {
				nextSyncState = SyncStatePending
				planOutbox = true
			}
		} else {
			nextSyncState = SyncStateLocalOnly
		}

		if _, err := w.ExecContext(ctx, `
			UPDATE backlog_item SET sync_state = ?, updated_by = ?, updated_at = ?
			WHERE id = ?`,
			string(nextSyncState), actor, nowMs, id,
		); err != nil {
			return fmt.Errorf("backlog: mark moved item pending: %w", err)
		}

		moved = BoardCard{
			BacklogItemID: id,
			Column:        col,
			SortKey:       newSortKey,
			Version:       newCardVer,
		}
		updatedItem := cur
		updatedItem.SyncState = nextSyncState
		updatedItem.UpdatedBy = actor
		updatedItem.UpdatedAt = nowMs
		updatedItem.Card = &moved

		if planOutbox {
			asUser := actor != "system"
			idemKey := in.IdempotencyKey
			if idemKey == "" {
				idemKey = fmt.Sprintf("bkl_move_%s_cv%d", id, newCardVer)
			}
			op := "update"
			if updatedItem.FeishuRecordID == "" {
				op = "create"
			}
			if _, err := s.planBacklogOutboxTx(ctx, w, tblMap, updatedItem, op, asUser, actor, idemKey); err != nil {
				return err
			}
		}

		if err := s.appendCardMovedEventTx(ctx, w, cur.ProjectID, moved, in.IdempotencyKey); err != nil {
			return err
		}
		return s.appendAuditTx(ctx, w, actor, AuditCardMoved, id, map[string]any{
			"project_id":   cur.ProjectID,
			"from_column":  cur.Card.Column,
			"to_column":    col,
			"sort_key":     newSortKey,
			"card_version": newCardVer,
		})
	})
	if err != nil {
		return BoardCard{}, err
	}
	return moved, nil
}

// ResolveSyncConflict resolves one conflicting field of a backlog item (keep local, keep remote,
// or custom JSON merge), clears that conflict, updates the 3-way merge base to the remote value so
// subsequent reconciles will not re-conflict, and re-queues outbound sync when local/custom won.
func (s *Service) ResolveSyncConflict(ctx context.Context, in ResolveConflictInput) (Item, error) {
	id := strings.TrimSpace(in.ID)
	field := strings.TrimSpace(in.Field)
	if id == "" {
		return Item{}, newError(ErrInvalidArgument, "id is required", nil)
	}
	if field == "" {
		return Item{}, newError(ErrInvalidArgument, "field is required", nil)
	}
	if in.Choice != ChoiceLocal && in.Choice != ChoiceRemote && in.Choice != ChoiceCustom {
		return Item{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid sync choice %q", in.Choice), nil)
	}
	var customVal any
	if in.Choice == ChoiceCustom {
		var err error
		customVal, err = ParseJSONValue(in.CustomValueJSON)
		if err != nil {
			return Item{}, err
		}
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" {
		actor = "system"
	}
	nowMs := s.now().UTC().UnixMilli()

	var resolved Item
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		cur, baseEnv, err := loadItemWithBaseTx(ctx, w, id)
		if err != nil {
			return err
		}
		if cur.ProjectID != "" && s.authz != nil {
			if err := s.authz.CanWriteProject(ctx, actor, cur.ProjectID); err != nil {
				return err
			}
		}

		// Find the conflict entry for field.
		conflictIdx := -1
		for i, c := range baseEnv.Conflicts {
			if c.Field == field {
				conflictIdx = i
				break
			}
		}
		if conflictIdx < 0 {
			return newError(ErrInvalidArgument, fmt.Sprintf("backlog item %q has no sync conflict on field %q", id, field), nil)
		}
		targetConflict := baseEnv.Conflicts[conflictIdx]

		remoteVal, err := ParseJSONValue(targetConflict.RemoteJSON)
		if err != nil {
			return fmt.Errorf("backlog: decode conflict remote_json for %q: %w", field, err)
		}
		localVal, err := ParseJSONValue(targetConflict.LocalJSON)
		if err != nil {
			return fmt.Errorf("backlog: decode conflict local_json for %q: %w", field, err)
		}

		var chosenVal any
		switch in.Choice {
		case ChoiceLocal:
			chosenVal = localVal
		case ChoiceRemote:
			chosenVal = remoteVal
		case ChoiceCustom:
			chosenVal = customVal
		}

		// Apply chosen value to local item (either board_card placement or fields JSON).
		fields := cloneMap(cur.Fields)
		card := cur.Card
		cardUpdated := false
		switch field {
		case FieldColumn:
			if card == nil {
				card = &BoardCard{BacklogItemID: id, Column: DefaultColumn, SortKey: SortKeyInitial(), Version: 1}
			}
			if colStr, ok := chosenVal.(string); ok && colStr != "" {
				card.Column = colStr
				card.Version++
				cardUpdated = true
			}
			if rCol, ok := remoteVal.(string); ok {
				baseEnv.BaseColumn = rCol
			}
		case FieldSortKey:
			if card == nil {
				card = &BoardCard{BacklogItemID: id, Column: DefaultColumn, SortKey: SortKeyInitial(), Version: 1}
			}
			if skStr, ok := chosenVal.(string); ok && skStr != "" {
				card.SortKey = skStr
				card.Version++
				cardUpdated = true
			}
			if rSK, ok := remoteVal.(string); ok {
				baseEnv.BaseSortKey = rSK
			}
		default:
			if chosenVal == nil {
				delete(fields, field)
			} else {
				fields[field] = chosenVal
			}
			// Advance the 3-way merge ancestor for this field to remoteVal (the remote state we
			// resolved against). If local/custom won, outbound push will update Feishu and then
			// advance BaseFields[field] to chosenVal on confirm.
			if remoteVal == nil {
				delete(baseEnv.BaseFields, field)
			} else {
				baseEnv.BaseFields[field] = remoteVal
			}
		}

		// Remove the resolved field from active conflicts.
		baseEnv.Conflicts = append(baseEnv.Conflicts[:conflictIdx], baseEnv.Conflicts[conflictIdx+1:]...)

		tblMap, err := s.resolveProjectTablesTx(ctx, w, cur.ProjectID)
		if err != nil {
			return err
		}

		// Determine resulting sync_state and whether an outbound push is required.
		var nextSyncState SyncState
		needPush := false
		if len(baseEnv.Conflicts) > 0 {
			nextSyncState = SyncStateConflict
		} else {
			baseEnv.ChangedInFeishu = false
			baseEnv.LastError = ""
			// Compare current local state against updated base to see if Feishu needs updating.
			localFull := buildComparableFieldMap(fields, card)
			baseFull := buildBaseFieldMap(baseEnv)
			hasLocalDiff := !mapsCanonicallyEqual(localFull, baseFull)
			if tblMap.AppToken == "" || s.outbox == nil {
				nextSyncState = SyncStateLocalOnly
			} else if hasLocalDiff || cur.FeishuRecordID == "" {
				nextSyncState = SyncStatePending
				needPush = true
			} else {
				nextSyncState = SyncStateSynced
				baseEnv.LastSyncedAt = nowMs
			}
		}

		rawFields, err := CanonicalJSONBytes(fields)
		if err != nil {
			return fmt.Errorf("backlog: marshal resolved fields: %w", err)
		}
		baseJSON, err := encodeSyncBase(baseEnv)
		if err != nil {
			return err
		}
		newVer := cur.Version + 1

		if cardUpdated && card != nil {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO board_card (backlog_item_id, column_key, sort_key, version) VALUES (?, ?, ?, ?)
				ON CONFLICT(backlog_item_id) DO UPDATE SET column_key = excluded.column_key, sort_key = excluded.sort_key, version = excluded.version`,
				id, card.Column, card.SortKey, card.Version,
			); err != nil {
				return fmt.Errorf("backlog: update resolved board_card: %w", err)
			}
		}

		if _, err := w.ExecContext(ctx, `
			UPDATE backlog_item
			SET version = ?, fields = ?, sync_state = ?, sync_base = ?, updated_by = ?, updated_at = ?
			WHERE id = ?`,
			newVer, string(rawFields), string(nextSyncState), baseJSON, actor, nowMs, id,
		); err != nil {
			return fmt.Errorf("backlog: update resolved backlog_item: %w", err)
		}

		title, _ := fields[FieldTitle].(string)
		resolved = cur
		resolved.Title = title
		resolved.Fields = fields
		resolved.FieldsJSON = string(rawFields)
		resolved.Version = newVer
		resolved.SyncState = nextSyncState
		resolved.Conflicts = slices.Clone(baseEnv.Conflicts)
		resolved.UpdatedBy = actor
		resolved.UpdatedAt = nowMs
		resolved.Card = card
		resolved.ChangedInFeishu = baseEnv.ChangedInFeishu
		resolved.LastSyncError = baseEnv.LastError

		if needPush {
			asUser := actor != "system"
			idemKey := in.IdempotencyKey
			if idemKey == "" {
				idemKey = fmt.Sprintf("bkl_resolve_%s_v%d", id, newVer)
			}
			op := "update"
			if resolved.FeishuRecordID == "" {
				op = "create"
			}
			if _, err := s.planBacklogOutboxTx(ctx, w, tblMap, resolved, op, asUser, actor, idemKey); err != nil {
				return err
			}
		}

		if err := s.appendItemEventTx(ctx, w, EventSyncResolved, resolved, in.IdempotencyKey); err != nil {
			return err
		}
		return s.appendAuditTx(ctx, w, actor, AuditSyncResolved, id, map[string]any{
			"project_id":          cur.ProjectID,
			"field":               field,
			"choice":              string(in.Choice),
			"remaining_conflicts": len(baseEnv.Conflicts),
			"sync_state":          string(nextSyncState),
			"version":             newVer,
		})
	})
	if err != nil {
		return Item{}, err
	}
	return resolved, nil
}

// ---------- Internal SQL, event, audit, and outbox helpers ----------

type rowScanner interface {
	Scan(dest ...any) error
}

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func scanItemWithBase(sc rowScanner) (Item, syncBaseEnvelope, error) {
	var (
		it          Item
		syncState   string
		syncBaseRaw string
		colKey      sql.NullString
		sortKey     sql.NullString
		cardVer     sql.NullInt64
	)
	if err := sc.Scan(
		&it.ID, &it.ProjectID, &it.Key, &it.Version, &it.FieldsJSON,
		&it.FeishuRecordID, &syncState, &syncBaseRaw, &it.UpdatedBy, &it.UpdatedAt,
		&colKey, &sortKey, &cardVer,
	); err != nil {
		return Item{}, syncBaseEnvelope{}, err
	}
	fields, err := ParseJSONObject(it.FieldsJSON)
	if err != nil {
		fields = map[string]any{}
	}
	it.Fields = fields
	if title, ok := fields[FieldTitle].(string); ok {
		it.Title = title
	}
	it.SyncState = ParseSyncState(syncState)
	baseEnv := decodeSyncBase(syncBaseRaw)
	it.Conflicts = slices.Clone(baseEnv.Conflicts)
	it.ChangedInFeishu = baseEnv.ChangedInFeishu
	it.LastSyncError = baseEnv.LastError
	if colKey.Valid || sortKey.Valid || cardVer.Valid {
		it.Card = &BoardCard{
			BacklogItemID: it.ID,
			Column:        colKey.String,
			SortKey:       sortKey.String,
			Version:       cardVer.Int64,
		}
	}
	return it, baseEnv, nil
}

func scanItemRow(sc rowScanner) (Item, error) {
	it, _, err := scanItemWithBase(sc)
	return it, err
}

func loadItemQuery(ctx context.Context, q queryRower, id string) (Item, error) {
	it, _, err := loadItemWithBaseQuery(ctx, q, id)
	return it, err
}

func loadItemWithBaseTx(ctx context.Context, w *store.Writer, id string) (Item, syncBaseEnvelope, error) {
	return loadItemWithBaseQuery(ctx, w, id)
}

func loadItemWithBaseQuery(ctx context.Context, q queryRower, id string) (Item, syncBaseEnvelope, error) {
	row := q.QueryRowContext(ctx, `
		SELECT b.id, COALESCE(b.project_id,''), COALESCE(b.key,''), b.version, b.fields,
		       COALESCE(b.feishu_record_id,''), COALESCE(b.sync_state,''), COALESCE(b.sync_base,''),
		       COALESCE(b.updated_by,''), COALESCE(b.updated_at,0),
		       bc.column_key, bc.sort_key, bc.version
		FROM backlog_item b
		LEFT JOIN board_card bc ON bc.backlog_item_id = b.id
		WHERE b.id = ?`, id)
	it, env, err := scanItemWithBase(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Item{}, syncBaseEnvelope{}, newError(ErrNotFound, fmt.Sprintf("backlog item %q not found", id), nil)
	}
	if err != nil {
		return Item{}, syncBaseEnvelope{}, fmt.Errorf("backlog: load item %q: %w", id, err)
	}
	return it, env, nil
}

func lastSortKeyInColumnTx(ctx context.Context, w *store.Writer, projectID, col string) (string, error) {
	var last sql.NullString
	err := w.QueryRowContext(ctx, `
		SELECT bc.sort_key
		FROM board_card bc
		JOIN backlog_item b ON b.id = bc.backlog_item_id
		WHERE b.project_id = ? AND bc.column_key = ?
		ORDER BY bc.sort_key DESC LIMIT 1`, projectID, col).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("backlog: query last sort_key in column %q: %w", col, err)
	}
	return last.String, nil
}

func listColumnCardsTx(ctx context.Context, w *store.Writer, projectID, col, excludeID string) ([]BoardCard, error) {
	rows, err := w.QueryContext(ctx, `
		SELECT bc.backlog_item_id, COALESCE(bc.column_key,''), COALESCE(bc.sort_key,''), COALESCE(bc.version,1)
		FROM board_card bc
		JOIN backlog_item b ON b.id = bc.backlog_item_id
		WHERE b.project_id = ? AND bc.column_key = ? AND bc.backlog_item_id != ?
		ORDER BY bc.sort_key ASC, bc.backlog_item_id ASC`, projectID, col, excludeID)
	if err != nil {
		return nil, fmt.Errorf("backlog: list cards in column %q: %w", col, err)
	}
	defer func() { _ = rows.Close() }()
	var out []BoardCard
	for rows.Next() {
		var c BoardCard
		if err := rows.Scan(&c.BacklogItemID, &c.Column, &c.SortKey, &c.Version); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Service) nextProjectKeyTx(ctx context.Context, w *store.Writer, projectID string) (string, error) {
	var count int64
	if err := w.QueryRowContext(ctx, `SELECT COUNT(*) FROM backlog_item WHERE project_id = ?`, projectID).Scan(&count); err != nil {
		return "", fmt.Errorf("backlog: count project items: %w", err)
	}
	// Ensure uniqueness even if custom keys already exist.
	for n := count + 1; ; n++ {
		cand := fmt.Sprintf("%s-%04d", s.keyPrefix, n)
		var exists int
		err := w.QueryRowContext(ctx, `SELECT 1 FROM backlog_item WHERE project_id = ? AND key = ? LIMIT 1`, projectID, cand).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return cand, nil
		}
		if err != nil {
			return "", err
		}
	}
}

func (s *Service) resolveProjectTablesTx(ctx context.Context, q queryRower, projectID string) (BaseTableMap, error) {
	var out BaseTableMap
	if s.tables != nil {
		if resolved, ok := s.tables.ResolveProjectTables(ctx, projectID); ok {
			out = resolved
		}
	}
	s.tablesMu.RLock()
	if explicit, ok := s.projectTables[projectID]; ok {
		if explicit.AppToken != "" {
			out.AppToken = explicit.AppToken
		}
		if explicit.BacklogTableID != "" {
			out.BacklogTableID = explicit.BacklogTableID
		}
		if explicit.RunsThreadsTableID != "" {
			out.RunsThreadsTableID = explicit.RunsThreadsTableID
		}
		if explicit.BuildsTableID != "" {
			out.BuildsTableID = explicit.BuildsTableID
		}
		if explicit.DecisionsTableID != "" {
			out.DecisionsTableID = explicit.DecisionsTableID
		}
		if explicit.DailyLogTableID != "" {
			out.DailyLogTableID = explicit.DailyLogTableID
		}
		if explicit.RisksApprovalsTable != "" {
			out.RisksApprovalsTable = explicit.RisksApprovalsTable
		}
	}
	s.tablesMu.RUnlock()

	if out.AppToken == "" && projectID != "" && q != nil {
		var appToken sql.NullString
		err := q.QueryRowContext(ctx, `SELECT feishu_base_app FROM project WHERE id = ?`, projectID).Scan(&appToken)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return BaseTableMap{}, fmt.Errorf("backlog: read project feishu_base_app: %w", err)
		}
		out.AppToken = strings.TrimSpace(appToken.String)
	}
	return out, nil
}

func (s *Service) planBacklogOutboxTx(
	ctx context.Context,
	w *store.Writer,
	tblMap BaseTableMap,
	it Item,
	op string,
	asUser bool,
	actor string,
	idemKey string,
) (outbox.SideEffect, error) {
	col := ""
	sortKey := ""
	cardVer := int64(0)
	if it.Card != nil {
		col = it.Card.Column
		sortKey = it.Card.SortKey
		cardVer = it.Card.Version
	}
	mirrorFields := BacklogMirrorRow{
		ItemID:         it.ID,
		ProjectID:      it.ProjectID,
		Key:            it.Key,
		Title:          it.Title,
		Column:         col,
		SortKey:        sortKey,
		Version:        it.Version,
		SyncState:      it.SyncState,
		Fields:         it.Fields,
		FeishuRecordID: it.FeishuRecordID,
		UpdatedBy:      it.UpdatedBy,
		UpdatedAt:      it.UpdatedAt,
	}.ToBaseFields()

	// Scrub all outbound fields with feishu.OutputFilter BEFORE writing to the outbox table.
	scrubbedFields, _ := s.filter.FilterMap(mirrorFields)

	tableID := tblMap.TableIDFor(Table9Backlog)
	payloadBytes, err := json.Marshal(BaseWritePayload{
		AppToken:       tblMap.AppToken,
		TableID:        tableID,
		TableNumber:    Table9Backlog,
		Operation:      op,
		RecordID:       it.FeishuRecordID,
		AsUser:         asUser,
		InitiatorID:    actor,
		BacklogItemID:  it.ID,
		ProjectID:      it.ProjectID,
		ItemKey:        it.Key,
		ItemVersion:    it.Version,
		CardVersion:    cardVer,
		ColumnKey:      col,
		SortKey:        sortKey,
		FeishuBaseApp:  tblMap.AppToken,
		FeishuRecordID: it.FeishuRecordID,
		Fields:         scrubbedFields,
	})
	if err != nil {
		return outbox.SideEffect{}, fmt.Errorf("backlog: marshal outbox payload: %w", err)
	}

	// Per-record target serializes concurrent mutations on the same Base record (Master Plan C25)
	// without head-of-line blocking across distinct backlog items.
	target := fmt.Sprintf("base:%s:record:%s", tblMap.AppToken, it.ID)
	return s.outbox.Plan(ctx, w, outbox.PlanRequest{
		OriginKind:  "backlog",
		OriginID:    it.ID,
		InitiatorID: actor,
		Kind:        outbox.KindFeishuBaseWrite,
		Target:      target,
		IdemKey:     idemKey,
		Payload:     payloadBytes,
	})
}

func (s *Service) appendItemEventTx(ctx context.Context, w *store.Writer, eventType string, it Item, idemKey string) error {
	if it.ProjectID == "" {
		return nil
	}
	ev := &v1.Event{
		IdempotencyKey: idemKey,
		Payload: &v1.Event_BacklogUpdated{
			BacklogUpdated: &v1.BacklogPayload{
				Item: it.ToProto(),
			},
		},
	}
	raw, err := proto.Marshal(ev)
	if err != nil {
		return fmt.Errorf("backlog: marshal %s stream event: %w", eventType, err)
	}
	_, err = w.AppendEvent(ctx, "project:"+it.ProjectID, eventType, raw)
	return err
}

func (s *Service) appendCardMovedEventTx(ctx context.Context, w *store.Writer, projectID string, card BoardCard, idemKey string) error {
	if projectID == "" {
		return nil
	}
	ev := &v1.Event{
		IdempotencyKey: idemKey,
		Payload: &v1.Event_BoardCardMoved{
			BoardCardMoved: &v1.BoardCardPayload{
				Card: card.ToProto(),
			},
		},
	}
	raw, err := proto.Marshal(ev)
	if err != nil {
		return fmt.Errorf("backlog: marshal %s stream event: %w", EventCardMoved, err)
	}
	_, err = w.AppendEvent(ctx, "project:"+projectID, EventCardMoved, raw)
	return err
}

func (s *Service) appendAuditTx(ctx context.Context, w *store.Writer, actor, action, target string, details map[string]any) error {
	if s.audit == nil {
		return nil
	}
	if actor == "" {
		actor = "system"
	}
	_, err := s.audit.AppendTx(ctx, w, audit.Entry{
		Actor:   actor,
		Action:  action,
		Target:  target,
		Details: details,
	})
	return err
}

func matchesQuery(it Item, queryLower string) bool {
	return strings.Contains(strings.ToLower(it.Key), queryLower) ||
		strings.Contains(strings.ToLower(it.Title), queryLower) ||
		strings.Contains(strings.ToLower(it.FieldsJSON), queryLower)
}

func encodePageToken(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

func decodePageToken(tok string) (int, error) {
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		return 0, newError(ErrInvalidArgument, "invalid page_token", err)
	}
	off, err := strconv.Atoi(string(raw))
	if err != nil || off < 0 {
		return 0, newError(ErrInvalidArgument, "invalid page_token", err)
	}
	return off, nil
}

func buildComparableFieldMap(fields map[string]any, card *BoardCard) map[string]any {
	out := make(map[string]any, len(fields)+2)
	for k, v := range fields {
		if IsBotProgressField(k) || k == "updated_by" {
			continue
		}
		out[k] = normalizeValue(deepCloneAny(v))
	}
	if card != nil {
		if card.Column != "" {
			out[FieldColumn] = card.Column
		}
		if card.SortKey != "" {
			out[FieldSortKey] = card.SortKey
		}
	}
	return out
}

func buildBaseFieldMap(env syncBaseEnvelope) map[string]any {
	out := make(map[string]any, len(env.BaseFields)+2)
	for k, v := range env.BaseFields {
		if IsBotProgressField(k) || k == "updated_by" {
			continue
		}
		out[k] = normalizeValue(deepCloneAny(v))
	}
	if env.BaseColumn != "" {
		out[FieldColumn] = env.BaseColumn
	}
	if env.BaseSortKey != "" {
		out[FieldSortKey] = env.BaseSortKey
	}
	return out
}

func mapsCanonicallyEqual(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || !CanonicalEqual(va, vb) {
			return false
		}
	}
	return true
}
