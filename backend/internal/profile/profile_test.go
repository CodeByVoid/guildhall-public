package profile_test

import (
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/CodeByVoid/guildhall/backend/internal/limits/limitstest"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
)

// Data-volume capacities as statfs reports them (Master Plan 21.2): a 256 GB Mac mini about 245 GB,
// a 512 GB one about 494 GB, decimal.
const (
	disk256 = uint64(245e9)
	disk512 = uint64(494e9)
)

// WP-014 acceptance: memsize 8, 16, 24, 32 GiB x disk 256 GB / 512 GB give the Master Plan Part 21
// profile, disk class and every cap value.
func TestStartAutoProfileAndEveryCap(t *testing.T) {
	tests := []struct {
		memGiB  uint64
		disk    uint64
		want    profile.Name
		display string
		class   profile.DiskClass
	}{
		{8, disk256, profile.Lean, "8 GB baseline", profile.DiskSmall},
		{8, disk512, profile.Lean, "8 GB baseline", profile.DiskNormal},
		{16, disk256, profile.Standard, "16 GB", profile.DiskSmall},
		{16, disk512, profile.Standard, "16 GB", profile.DiskNormal},
		{24, disk256, profile.Plus, "24 GB+", profile.DiskSmall},
		{24, disk512, profile.Plus, "24 GB+", profile.DiskNormal},
		{32, disk256, profile.Plus, "24 GB+", profile.DiskSmall},
		{32, disk512, profile.Plus, "24 GB+", profile.DiskNormal},
	}
	for _, tt := range tests {
		t.Run(string(tt.want)+"/"+string(tt.class)+"/"+strconv.FormatUint(tt.memGiB, 10)+"GiB", func(t *testing.T) {
			h := newHarness(tt.memGiB*gib, tt.disk)
			m := h.start(t, profile.Config{})
			r := m.Resolved()
			if r.Name != tt.want || r.Auto != tt.want || r.Disk != tt.class || r.Forced || r.Refused != "" {
				t.Fatalf("Resolved = %+v", r)
			}
			c := m.Caps()
			if c.Name() != tt.want || c.DiskClass() != tt.class || c.DisplayName() != tt.display {
				t.Fatalf("Caps = %s/%s %q", c.Name(), c.DiskClass(), c.DisplayName())
			}
			want := limitstest.Want(tt.want, tt.class)
			got := map[string]any{}
			for _, e := range c.Entries() {
				got[e.Name] = e.Value
			}
			if !reflect.DeepEqual(got, want) {
				for k, w := range want {
					if !reflect.DeepEqual(got[k], w) {
						t.Errorf("cap %s = %#v, want %#v", k, got[k], w)
					}
				}
				t.Fatalf("caps differ from the fixture (%d vs %d entries)", len(got), len(want))
			}
			ev := h.pub.last(t)
			if ev.topic != "hub" || ev.event != "hub.profile" || ev.payload.RestartNeeded ||
				ev.payload.Name != tt.want || ev.payload.DisplayName != tt.display ||
				ev.payload.MemoryBytes != tt.memGiB*gib || ev.payload.DataVolumeBytes != tt.disk {
				t.Fatalf("published %+v", ev)
			}
			if len(h.audit.events) != 0 || len(h.alerts.alerts) != 0 {
				t.Fatalf("unexpected audit %v / alerts %v", h.audit.actions(), h.alerts.alerts)
			}
		})
	}
}

// WP-014 acceptance: forcing plus on 16 GiB starts standard with the audit record.
func TestForcedPlusOn16GiBStartsStandard(t *testing.T) {
	h := newHarness(16*gib, disk512)
	m := h.start(t, profile.Config{Profile: "plus"})
	r := m.Resolved()
	if r.Name != profile.Standard || r.Refused != "plus" || r.Forced {
		t.Fatalf("Resolved = %+v", r)
	}
	if m.Caps().Name() != profile.Standard || m.Caps().AgentTurnsTotal() != 10 {
		t.Fatalf("caps of %s, turns %d", m.Caps().Name(), m.Caps().AgentTurnsTotal())
	}
	if got := h.audit.actions(); !reflect.DeepEqual(got, []string{"hub.profile_refused"}) {
		t.Fatalf("audit = %v", got)
	}
	ev := h.audit.events[0]
	if ev.Actor != "system" || ev.Detail["wanted"] != "plus" || ev.Detail["hardware"] != "standard" ||
		ev.Detail["memsize_bytes"] != 16*gib {
		t.Fatalf("audit event = %+v", ev)
	}
	if len(h.alerts.alerts) != 1 || h.alerts.alerts[0].Kind != "hub_profile_refused" ||
		h.alerts.alerts[0].Severity != "warning" || h.alerts.alerts[0].DedupeKey != "hub_profile_refused:boot_test" {
		t.Fatalf("alerts = %+v", h.alerts.alerts)
	}
	logs := h.logs.String()
	if !strings.Contains(logs, `"level":"ERROR"`) || !strings.Contains(logs, `"msg":"profile_exceeds_hardware"`) ||
		!strings.Contains(logs, `"wanted":"plus"`) || !strings.Contains(logs, `"hardware":"standard"`) {
		t.Fatalf("log = %s", logs)
	}
	if p := h.pub.last(t).payload; p.RefusedValue != "plus" || p.Name != profile.Standard {
		t.Fatalf("published %+v", p)
	}
}

