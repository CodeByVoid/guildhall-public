//go:build cgo

package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

func TestBuilddVersionFlag(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := run(context.Background(), []string{"--version"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("--version exit code = %d, stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "guild-buildd") {
		t.Fatalf("unexpected version output: %q", out.String())
	}
}

func TestBuilddCLIMatchesLaunchdPlistTemplate(t *testing.T) {
	// Verify ops/launchd/com.guildhall.buildd.plist.tmpl passes `--socket <SocketPath>` and that
	// guild-buildd accepts those exact ProgramArguments and infers HubRoot from `<HubRoot>/run/buildd.sock`.
	tmplPath := filepath.Join("..", "..", "..", "ops", "launchd", "com.guildhall.buildd.plist.tmpl")
	raw, err := os.ReadFile(tmplPath)
	if err != nil {
		t.Fatalf("read plist template: %v", err)
	}
	text := string(raw)
	if !strings.Contains(text, "<string>--socket</string>") || !strings.Contains(text, "{{xml .SocketPath}}") {
		t.Fatalf("plist template missing expected --socket ProgramArguments:\n%s", text)
	}

	// Render a minimal XML substitution and parse ProgramArguments to exercise exact argv.
	rendered := strings.NewReplacer(
		"{{xml .Label}}", "com.guildhall.buildd",
		"{{xml .Binary}}", "/tmp/gh/bin/guild-buildd",
		"{{xml .SocketPath}}", "/tmp/gh/run/buildd.sock",
		"{{xml .HubRoot}}", "/tmp/gh",
		"{{.ThrottleInterval}}", "10",
		"{{.ExitTimeOut}}", "30",
		"{{.NumberOfFiles}}", "8192",
		"{{xml .StdOutPath}}", "/tmp/gh/logs/buildd.stdout.log",
		"{{xml .StdErrPath}}", "/tmp/gh/logs/buildd.stderr.log",
		"{{xml .HomeDir}}", "/tmp",
		"{{xml .Path}}", "/usr/bin:/bin",
	).Replace(text)

	// Extract strings inside the <array> under ProgramArguments.
	dec := xml.NewDecoder(strings.NewReader(rendered))
	var (
		inArray bool
		progArg []string
	)
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "array" {
				inArray = true
			} else if inArray && t.Name.Local == "string" {
				var s string
				if err := dec.DecodeElement(&s, &t); err == nil {
					progArg = append(progArg, s)
				}
			}
		case xml.EndElement:
			if t.Name.Local == "array" {
				inArray = false
			}
		}
	}
	if len(progArg) != 3 || progArg[1] != "--socket" || progArg[2] != "/tmp/gh/run/buildd.sock" {
		t.Fatalf("unexpected plist ProgramArguments: %v", progArg)
	}

	root, sock, err := resolvePaths("", progArg[2])
	if err != nil {
		t.Fatalf("resolvePaths: %v", err)
	}
	if root != "/tmp/gh" || sock != "/tmp/gh/run/buildd.sock" {
		t.Fatalf("resolvePaths = (%q, %q), want (/tmp/gh, /tmp/gh/run/buildd.sock)", root, sock)
	}
}

