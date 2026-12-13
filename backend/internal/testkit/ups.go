package testkit

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// UPSMode represents the simulated power/UPS condition for V6 UPS tests (R32, R46, hubstatus.proto).
type UPSMode string

const (
	UPSModeNone       UPSMode = "none"
	UPSModeACPower    UPSMode = "ac_power"
	UPSModeOnBattery  UPSMode = "on_battery"
	UPSModeLowBattery UPSMode = "low_battery"
	UPSModeDraining   UPSMode = "draining"
	UPSModeFlushing   UPSMode = "flushing"
)

// UPSSample represents one parsed reading from macOS `pmset -g batt`.
type UPSSample struct {
	Present     bool
	OnBattery   bool
	Percent     int
	MinutesLeft int
	ModelName   string
	State       v1.UpsState
}

// FakeUPS generates realistic macOS `pmset -g batt` output and converts state directly to
// `*v1.UpsStatus` for HubStatus and power-loss / low-battery tests (WP-024, WP-514).
type FakeUPS struct {
	mu          sync.RWMutex
	mode        UPSMode
	modelName   string
	percent     int
	minutesLeft int
}

// NewFakeUPS returns a FakeUPS initialized to AC power with a connected USB UPS at 100%.
func NewFakeUPS() *FakeUPS {
	return &FakeUPS{
		mode:        UPSModeACPower,
		modelName:   "Back-UPS 650",
		percent:     100,
		minutesLeft: 45,
	}
}

// SetNone simulates a hub with no USB UPS attached.
func (u *FakeUPS) SetNone() {
	u.mu.Lock()
	u.mode = UPSModeNone
	u.percent = 0
	u.minutesLeft = 0
	u.mu.Unlock()
}

// SetACPower simulates mains AC power with a connected UPS.
func (u *FakeUPS) SetACPower(percent int) {
	u.mu.Lock()
	u.mode = UPSModeACPower
	u.percent = clampPercent(percent)
	u.minutesLeft = 0
	u.mu.Unlock()
}

// SetOnBattery simulates running on UPS battery power (triggers `ups_on_battery` alert and
// `DEGRADED_KIND_ON_BATTERY` in HubStatus).
func (u *FakeUPS) SetOnBattery(percent, minutesLeft int) {
	u.mu.Lock()
	u.mode = UPSModeOnBattery
	u.percent = clampPercent(percent)
	u.minutesLeft = max(0, minutesLeft)
	u.mu.Unlock()
}

// SetLowBattery simulates critical low-battery shutdown pending (`draining` or `flushing`).
func (u *FakeUPS) SetLowBattery(percent, minutesLeft int, flushing bool) {
	u.mu.Lock()
	if flushing {
		u.mode = UPSModeFlushing
	} else {
		u.mode = UPSModeDraining
	}
	u.percent = clampPercent(percent)
	u.minutesLeft = max(0, minutesLeft)
	u.mu.Unlock()
}

// SetModelName overrides the simulated USB UPS device name printed in `pmset -g batt`.
func (u *FakeUPS) SetModelName(name string) {
	u.mu.Lock()
	if strings.TrimSpace(name) != "" {
		u.modelName = strings.TrimSpace(name)
	}
	u.mu.Unlock()
}

// PmsetOutput renders the exact macOS `pmset -g batt` stdout matching the current FakeUPS state.
func (u *FakeUPS) PmsetOutput() string {
	u.mu.RLock()
	defer u.mu.RUnlock()

	switch u.mode {
	case UPSModeNone:
		return "Now drawing from 'AC Power'\n"
	case UPSModeACPower:
		status := "charged"
		if u.percent < 100 {
			status = "charging"
		}
		return fmt.Sprintf(
			"Now drawing from 'AC Power'\n -UPS %s (id=12345678)\t%d%%; %s; 0:00 remaining present: true\n",
			u.modelName, u.percent, status,
		)
	default:
		hrs := u.minutesLeft / 60
		mins := u.minutesLeft % 60
		return fmt.Sprintf(
			"Now drawing from 'Battery Power'\n -UPS %s (id=12345678)\t%d%%; discharging; %d:%02d remaining present: true\n",
			u.modelName, u.percent, hrs, mins,
		)
	}
}

