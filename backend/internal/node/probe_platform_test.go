package node

import (
	"slices"
	"testing"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

func TestDeriveReadyKindsWindowsAndLinuxNodes(t *testing.T) {
	// Windows build node advertising windows:msbuild advertises JOB_KIND_WINDOWS (WP-118).
	winKinds := DeriveReadyKinds([]string{"os:windows", "arch:amd64", "windows:msbuild", "dotnet:10"}, false, false)
	if !slices.Contains(winKinds, v1.JobKind_JOB_KIND_WINDOWS) {
		t.Fatalf("expected JOB_KIND_WINDOWS for Windows node, got %v", winKinds)
	}
	if slices.Contains(winKinds, v1.JobKind_JOB_KIND_RELEASE) {
		t.Fatalf("untrusted Windows node must NOT advertise JOB_KIND_RELEASE, got %v", winKinds)
	}

	// Trusted Windows node with local signer configured advertises JOB_KIND_RELEASE.
	winTrusted := DeriveReadyKinds([]string{"os:windows", "arch:arm64", "windows:msbuild", "dotnet:10"}, true, true)
	if !slices.Contains(winTrusted, v1.JobKind_JOB_KIND_RELEASE) {
		t.Fatalf("trusted Windows node should advertise JOB_KIND_RELEASE, got %v", winTrusted)
	}

	// Linux Android-only node (no emulator) advertises compile/test/package, NEVER windows, ui-test, or release (WP-190).
	linuxKinds := DeriveReadyKinds([]string{"os:linux", "arch:amd64", "jdk:21", "android-sdk:36"}, true, true)
	if slices.Contains(linuxKinds, v1.JobKind_JOB_KIND_WINDOWS) {
		t.Fatalf("Linux node must NOT advertise JOB_KIND_WINDOWS, got %v", linuxKinds)
	}
	if slices.Contains(linuxKinds, v1.JobKind_JOB_KIND_UI_TEST) {
		t.Fatalf("Linux Android-only node without emulator must NOT advertise JOB_KIND_UI_TEST, got %v", linuxKinds)
	}
	if slices.Contains(linuxKinds, v1.JobKind_JOB_KIND_RELEASE) {
		t.Fatalf("Linux node must NEVER advertise JOB_KIND_RELEASE even if trusted flag passed, got %v", linuxKinds)
	}
	if !slices.Contains(linuxKinds, v1.JobKind_JOB_KIND_COMPILE) || !slices.Contains(linuxKinds, v1.JobKind_JOB_KIND_TEST) {
		t.Fatalf("Linux node should advertise compile & test, got %v", linuxKinds)
	}
}
