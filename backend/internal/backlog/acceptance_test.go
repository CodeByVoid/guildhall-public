package backlog_test

import (
	"fmt"
	"slices"
	"testing"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/backlog"
	"github.com/CodeByVoid/guildhall/backend/internal/larkcli"
)

// TestAcceptanceConcurrentEditConflictAndResolution proves WP-126 Acceptance #1:
//   - Local edit + concurrent fake Feishu Base edit on the same field(s) produces
//     `SYNC_STATE_CONFLICT` with accurate `local_json`, `remote_json`, and `base_json`
//     without losing either edit (tested for BOTH inbound pull detection AND pre-push conflict
//     detection where Feishu is NOT overwritten per Master Plan 4.4 step 5).
//   - `ResolveSyncConflict` (keep local, keep remote, and custom field merge) clears conflicts,
//     re-queues outbound sync via outbox, and converges cleanly back to `SYNC_STATE_SYNCED`.
func TestAcceptanceConcurrentEditConflictAndResolution(t *testing.T) {
	t.Run("pull_detects_conflict_and_resolves_local_remote_custom", func(t *testing.T) {
		env := newBacklogTestEnv(t, harnessOpts{baseApp: "app_conflict_pull", startOutbox: false})
		ctx := ctxAsMember("mem_alice")

		// 1. Create an item and sync it out via outbox to Fake Feishu Base -> SYNC_STATE_SYNCED.
		createResp, err := env.handler.CreateItem(ctx, &v1.CreateItemRequest{
			IdempotencyKey: "idem_acc_c1",
			ProjectId:      "prj_alpha",
			Title:          "Original acceptance title",
			FieldsJson:     `{"priority":"P2","description":"Base description","reviewer":"unassigned"}`,
			Column:         "todo",
		})
		if err != nil {
			t.Fatalf("CreateItem: %v", err)
		}
		itemID := createResp.GetItem().GetId()
		env.drainOutbox(ctx)

		syncedResp, err := env.handler.GetItem(ctx, &v1.GetItemRequest{Id: itemID})
		if err != nil {
			t.Fatalf("GetItem after initial sync: %v", err)
		}
		synced := syncedResp.GetItem()
		if synced.GetSyncState() != v1.SyncState_SYNC_STATE_SYNCED || synced.GetFeishuRecordId() == "" {
			t.Fatalf("expected SYNCED with feishu_record_id, got state=%v rec=%q",
				synced.GetSyncState(), synced.GetFeishuRecordId())
		}
		recID := synced.GetFeishuRecordId()

		// 2. Concurrent edits on BOTH sides:
		//    - Local edit (Alice) changes title, priority, and description (remains pending before push).
		if _, err := env.handler.UpdateItem(ctx, &v1.UpdateItemRequest{
			IdempotencyKey:  "idem_acc_u1",
			Id:              itemID,
			ExpectedVersion: synced.GetVersion(),
			PatchJson:       `{"title":"Local Alice title","priority":"P0","description":"Local Alice description"}`,
		}); err != nil {
			t.Fatalf("local UpdateItem: %v", err)
		}

		//    - Remote edit (Feishu user) concurrently changes the SAME 3 fields PLUS disjoint `reviewer`.
		if _, err := env.fakeBase.RemoteUpdateRecord("app_conflict_pull", backlog.DefaultTable9ID, recID, map[string]any{
			"title":       "Remote Feishu title",
			"priority":    "P3",
			"description": "Remote Feishu description",
			"reviewer":    "carol",
		}); err != nil {
			t.Fatalf("RemoteUpdateRecord: %v", err)
		}

		// 3. Inbound PullProject runs 3-way field-level diff -> detects 3 field conflicts, fast-forwards `reviewer`!
		pullRes, err := env.svc.PullProject(ctx, "prj_alpha", "mem_alice")
		if err != nil {
			t.Fatalf("PullProject: %v", err)
		}
		if pullRes.Conflicts != 1 || len(pullRes.ConflictIDs) != 1 || pullRes.ConflictIDs[0] != itemID {
			t.Fatalf("PullSummary = %+v, want Conflicts=1 for %s", pullRes, itemID)
		}

		confResp, err := env.handler.GetItem(ctx, &v1.GetItemRequest{Id: itemID})
		if err != nil {
			t.Fatalf("GetItem in conflict: %v", err)
		}
		conf := confResp.GetItem()
		if conf.GetSyncState() != v1.SyncState_SYNC_STATE_CONFLICT {
			t.Fatalf("sync_state = %v, want SYNC_STATE_CONFLICT", conf.GetSyncState())
		}
		if len(conf.GetConflicts()) != 3 {
			t.Fatalf("conflicts len = %d, want 3: %+v", len(conf.GetConflicts()), conf.GetConflicts())
		}

		byField := make(map[string]*v1.SyncConflict, len(conf.GetConflicts()))
		for _, c := range conf.GetConflicts() {
			byField[c.GetField()] = c
		}
		assertConflict(t, byField["title"], `"Local Alice title"`, `"Remote Feishu title"`, `"Original acceptance title"`)
		assertConflict(t, byField["priority"], `"P0"`, `"P3"`, `"P2"`)
		assertConflict(t, byField["description"], `"Local Alice description"`, `"Remote Feishu description"`, `"Base description"`)

		// Verify disjoint remote-only field `reviewer` was fast-forwarded cleanly.
		curDom, err := env.svc.GetItem(ctx, "mem_alice", itemID)
		if err != nil {
			t.Fatalf("svc.GetItem: %v", err)
		}
		if curDom.Fields["reviewer"] != "carol" || !curDom.ChangedInFeishu {
			t.Fatalf("expected reviewer=carol & ChangedInFeishu=true, got reviewer=%v changed=%v",
				curDom.Fields["reviewer"], curDom.ChangedInFeishu)
		}

		// 4. Resolve each field with a different strategy:
		//    - title -> KEEP LOCAL (via Connect RPC)
		res1, err := env.handler.ResolveSyncConflict(ctx, &v1.ResolveSyncConflictRequest{
			IdempotencyKey: "idem_res_title",
			Id:             itemID,
			Field:          "title",
			Choice:         v1.SyncChoice_SYNC_CHOICE_LOCAL,
		})
		if err != nil {
			t.Fatalf("ResolveSyncConflict(title, LOCAL): %v", err)
		}
		if res1.GetItem().GetSyncState() != v1.SyncState_SYNC_STATE_CONFLICT || len(res1.GetItem().GetConflicts()) != 2 {
			t.Fatalf("after 1/3 resolved: state=%v conflicts=%d", res1.GetItem().GetSyncState(), len(res1.GetItem().GetConflicts()))
		}

		//    - priority -> KEEP REMOTE (via Connect RPC)
		res2, err := env.handler.ResolveSyncConflict(ctx, &v1.ResolveSyncConflictRequest{
			IdempotencyKey: "idem_res_prio",
			Id:             itemID,
			Field:          "priority",
			Choice:         v1.SyncChoice_SYNC_CHOICE_REMOTE,
		})
		if err != nil {
			t.Fatalf("ResolveSyncConflict(priority, REMOTE): %v", err)
		}
		if res2.GetItem().GetSyncState() != v1.SyncState_SYNC_STATE_CONFLICT || len(res2.GetItem().GetConflicts()) != 1 {
			t.Fatalf("after 2/3 resolved: state=%v conflicts=%d", res2.GetItem().GetSyncState(), len(res2.GetItem().GetConflicts()))
		}

		//    - description -> CUSTOM MERGE (combines both edits)
		res3, err := env.svc.ResolveSyncConflict(ctx, backlog.ResolveConflictInput{
			ActorID:         "mem_alice",
			ID:              itemID,
			Field:           "description",
			Choice:          backlog.ChoiceCustom,
			CustomValueJSON: `"Merged: Local Alice + Remote Feishu description"`,
			IdempotencyKey:  "idem_res_desc",
		})
		if err != nil {
			t.Fatalf("ResolveSyncConflict(description, CUSTOM): %v", err)
		}
		if res3.SyncState != backlog.SyncStatePending || len(res3.Conflicts) != 0 {
			t.Fatalf("after 3/3 resolved before push: state=%q conflicts=%d", res3.SyncState, len(res3.Conflicts))
		}

		// 5. Execute outbox push -> item converges cleanly back to SYNC_STATE_SYNCED and updates Feishu Base!
		env.drainOutbox(ctx)

		finalResp, err := env.handler.GetItem(ctx, &v1.GetItemRequest{Id: itemID})
		if err != nil {
			t.Fatalf("GetItem final: %v", err)
		}
		final := finalResp.GetItem()
		if final.GetSyncState() != v1.SyncState_SYNC_STATE_SYNCED || len(final.GetConflicts()) != 0 {
			t.Fatalf("expected final SYNC_STATE_SYNCED with 0 conflicts, got state=%v conflicts=%+v",
				final.GetSyncState(), final.GetConflicts())
		}

		remoteRec, ok := env.fakeBase.RemoteGetRecord("app_conflict_pull", backlog.DefaultTable9ID, recID)
		if !ok {
			t.Fatalf("remote record missing after resolution push")
		}
		if remoteRec.Fields["title"] != "Local Alice title" ||
			remoteRec.Fields["priority"] != "P3" ||
			remoteRec.Fields["description"] != "Merged: Local Alice + Remote Feishu description" ||
			remoteRec.Fields["reviewer"] != "carol" {
			t.Fatalf("remote record after conflict resolution mismatch: %+v", remoteRec.Fields)
		}

		// Subsequent pull must be a clean no-op (0 conflicts).
		pull2, err := env.svc.PullProject(ctx, "prj_alpha", "mem_alice")
		if err != nil {
			t.Fatalf("PullProject post-resolution: %v", err)
		}
		if pull2.Conflicts != 0 || pull2.Unchanged != 1 {
			t.Fatalf("post-resolution pull = %+v, want Unchanged=1 Conflicts=0", pull2)
		}
	})

	t.Run("pre_push_check_detects_conflict_without_overwriting_feishu", func(t *testing.T) {
		env := newBacklogTestEnv(t, harnessOpts{baseApp: "app_conflict_push", startOutbox: true})
		ctx := ctxAsMember("mem_alice")

		// 1. Create and sync item via background outbox pool.
		createResp, err := env.handler.CreateItem(ctx, &v1.CreateItemRequest{
			ProjectId: "prj_alpha",
			Title:     "Spec v1",
			Column:    "todo",
		})
		if err != nil {
			t.Fatalf("CreateItem: %v", err)
		}
		itemID := createResp.GetItem().GetId()
		env.waitOutboxEmpty(ctx)

		cur, err := env.handler.GetItem(ctx, &v1.GetItemRequest{Id: itemID})
		if err != nil {
			t.Fatalf("GetItem: %v", err)
		}
		recID := cur.GetItem().GetFeishuRecordId()
		if recID == "" {
			t.Fatalf("expected feishu_record_id after sync")
		}

		// 2. Remote user edits `title` directly in Feishu Base.
		if _, err := env.fakeBase.RemoteUpdateRecord("app_conflict_push", backlog.DefaultTable9ID, recID, map[string]any{
			"title": "Feishu concurrent edit",
		}); err != nil {
			t.Fatalf("RemoteUpdateRecord: %v", err)
		}

		// 3. Local member edits `title` concurrently -> outbox runs pre-push check and MUST NOT overwrite Feishu!
		if _, err := env.handler.UpdateItem(ctx, &v1.UpdateItemRequest{
			Id:              itemID,
			ExpectedVersion: cur.GetItem().GetVersion(),
			PatchJson:       `{"title":"Guild Hall concurrent edit"}`,
		}); err != nil {
			t.Fatalf("UpdateItem: %v", err)
		}
		env.waitOutboxEmpty(ctx)

		// Verify Feishu Base was NOT overwritten!
		remoteRec, ok := env.fakeBase.RemoteGetRecord("app_conflict_push", backlog.DefaultTable9ID, recID)
		if !ok || remoteRec.Fields["title"] != "Feishu concurrent edit" {
			t.Fatalf("Feishu Base must NOT be overwritten on conflict! got %+v", remoteRec.Fields)
		}

		// Verify local item entered SYNC_STATE_CONFLICT with exact 3-way snapshot.
		confResp, err := env.handler.GetItem(ctx, &v1.GetItemRequest{Id: itemID})
		if err != nil {
			t.Fatalf("GetItem conflict: %v", err)
		}
		if confResp.GetItem().GetSyncState() != v1.SyncState_SYNC_STATE_CONFLICT || len(confResp.GetItem().GetConflicts()) != 1 {
			t.Fatalf("expected SYNC_STATE_CONFLICT with 1 conflict, got %+v", confResp.GetItem())
		}
		assertConflict(t, confResp.GetItem().GetConflicts()[0], `"Guild Hall concurrent edit"`, `"Feishu concurrent edit"`, `"Spec v1"`)

		// 4. Resolve keeping remote -> immediately transitions back to SYNC_STATE_SYNCED without overwriting Feishu.
		res, err := env.handler.ResolveSyncConflict(ctx, &v1.ResolveSyncConflictRequest{
			Id:     itemID,
			Field:  "title",
			Choice: v1.SyncChoice_SYNC_CHOICE_REMOTE,
		})
		if err != nil {
			t.Fatalf("ResolveSyncConflict(REMOTE): %v", err)
		}
		if res.GetItem().GetSyncState() != v1.SyncState_SYNC_STATE_SYNCED || res.GetItem().GetTitle() != "Feishu concurrent edit" {
			t.Fatalf("expected immediate SYNC_STATE_SYNCED with remote title, got state=%v title=%q",
				res.GetItem().GetSyncState(), res.GetItem().GetTitle())
		}
	})
}