// HubStatusUPS returns the `*v1.UpsStatus` corresponding to the current FakeUPS state.
func (u *FakeUPS) HubStatusUPS() *v1.UpsStatus {
	u.mu.RLock()
	defer u.mu.RUnlock()

	switch u.mode {
	case UPSModeNone:
		return &v1.UpsStatus{
			Present: false,
			State:   v1.UpsState_UPS_STATE_NONE,
		}
	case UPSModeACPower:
		return &v1.UpsStatus{
			Present:     true,
			OnBattery:   false,
			Percent:     int32(u.percent), //nolint:gosec // 0..100
			MinutesLeft: 0,
			State:       v1.UpsState_UPS_STATE_NORMAL,
		}
	case UPSModeDraining, UPSModeLowBattery:
		return &v1.UpsStatus{
			Present:     true,
			OnBattery:   true,
			Percent:     int32(u.percent),     //nolint:gosec // 0..100
			MinutesLeft: int32(u.minutesLeft), //nolint:gosec // small minutes
			State:       v1.UpsState_UPS_STATE_DRAINING,
		}
	case UPSModeFlushing:
		return &v1.UpsStatus{
			Present:     true,
			OnBattery:   true,
			Percent:     int32(u.percent),     //nolint:gosec // 0..100
			MinutesLeft: int32(u.minutesLeft), //nolint:gosec // small minutes
			State:       v1.UpsState_UPS_STATE_FLUSHING,
		}
	default:
		return &v1.UpsStatus{
			Present:     true,
			OnBattery:   true,
			Percent:     int32(u.percent),     //nolint:gosec // 0..100
			MinutesLeft: int32(u.minutesLeft), //nolint:gosec // small minutes
			State:       v1.UpsState_UPS_STATE_ON_BATTERY,
		}
	}
}

var (
	pmsetPercentRe = regexp.MustCompile(`(\d+)%`)
	pmsetRemainRe  = regexp.MustCompile(`(\d+):(\d{2})\s+remaining`)
	pmsetModelRe   = regexp.MustCompile(`-UPS\s+([^\(\t]+)`)
)

// ParsePmsetOutput parses macOS `pmset -g batt` stdout into a structured UPSSample.
func ParsePmsetOutput(out string) UPSSample {
	s := UPSSample{
		State: v1.UpsState_UPS_STATE_NONE,
	}
	lower := strings.ToLower(out)
	if strings.Contains(lower, "battery power") {
		s.OnBattery = true
	}
	if m := pmsetModelRe.FindStringSubmatch(out); len(m) == 2 {
		s.Present = true
		s.ModelName = strings.TrimSpace(m[1])
	}
	if m := pmsetPercentRe.FindStringSubmatch(out); len(m) == 2 {
		if v, err := strconv.Atoi(m[1]); err == nil {
			s.Percent = clampPercent(v)
		}
	}
	if m := pmsetRemainRe.FindStringSubmatch(out); len(m) == 3 {
		h, _ := strconv.Atoi(m[1])
		mn, _ := strconv.Atoi(m[2])
		s.MinutesLeft = h*60 + mn
	}
	if !s.Present {
		s.State = v1.UpsState_UPS_STATE_NONE
	} else if !s.OnBattery {
		s.State = v1.UpsState_UPS_STATE_NORMAL
	} else if s.Percent <= 15 || (s.MinutesLeft > 0 && s.MinutesLeft <= 5) {
		s.State = v1.UpsState_UPS_STATE_DRAINING
	} else {
		s.State = v1.UpsState_UPS_STATE_ON_BATTERY
	}
	return s
}

func clampPercent(p int) int {
	if p < 0 {
		return 0
	}
	if p > 100 {
		return 100
	}
	return p
}
