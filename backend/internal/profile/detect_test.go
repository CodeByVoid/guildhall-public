package profile

import (
	"strings"
	"testing"
)

func TestParseMeminfo(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    uint64
		wantErr bool
	}{
		{"8 GiB", "MemTotal:        8388608 kB\nMemFree: 1 kB\n", 8 << 30, false},
		{"later line", "Foo: 1 kB\nMemTotal: 16777216 kB\n", 16 << 30, false},
		{"no MemTotal", "MemFree: 1 kB\n", 0, true},
		{"bad number", "MemTotal: lots kB\n", 0, true},
		{"bad unit", "MemTotal: 8 MB\n", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseMeminfo(strings.NewReader(tt.in))
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("parseMeminfo = %d, %v", got, err)
			}
		})
	}
}

// The platform probe reads this machine (macOS locally, Linux ARM64 in CI).
func TestSystemProbeReadsThisMachine(t *testing.T) {
	p := SystemProbe()
	mem, err := p.MemBytes()
	if err != nil || mem < 1<<30 {
		t.Fatalf("MemBytes = %d, %v", mem, err)
	}
	vol, err := p.VolumeBytes(t.TempDir())
	if err != nil || vol < 1<<30 {
		t.Fatalf("VolumeBytes = %d, %v", vol, err)
	}
	if _, err := p.VolumeBytes("/does/not/exist/guildhall"); err == nil {
		t.Fatal("VolumeBytes of a missing path succeeded")
	}
	r, err := Resolve(Config{DataRoot: t.TempDir()}, p)
	if err != nil {
		t.Fatalf("Resolve on this machine: %v", err)
	}
	t.Logf("this machine: %s (%d bytes), %s (%d bytes)", r.Name, r.MemBytes, r.Disk, r.DiskBytes)
}
