package stream

import (
	"context"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

func TestHubStatusPriorityRedactionCoalescingAndKeepalive(t *testing.T) {
	v := newStaticVerifier()
	v.add("tok_admin", identity.Session{MemberID: "mem_admin", DeviceID: "dev_admin"})
	v.add("tok_user", identity.Session{MemberID: "mem_user", DeviceID: "dev_user"})

	roles := newFakeRoleChecker()
	roles.set("mem_admin", identity.RoleGrant{Role: identity.RoleAdmin, Scope: "all"})
	roles.set("mem_user", identity.RoleGrant{Role: identity.RoleMember, Scope: "all"})

	ts := newTestServer(t, Config{
		BootID:               "boot_hs",
		Caps:                 limits.For(limits.Lean, limits.DiskNormal),
		Verifier:             v,
		Authorizer:           NewRoleAuthorizer(nil, roles),
		HubStatusMinInterval: 80 * time.Millisecond,
		HubStatusKeepalive:   250 * time.Millisecond,
		AffectsMe: AffectsMeFunc(func(_ context.Context, memberID string, _ *v1.HubStatus) []v1.DegradedKind {
			if memberID == "mem_user" {
				return []v1.DegradedKind{v1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE}
			}
			return nil
		}),
	})

	cAdmin := dialWS(t, ts.wsURL)
	cAdmin.hello("tok_admin", "dev_admin")

	cUser := dialWS(t, ts.wsURL)
	cUser.hello("tok_user", "dev_user")

	// Publish an unsorted HubStatus containing client-only HUB_UNREACHABLE + admin-only details.
	ts.hub.UpdateHubStatus(&v1.HubStatus{
		Degraded: []*v1.DegradedReason{
			{Kind: v1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE, Since: 100},
			{Kind: v1.DegradedKind_DEGRADED_KIND_HUB_UNREACHABLE, Since: 50},
			{Kind: v1.DegradedKind_DEGRADED_KIND_ON_BATTERY, Since: 200},
			{Kind: v1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE, Since: 150},
		},
		Memory: &v1.MemoryStatus{
			Pressure:  v1.MemoryPressure_MEMORY_PRESSURE_CRITICAL,
			UsedBytes: 7 << 30,
			SwapBytes: 4 << 30,
		},
		Disk: &v1.DiskStatus{
			UsedPercent: 92,
			Level:       3,
			FreeBytes:   20 << 30,
		},
		Profile: &v1.HubProfile{
			Name:        v1.ProfileName_PROFILE_NAME_LEAN,
			MemoryBytes: 8 << 30,
			Forced:      true,
			DisplayName: "8 GB baseline",
			DisplayKey:  "hub.profile.chip.lean",
		},
		Window: &v1.WindowStatus{
			Enabled:  true,
			Active:   true,
			Manual:   true,
			ManualBy: "Alice",
			Start:    "01:00",
			End:      "05:00",
			State:    v1.WindowState_WINDOW_STATE_ACTIVE,
		},
		Ups: &v1.UpsStatus{
			Present:     true,
			OnBattery:   true,
			Percent:     42,
			MinutesLeft: 18,
			State:       v1.UpsState_UPS_STATE_ON_BATTERY,
		},
		Alerts: &v1.AlertCounts{Open: 3, Critical: 1, Unacknowledged: 2},
		OnDuty: &v1.OnDutyNow{
			RosterConfigured: true,
			Primary:          &v1.OnDutyPerson{MemberId: "mem_admin", Name: "Admin One", Until: 99999},
			Backup:           &v1.OnDutyPerson{MemberId: "mem_bak", Name: "Backup Two", Until: 99999},
		},
	})

	// Admin receives full details and priority-sorted degraded list (no HUB_UNREACHABLE).
	fAdmin := cAdmin.readFrame(2 * time.Second)
	hsAdmin := fAdmin.GetHubStatus()
	if hsAdmin == nil {
		t.Fatalf("expected HubStatus for admin, got %+v", fAdmin)
	}
	if len(hsAdmin.GetDegraded()) != 3 ||
		hsAdmin.GetDegraded()[0].GetKind() != v1.DegradedKind_DEGRADED_KIND_ON_BATTERY ||
		hsAdmin.GetDegraded()[1].GetKind() != v1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE ||
		hsAdmin.GetDegraded()[2].GetKind() != v1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE {
		t.Fatalf("admin degraded reasons not sorted/filtered: %+v", hsAdmin.GetDegraded())
	}
	if hsAdmin.GetAlerts().GetOpen() != 3 || hsAdmin.GetMemory().GetSwapBytes() != 4<<30 ||
		hsAdmin.GetDisk().GetUsedPercent() != 92 || hsAdmin.GetOnDuty().GetBackup().GetName() != "Backup Two" {
		t.Fatalf("admin should receive full HubStatus fields: %+v", hsAdmin)
	}

	// Non-admin receives redacted fields + affects_me + window manual_by.
	fUser := cUser.readFrame(2 * time.Second)
	hsUser := fUser.GetHubStatus()
	if hsUser == nil {
		t.Fatalf("expected HubStatus for user, got %+v", fUser)
	}
	if hsUser.GetAlerts() != nil {
		t.Fatalf("non-admin must not receive alerts: %+v", hsUser.GetAlerts())
	}
	if hsUser.GetMemory().GetPressure() != v1.MemoryPressure_MEMORY_PRESSURE_CRITICAL || hsUser.GetMemory().GetSwapBytes() != 0 {
		t.Fatalf("non-admin memory must carry pressure only: %+v", hsUser.GetMemory())
	}
	if hsUser.GetDisk().GetLevel() != 3 || hsUser.GetDisk().GetUsedPercent() != 0 || hsUser.GetDisk().GetFreeBytes() != 0 {
		t.Fatalf("non-admin disk must carry level only: %+v", hsUser.GetDisk())
	}
	if hsUser.GetUps().GetState() != v1.UpsState_UPS_STATE_ON_BATTERY || !hsUser.GetUps().GetOnBattery() || hsUser.GetUps().GetPercent() != 0 {
		t.Fatalf("non-admin ups must carry on_battery and state only: %+v", hsUser.GetUps())
	}
	if hsUser.GetOnDuty().GetPrimary().GetName() != "Admin One" || hsUser.GetOnDuty().GetPrimary().GetMemberId() != "" || hsUser.GetOnDuty().GetBackup() != nil {
		t.Fatalf("non-admin on_duty must carry primary name only: %+v", hsUser.GetOnDuty())
	}
	if hsUser.GetWindow().GetManualBy() != "Alice" {
		t.Fatalf("non-admin window must keep manual_by: %+v", hsUser.GetWindow())
	}
	if len(hsUser.GetAffectsMe()) != 1 || hsUser.GetAffectsMe()[0] != v1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE {
		t.Fatalf("non-admin affects_me = %+v, want [WINDOW_ACTIVE]", hsUser.GetAffectsMe())
	}

	// Verify reducer projection on the HubStatus frame.
	hubState := reducers.ReduceHub(reducers.NewHubState(), fUser)
	if !hubState.HeaderIndicator.Visible || hubState.HeaderIndicator.PrimaryKind != "DEGRADED_KIND_ON_BATTERY" || hubState.HeaderIndicator.ExtraCount != 2 {
		t.Fatalf("unexpected header indicator projection: %+v", hubState.HeaderIndicator)
	}

	// Rapid burst of updates coalesces to one broadcast per HubStatusMinInterval, delivering latest state.
	for i := 0; i < 5; i++ {
		ts.hub.UpdateHubStatus(&v1.HubStatus{Recovering: i == 4})
	}
	hsLatest := cUser.readFrame(2 * time.Second).GetHubStatus()
	if hsLatest == nil || !hsLatest.GetRecovering() || len(hsLatest.GetDegraded()) != 0 {
		t.Fatalf("expected coalesced latest healthy HubStatus(recovering=true), got %+v", hsLatest)
	}

	// Keepalive delivers HubStatus again after HubStatusKeepalive (250ms).
	hsKeepalive := cUser.readFrame(1 * time.Second).GetHubStatus()
	if hsKeepalive == nil {
		t.Fatalf("expected HubStatus keepalive frame")
	}
}
