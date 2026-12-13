package checklist

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestEmbeddedDefinitionsInSyncWithOpsChecklists(t *testing.T) {
	opsDir := filepath.Join("..", "..", "..", "ops", "checklists")
	for _, kind := range AllKinds() {
		opsPath := filepath.Join(opsDir, string(kind)+".yaml")
		opsRaw, err := os.ReadFile(opsPath)
		if err != nil {
			t.Fatalf("read %s: %v", opsPath, err)
		}
		embRaw, err := embeddedDefinitions.ReadFile("defaults/" + string(kind) + ".yaml")
		if err != nil {
			t.Fatalf("read embedded defaults/%s.yaml: %v", kind, err)
		}
		if !bytes.Equal(opsRaw, embRaw) {
			t.Fatalf("embedded defaults/%s.yaml drifted from %s", kind, opsPath)
		}
	}

	// Verify embedded defaults parse and validate identically when loaded directly.
	for _, kind := range AllKinds() {
		raw, err := embeddedDefinitions.ReadFile("defaults/" + string(kind) + ".yaml")
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) == 0 {
			t.Fatalf("empty embedded checklist %s", kind)
		}
	}
	defs, err := LoadAllDefinitions("")
	if err != nil {
		t.Fatalf("LoadAllDefinitions(\"\"): %v", err)
	}
	if len(defs) != len(AllKinds()) {
		t.Fatalf("loaded %d definitions, want %d", len(defs), len(AllKinds()))
	}
}
