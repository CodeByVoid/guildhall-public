package limits_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

func TestApplyOverrides(t *testing.T) {
	lean := limits.For(limits.Lean, limits.DiskNormal)
	std := limits.For(limits.Standard, limits.DiskNormal)
	small := limits.For(limits.Standard, limits.DiskSmall)
	tests := []struct {
		name        string
		base        limits.Caps
		set         map[string]string
		wantCap     string
		wantValue   any
		wantRefused []string
	}{
		{"lower a count", std, map[string]string{"caps.agent_turns_total": "8"}, "AgentTurnsTotal", 8, nil},
		{"equal is accepted", lean, map[string]string{"caps.hermes_runs": "6"}, "HermesRuns", 6, nil},
		{"raise a count is clamped", lean, map[string]string{"caps.agent_turns_total": "10"}, "AgentTurnsTotal", 6,
			[]string{"caps.agent_turns_total"}},
		{"lower bytes with unit", lean, map[string]string{"stream.send_buffer_bytes": "256KiB"},
			"StreamSendBufferBytes", uint64(256 << 10), nil},
		{"lower bytes plain", lean, map[string]string{"stream.send_buffer_bytes": "262144"},
			"StreamSendBufferBytes", uint64(256 << 10), nil},
		{"raise bytes is clamped", lean, map[string]string{"store.cache_size_bytes": "256MiB"},
			"SQLiteCacheBytes", uint64(48 << 20), []string{"store.cache_size_bytes"}},
		{"lower duration", std, map[string]string{"caps.codex_idle_stop": "3m"}, "CodexIdleStop", 3 * time.Minute, nil},
		{"raise duration is clamped", lean, map[string]string{"caps.hermes_idle_stop": "15m"},
			"HermesIdleStop", 5 * time.Minute, []string{"caps.hermes_idle_stop"}},
		{"turn a permission off", std, map[string]string{"caps.windows_vm": "false"}, "WindowsVMOnHub", false, nil},
		{"turn a permission on is refused", lean, map[string]string{"caps.wall_on_hub": "true"}, "WallOnHub", false,
			[]string{"caps.wall_on_hub"}},
		{"set a cap where the profile has none", std, map[string]string{"caps.xcodebuild_jobs": "6"},
			"XcodebuildJobs", 6, nil},
		{"worktree cap on disk-normal", std, map[string]string{"caps.worktrees_active": "20"},
			"WorktreesActiveCap", 20, nil},
		{"raise worktree cap on disk-small", small, map[string]string{"caps.worktrees_active": "13"},
			"WorktreesActiveCap", 12, []string{"caps.worktrees_active"}},
		{"Windows VM on a small disk stays off", small, map[string]string{"caps.windows_vm": "true"},
			"WindowsVMOnHub", false, []string{"caps.windows_vm"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, refused, err := limits.ApplyOverrides(tt.base, tt.set)
			if err != nil {
				t.Fatalf("ApplyOverrides: %v", err)
			}
			if v := entryValue(got, tt.wantCap); !reflect.DeepEqual(v, tt.wantValue) {
				t.Errorf("%s = %#v, want %#v", tt.wantCap, v, tt.wantValue)
			}
			var keys []string
			for _, r := range refused {
				keys = append(keys, r.Key)
				if r.Configured == "" || r.ProfileValue == "" {
					t.Errorf("refusal %+v lacks values", r)
				}
			}
			if !reflect.DeepEqual(keys, tt.wantRefused) {
				t.Errorf("refused %v, want %v", keys, tt.wantRefused)
			}
			// The base value is never modified.
			if !reflect.DeepEqual(tt.base.Entries(), limitsFor(tt.base).Entries()) {
				t.Error("ApplyOverrides modified its input")
			}
		})
	}
}

func TestApplyOverridesErrors(t *testing.T) {
	base := limits.For(limits.Standard, limits.DiskNormal)
	tests := map[string]map[string]string{
		"unknown key":            {"caps.turbo": "1"},
		"not overridable":        {"caps.turns_per_thread": "1"},
		"malformed count":        {"caps.hermes_runs": "six"},
		"zero count":             {"caps.hermes_runs": "0"},
		"negative count":         {"caps.hermes_runs": "-1"},
		"zero means unlimited":   {"caps.xcodebuild_jobs": "0"},
		"malformed bytes":        {"stream.send_buffer_bytes": "1.5MiB"},
		"malformed duration":     {"caps.codex_idle_stop": "soon"},
		"zero duration":          {"caps.codex_idle_stop": "0s"},
		"malformed bool":         {"caps.windows_vm": "maybe"},
		"one bad key among good": {"caps.hermes_runs": "4", "caps.nope": "1"},
	}
	for name, set := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, err := limits.ApplyOverrides(base, set)
			if !errors.Is(err, limits.ErrBadOverride) {
				t.Fatalf("err = %v, want ErrBadOverride", err)
			}
		})
	}
}

func TestApplyOverridesNilIsIdentity(t *testing.T) {
	base := limits.For(limits.Lean, limits.DiskSmall)
	got, refused, err := limits.ApplyOverrides(base, nil)
	if err != nil || len(refused) != 0 || !reflect.DeepEqual(got, base) {
		t.Fatalf("ApplyOverrides(nil) = %v, %v, %v", got.Name(), refused, err)
	}
}

func limitsFor(c limits.Caps) limits.Caps { return limits.For(c.Name(), c.DiskClass()) }

func entryValue(c limits.Caps, name string) any {
	for _, e := range c.Entries() {
		if e.Name == name {
			return e.Value
		}
	}
	return nil
}
