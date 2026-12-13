package limits

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"time"
)

// ErrBadOverride marks a guildd.yaml cap override that cannot be applied at all: an unknown or
// non-overridable key, or a malformed or non-positive value. guildd treats it as a configuration
// error (exit 78).
var ErrBadOverride = errors.New("bad cap override")

// Refusal records an override that tried to raise a cap above its profile value
// (CAP_EXCEEDS_PROFILE, Master Plan 21.5). The profile value is kept.
type Refusal struct {
	Key          string // guildd.yaml key
	Configured   string // the value in guildd.yaml
	ProfileValue string // the value kept
}

type valueKind int

const (
	kindCount valueKind = iota
	kindBytes
	kindDuration
	kindBool
)

// overrideField is one overridable cap; tables.go lists them in overrideFields.
type overrideField struct {
	name          string
	kind          valueKind
	zeroUnlimited bool // 0 in the profile means "no limit", so any positive value lowers it
	get           func(c *Caps) int64
	set           func(c *Caps, v int64)
}

var bytesValue = regexp.MustCompile(`^(\d+)(KiB|MiB|GiB)?$`)

// OverrideKeys returns the guildd.yaml keys that may lower a cap, sorted.
func OverrideKeys() []string {
	keys := make([]string, 0, len(overrideFields))
	for k := range overrideFields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ApplyOverrides returns base with the configured caps lowered. Config may lower a cap but never
// raise it above the profile (Dev Plan §0.2 item 17): a raise is not applied and is returned as a
// Refusal for guildd to log as cap_exceeds_profile. Values are positive integers (counts), integers
// with an optional KiB/MiB/GiB suffix (bytes), Go durations, or true/false (a permission can only be
// turned off). base is not modified.
func ApplyOverrides(base Caps, overrides map[string]string) (Caps, []Refusal, error) {
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := base
	var refused []Refusal
	for _, key := range keys {
		f, ok := overrideFields[key]
		if !ok {
			return base, nil, fmt.Errorf("limits: %w: unknown or non-overridable key %q (overridable: %v)",
				ErrBadOverride, key, OverrideKeys())
		}
		v, err := parseOverride(f.kind, overrides[key])
		if err != nil {
			return base, nil, fmt.Errorf("limits: %w: %s: %w", ErrBadOverride, key, err)
		}
		cur := f.get(&out)
		if lowers(f, cur, v) {
			f.set(&out, v)
			continue
		}
		refused = append(refused, Refusal{Key: key, Configured: overrides[key], ProfileValue: format(f.kind, cur)})
	}
	return out, refused, nil
}

// lowers reports whether v is at or below the profile value cur.
func lowers(f overrideField, cur, v int64) bool {
	if f.kind == kindBool {
		return v == 0 || cur != 0
	}
	if cur == 0 && f.zeroUnlimited {
		return true
	}
	return v <= cur
}

func parseOverride(kind valueKind, s string) (int64, error) {
	switch kind {
	case kindBool:
		b, err := strconv.ParseBool(s)
		if err != nil {
			return 0, fmt.Errorf("want true or false: %w", err)
		}
		return boolInt(b), nil
	case kindDuration:
		d, err := time.ParseDuration(s)
		if err != nil || d <= 0 {
			return 0, fmt.Errorf("want a positive duration such as 90s or 2m, got %q", s)
		}
		return int64(d), nil
	case kindBytes:
		m := bytesValue.FindStringSubmatch(s)
		if m == nil {
			return 0, fmt.Errorf("want <integer>[KiB|MiB|GiB], got %q", s)
		}
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("want a positive size, got %q", s)
		}
		unit := map[string]int64{"": 1, "KiB": int64(kib), "MiB": int64(mib), "GiB": int64(gib)}[m[2]]
		return n * unit, nil
	default:
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("want a positive integer, got %q", s)
		}
		return n, nil
	}
}

func format(kind valueKind, v int64) string {
	switch kind {
	case kindBool:
		return strconv.FormatBool(v != 0)
	case kindDuration:
		return time.Duration(v).String()
	default:
		return strconv.FormatInt(v, 10)
	}
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
