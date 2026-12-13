package diagnostics_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/diagnostics"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

func TestStackHashNormalization(t *testing.T) {
	t.Run("apple_aslr_and_offsets_group_identically", func(t *testing.T) {
		stackA := strings.Join([]string{
			"0   GuildHallMac   0x0000000104a2b140 SessionActor.refreshToken() + 128 (SessionActor.swift:142)",
			"1   GuildHallMac   0x0000000104a2c010 RPCClient.call() + 64",
			"2   libswift_Concurrency.dylib 0x000000019b123456 swift_task_switch + 16",
		}, "\n")
		stackB := strings.Join([]string{
			"0   GuildHallMac   0x0000000109f8d220 SessionActor.refreshToken() + 132 (SessionActor.swift:142)",
			"1   GuildHallMac   0x0000000109f8e110 RPCClient.call() + 72",
			"2   libswift_Concurrency.dylib 0x00000001aa998877 swift_task_switch + 20",
		}, "\n")
		stackDifferent := strings.Join([]string{
			"0   GuildHallMac   0x0000000104a2b140 ThreadStore.apply() + 128 (ThreadStore.swift:88)",
			"1   GuildHallMac   0x0000000104a2c010 RPCClient.call() + 64",
		}, "\n")

		hA := diagnostics.ComputeStackHash(stackA)
		hB := diagnostics.ComputeStackHash(stackB)
		hDiff := diagnostics.ComputeStackHash(stackDifferent)

		if len(hA) != 64 {
			t.Fatalf("expected 64-char sha256 hex, got len %d (%q)", len(hA), hA)
		}
		if hA != hB {
			t.Fatalf("expected identical stack_hash across ASLR slides & offsets:\nA=%s (%v)\nB=%s (%v)",
				hA, diagnostics.NormalizeStackFrames(stackA, 10),
				hB, diagnostics.NormalizeStackFrames(stackB, 10))
		}
		if hA == hDiff {
			t.Fatalf("distinct crash functions must produce different stack_hash")
		}
	})

	t.Run("top_10_frames_only", func(t *testing.T) {
		var top10 []string
		for i := 0; i < 10; i++ {
			top10 = append(top10, "at com.guildhall.Core.step"+string(rune('A'+i))+"(Core.kt:10)")
		}
		stackA := strings.Join(append(append([]string(nil), top10...),
			"at com.guildhall.Tail.alpha(Tail.kt:1)",
			"at com.guildhall.Tail.beta(Tail.kt:2)",
		), "\n")
		stackB := strings.Join(append(append([]string(nil), top10...),
			"at com.guildhall.OtherTail.gamma(Other.kt:99)",
			"at com.guildhall.OtherTail.delta(Other.kt:100)",
		), "\n")

		if diagnostics.ComputeStackHash(stackA) != diagnostics.ComputeStackHash(stackB) {
			t.Fatalf("frames beyond top 10 must not affect stack_hash")
		}

		// Changing frame 10 MUST change the hash.
		modified := append([]string(nil), top10...)
		modified[9] = "at com.guildhall.Core.differentFrame10(Core.kt:99)"
		if diagnostics.ComputeStackHash(stackA) == diagnostics.ComputeStackHash(strings.Join(modified, "\n")) {
			t.Fatalf("changing frame 10 must change stack_hash")
		}
	})

	t.Run("android_object_hashes_and_windows_hex_offsets_normalized", func(t *testing.T) {
		androidA := "java.lang.IllegalStateException: state@4a3b2c1d\n  at com.guildhall.state.ThreadReducer.apply(ThreadReducer.kt:142)"
		androidB := "java.lang.IllegalStateException: state@9f8e7d6c\n  at com.guildhall.state.ThreadReducer.apply(ThreadReducer.kt:142)"
		if diagnostics.ComputeStackHash(androidA) != diagnostics.ComputeStackHash(androidB) {
			t.Fatalf("object instance hashes must normalize identically")
		}

		winA := "GuildHall.exe!GuildHall::Session::Connect+0x24 (src\\session.cpp:88)"
		winB := "GuildHall.exe!GuildHall::Session::Connect+0x48 (src\\session.cpp:88)"
		if diagnostics.ComputeStackHash(winA) != diagnostics.ComputeStackHash(winB) {
			t.Fatalf("windows post-symbol hex offsets must normalize identically")
		}
	})

	t.Run("unsymbolicated_apple_preserves_image_offset", func(t *testing.T) {
		// Same crash with different ASLR base -> same hash.
		rawA := "0   GuildHallMac   0x0000000104a2b140 0x104a00000 + 176448"
		rawB := "0   GuildHallMac   0x0000000108a2b140 0x108a00000 + 176448"
		// Different crash at different image offset -> different hash.
		rawDiff := "0   GuildHallMac   0x0000000104a99999 0x104a00000 + 629145"

		if diagnostics.ComputeStackHash(rawA) != diagnostics.ComputeStackHash(rawB) {
			t.Fatalf("same unsymbolicated image offset across ASLR slides must group")
		}
		if diagnostics.ComputeStackHash(rawA) == diagnostics.ComputeStackHash(rawDiff) {
			t.Fatalf("distinct unsymbolicated image offsets must not collide")
		}
	})
}

