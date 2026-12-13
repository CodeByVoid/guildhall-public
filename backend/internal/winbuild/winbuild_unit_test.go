package winbuild

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestExtractSourceArchiveBlocksTraversalAndSymlinks(t *testing.T) {
	cases := []struct {
		name      string
		entryName string
		typeflag  byte
		linkname  string
	}{
		{name: "parent traversal", entryName: "../evil.txt", typeflag: tar.TypeReg},
		{name: "nested parent traversal", entryName: "src/../../evil.txt", typeflag: tar.TypeReg},
		{name: "absolute unix path", entryName: "/etc/passwd", typeflag: tar.TypeReg},
		{name: "windows drive letter", entryName: `C:\Windows\evil.exe`, typeflag: tar.TypeReg},
		{name: "windows backslash traversal", entryName: `sub\..\..\evil.txt`, typeflag: tar.TypeReg},
		{name: "symlink disallowed", entryName: "link.txt", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			tw := tar.NewWriter(gz)
			hdr := &tar.Header{
				Name:     tc.entryName,
				Mode:     0o644,
				Typeflag: tc.typeflag,
				Linkname: tc.linkname,
			}
			if tc.typeflag == tar.TypeReg {
				hdr.Size = 4
			}
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatal(err)
			}
			if tc.typeflag == tar.TypeReg {
				if _, err := tw.Write([]byte("evil")); err != nil {
					t.Fatal(err)
				}
			}
			_ = tw.Close()
			_ = gz.Close()

			dest := t.TempDir()
			_, err := ExtractSourceArchive(&buf, dest, ArchiveLimits{})
			if !errors.Is(err, ErrPathTraversal) {
				t.Fatalf("expected ErrPathTraversal for %q, got %v", tc.entryName, err)
			}
		})
	}
}

