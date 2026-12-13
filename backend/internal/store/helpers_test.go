package store

import (
	"context"
	"path/filepath"
	"testing"
)

func testOptions(t *testing.T, profile string) Options {
	t.Helper()
	sizes, err := SizesForProfile(profile)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	return Options{Path: filepath.Join(dir, "db", "guild.db"), BackupDir: filepath.Join(dir, "backups")}.WithSizes(sizes)
}

func openTest(t *testing.T, o Options) *Store {
	t.Helper()
	s, err := Open(context.Background(), o)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return s
}

func readInt(t *testing.T, s *Store, query string, args ...any) int64 {
	t.Helper()
	var v int64
	err := s.Read(context.Background(), func(r *Reader) error {
		return r.QueryRowContext(context.Background(), query, args...).Scan(&v)
	})
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return v
}