// WP-014 acceptance [V6]: on 8 GiB AcpAllowed is true, the window heavy budget is 4.5 GiB and the
// display name is "8 GB baseline".
func TestLeanV6Baseline(t *testing.T) {
	h := newHarness(8*gib, disk256)
	m := h.start(t, profile.Config{})
	c := m.Caps()
	if !c.AcpAllowed() {
		t.Error("AcpAllowed = false")
	}
	if got := c.WindowHeavyBudgetBytes(); got != 9*gib/2 {
		t.Errorf("WindowHeavyBudgetBytes = %d, want 4.5 GiB", got)
	}
	if got := c.DisplayName(); got != "8 GB baseline" {
		t.Errorf("DisplayName = %q", got)
	}
	if got := m.HubProfile().DisplayName; got != "8 GB baseline" {
		t.Errorf("HubProfile.DisplayName = %q", got)
	}
	if c.AgentTurnsTotal() != 6 || c.HermesRuns() != 6 || c.ExecutorProcessesTotal() != 2 || !c.CodexACPShareSlot() {
		t.Error("lean concurrency caps differ from R46/R56")
	}
}

func TestResolveSelection(t *testing.T) {
	tests := []struct {
		name        string
		mem, disk   uint64
		cfg         profile.Config
		want        profile.Name
		wantDisk    profile.DiskClass
		forced      bool
		refused     string
		diskRefused string
	}{
		{"11.99 GiB is lean", 12*gib - 1, disk512, profile.Config{}, profile.Lean, profile.DiskNormal, false, "", ""},
		{"12 GiB is standard", 12 * gib, disk512, profile.Config{}, profile.Standard, profile.DiskNormal, false, "", ""},
		{"23.99 GiB is standard", 24*gib - 1, disk512, profile.Config{}, profile.Standard, profile.DiskNormal, false, "", ""},
		{"64 GiB is plus", 64 * gib, disk512, profile.Config{}, profile.Plus, profile.DiskNormal, false, "", ""},
		{"399 GB is small", 16 * gib, 399e9, profile.Config{}, profile.Standard, profile.DiskSmall, false, "", ""},
		{"400 GB is normal", 16 * gib, 400e9, profile.Config{}, profile.Standard, profile.DiskNormal, false, "", ""},
		{"auto explicit", 16 * gib, disk512, profile.Config{Profile: "auto"}, profile.Standard, profile.DiskNormal, false, "", ""},
		{"lean forced on 16", 16 * gib, disk512, profile.Config{Profile: "lean"}, profile.Lean, profile.DiskNormal, true, "", ""},
		{"standard forced on 32", 32 * gib, disk512, profile.Config{Profile: "standard"}, profile.Standard, profile.DiskNormal, true, "", ""},
		{"same as hardware is not forced", 16 * gib, disk512, profile.Config{Profile: "standard"}, profile.Standard, profile.DiskNormal, false, "", ""},
		{"standard refused on 8", 8 * gib, disk512, profile.Config{Profile: "standard"}, profile.Lean, profile.DiskNormal, false, "standard", ""},
		{"plus refused on 8", 8 * gib, disk512, profile.Config{Profile: "plus"}, profile.Lean, profile.DiskNormal, false, "plus", ""},
		{"small forced on 512", 16 * gib, disk512, profile.Config{DiskClass: "small"}, profile.Standard, profile.DiskSmall, false, "", ""},
		{"disk-small spelling", 16 * gib, disk512, profile.Config{DiskClass: "disk-small"}, profile.Standard, profile.DiskSmall, false, "", ""},
		{"normal refused on 256", 16 * gib, disk256, profile.Config{DiskClass: "normal"}, profile.Standard, profile.DiskSmall, false, "", "normal"},
		{"normal on 512 is fine", 16 * gib, disk512, profile.Config{DiskClass: "disk-normal"}, profile.Standard, profile.DiskNormal, false, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &fakeProbe{mem: tt.mem, disk: tt.disk}
			r, err := profile.Resolve(tt.cfg, p)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if r.Name != tt.want || r.Disk != tt.wantDisk || r.Forced != tt.forced || r.Refused != tt.refused ||
				r.DiskRefused != tt.diskRefused {
				t.Fatalf("Resolve = %+v", r)
			}
			if p.path != profile.DefaultDataRoot {
				t.Errorf("statfs path = %q, want the default data root", p.path)
			}
		})
	}
}

