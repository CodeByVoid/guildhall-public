package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/winbuild"
)

func TestWinAgentVersionFlag(t *testing.T) {
	var out, errBuf bytes.Buffer
	rc := run(context.Background(), []string{"--version"}, &out, &errBuf)
	if rc != 0 {
		t.Fatalf("--version rc=%d stderr=%s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "guild-winagent") {
		t.Fatalf("unexpected version output: %q", out.String())
	}
}

func TestWinAgentServeHealthAndJobEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	if err := os.MkdirAll(srcDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "GuildHall.Core.csproj"), []byte("<Project />"), 0o644); err != nil {
		t.Fatal(err)
	}

	var tarBuf bytes.Buffer
	if err := winbuild.CreateSourceArchive(srcDir, &tarBuf); err != nil {
		t.Fatalf("CreateSourceArchive: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	boundCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- serveAgent(ctx, serveConfig{
			listenAddr: "127.0.0.1:0",
			workDir:    filepath.Join(tmp, "work"),
			authToken:  "vm-secret-token",
			logger:     slog.New(slog.DiscardHandler),
		}, func(addr string) {
			boundCh <- addr
		})
	}()

	var addr string
	select {
	case addr = <-boundCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for guild-winagent to bind")
	}

	client := &winbuild.AgentClient{
		BaseURL:   "http://" + addr,
		AuthToken: "vm-secret-token",
	}
	hr, err := client.WaitHealthy(ctx, 5*time.Second, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("WaitHealthy: %v", err)
	}
	if hr.Status != "ok" || hr.Version != winagentVersion {
		t.Fatalf("unexpected health response: %+v", hr)
	}

	var streamedLogs strings.Builder
	artDest := filepath.Join(tmp, "downloaded")
	res, err := client.RunJob(ctx, winbuild.JobRequest{
		JobID:         "job_winagent_smoke",
		Command:       "mkdir -p out && echo built-core > out/GuildHall.Core.dll && echo build-complete",
		ArtifactGlobs: []string{"out/*.dll"},
	}, bytes.NewReader(tarBuf.Bytes()), winbuild.RunHooks{
		ArtifactDestDir: artDest,
		OnLogChunk: func(_ context.Context, ch winbuild.LogChunk) error {
			streamedLogs.WriteString(ch.Data)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	if res.Outcome != winbuild.OutcomeSucceeded || res.ExitCode != 0 {
		t.Fatalf("unexpected job result: %+v", res)
	}
	if !strings.Contains(streamedLogs.String(), "build-complete") {
		t.Fatalf("expected streamed log line, got %q", streamedLogs.String())
	}
	if len(res.Artifacts) != 1 || res.Artifacts[0].Name != "GuildHall.Core.dll" {
		t.Fatalf("expected 1 artifact GuildHall.Core.dll, got %+v", res.Artifacts)
	}
	data, err := os.ReadFile(res.Artifacts[0].AbsPath)
	if err != nil || strings.TrimSpace(string(data)) != "built-core" {
		t.Fatalf("downloaded artifact content=%q err=%v", string(data), err)
	}

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("serveAgent shutdown err: %v", err)
	}
}