// TestAcceptance50CardBoardRoundTrip proves WP-126 Acceptance #2:
//   - Create 50 backlog items + board cards across 5 columns.
//   - Perform MoveCard reorderings (top, middle, bottom, cross-column).
//   - Sync all 50 out through internal/outbox + internal/larkcli (`--as user`) to Fake Feishu Base.
//   - Re-import/pull into a brand-new SQLite database from Fake Feishu Base.
//   - Assert all 50 cards match in key, title, fields, column, exact per-column sort order, and
//     feishu_record_id!
func TestAcceptance50CardBoardRoundTrip(t *testing.T) {
	sharedFakeBase := larkcli.NewFakeBaseServer(nil)
	envA := newBacklogTestEnv(t, harnessOpts{
		fakeBase:    sharedFakeBase,
		baseApp:     "app_50card_board",
		startOutbox: true,
	})
	ctx := ctxAsMember("mem_alice")

	columns := []string{"backlog", "todo", "in_progress", "review", "done"}
	createdIDs := make([]string, 0, 50)
	byColumnInitial := make(map[string][]string, len(columns))

	// 1. Create 50 backlog items across 5 columns (10 per column) with rich structured fields.
	for i := range 50 {
		col := columns[i%len(columns)]
		prio := fmt.Sprintf("P%d", i%4)
		fieldsJSON := fmt.Sprintf(
			`{"priority":%q,"story_points":%d,"assignee":%q,"labels":[%q,"wp126"],"acceptance":"Card #%02d passes round-trip"}`,
			prio, (i%8)+1, fmt.Sprintf("dev_%d", i%5), col, i+1,
		)
		resp, err := envA.handler.CreateItem(ctx, &v1.CreateItemRequest{
			IdempotencyKey: fmt.Sprintf("idem_50_create_%02d", i+1),
			ProjectId:      "prj_alpha",
			Title:          fmt.Sprintf("Board Card %02d (%s)", i+1, col),
			FieldsJson:     fieldsJSON,
			Column:         col,
		})
		if err != nil {
			t.Fatalf("CreateItem #%d: %v", i+1, err)
		}
		id := resp.GetItem().GetId()
		createdIDs = append(createdIDs, id)
		byColumnInitial[col] = append(byColumnInitial[col], id)
	}

	// Wait for initial 50 creates to flush so every item acquires a feishu_record_id.
	envA.waitOutboxEmpty(ctx)

	// 2. Perform deterministic MoveCard reorderings across and within columns:
	//    a) Move last card of "todo" to top of "todo" (before first card).
	todoCards := byColumnInitial["todo"]
	if _, err := envA.handler.MoveCard(ctx, &v1.MoveCardRequest{
		IdempotencyKey:  "idem_50_move_1",
		Id:              todoCards[len(todoCards)-1],
		Column:          "todo",
		BeforeId:        todoCards[0],
		ExpectedVersion: 1,
	}); err != nil {
		t.Fatalf("MoveCard todo last->top: %v", err)
	}

	//    b) Move 3rd card of "backlog" into middle of "in_progress" (before 5th card of in_progress).
	inProgCards := byColumnInitial["in_progress"]
	if _, err := envA.handler.MoveCard(ctx, &v1.MoveCardRequest{
		IdempotencyKey:  "idem_50_move_2",
		Id:              byColumnInitial["backlog"][2],
		Column:          "in_progress",
		BeforeId:        inProgCards[4],
		ExpectedVersion: 1,
	}); err != nil {
		t.Fatalf("MoveCard backlog->in_progress middle: %v", err)
	}

	//    c) Move 1st card of "review" to end of "done" (before_id = "").
	if _, err := envA.handler.MoveCard(ctx, &v1.MoveCardRequest{
		IdempotencyKey:  "idem_50_move_3",
		Id:              byColumnInitial["review"][0],
		Column:          "done",
		BeforeId:        "",
		ExpectedVersion: 1,
	}); err != nil {
		t.Fatalf("MoveCard review->done end: %v", err)
	}

	//    d) Move that same card again (card version is now 2) to top of "review"!
	if _, err := envA.handler.MoveCard(ctx, &v1.MoveCardRequest{
		IdempotencyKey:  "idem_50_move_4",
		Id:              byColumnInitial["review"][0],
		Column:          "review",
		BeforeId:        byColumnInitial["review"][1],
		ExpectedVersion: 2,
	}); err != nil {
		t.Fatalf("MoveCard done->review top: %v", err)
	}

	//    e) Also patch fields on one card to verify field edits survive round-trip too.
	if _, err := envA.handler.UpdateItem(ctx, &v1.UpdateItemRequest{
		IdempotencyKey:  "idem_50_upd_1",
		Id:              createdIDs[0],
		ExpectedVersion: 1,
		PatchJson:       `{"title":"Board Card 01 (updated before round-trip)","priority":"P0"}`,
	}); err != nil {
		t.Fatalf("UpdateItem card 0: %v", err)
	}

	// 3. Wait for all 50 items + moves + updates to confirm through outbox -> Fake Feishu Base.
	envA.waitOutboxEmpty(ctx)

	// Verify Fake Feishu Base holds exactly 50 records (no duplicates!) and every local item is SYNCED.
	remoteRecs := sharedFakeBase.RemoteListRecords("app_50card_board", backlog.DefaultTable9ID)
	if len(remoteRecs) != 50 {
		t.Fatalf("Fake Feishu Base record count = %d, want exactly 50", len(remoteRecs))
	}

	origResp, err := envA.handler.ListItems(ctx, &v1.ListItemsRequest{ProjectId: "prj_alpha"})
	if err != nil {
		t.Fatalf("ListItems orig: %v", err)
	}
	origItems := origResp.GetItems()
	if len(origItems) != 50 {
		t.Fatalf("origItems count = %d, want 50", len(origItems))
	}
	for _, it := range origItems {
		if it.GetSyncState() != v1.SyncState_SYNC_STATE_SYNCED {
			t.Fatalf("orig item %s sync_state = %v, want SYNC_STATE_SYNCED", it.GetId(), it.GetSyncState())
		}
		if it.GetFeishuRecordId() == "" {
			t.Fatalf("orig item %s missing feishu_record_id", it.GetId())
		}
	}

	// 4. Spin up a BRAND-NEW empty SQLite DB + backlog.Service pointing at the SAME Fake Feishu Base
	//    and re-import all 50 cards via PullProject!
	envB := newBacklogTestEnv(t, harnessOpts{
		fakeBase:    sharedFakeBase,
		baseApp:     "app_50card_board",
		startOutbox: false,
	})
	pullSummary, err := envB.svc.PullProject(ctx, "prj_alpha", "mem_alice")
	if err != nil {
		t.Fatalf("envB PullProject: %v", err)
	}
	if pullSummary.Imported != 50 || pullSummary.Conflicts != 0 {
		t.Fatalf("envB PullSummary = %+v, want Imported=50 Conflicts=0", pullSummary)
	}

	reimpResp, err := envB.handler.ListItems(ctx, &v1.ListItemsRequest{ProjectId: "prj_alpha"})
	if err != nil {
		t.Fatalf("envB ListItems: %v", err)
	}
	reimpItems := reimpResp.GetItems()
	if len(reimpItems) != 50 {
		t.Fatalf("reimported items count = %d, want 50", len(reimpItems))
	}

	// 5. Assert exact 1-to-1 match across all 50 cards: title, key, fields, column, sort_key,
	//    per-column ordering, sync_state, and feishu_record_id!
	origByID := make(map[string]*v1.BacklogItem, 50)
	origOrderByCol := make(map[string][]string, len(columns))
	for _, it := range origItems {
		origByID[it.GetId()] = it
		col := it.GetCard().GetColumn()
		origOrderByCol[col] = append(origOrderByCol[col], it.GetId())
	}

	reimpOrderByCol := make(map[string][]string, len(columns))
	for _, got := range reimpItems {
		want, ok := origByID[got.GetId()]
		if !ok {
			t.Fatalf("unexpected reimported item id %q", got.GetId())
		}
		if got.GetKey() != want.GetKey() {
			t.Fatalf("item %s key = %q, want %q", got.GetId(), got.GetKey(), want.GetKey())
		}
		if got.GetTitle() != want.GetTitle() {
			t.Fatalf("item %s title = %q, want %q", got.GetId(), got.GetTitle(), want.GetTitle())
		}
		if got.GetFeishuRecordId() != want.GetFeishuRecordId() {
			t.Fatalf("item %s feishu_record_id = %q, want %q", got.GetId(), got.GetFeishuRecordId(), want.GetFeishuRecordId())
		}
		if got.GetSyncState() != v1.SyncState_SYNC_STATE_SYNCED {
			t.Fatalf("item %s sync_state = %v, want SYNC_STATE_SYNCED", got.GetId(), got.GetSyncState())
		}
		if got.GetCard().GetColumn() != want.GetCard().GetColumn() || got.GetCard().GetSortKey() != want.GetCard().GetSortKey() {
			t.Fatalf("item %s card = (%q, %q), want (%q, %q)",
				got.GetId(), got.GetCard().GetColumn(), got.GetCard().GetSortKey(),
				want.GetCard().GetColumn(), want.GetCard().GetSortKey())
		}
		wantFields, _ := backlog.ParseJSONObject(want.GetFieldsJson())
		gotFields, _ := backlog.ParseJSONObject(got.GetFieldsJson())
		if !backlog.CanonicalEqual(wantFields, gotFields) {
			t.Fatalf("item %s fields mismatch:\ngot:  %s\nwant: %s", got.GetId(), got.GetFieldsJson(), want.GetFieldsJson())
		}
		reimpOrderByCol[got.GetCard().GetColumn()] = append(reimpOrderByCol[got.GetCard().GetColumn()], got.GetId())
	}

	for _, col := range columns {
		if !slices.Equal(origOrderByCol[col], reimpOrderByCol[col]) {
			t.Fatalf("column %q card order mismatch after 50-card round-trip:\ngot:  %v\nwant: %v",
				col, reimpOrderByCol[col], origOrderByCol[col])
		}
	}
}

func assertConflict(t *testing.T, c *v1.SyncConflict, wantLocal, wantRemote, wantBase string) {
	t.Helper()
	if c == nil {
		t.Fatalf("missing expected SyncConflict")
	}
	if c.GetLocalJson() != wantLocal || c.GetRemoteJson() != wantRemote || c.GetBaseJson() != wantBase {
		t.Fatalf("conflict %q = (local=%s, remote=%s, base=%s), want (local=%s, remote=%s, base=%s)",
			c.GetField(), c.GetLocalJson(), c.GetRemoteJson(), c.GetBaseJson(),
			wantLocal, wantRemote, wantBase)
	}
}
