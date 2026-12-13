package capsgen

import (
	"strings"
	"testing"
)

const header = "profiles: [lean, standard, plus]\ndisk_classes: [disk-small, disk-normal]\n"

func TestGenerateRejects(t *testing.T) {
	row := func(body string) string { return header + "profile_caps:\n  - " + body + "\n" }
	tests := map[string]string{
		"unknown field":   row("{name: A, kind: count, values: [1, 1, 1], doc: d, spec: s, colour: red}"),
		"unexported name": row("{name: a, kind: count, values: [1, 1, 1], doc: d, spec: s}"),
		"unknown kind":    row("{name: A, kind: float, values: [1, 1, 1], doc: d, spec: s}"),
		"value count":     row("{name: A, kind: count, values: [1, 1], doc: d, spec: s}"),
		"no doc":          row("{name: A, kind: count, values: [1, 1, 1], spec: s}"),
		"negative count":  row("{name: A, kind: count, values: [1, -1, 1], doc: d, spec: s}"),
		"bad bytes":       row("{name: A, kind: bytes, values: [1.5GiB, 1, 1], doc: d, spec: s}"),
		"bad duration":    row("{name: A, kind: duration, values: [2m, soon, 1m], doc: d, spec: s}"),
		"bad bool":        row("{name: A, kind: bool, values: [yes please, true, true], doc: d, spec: s}"),
		"string key":      row("{name: A, key: caps.a, kind: string, values: [a, b, c], doc: d, spec: s}"),
		"bad key":         row("{name: A, key: A, kind: count, values: [1, 1, 1], doc: d, spec: s}"),
		"duplicate name": header + "profile_caps:\n  - {name: A, kind: count, values: [1, 1, 1], doc: d, spec: s}\n" +
			"  - {name: A, kind: count, values: [1, 1, 1], doc: d, spec: s}\n",
		"duplicate key": header + "profile_caps:\n  - {name: A, key: caps.a, kind: count, values: [1, 1, 1], doc: d, spec: s}\n" +
			"  - {name: B, key: caps.a, kind: count, values: [1, 1, 1], doc: d, spec: s}\n",
		"no profiles": "profile_caps: []\n",
	}
	for name, src := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := Generate([]byte(src)); err == nil {
				t.Fatal("Generate accepted it")
			}
		})
	}
}

func TestGenerateSmallTable(t *testing.T) {
	src := header + `profile_caps:
  - {name: ACPProcesses, key: caps.acp_processes, kind: count, values: [1, 2, 3], doc: the ACP cap, spec: MP 21.5}
  - {name: IdleStop, kind: duration, values: [90s, 5m, 10m], doc: the idle stop, spec: R19}
disk_caps:
  - {name: CacheBytes, kind: bytes, zero: no cap, values: [8GiB, 0], doc: the cache, spec: MP 21.11}
`
	out, err := Generate([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"acpProcesses int", "90 * time.Second", "5 * time.Minute", "8 * gib",
		"func (c Caps) ACPProcesses() int { return c.p.acpProcesses }",
		"// CacheBytes returns the cache; 0 means no cap.",
		`"caps.acp_processes": {`, "DiskSmall: {", "Plus: {",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("generated code lacks %q:\n%s", want, out)
		}
	}
}

func TestFieldName(t *testing.T) {
	for in, want := range map[string]string{
		"ACPProcesses": "acpProcesses", "HermesRuns": "hermesRuns", "WindowsVMOnHub": "windowsVMOnHub",
		"GoMemLimitBytes": "goMemLimitBytes", "ACP": "acp",
	} {
		if got := field(in); got != want {
			t.Errorf("field(%s) = %s, want %s", in, got, want)
		}
	}
}
