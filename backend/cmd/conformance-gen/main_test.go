package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestConformanceGenDeterministic(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()

	if err := run(dirA, false); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if err := run(dirB, false); err != nil {
		t.Fatalf("second run: %v", err)
	}

	entriesA, err := os.ReadDir(dirA)
	if err != nil {
		t.Fatalf("readdir A: %v", err)
	}
	entriesB, err := os.ReadDir(dirB)
	if err != nil {
		t.Fatalf("readdir B: %v", err)
	}
	if len(entriesA) < 12 {
		t.Fatalf("generated %d fixtures, want >= 12", len(entriesA))
	}
	if len(entriesA) != len(entriesB) {
		t.Fatalf("file count mismatch: %d vs %d", len(entriesA), len(entriesB))
	}
	for i := range entriesA {
		name := entriesA[i].Name()
		if name != entriesB[i].Name() {
			t.Fatalf("filename mismatch at %d: %q vs %q", i, name, entriesB[i].Name())
		}
		aBytes, err := os.ReadFile(filepath.Join(dirA, name))
		if err != nil {
			t.Fatalf("read A/%s: %v", name, err)
		}
		bBytes, err := os.ReadFile(filepath.Join(dirB, name))
		if err != nil {
			t.Fatalf("read B/%s: %v", name, err)
		}
		if !bytes.Equal(aBytes, bBytes) {
			t.Fatalf("non-deterministic output for %s", name)
		}
	}
}

func TestCheckedInFixturesMatchGenerator(t *testing.T) {
	outDir := filepath.Clean(filepath.Join("..", "..", "..", "contracts", "conformance"))
	if err := run(outDir, true); err != nil {
		t.Fatalf("checked-in fixtures out of sync with generator: %v", err)
	}
}
