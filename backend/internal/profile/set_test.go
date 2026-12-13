package profile_test

import (
	"errors"
	"reflect"
	"sync"
	"testing"

	"github.com/CodeByVoid/guildhall/backend/internal/profile"
)

func TestSetHubProfile(t *testing.T) {
	tests := []struct {
		name        string
		mem         uint64
		startWith   string
		set         string
		wantRestart bool
	}{
		{"lower to lean on 16 GiB", 16 * gib, "", "lean", true},
		{"back to auto from forced lean", 16 * gib, "lean", "auto", true},
		{"explicit value equal to running", 16 * gib, "", "standard", false},
		{"auto when already auto", 24 * gib, "", "auto", false},
		{"standard on a 24 GiB hub", 24 * gib, "", "standard", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(tt.mem, disk512)
			m := h.start(t, profile.Config{Profile: tt.startWith})
			running := m.Caps()
			hp, err := m.SetHubProfile(t.Context(), "mem_admin", tt.set)
			if err != nil {
				t.Fatalf("SetHubProfile: %v", err)
			}
			if got := h.cfg.values["hub.profile"]; got != tt.set {
				t.Errorf("config hub.profile = %q, want %q", got, tt.set)
			}
			if hp.RestartNeeded != tt.wantRestart || m.HubProfile().RestartNeeded != tt.wantRestart {
				t.Errorf("restart_needed = %v, want %v", hp.RestartNeeded, tt.wantRestart)
			}
			if hp.Configured != tt.set {
				t.Errorf("Configured = %q", hp.Configured)
			}
			ev := h.pub.last(t)
			if ev.topic != "hub" || ev.event != "hub.profile" || ev.payload.RestartNeeded != tt.wantRestart {
				t.Errorf("published %+v", ev)
			}
			// Caps never change at runtime (Master Plan 21.3).
			if !reflect.DeepEqual(m.Caps(), running) {
				t.Error("caps changed without a restart")
			}
			last := h.audit.events[len(h.audit.events)-1]
			old := tt.startWith
			if old == "" {
				old = "auto"
			}
			if last.Action != "setting.changed" || last.Actor != "mem_admin" || last.Detail["key"] != "hub.profile" ||
				last.Detail["old_value"] != old || last.Detail["new_value"] != tt.set {
				t.Errorf("audit = %+v", last)
			}
		})
	}
}

func TestSetHubProfileRefusals(t *testing.T) {
	writeErr := errors.New("ops repo unreachable")
	tests := []struct {
		name     string
		mem      uint64
		set      string
		writeErr error
		want     error
	}{
		{"above hardware", 16 * gib, "plus", nil, profile.ErrProfileExceedsHardware},
		{"unknown value", 16 * gib, "max", nil, profile.ErrBadConfig},
		{"empty value", 16 * gib, "", nil, profile.ErrBadConfig},
		{"config write fails", 16 * gib, "lean", writeErr, writeErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(tt.mem, disk512)
			m := h.start(t, profile.Config{})
			h.cfg.err = tt.writeErr
			published := len(h.pub.events)
			_, err := m.SetHubProfile(t.Context(), "mem_admin", tt.set)
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			if len(h.cfg.values) != 0 || m.HubProfile().RestartNeeded || len(h.pub.events) != published ||
				len(h.audit.events) != 0 {
				t.Fatal("a refused change left a trace")
			}
		})
	}
}

func TestSetHubProfilePublishFailureKeepsState(t *testing.T) {
	h := newHarness(16*gib, disk512)
	m := h.start(t, profile.Config{})
	pubErr := errors.New("stream down")
	h.pub.err = pubErr
	if _, err := m.SetHubProfile(t.Context(), "mem_admin", "lean"); !errors.Is(err, pubErr) {
		t.Fatalf("err = %v", err)
	}
	// The value is in guildd.yaml, so the state must say a restart is needed.
	if hp := m.HubProfile(); !hp.RestartNeeded || hp.Configured != "lean" {
		t.Fatalf("HubProfile = %+v", hp)
	}
}

func TestSetHubProfileConcurrent(t *testing.T) {
	h := newHarness(32*gib, disk512)
	m := h.start(t, profile.Config{})
	var wg sync.WaitGroup
	for _, v := range []string{"lean", "standard", "plus", "auto", "lean", "standard"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.SetHubProfile(t.Context(), "mem_admin", v); err != nil {
				t.Errorf("SetHubProfile(%s): %v", v, err)
			}
			_ = m.HubProfile()
		}()
	}
	wg.Wait()
	hp := m.HubProfile()
	if want := hp.Configured == "lean" || hp.Configured == "standard"; hp.RestartNeeded != want {
		t.Fatalf("HubProfile = %+v", hp)
	}
}
