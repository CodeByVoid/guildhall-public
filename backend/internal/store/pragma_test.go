package store

import (
	"context"
	"strings"
	"testing"
)

func TestPragmasPerProfile(t *testing.T) {
	cases := []struct {
		profile              string
		cacheBytes, mmap     int64
		tempStore            int64 // 1 FILE, 2 MEMORY
		writerKiB, readerKiB int64
	}{
		{"lean", 48 * mib, 64 * mib, 1, 24 * 1024, 3 * 1024},
		{"standard", 192 * mib, 256 * mib, 2, 96 * 1024, 12 * 1024},
		{"plus", 256 * mib, 256 * mib, 2, 128 * 1024, 16 * 1024},
	}
	for _, tc := range cases {
		t.Run(tc.profile, func(t *testing.T) {
			sizes, err := SizesForProfile(tc.profile)
			if err != nil {
				t.Fatal(err)
			}
			if sizes.CacheSizeBytes != tc.cacheBytes || sizes.MmapSizeBytes != tc.mmap {
				t.Fatalf("sizes = %+v, want cache %d mmap %d", sizes, tc.cacheBytes, tc.mmap)
			}
			s := openTest(t, testOptions(t, tc.profile))
			common := map[string]int64{
				"synchronous":  1, // NORMAL
				"busy_timeout": 5000,
				"foreign_keys": 1,
				"temp_store":   tc.tempStore,
				"mmap_size":    tc.mmap,
			}
			writer := map[string]int64{"cache_size": -tc.writerKiB, "wal_autocheckpoint": 1000, "query_only": 0}
			reader := map[string]int64{"cache_size": -tc.readerKiB, "query_only": 1}
			ctx := context.Background()
			err = s.Tx(ctx, func(w *Writer) error {
				checkPragmas(t, "writer", w.QueryRowContext, common, writer)
				var mode string
				if err := w.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
					return err
				}
				if mode != "wal" {
					t.Errorf("writer journal_mode = %q, want wal", mode)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			err = s.Read(ctx, func(r *Reader) error {
				checkPragmas(t, "reader", r.QueryRowContext, common, reader)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func checkPragmas[R interface{ Scan(...any) error }](t *testing.T, who string,
	q func(context.Context, string, ...any) R, sets ...map[string]int64) {
	t.Helper()
	for _, set := range sets {
		for name, want := range set {
			var got int64
			if err := q(context.Background(), "PRAGMA "+name).Scan(&got); err != nil {
				t.Fatalf("%s PRAGMA %s: %v", who, name, err)
			}
			if got != want {
				t.Errorf("%s PRAGMA %s = %d, want %d", who, name, got, want)
			}
		}
	}
}

func TestSizesForUnknownProfile(t *testing.T) {
	if _, err := SizesForProfile("auto"); err == nil || !strings.Contains(err.Error(), "unknown hub profile") {
		t.Fatalf("SizesForProfile(auto) error = %v, want unknown hub profile", err)
	}
}

func TestReaderIsReadOnly(t *testing.T) {
	s := openTest(t, testOptions(t, "lean"))
	ctx := context.Background()
	err := s.Read(ctx, func(r *Reader) error {
		_, err := r.tx.ExecContext(ctx, "INSERT INTO topic_seq (topic, last_seq) VALUES ('x', 1)")
		return err
	})
	if err == nil {
		t.Fatal("insert through a reader succeeded, want a read-only error")
	}
}
