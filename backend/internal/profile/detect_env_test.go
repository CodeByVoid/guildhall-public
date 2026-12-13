//go:build !darwin

package profile

import "testing"

func TestEnvOverride(t *testing.T) {
	t.Setenv("GUILDHALL_FAKE_MEMSIZE", "8589934592")
	t.Setenv("GUILDHALL_FAKE_DISK", "245000000000")
	r, err := Resolve(Config{DataRoot: t.TempDir()}, SystemProbe())
	if err != nil {
		t.Fatal(err)
	}
	if r.Name != Lean || r.Disk != DiskSmall {
		t.Fatalf("Resolve = %+v", r)
	}
	t.Setenv("GUILDHALL_FAKE_MEMSIZE", "eight")
	if _, err := SystemProbe().MemBytes(); err == nil {
		t.Fatal("malformed GUILDHALL_FAKE_MEMSIZE accepted")
	}
}