func TestLocalSymbolicationAllFormats(t *testing.T) {
	ctx := context.Background()

	t.Run("android_proguard_r8_from_dir_store", func(t *testing.T) {
		symDir := t.TempDir()
		buildDir := filepath.Join(symDir, "android", "420")
		if err := os.MkdirAll(buildDir, 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		r8Mapping := `# compiler: R8
com.guildhall.net.AuthException -> a.b.e:
com.guildhall.state.ThreadReducer -> a.b.c:
    10:25:void apply(com.guildhall.Event):140:155 -> a
    boolean active -> f
`
		if err := os.WriteFile(filepath.Join(buildDir, "mapping.txt"), []byte(r8Mapping), 0o600); err != nil {
			t.Fatalf("write mapping.txt: %v", err)
		}

		dirStore, err := diagnostics.NewDirSymbolStore(symDir)
		if err != nil {
			t.Fatalf("NewDirSymbolStore: %v", err)
		}
		sym := diagnostics.NewSymbolicator(dirStore, nil)

		raw := "a.b.e: session rejected\n    at a.b.c.a(SourceFile:15)\n    at android.os.Handler.dispatchMessage(Handler.java:106)"
		got, ok := sym.Symbolicate(ctx, diagnostics.PlatformAndroid, "420", raw)
		if !ok {
			t.Fatalf("expected R8 symbolication to resolve frames")
		}
		if !strings.Contains(got, "com.guildhall.net.AuthException: session rejected") {
			t.Fatalf("expected deobfuscated exception class, got:\n%s", got)
		}
		if !strings.Contains(got, "at com.guildhall.state.ThreadReducer.apply(ThreadReducer.java:145)") {
			t.Fatalf("expected deobfuscated method and line 145, got:\n%s", got)
		}

		// Path traversal build string must safely return unresolved without error.
		if _, travOK := sym.Symbolicate(ctx, diagnostics.PlatformAndroid, "../../etc", raw); travOK {
			t.Fatalf("path traversal build must not resolve symbols")
		}
	})

	t.Run("apple_dsym_from_blob_store", func(t *testing.T) {
		tmp := t.TempDir()
		sizes, err := store.SizesForProfile("lean")
		if err != nil {
			t.Fatalf("SizesForProfile: %v", err)
		}
		st, err := store.Open(ctx, store.Options{Path: filepath.Join(tmp, "hub.db")}.WithSizes(sizes))
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		defer func() { _ = st.Close() }()

		bs, err := blob.Open(st, blob.Config{Root: filepath.Join(tmp, "blobs")})
		if err != nil {
			t.Fatalf("open blob store: %v", err)
		}
		dsymJSON := `{
  "image": "GuildHallMac",
  "uuid": "11111111-2222-3333-4444-555555555555",
  "base_address": "0x100000000",
  "symbols": [
    {"address": "0x10002b100", "size": 256, "name": "SessionActor.refreshToken()", "file": "SessionActor.swift", "line": 142},
    {"address": "0x10002c000", "size": 128, "name": "RPCClient.call()", "file": "RPCClient.swift", "line": 89}
  ]
}`
		meta, err := bs.Put(ctx, strings.NewReader(dsymJSON), blob.PutOptions{Class: blob.ClassArtifact})
		if err != nil {
			t.Fatalf("put dsym blob: %v", err)
		}

		blobSyms, err := diagnostics.NewBlobSymbolStore(bs)
		if err != nil {
			t.Fatalf("NewBlobSymbolStore: %v", err)
		}
		if err := blobSyms.Register(diagnostics.PlatformMacOS, "108", diagnostics.SymbolFormatDSYM, "GuildHallMac.dsym.json", meta.SHA256); err != nil {
			t.Fatalf("register blob symbol: %v", err)
		}
		sym := diagnostics.NewSymbolicator(blobSyms, nil)

		raw := strings.Join([]string{
			"0   GuildHallMac   0x0000000104a2b140 0x104a00000 + 176448",
			"1   GuildHallMac   0x0000000104a2c020 0x104a00000 + 180256",
		}, "\n")
		got, ok := sym.Symbolicate(ctx, diagnostics.PlatformMacOS, "108", raw)
		if !ok {
			t.Fatalf("expected dSYM symbolication to succeed")
		}
		if !strings.Contains(got, "SessionActor.refreshToken() + 64 (SessionActor.swift:142)") {
			t.Fatalf("expected frame 0 symbolicated, got:\n%s", got)
		}
		if !strings.Contains(got, "RPCClient.call() + 32 (RPCClient.swift:89)") {
			t.Fatalf("expected frame 1 symbolicated, got:\n%s", got)
		}
	})

	t.Run("windows_pdb_from_memory_store", func(t *testing.T) {
		mem := diagnostics.NewMemorySymbolStore()
		pdbJSON := `{
  "module": "GuildHall.exe",
  "base_address": "0x140000000",
  "symbols": [
    {"rva": "0x1200", "size": 256, "name": "GuildHall::Session::Connect", "file": "src\\session.cpp", "line": 88}
  ]
}`
		mem.Add(diagnostics.SymbolArtifact{
			Platform: diagnostics.PlatformWindows,
			Build:    "901",
			Format:   diagnostics.SymbolFormatPDB,
			Name:     "GuildHall.pdb.json",
			Data:     []byte(pdbJSON),
		})
		sym := diagnostics.NewSymbolicator(mem, nil)

		raw := "   at GuildHall.exe!0x12a0\n   at GuildHall.exe!0x0000000140001240"
		got, ok := sym.Symbolicate(ctx, diagnostics.PlatformWindows, "901", raw)
		if !ok {
			t.Fatalf("expected PDB symbolication to succeed")
		}
		if !strings.Contains(got, "GuildHall.exe!GuildHall::Session::Connect+0xa0 (src\\session.cpp:88)") {
			t.Fatalf("expected RVA frame resolved, got:\n%s", got)
		}
		if !strings.Contains(got, "GuildHall.exe!GuildHall::Session::Connect+0x40 (src\\session.cpp:88)") {
			t.Fatalf("expected base+RVA frame resolved, got:\n%s", got)
		}
	})

	t.Run("h5_sourcemap_v3_vlq", func(t *testing.T) {
		mem := diagnostics.NewMemorySymbolStore()
		// AAAA = genCol 0, srcIdx 0, origLine 0, origCol 0; AAACA = genCol 0, srcIdx 0, origLine 1, origCol 0, nameIdx 0
		// Let's encode genLine 1, genCol 1 -> sources[0] ("src/Thread.svelte"), origLine 1, origCol 1, names[0] ("renderThread"): "AAAAA"
		sm := `{
  "version": 3,
  "file": "app.js",
  "sources": ["src/Thread.svelte"],
  "names": ["renderThread"],
  "mappings": "AAAAA"
}`
		mem.Add(diagnostics.SymbolArtifact{
			Platform: diagnostics.PlatformH5,
			Build:    "web-12",
			Format:   diagnostics.SymbolFormatSourceMap,
			Name:     "app.js.map",
			Data:     []byte(sm),
		})
		sym := diagnostics.NewSymbolicator(mem, nil)

		raw := "TypeError: boom\n    at e (https://hub.example.com/assets/app.js:1:1)"
		got, ok := sym.Symbolicate(ctx, diagnostics.PlatformH5, "web-12", raw)
		if !ok {
			t.Fatalf("expected H5 source map symbolication to succeed")
		}
		if !strings.Contains(got, "at renderThread (src/Thread.svelte:1:1)") {
			t.Fatalf("expected JS frame resolved via VLQ source map, got:\n%s", got)
		}
	})

	t.Run("malformed_symbol_map_falls_back_gracefully", func(t *testing.T) {
		mem := diagnostics.NewMemorySymbolStore()
		mem.Add(diagnostics.SymbolArtifact{
			Platform: diagnostics.PlatformMacOS,
			Build:    "bad",
			Format:   diagnostics.SymbolFormatDSYM,
			Name:     "corrupt.dsym.json",
			Data:     []byte("{not valid json"),
		})
		sym := diagnostics.NewSymbolicator(mem, nil)
		raw := "0   GuildHallMac   0x0000000104a2b140 0x104a00000 + 176448"
		got, ok := sym.Symbolicate(ctx, diagnostics.PlatformMacOS, "bad", raw)
		if ok || got != raw {
			t.Fatalf("expected graceful fallback to raw stack, got ok=%v stack=%q", ok, got)
		}
	})

	t.Run("text_dsym_text_pdb_and_multi_store", func(t *testing.T) {
		symDir := t.TempDir()
		macDir := filepath.Join(symDir, "macos", "700")
		winDir := filepath.Join(symDir, "windows", "701")
		if err := os.MkdirAll(macDir, 0o750); err != nil {
			t.Fatalf("mkdir mac: %v", err)
		}
		if err := os.MkdirAll(winDir, 0o750); err != nil {
			t.Fatalf("mkdir win: %v", err)
		}
		if err := os.WriteFile(filepath.Join(macDir, "app.dsym.txt"),
			[]byte("GuildHallMac 0x2b100 SessionActor.connect() (SessionActor.swift:55)\n"), 0o600); err != nil {
			t.Fatalf("write dsym.txt: %v", err)
		}
		if err := os.WriteFile(filepath.Join(winDir, "app.pdb.txt"),
			[]byte("GuildHall.exe 0x2000 GuildHall::Worker::Tick (worker.cpp:31)\n"), 0o600); err != nil {
			t.Fatalf("write pdb.txt: %v", err)
		}

		dirStore, err := diagnostics.NewDirSymbolStore(symDir)
		if err != nil {
			t.Fatalf("NewDirSymbolStore: %v", err)
		}
		memStore := diagnostics.NewMemorySymbolStore()
		multi := diagnostics.NewMultiSymbolStore(memStore, dirStore)
		sym := diagnostics.NewSymbolicator(multi, nil)

		gotMac, okMac := sym.Symbolicate(ctx, diagnostics.PlatformMacOS, "700",
			"0   GuildHallMac   0x0000000104a2b110 0x104a00000 + 0x2b110")
		if !okMac || !strings.Contains(gotMac, "SessionActor.connect() + 16 (SessionActor.swift:55)") {
			t.Fatalf("text dsym failed: ok=%v got=%q", okMac, gotMac)
		}

		gotWin, okWin := sym.Symbolicate(ctx, diagnostics.PlatformWindows, "701",
			"   at GuildHall.exe+0x2008")
		if !okWin || !strings.Contains(gotWin, "GuildHall.exe!GuildHall::Worker::Tick+0x8 (worker.cpp:31)") {
			t.Fatalf("text pdb failed: ok=%v got=%q", okWin, gotWin)
		}
	})
}