func TestBuilddRunsSingleJobEndToEnd(t *testing.T) {
	dir := t.TempDir()
	caps := limits.For(limits.Lean, limits.DiskNormal)
	sizes, _ := store.SizesForProfile(string(caps.Name()))
	st, err := store.Open(context.Background(), store.Options{Path: filepath.Join(dir, "guild.db")}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	q, err := buildq.New(context.Background(), buildq.Config{Caps: caps}, buildq.Deps{Store: st})
	if err != nil {
		t.Fatalf("new queue: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })

	// Short temp socket path for macOS sun_path limit.
	sockBase, err := os.MkdirTemp("/tmp", "ghbd-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockBase) })
	sockPath := filepath.Join(sockBase, "run", "buildd.sock")

	ss, err := buildq.ListenUnix(sockPath, q)
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close(context.Background()) })

	ctx, cancel := context.WithCancel(context.Background())
	var out, errBuf bytes.Buffer
	done := make(chan int, 1)
	go func() {
		// Launch with the EXACT `--socket <path>` CLI form used by com.guildhall.buildd.plist.tmpl!
		done <- run(ctx, []string{"--socket", sockPath, "--log-batch-ms", "50", "--poll-timeout", "2s"}, &out, &errBuf)
	}()

	job, err := q.Submit(context.Background(), buildq.SubmitSpec{
		Kind:    buildq.KindCompile,
		Tool:    "/bin/sh",
		Args:    []string{"-c", "echo buildd-ok"},
		WorkDir: dir,
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ := q.GetJob(context.Background(), job.ID)
		if cur != nil && cur.State == buildq.StateSucceeded {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	cancel()
	exitCode := <-done
	if exitCode != 0 {
		t.Fatalf("guild-buildd exit code = %d, stderr:\n%s", exitCode, errBuf.String())
	}

	cur, err := q.GetJob(context.Background(), job.ID)
	if err != nil || cur.State != buildq.StateSucceeded || cur.ExitCode == nil || *cur.ExitCode != 0 {
		t.Fatalf("final job state = %+v, err=%v", cur, err)
	}
	logs, _, _, err := q.GetJobLog(context.Background(), job.ID, 0, 1024)
	if err != nil || strings.TrimSpace(string(logs)) != "buildd-ok" {
		t.Fatalf("job logs = %q, err=%v", string(logs), err)
	}
}

type fakeProbe struct {
	mem uint64
	vol uint64
}

func (f fakeProbe) MemBytes() (uint64, error)            { return f.mem, nil }
func (f fakeProbe) VolumeBytes(_ string) (uint64, error) { return f.vol, nil }

func TestResolveBuilddCapsHonorsHardwareAndLowerOverride(t *testing.T) {
	tmp := t.TempDir()
	probe8GBSmall := fakeProbe{mem: 8 << 30, vol: 245_000_000_000}
	probe16GBNormal := fakeProbe{mem: 16 << 30, vol: 500_000_000_000}

	// 8 GB + 245 GB auto -> lean + disk-small (Gradle 1536 MiB, cache cap 8 GiB, xcodebuild -jobs 4).
	caps, err := resolveBuilddCaps(tmp, "", "auto", "auto", probe8GBSmall, nil)
	if err != nil {
		t.Fatalf("resolveBuilddCaps 8GB auto: %v", err)
	}
	if caps.Name() != limits.Lean || caps.DiskClass() != limits.DiskSmall ||
		caps.GradleXmxBytes() != 1536<<20 || caps.GradleCacheCapBytes() != 8<<30 || caps.XcodebuildJobs() != 4 {
		t.Fatalf("unexpected 8GB caps: profile=%s disk=%s xmx=%d cache=%d xcjobs=%d",
			caps.Name(), caps.DiskClass(), caps.GradleXmxBytes(), caps.GradleCacheCapBytes(), caps.XcodebuildJobs())
	}

	// Trying to raise profile above 8 GB hardware -> refused, stays lean!
	capsRefused, err := resolveBuilddCaps(tmp, "", "plus", "normal", probe8GBSmall, nil)
	if err != nil {
		t.Fatalf("resolveBuilddCaps raised: %v", err)
	}
	if capsRefused.Name() != limits.Lean || capsRefused.DiskClass() != limits.DiskSmall {
		t.Fatalf("expected hardware cap enforcement (lean/disk-small), got %s/%s", capsRefused.Name(), capsRefused.DiskClass())
	}

	// Lowering 16 GB hardware to lean + disk-small is allowed.
	capsLowered, err := resolveBuilddCaps(tmp, "", "lean", "small", probe16GBNormal, nil)
	if err != nil {
		t.Fatalf("resolveBuilddCaps lowered: %v", err)
	}
	if capsLowered.Name() != limits.Lean || capsLowered.DiskClass() != limits.DiskSmall {
		t.Fatalf("expected lowered lean/disk-small, got %s/%s", capsLowered.Name(), capsLowered.DiskClass())
	}

	// Invalid profile exits 78 (EX_CONFIG).
	var out, errBuf bytes.Buffer
	rc := run(context.Background(), []string{"--root", tmp, "--profile", "mega-invalid"}, &out, &errBuf)
	if rc != 78 {
		t.Fatalf("invalid --profile exit code = %d, want 78; stderr=%s", rc, errBuf.String())
	}
	_ = profile.Lean
}
