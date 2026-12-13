package limits_test

import (
	"bytes"
	"os"
	"reflect"
	"sort"
	"testing"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/limits/internal/capsgen"
	"github.com/CodeByVoid/guildhall/backend/internal/limits/limitstest"
)

var (
	allProfiles = []limits.Name{limits.Lean, limits.Standard, limits.Plus}
	allDisks    = []limits.DiskClass{limits.DiskSmall, limits.DiskNormal}
)

func TestForMatchesFixture(t *testing.T) {
	for _, p := range allProfiles {
		for _, d := range allDisks {
			t.Run(string(p)+"/"+string(d), func(t *testing.T) {
				c := limits.For(p, d)
				if c.Name() != p || c.DiskClass() != d {
					t.Fatalf("For(%s, %s) = %s/%s", p, d, c.Name(), c.DiskClass())
				}
				assertCaps(t, c, limitstest.Want(p, d))
			})
		}
	}
}

// assertCaps compares every entry of c with want, and fails on a cap missing from either side.
func assertCaps(t *testing.T, c limits.Caps, want map[string]any) {
	t.Helper()
	seen := map[string]bool{}
	for _, e := range c.Entries() {
		seen[e.Name] = true
		w, ok := want[e.Name]
		if !ok {
			t.Errorf("cap %s = %v has no fixture value", e.Name, e.Value)
			continue
		}
		if !reflect.DeepEqual(e.Value, w) {
			t.Errorf("cap %s = %#v, want %#v", e.Name, e.Value, w)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("fixture cap %s missing from Caps.Entries", name)
		}
	}
}

func TestGettersMatchEntries(t *testing.T) {
	c := limits.For(limits.Lean, limits.DiskSmall)
	v := reflect.ValueOf(c)
	for _, e := range c.Entries() {
		m := v.MethodByName(e.Name)
		if !m.IsValid() {
			t.Errorf("no getter %s", e.Name)
			continue
		}
		if got := m.Call(nil)[0].Interface(); !reflect.DeepEqual(got, e.Value) {
			t.Errorf("%s() = %#v, entry %#v", e.Name, got, e.Value)
		}
	}
}

func TestV6BaselineValues(t *testing.T) {
	c := limits.For(limits.Lean, limits.DiskNormal)
	if !c.AcpAllowed() {
		t.Error("AcpAllowed on lean = false, want true (R46)")
	}
	if got, want := c.WindowHeavyBudgetBytes(), uint64(4608)<<20; got != want {
		t.Errorf("WindowHeavyBudgetBytes = %d, want %d (4.5 GiB)", got, want)
	}
	if got := c.DisplayName(); got != "8 GB baseline" {
		t.Errorf("DisplayName = %q", got)
	}
	if c.WindowsVMOnHub() || c.EmulatorOnHub() || c.WallOnHub() {
		t.Error("lean must not allow the Windows VM, the Android emulator or the wall on the hub")
	}
}

func TestForUnknownPanicsLookupErrors(t *testing.T) {
	if _, err := limits.Lookup("huge", limits.DiskNormal); err == nil {
		t.Error("Lookup(huge) succeeded")
	}
	if _, err := limits.Lookup(limits.Lean, "disk-tiny"); err == nil {
		t.Error("Lookup(disk-tiny) succeeded")
	}
	defer func() {
		if recover() == nil {
			t.Error("For(huge) did not panic")
		}
	}()
	limits.For("huge", limits.DiskNormal)
}

func TestCapsValueSemantics(t *testing.T) {
	a := limits.For(limits.Lean, limits.DiskSmall)
	b := limits.For(limits.Lean, limits.DiskSmall)
	if !reflect.DeepEqual(a, b) {
		t.Fatal("For is not deterministic")
	}
	// Entries returns a fresh slice: editing it cannot change the caps.
	e := a.Entries()
	e[0].Value = "changed"
	if reflect.DeepEqual(e, a.Entries()) {
		t.Fatal("Entries shares state with Caps")
	}
}

func TestOverrideKeysAreSortedAndKnown(t *testing.T) {
	keys := limits.OverrideKeys()
	if !sort.StringsAreSorted(keys) || len(keys) == 0 {
		t.Fatalf("OverrideKeys = %v", keys)
	}
	byKey := map[string]bool{}
	for _, e := range limits.For(limits.Plus, limits.DiskNormal).Entries() {
		byKey[e.Key] = true
	}
	for _, k := range keys {
		if !byKey[k] {
			t.Errorf("override key %s has no entry", k)
		}
	}
}

func TestTablesGoIsCurrent(t *testing.T) {
	src, err := os.ReadFile("limits.yaml")
	if err != nil {
		t.Fatal(err)
	}
	want, err := capsgen.Generate(src)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("tables.go")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("tables.go is stale: run `go generate ./internal/limits`")
	}
}