func TestResolveErrors(t *testing.T) {
	probeErr := errors.New("sysctl failed")
	tests := map[string]struct {
		cfg   profile.Config
		probe *fakeProbe
		want  error
	}{
		"unknown profile":    {profile.Config{Profile: "huge"}, &fakeProbe{mem: 16 * gib, disk: disk512}, profile.ErrBadConfig},
		"upper-case profile": {profile.Config{Profile: "Lean"}, &fakeProbe{mem: 16 * gib, disk: disk512}, profile.ErrBadConfig},
		"unknown disk class": {profile.Config{DiskClass: "huge"}, &fakeProbe{mem: 16 * gib, disk: disk512}, profile.ErrBadConfig},
		"memsize fails":      {profile.Config{}, &fakeProbe{memErr: probeErr}, probeErr},
		"statfs fails":       {profile.Config{}, &fakeProbe{mem: 16 * gib, diskErr: probeErr}, probeErr},
		"zero memsize":       {profile.Config{}, &fakeProbe{mem: 0, disk: disk512}, profile.ErrProbe},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := profile.Resolve(tt.cfg, tt.probe); !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestStartDiskClassRefusedIsAudited(t *testing.T) {
	h := newHarness(8*gib, disk256)
	m := h.start(t, profile.Config{DiskClass: "normal"})
	if m.Resolved().Disk != profile.DiskSmall || m.Caps().WorktreesActiveCap() != 12 {
		t.Fatalf("disk = %s, worktrees cap %d", m.Resolved().Disk, m.Caps().WorktreesActiveCap())
	}
	if got := h.audit.actions(); !reflect.DeepEqual(got, []string{"hub.disk_class_refused"}) {
		t.Fatalf("audit = %v", got)
	}
	if !strings.Contains(h.logs.String(), `"msg":"disk_class_exceeds_hardware"`) {
		t.Fatalf("log = %s", h.logs.String())
	}
}

func TestStartCapOverrides(t *testing.T) {
	h := newHarness(16*gib, disk512)
	m := h.start(t, profile.Config{CapOverrides: map[string]string{
		"caps.agent_turns_total": "8",  // lower: applied
		"caps.hermes_runs":       "20", // raise: refused, profile value kept
	}})
	c := m.Caps()
	if c.AgentTurnsTotal() != 8 || c.HermesRuns() != 8 {
		t.Fatalf("turns %d, hermes %d", c.AgentTurnsTotal(), c.HermesRuns())
	}
	logs := h.logs.String()
	if !strings.Contains(logs, `"msg":"cap_exceeds_profile"`) || !strings.Contains(logs, `"key":"caps.hermes_runs"`) {
		t.Fatalf("log = %s", logs)
	}
	if r := m.CapRefusals(); len(r) != 1 || r[0].Key != "caps.hermes_runs" {
		t.Fatalf("refusals = %+v", r)
	}
}

func TestStartErrors(t *testing.T) {
	auditErr := errors.New("audit down")
	t.Run("bad override", func(t *testing.T) {
		h := newHarness(16*gib, disk512)
		_, err := profile.Start(t.Context(), profile.Config{CapOverrides: map[string]string{"caps.x": "1"}}, h.probe, h.deps())
		if !errors.Is(err, profile.ErrBadConfig) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("missing dependency", func(t *testing.T) {
		h := newHarness(16*gib, disk512)
		d := h.deps()
		d.Publisher = nil
		if _, err := profile.Start(t.Context(), profile.Config{}, h.probe, d); err == nil {
			t.Fatal("Start without a publisher succeeded")
		}
	})
	t.Run("audit failure is returned", func(t *testing.T) {
		h := newHarness(16*gib, disk512)
		h.audit.err = auditErr
		_, err := profile.Start(t.Context(), profile.Config{Profile: "plus"}, h.probe, h.deps())
		if !errors.Is(err, auditErr) {
			t.Fatalf("err = %v", err)
		}
	})
}