func TestTrustedSigningChannelScrubsPasswordAndZeroesPFX(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	secretPassword := "UltraSecretPFXPass#2026!"
	rawPFX := []byte("FAKE-PKCS12-BINARY-MATERIAL-SENSITIVE-BYTES")

	// 1. Untrusted runner MUST refuse signing material and zero PFX bytes in memory.
	untrusted, err := NewRunner(RunnerConfig{
		WorkDir:        filepath.Join(tmp, "untrusted-work"),
		TrustedSigning: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	matDenied := &SigningMaterial{
		PFXBytes: append([]byte(nil), rawPFX...),
		Password: secretPassword,
	}
	pfxSliceRef := matDenied.PFXBytes
	resDenied, err := untrusted.Execute(ctx, JobRequest{
		JobID:          "job_sign_denied",
		Command:        "echo should-not-run",
		TrustedSigning: true,
		Signing:        matDenied,
	}, nil, RunHooks{})
	if !errors.Is(err, ErrSigningNotAllowed) || resDenied.EndReason != ReasonSigningNotAllowed {
		t.Fatalf("expected signing_not_allowed_here on untrusted runner, got res=%+v err=%v", resDenied, err)
	}
	for i, b := range pfxSliceRef {
		if b != 0 {
			t.Fatalf("expected PFX memory zeroed on refusal at index %d, got %d", i, b)
		}
	}

	// 2. Trusted runner signs MSIX, scrubs password from logs, recomputes SHA-256, and removes ephemeral PFX.
	var observedPFXPath string
	var pfxExistedDuringSign bool
	trusted, err := NewRunner(RunnerConfig{
		WorkDir:        filepath.Join(tmp, "trusted-work"),
		TrustedSigning: true,
		SignTool: func(_ context.Context, req SignRequest) (string, error) {
			observedPFXPath = req.PFXPath
			if fi, serr := os.Stat(req.PFXPath); serr == nil && fi.Size() == int64(len(rawPFX)) {
				pfxExistedDuringSign = true
			}
			// Simulate signtool mutating the MSIX signature block AND printing the password in verbose output!
			cur, rerr := os.ReadFile(req.ArtifactPath)
			if rerr != nil {
				return "", rerr
			}
			if werr := os.WriteFile(req.ArtifactPath, append(cur, []byte("\nSIGNED-OK")...), 0o644); werr != nil {
				return "", werr
			}
			return "signtool invoked with /p " + req.Password + " on " + filepath.Base(req.ArtifactPath), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	preserveDir := filepath.Join(tmp, "preserved")
	matAllowed := &SigningMaterial{
		PFXBytes:        append([]byte(nil), rawPFX...),
		Password:        secretPassword,
		Description:     "GuildHall.App",
		VerifySignature: true,
	}
	pfxBufRef := matAllowed.PFXBytes

	var streamedLogs strings.Builder
	res, err := trusted.Execute(ctx, JobRequest{
		JobID:          "job_sign_ok",
		Command:        "mkdir -p out && echo msix-payload > out/GuildHall.App.msix",
		ArtifactGlobs:  []string{"out/*.msix"},
		TrustedSigning: true,
		Signing:        matAllowed,
	}, nil, RunHooks{
		PreserveArtifactsDir: preserveDir,
		OnLogChunk: func(_ context.Context, ch LogChunk) error {
			streamedLogs.WriteString(ch.Data)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("trusted Execute failed: %v", err)
	}
	if res.Outcome != OutcomeSucceeded || !res.WorkspaceClean {
		t.Fatalf("unexpected trusted signing result: %+v", res)
	}
	if !pfxExistedDuringSign || observedPFXPath == "" {
		t.Fatalf("expected ephemeral PFX file during signTool invocation")
	}
	// Ephemeral PFX file MUST be unlinked after signing.
	if _, serr := os.Stat(observedPFXPath); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("ephemeral PFX file %q still exists after signing (stat err=%v)", observedPFXPath, serr)
	}
	// In-memory PFX slice MUST be zeroed.
	for i, b := range pfxBufRef {
		if b != 0 {
			t.Fatalf("expected PFX memory zeroed after signing at index %d, got %d", i, b)
		}
	}
	// Password MUST NEVER appear in aggregated or streamed logs.
	if strings.Contains(res.Logs, secretPassword) || strings.Contains(streamedLogs.String(), secretPassword) {
		t.Fatalf("PFX password leaked in logs!\nlogs=%q\nstream=%q", res.Logs, streamedLogs.String())
	}
	if !strings.Contains(res.Logs, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in scrubbed logs, got %q", res.Logs)
	}
	if len(res.Artifacts) != 1 || !res.Artifacts[0].Signed {
		t.Fatalf("expected 1 signed artifact, got %+v", res.Artifacts)
	}
	// Verify SHA-256 reflects the signed bytes.
	gotSHA, _, err := HashFileSHA256(res.Artifacts[0].AbsPath)
	if err != nil || gotSHA != res.Artifacts[0].SHA256 {
		t.Fatalf("signed artifact sha mismatch: file=%s reported=%s err=%v", gotSHA, res.Artifacts[0].SHA256, err)
	}
}

func TestParseTRXAndMSIXVersionR24(t *testing.T) {
	trx := `<?xml version="1.0" encoding="UTF-8"?>
<TestRun id="run-1" xmlns="http://microsoft.com/schemas/VisualStudio/TeamTest/2010">
  <TestDefinitions>
    <UnitTest name="BuildsCore" id="t1">
      <TestMethod className="GuildHall.Core.Tests.CoreTests, GuildHall.Core.Tests" name="BuildsCore" />
    </UnitTest>
    <UnitTest name="FailsEdgeCase" id="t2">
      <TestMethod className="GuildHall.Core.Tests.CoreTests" name="FailsEdgeCase" />
    </UnitTest>
    <UnitTest name="SkippedCase" id="t3">
      <TestMethod className="GuildHall.Core.Tests.CoreTests" name="SkippedCase" />
    </UnitTest>
  </TestDefinitions>
  <Results>
    <UnitTestResult testId="t1" testName="BuildsCore" duration="00:00:00.2500000" outcome="Passed" />
    <UnitTestResult testId="t2" testName="FailsEdgeCase" duration="00:00:01.1000000" outcome="Failed">
      <Output><ErrorInfo><Message>Expected 200</Message><StackTrace>at CoreTests.cs:42</StackTrace></ErrorInfo></Output>
    </UnitTestResult>
    <UnitTestResult testId="t3" testName="SkippedCase" duration="00:00:00.0000000" outcome="NotExecuted" />
  </Results>
</TestRun>`

	sum, err := ParseTRX([]byte(trx))
	if err != nil {
		t.Fatalf("ParseTRX: %v", err)
	}
	if sum.Total != 3 || sum.Passed != 1 || sum.Failed != 1 || sum.Skipped != 1 || sum.DurationMs != 1350 {
		t.Fatalf("unexpected TRX summary: %+v", sum)
	}
	if sum.Cases[0].Suite != "GuildHall.Core.Tests.CoreTests" {
		t.Fatalf("unexpected suite: %q", sum.Cases[0].Suite)
	}
	if !strings.Contains(sum.Cases[1].FailureSnippet, "Expected 200") {
		t.Fatalf("unexpected failure snippet: %q", sum.Cases[1].FailureSnippet)
	}

	// R24 MSIX version formatting: sideload vs store.
	if got := FormatMSIXVersion(1, 2, 42, false); got != "1.2.0.42" {
		t.Fatalf("sideload MSIX version = %q, want 1.2.0.42", got)
	}
	if got := FormatMSIXVersion(1, 2, 65540, true); got != "1.2.4.0" {
		t.Fatalf("store MSIX version = %q, want 1.2.4.0", got)
	}
}

type fakeFileInfo struct {
	name string
	dir  bool
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 1024 }
func (f fakeFileInfo) Mode() fs.FileMode  { return 0o755 }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.dir }
func (f fakeFileInfo) Sys() any           { return nil }

type fakeDirEntry struct {
	name string
	dir  bool
}

func (d fakeDirEntry) Name() string               { return d.name }
func (d fakeDirEntry) IsDir() bool                { return d.dir }
func (d fakeDirEntry) Type() fs.FileMode          { return 0 }
func (d fakeDirEntry) Info() (fs.FileInfo, error) { return fakeFileInfo(d), nil }

func TestWindowsAndLinuxToolchainProbers(t *testing.T) {
	ctx := context.Background()

	// 1. WindowsProber detects Visual Studio Build Tools, MSBuild, Windows SDK/MakeAppx, .NET LTS, signtool.
	wp := &WindowsProber{
		Arch: "amd64",
		Getenv: func(k string) string {
			if k == "ProgramFiles(x86)" {
				return `C:\Program Files (x86)`
			}
			return ""
		},
		StatPath: func(p string) (os.FileInfo, error) {
			low := strings.ToLower(p)
			if strings.Contains(low, "vswhere.exe") ||
				strings.Contains(low, "msbuild.exe") ||
				strings.Contains(low, "makeappx.exe") ||
				strings.Contains(low, "signtool.exe") {
				return fakeFileInfo{name: filepath.Base(p)}, nil
			}
			return nil, os.ErrNotExist
		},
		ReadDir: func(dir string) ([]os.DirEntry, error) {
			if strings.Contains(strings.ToLower(dir), "windows kits") {
				return []os.DirEntry{fakeDirEntry{name: "10.0.26100.0", dir: true}}, nil
			}
			return nil, os.ErrNotExist
		},
		LookPath: func(file string) (string, error) {
			return "", exec.ErrNotFound
		},
		RunCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
			low := strings.ToLower(name)
			switch {
			case strings.Contains(low, "vswhere"):
				if slices.Contains(args, "installationVersion") {
					return []byte("18.0.100\n"), nil
				}
				return []byte(`C:\Program Files (x86)\Microsoft Visual Studio\2026\BuildTools` + "\n"), nil
			case strings.Contains(low, "msbuild"):
				return []byte("18.0.100.12345\n"), nil
			case low == "dotnet":
				return []byte("8.0.404 [C:\\Program Files\\dotnet\\sdk]\n10.0.100 [C:\\Program Files\\dotnet\\sdk]\n"), nil
			case low == "git":
				return []byte("git version 2.48.1.windows.1\n"), nil
			default:
				return nil, errors.New("unexpected command: " + name)
			}
		},
	}

	wrep := wp.Probe(ctx)
	for _, want := range []string{"os:windows", "arch:amd64", "windows:msbuild", "windows:msix", "windows:signtool", "dotnet:8", "dotnet:10", "windows-sdk:10.0.26100.0"} {
		if !slices.Contains(wrep.Capabilities, want) {
			t.Fatalf("WindowsProber missing capability %q in %v", want, wrep.Capabilities)
		}
	}
	if len(wrep.MissingRequired) != 0 {
		t.Fatalf("expected 0 missing required Windows tools, got %v", wrep.MissingRequired)
	}

	// 2. LinuxAndroidProber detects JDK 21 + Android SDK 36, with NO emulator or Windows caps.
	lp := &LinuxAndroidProber{
		Arch: "amd64",
		Getenv: func(k string) string {
			if k == "ANDROID_HOME" {
				return "/opt/android-sdk"
			}
			return ""
		},
		ReadDir: func(dir string) ([]os.DirEntry, error) {
			if strings.HasSuffix(filepath.ToSlash(dir), "/opt/android-sdk/platforms") {
				return []os.DirEntry{fakeDirEntry{name: "android-36", dir: true}}, nil
			}
			return nil, os.ErrNotExist
		},
		RunCmd: func(_ context.Context, name string, _ ...string) ([]byte, error) {
			switch name {
			case "java":
				return []byte(`openjdk version "21.0.5" 2024-10-15 LTS`), nil
			case "sdkmanager":
				return []byte("platforms;android-36 | 1 | Android SDK Platform 36\n"), nil
			case "go":
				return []byte("go version go1.26.0 linux/amd64"), nil
			default:
				return nil, errors.New("not found")
			}
		},
	}
	lrep := lp.Probe(ctx)
	for _, want := range []string{"os:linux", "arch:amd64", "jdk:21", "android-sdk:36", "go:1.26"} {
		if !slices.Contains(lrep.Capabilities, want) {
			t.Fatalf("LinuxAndroidProber missing capability %q in %v", want, lrep.Capabilities)
		}
	}
	for _, c := range lrep.Capabilities {
		if strings.HasPrefix(c, "android-emulator:") || strings.HasPrefix(c, "windows:") {
			t.Fatalf("Linux Android-only prober must not advertise %q", c)
		}
	}
}

func TestInstallScriptsAndLinuxRunbookExistAndValidate(t *testing.T) {
	ps1Path := filepath.Join("..", "..", "..", "ops", "node", "install-windows.ps1")
	ps1Raw, err := os.ReadFile(ps1Path)
	if err != nil {
		t.Fatalf("read install-windows.ps1: %v", err)
	}
	ps1Text := string(ps1Raw)
	for _, needle := range []string{"vswhere.exe", "Windows Kits", "makeappx.exe", "dotnet --list-sdks", "--node", "GuildHallNode"} {
		if !strings.Contains(ps1Text, needle) {
			t.Fatalf("install-windows.ps1 missing expected check/string %q", needle)
		}
	}

	shPath := filepath.Join("..", "..", "..", "ops", "node", "install-linux.sh")
	if out, err := exec.Command("bash", "-n", shPath).CombinedOutput(); err != nil {
		t.Fatalf("bash -n install-linux.sh failed: %v\n%s", err, string(out))
	}
	shRaw, err := os.ReadFile(shPath)
	if err != nil {
		t.Fatalf("read install-linux.sh: %v", err)
	}
	for _, needle := range []string{"sdkmanager", "guildhall-node.service", "--os linux", "systemctl"} {
		if !strings.Contains(string(shRaw), needle) {
			t.Fatalf("install-linux.sh missing expected check/string %q", needle)
		}
	}

	mdPath := filepath.Join("..", "..", "..", "ops", "node-setup", "linux.md")
	mdRaw, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("read ops/node-setup/linux.md: %v", err)
	}
	for _, needle := range []string{"JDK 21", "sdkmanager", "guildhall-node.service", "linux_node_no_signing"} {
		if !strings.Contains(string(mdRaw), needle) {
			t.Fatalf("ops/node-setup/linux.md missing expected section/string %q", needle)
		}
	}
}
