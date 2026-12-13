package flags_test

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/flags"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

func openFlagsHarness(t *testing.T) (*store.Store, *audit.Log, *policy.Engine, *testkit.FakeClock, []string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	clk := testkit.NewClock(time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC))

	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(dir, "guild.db"),
		CacheSizeBytes: 8 << 20,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	aud, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(dir, "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	// Seed 10 active test members; mem_alice is super_admin, mem_bob is admin.
	memberIDs := []string{
		"mem_alice", "mem_bob", "mem_carol", "mem_dave", "mem_erin",
		"mem_frank", "mem_grace", "mem_heidi", "mem_ivan", "mem_judy",
	}
	nowMs := clk.UnixMilli()
	err = st.Tx(ctx, func(w *store.Writer) error {
		for i, mid := range memberIDs {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO member (id, feishu_open_id, name, status, language)
				VALUES (?, ?, ?, 'active', 'en')`,
				mid, fmt.Sprintf("ou_%02d", i+1), fmt.Sprintf("Member %02d", i+1)); err != nil {
				return err
			}
			role := "member"
			switch i {
			case 0:
				role = "super_admin"
			case 1:
				role = "admin"
			}
			if _, err := w.ExecContext(ctx, `
				INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason)
				VALUES (?, ?, 'all', 'init', ?, 'seed')`, mid, role, nowMs); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed 10 members: %v", err)
	}
	return st, aud, pol, clk, memberIDs
}

// TestWP518AcceptancePercentageRolloutReconnectStabilityAndMeTopicDiff verifies Dev Plan §22.8 WP-518:
//  1. A flag at 30% rollout reaches ~3 of 10 test members (deterministic SHA-256 bucketing)
//     and stays 100% identical across reconnects and fresh Service restarts.
//  2. Precedence order works: member override > role rule > percentage > default.
//  3. `WelcomeDecorator` delivers the evaluated map into `Welcome.feature_flags`.
//  4. Updating a flag appends `flags.changed` events onto affected members' `me:<member_id>`
//     topic in SQLite `event` table, cleanly applied by `stream/reducers.ApplyMe`.
func TestWP518AcceptancePercentageRolloutReconnectStabilityAndMeTopicDiff(t *testing.T) {
	ctx := context.Background()
	st, aud, pol, clk, memberIDs := openFlagsHarness(t)

	svc, err := flags.New(flags.Deps{
		Store: st,
		Roles: flags.NewPolicyRoleResolver(pol),
		Audit: flags.NewAuditAdapter(aud),
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("flags.New: %v", err)
	}
	if err := svc.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}

	// 1. Create a 30% rollout flag ("board.layout_v2", per Master Plan Part 23.18).
	pct30 := 30
	setRes, err := svc.SetFlag(ctx, flags.SetFlagInput{
		Key:          "board.layout_v2",
		Description:  "Gradual rollout of new P22 board layout",
		DefaultValue: false,
		Rules:        flags.Rules{Percentage: &pct30},
		ActorID:      "mem_alice",
	})
	if err != nil {
		t.Fatalf("SetFlag(30%%): %v", err)
	}
	if setRes.Flag.Version != 1 {
		t.Fatalf("expected version 1, got %d", setRes.Flag.Version)
	}

	// Evaluate WelcomeFlags for all 10 test members.
	firstPass := make(map[string]bool, len(memberIDs))
	enabledCount := 0
	for _, mid := range memberIDs {
		wf, err := svc.WelcomeFlags(ctx, mid)
		if err != nil {
			t.Fatalf("WelcomeFlags(%s): %v", mid, err)
		}
		firstPass[mid] = wf["board.layout_v2"]
		if wf["board.layout_v2"] {
			enabledCount++
		}
	}
	// 30% of 10 test members reaches ~3 (exact 3 for this 10-member set, within 2..4).
	if enabledCount < 2 || enabledCount > 4 {
		t.Fatalf("30%% rollout enabled %d/10 members (want ~3, range 2..4); map=%v", enabledCount, firstPass)
	}

	// Verify statistical calibration across 1000 distinct member IDs (~30% +/- 4%).
	var enabled1000 int
	for i := 0; i < 1000; i++ {
		if setRes.Flag.Evaluate(fmt.Sprintf("mem_sample_%04d", i), nil) {
			enabled1000++
		}
	}
	if enabled1000 < 260 || enabled1000 > 340 {
		t.Fatalf("30%% rollout across 1000 members enabled %d (want 260..340)", enabled1000)
	}

	// 2. Reconnect stability: construct a brand-new Service against the same SQLite DB and verify
	//    every member receives the EXACT same flag evaluation across reconnects!
	restartedSvc, err := flags.New(flags.Deps{
		Store: st,
		Roles: flags.NewPolicyRoleResolver(pol),
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("flags.New(restarted): %v", err)
	}
	decorator := &flags.WelcomeDecorator{Flags: restartedSvc}
	for _, mid := range memberIDs {
		mw, err := decorator.LoadWelcome(ctx, identity.Session{MemberID: mid})
		if err != nil {
			t.Fatalf("LoadWelcome(%s): %v", mid, err)
		}
		if mw.FeatureFlags["board.layout_v2"] != firstPass[mid] {
			t.Fatalf("member %s flag drifted across reconnect: first=%v after=%v",
				mid, firstPass[mid], mw.FeatureFlags["board.layout_v2"])
		}
	}

	// 3. Verify precedence order: member override > role rule > percentage > default.
	//    Give role `admin` true (mem_bob), explicitly override `mem_bob` to false, and override `mem_judy` to true!
	updRes, err := svc.SetFlag(ctx, flags.SetFlagInput{
		Key:          "board.layout_v2",
		Description:  "Updated rules with role and member overrides",
		DefaultValue: false,
		Rules: flags.Rules{
			MemberOverrides: map[string]bool{
				"mem_bob":  false, // overrides admin role rule!
				"mem_judy": true,  // overrides percentage!
			},
			RoleRules: []flags.RoleRule{
				{Role: "super_admin", Enabled: true}, // enables mem_alice!
				{Role: "admin", Enabled: true},       // would enable mem_bob, overridden above
			},
			Percentage: &pct30,
		},
		ActorID: "mem_alice",
	})
	if err != nil {
		t.Fatalf("SetFlag(precedence): %v", err)
	}
	if updRes.Flag.Version != 2 {
		t.Fatalf("expected version 2, got %d", updRes.Flag.Version)
	}

	checkFlag := func(mid string, want bool) {
		t.Helper()
		wf, err := svc.WelcomeFlags(ctx, mid)
		if err != nil {
			t.Fatalf("WelcomeFlags(%s): %v", mid, err)
		}
		if wf["board.layout_v2"] != want {
			t.Fatalf("member %s board.layout_v2 = %v, want %v", mid, wf["board.layout_v2"], want)
		}
	}
	checkFlag("mem_alice", true) // super_admin role rule
	checkFlag("mem_bob", false)  // member override beats admin role rule
	checkFlag("mem_judy", true)  // member override beats percentage

	// 4. Verify `flags.changed` event was persisted onto topic `me:<memberID>` and applies cleanly
	//    via stream/reducers!
	if len(updRes.NotifiedMembers) == 0 {
		t.Fatalf("expected at least 1 affected member notified via me topic diff event")
	}
	sampleDiff := updRes.NotifiedMembers[0]
	var (
		evType  string
		payload []byte
	)
	if err := st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT type, payload FROM event WHERE topic = ? AND seq = ?`,
			sampleDiff.Topic, sampleDiff.EventSeq).Scan(&evType, &payload)
	}); err != nil {
		t.Fatalf("read persisted me event (%s/%d): %v", sampleDiff.Topic, sampleDiff.EventSeq, err)
	}
	if evType != flags.EventFlagsChanged {
		t.Fatalf("event type = %q, want %q", evType, flags.EventFlagsChanged)
	}
	var pbFlags v1.FlagsChanged
	if err := protojson.Unmarshal(payload, &pbFlags); err != nil {
		t.Fatalf("unmarshal v1.FlagsChanged: %v", err)
	}
	if !reflect.DeepEqual(pbFlags.GetFlags(), sampleDiff.FullFlags) {
		t.Fatalf("decoded FlagsChanged = %v, want %v", pbFlags.GetFlags(), sampleDiff.FullFlags)
	}

	// Verify stream MeReducer consumes initial Snapshot + live Event_FlagsChanged seamlessly.
	meState := reducers.NewMeState()
	meState = reducers.ReduceMe(meState, &v1.ServerFrame{
		Frame: &v1.ServerFrame_Snapshot{
			Snapshot: &v1.Snapshot{
				Topic: "me",
				Seq:   sampleDiff.EventSeq - 1,
				State: &v1.Snapshot_Me{
					Me: &v1.MeSnapshot{},
				},
			},
		},
	})
	meState = reducers.ReduceMe(meState, &v1.ServerFrame{
		Frame: &v1.ServerFrame_Event{
			Event: &v1.Event{
				Topic: "me",
				Seq:   sampleDiff.EventSeq,
				Type:  flags.EventFlagsChanged,
				Payload: &v1.Event_FlagsChanged{
					FlagsChanged: &pbFlags,
				},
			},
		},
	})
	if !reflect.DeepEqual(meState.FeatureFlags, sampleDiff.FullFlags) {
		t.Fatalf("MeReducer FeatureFlags = %v, want %v", meState.FeatureFlags, sampleDiff.FullFlags)
	}
}
