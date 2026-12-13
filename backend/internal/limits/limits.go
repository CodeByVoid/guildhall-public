package limits

//go:generate go run ./internal/capsgen/cmd/capsgen -in limits.yaml -out tables.go

import "fmt"

// Name is a hub profile key. The keys stay lean, standard and plus in config, events, metrics and
// audit; people see Caps.DisplayName instead (Master Plan 21.2, R46).
type Name string

// The three profiles, by physical memory (Master Plan 21.2).
const (
	Lean     Name = "lean"     // < 12 GiB: the 8 GB baseline, reference design and acceptance gate
	Standard Name = "standard" // 12 GiB <= memory < 24 GiB
	Plus     Name = "plus"     // >= 24 GiB
)

// Rank orders profiles lean < standard < plus; it returns -1 for an unknown name.
func (n Name) Rank() int {
	switch n {
	case Lean:
		return 0
	case Standard:
		return 1
	case Plus:
		return 2
	default:
		return -1
	}
}

// DiskClass is the data-volume class (Master Plan 21.2).
type DiskClass string

// The two disk classes.
const (
	DiskSmall  DiskClass = "disk-small"  // < 400 GB usable
	DiskNormal DiskClass = "disk-normal" // >= 400 GB usable
)

// Binary size units used by tables.go.
const (
	kib uint64 = 1 << 10
	mib        = kib << 10
	gib        = mib << 10
)

// Caps is the immutable set of limits for one profile and disk class. Every field is unexported and
// read through a getter, and Caps is passed by value, so no module can change a cap it was given.
// The zero value is not valid; build Caps with For or Lookup.
type Caps struct {
	name Name
	disk DiskClass
	p    profileRow
	d    diskRow
}

// Entry is one cap for listing (GetHubStatus, guildctl verify, tests).
type Entry struct {
	Name  string // getter name, e.g. "AgentTurnsTotal"
	Key   string // guildd.yaml key that may lower it; "" if it cannot be overridden
	Value any    // int, uint64 (bytes), time.Duration, bool or string
}

// Name returns the profile these caps belong to.
func (c Caps) Name() Name { return c.name }

// DiskClass returns the disk class these caps belong to.
func (c Caps) DiskClass() DiskClass { return c.disk }

// Lookup returns the caps of a profile and disk class.
func Lookup(name Name, disk DiskClass) (Caps, error) {
	p, ok := profileRows[name]
	if !ok {
		return Caps{}, fmt.Errorf("limits: unknown profile %q", name)
	}
	d, ok := diskRows[disk]
	if !ok {
		return Caps{}, fmt.Errorf("limits: unknown disk class %q", disk)
	}
	if !d.windowsVMAllowedOnDisk {
		// A disk-small volume has no room for the Windows VM on any profile (Master Plan 21.2, 21.11).
		p.windowsVMOnHub = false
		p.windowsVMRAMBytes = 0
	}
	return Caps{name: name, disk: disk, p: p, d: d}, nil
}

// For is Lookup for names that are known to be valid (the output of profile resolution, test
// fixtures). It panics on an unknown profile or disk class.
func For(name Name, disk DiskClass) Caps {
	c, err := Lookup(name, disk)
	if err != nil {
		panic(err)
	}
	return c
}
