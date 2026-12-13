package profile

import (
	"errors"
	"fmt"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

// Name, DiskClass and Caps are the limits types; profile re-exports them so callers can write
// profile.Lean and profile.Caps (Dev Plan §19.3).
type (
	Name      = limits.Name
	DiskClass = limits.DiskClass
	Caps      = limits.Caps
)

// Profile keys and disk classes.
const (
	Lean       = limits.Lean
	Standard   = limits.Standard
	Plus       = limits.Plus
	DiskSmall  = limits.DiskSmall
	DiskNormal = limits.DiskNormal
)

const (
	gib        = uint64(1) << 30
	leanBelow  = 12 * gib      // memory < 12 GiB -> lean (Master Plan 21.3 step 2)
	plusFrom   = 24 * gib      // memory >= 24 GiB -> plus
	smallBelow = uint64(400e9) // data volume < 400 GB (decimal) -> disk-small (21.3 step 3)

	// DefaultDataRoot is the hub data root whose volume is measured (Dev Plan §19.3).
	DefaultDataRoot = "/Users/guildhall/GuildHall"
	// ConfigKey is the guildd.yaml key of the profile.
	ConfigKey = "hub.profile"
	auto      = "auto"
)

var (
	// ErrBadConfig marks an unknown hub.profile or hub.disk_class value or a bad cap override; guildd
	// exits 78 (EX_CONFIG) on it at start.
	ErrBadConfig = errors.New("bad hub profile configuration")
	// ErrProfileExceedsHardware is PROFILE_EXCEEDS_HARDWARE (wire reason profile_exceeds_hardware).
	ErrProfileExceedsHardware = errors.New("profile_exceeds_hardware")
	// ErrProbe marks hardware detection that returned an impossible value.
	ErrProbe = errors.New("hardware probe")
)

// Config is the part of guildd.yaml profile reads.
type Config struct {
	Profile      string            // hub.profile: auto|lean|standard|plus ("" = auto)
	DiskClass    string            // hub.disk_class: auto|small|normal (disk-small|disk-normal accepted)
	DataRoot     string            // "" = DefaultDataRoot
	CapOverrides map[string]string // caps.* and the other keys of limits.OverrideKeys
}

// Resolved is the outcome of detection and selection.
type Resolved struct {
	Name        Name
	Disk        DiskClass
	MemBytes    uint64 // hw.memsize
	DiskBytes   uint64 // statfs f_blocks * f_bsize of the data volume
	Auto        Name
	AutoDisk    DiskClass
	Forced      bool   // hub.profile named a lower profile than the hardware, and it was accepted
	Refused     string // the refused hub.profile value (PROFILE_EXCEEDS_HARDWARE), or ""
	DiskForced  bool   // hub.disk_class forced disk-small on a normal disk
	DiskRefused string // the refused hub.disk_class value (DISK_CLASS_EXCEEDS_HARDWARE), or ""
	Configured  string // hub.profile as configured ("auto" when empty)
}

// HardwareProfile is the auto profile for a physical memory size.
func HardwareProfile(memBytes uint64) Name {
	switch {
	case memBytes < leanBelow:
		return Lean
	case memBytes < plusFrom:
		return Standard
	default:
		return Plus
	}
}

// HardwareDiskClass is the auto disk class for a data-volume capacity.
func HardwareDiskClass(volumeBytes uint64) DiskClass {
	if volumeBytes < smallBelow {
		return DiskSmall
	}
	return DiskNormal
}

// Resolve detects the hardware and applies Master Plan 21.3 steps 1–8. It has no side effects;
// Start logs, audits and publishes the result.
func Resolve(cfg Config, p Probe) (Resolved, error) {
	mem, err := p.MemBytes()
	if err != nil {
		return Resolved{}, fmt.Errorf("profile: hw.memsize: %w", err)
	}
	root := cfg.DataRoot
	if root == "" {
		root = DefaultDataRoot
	}
	vol, err := p.VolumeBytes(root)
	if err != nil {
		return Resolved{}, fmt.Errorf("profile: statfs %s: %w", root, err)
	}
	if mem == 0 || vol == 0 {
		return Resolved{}, fmt.Errorf("profile: %w: memsize %d, volume %d bytes", ErrProbe, mem, vol)
	}
	r := Resolved{MemBytes: mem, DiskBytes: vol, Auto: HardwareProfile(mem), AutoDisk: HardwareDiskClass(vol)}
	if err := r.selectProfile(cfg.Profile); err != nil {
		return Resolved{}, err
	}
	if err := r.selectDisk(cfg.DiskClass); err != nil {
		return Resolved{}, err
	}
	return r, nil
}

func (r *Resolved) selectProfile(configured string) error {
	if configured == "" {
		configured = auto
	}
	r.Configured = configured
	want, err := parseProfile(configured, r.Auto)
	if err != nil {
		return err
	}
	switch {
	case want.Rank() > r.Auto.Rank():
		r.Name, r.Refused = r.Auto, configured // step 7: refuse, start in auto
	default:
		r.Name, r.Forced = want, want != r.Auto // steps 5 and 6
	}
	return nil
}

func (r *Resolved) selectDisk(configured string) error {
	switch configured {
	case "", auto:
		r.Disk = r.AutoDisk
	case "small", string(DiskSmall):
		r.Disk, r.DiskForced = DiskSmall, r.AutoDisk != DiskSmall
	case "normal", string(DiskNormal):
		r.Disk = r.AutoDisk
		if r.AutoDisk == DiskSmall {
			r.DiskRefused = configured // step 8: DISK_CLASS_EXCEEDS_HARDWARE, start in disk-small
		}
	default:
		return fmt.Errorf("profile: %w: unknown hub.disk_class %q (want auto, small or normal)", ErrBadConfig, configured)
	}
	return nil
}

// parseProfile maps a hub.profile value to a profile; "auto" maps to the hardware profile.
func parseProfile(v string, hardware Name) (Name, error) {
	if v == auto {
		return hardware, nil
	}
	if n := Name(v); n.Rank() >= 0 {
		return n, nil
	}
	return "", fmt.Errorf("profile: %w: unknown hub.profile %q (want auto, lean, standard or plus)", ErrBadConfig, v)
}
