//go:build cgo

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/node"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type cliStaticKey struct{ key []byte }

func (k cliStaticKey) LoadMasterKey(context.Context) ([]byte, error) {
	out := make([]byte, len(k.key))
	copy(out, k.key)
	return out, nil
}

type cliAllowRoles struct{}

func (cliAllowRoles) HasRole(context.Context, string, identity.Role, string) (bool, error) {
	return true, nil
}

func startLoopbackHubForCLI(t *testing.T) (*nodes.Manager, *testkit.FakeClock) {
	t.Helper()
	dir := t.TempDir()
	clock := testkit.NewClock(time.Now().UTC())

	sizes, _ := store.SizesForProfile("lean")
	st, err := store.Open(context.Background(), store.Options{Path: filepath.Join(dir, "guild.db")}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(), `
			INSERT INTO member (id, feishu_open_id, name, language, status)
			VALUES ('mem_admin', 'ou_admin', 'Admin', 'en', 'active')`)
		return err
	}); err != nil {
		t.Fatalf("seed member: %v", err)
	}

	key := bytes.Repeat([]byte{0x42}, 32)
	sec, err := secrets.Open(context.Background(), secrets.Options{
		Dir:      filepath.Join(dir, "secrets"),
		Keychain: cliStaticKey{key: key},
	})
	if err != nil {
		t.Fatalf("open secrets: %v", err)
	}
	blobs, err := blob.Open(st, blob.Config{Root: filepath.Join(dir, "blobs"), Now: clock.Now})
	if err != nil {
		t.Fatalf("open blobs: %v", err)
	}
	mgr, err := nodes.New(context.Background(), nodes.Config{
		ListenAddr:           "127.0.0.1:0",
		BundleDir:            filepath.Join(dir, "bundles"),
		LivenessTickInterval: -1,
	}, nodes.Deps{
		Store:   st,
		Secrets: sec,
		Blobs:   blobs,
		Roles:   cliAllowRoles{},
		Now:     clock.Now,
	})
	if err != nil {
		t.Fatalf("new nodes manager: %v", err)
	}
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("start nodes manager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close(context.Background()) })
	return mgr, clock
}

func TestNodeCLIEnrollStatusServiceAndUninstall(t *testing.T) {
	mgr, _ := startLoopbackHubForCLI(t)
	ctx := context.Background()

	tokResp, err := mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "CLI Test Mac",
		Os:   v1.NodeOs_NODE_OS_MACOS,
	})
	if err != nil {
		t.Fatalf("CreateBuildNode: %v", err)
	}

	nodeHome := filepath.Join(t.TempDir(), "GuildHallNode")
	plistDir := filepath.Join(t.TempDir(), "LaunchAgents")

	// 1. `--node status --json` before enroll reports enrolled=false.
	var out, errBuf bytes.Buffer
	rc := run(ctx, []string{"--node", "status", "--home", nodeHome, "--plist-dir", plistDir, "--json"}, &out, &errBuf)
	if rc != 0 {
		t.Fatalf("status before enroll rc=%d stderr=%s", rc, errBuf.String())
	}
	var stBefore node.StatusReport
	if err := json.Unmarshal(out.Bytes(), &stBefore); err != nil {
		t.Fatalf("decode status before enroll: %v\n%s", err, out.String())
	}
	if stBefore.Enrolled {
		t.Fatalf("expected enrolled=false before enroll, got %+v", stBefore)
	}

	// 2. `--node enroll` (using hub pin & one-time token) must succeed and NEVER print token or private key!
	out.Reset()
	errBuf.Reset()
	rc = run(ctx, []string{
		"--node", "enroll",
		"--home", nodeHome,
		"--hub", mgr.BaseURL(),
		"--token", tokResp.GetOneTimeToken(),
		"--pin", mgr.HubPin(),
		"--name", "CLI Test Mac",
		"--os", "macos",
		"--json",
	}, &out, &errBuf)
	if rc != 0 {
		t.Fatalf("enroll rc=%d stderr=%s", rc, errBuf.String())
	}
	combined := out.String() + errBuf.String()
	if strings.Contains(combined, tokResp.GetOneTimeToken()) || strings.Contains(combined, "PRIVATE KEY") {
		t.Fatalf("enroll output leaked secret material:\n%s", combined)
	}
	var enrollRes node.EnrollResult
	if err := json.Unmarshal(out.Bytes(), &enrollRes); err != nil {
		t.Fatalf("decode enroll output: %v\n%s", err, out.String())
	}
	if enrollRes.NodeID != tokResp.GetNode().GetId() {
		t.Fatalf("enroll node_id = %q, want %q", enrollRes.NodeID, tokResp.GetNode().GetId())
	}

	// 3. On macOS, `--node service install --no-load` writes a valid plist using ops/node template.
	if runtime.GOOS == "darwin" {
		tmplPath := filepath.Join("..", "..", "..", "ops", "node", "com.guildhall.buildnode.plist.tmpl")
		out.Reset()
		errBuf.Reset()
		rc = run(ctx, []string{
			"--node", "service", "install",
			"--home", nodeHome,
			"--binary", "/usr/local/bin/guild-buildd",
			"--plist-dir", plistDir,
			"--template", tmplPath,
			"--no-load",
			"--json",
		}, &out, &errBuf)
		if rc != 0 {
			t.Fatalf("service install rc=%d stderr=%s", rc, errBuf.String())
		}
		plistPath := filepath.Join(plistDir, node.LaunchAgentLabel+".plist")
		if _, err := os.Stat(plistPath); err != nil {
			t.Fatalf("expected installed plist at %s: %v", plistPath, err)
		}
	}

	// 4. `--node status --json` after enroll reports enrolled=true, 30 GiB cache cap, valid cert, and plist state.
	out.Reset()
	errBuf.Reset()
	rc = run(ctx, []string{"--node", "status", "--home", nodeHome, "--plist-dir", plistDir, "--json"}, &out, &errBuf)
	if rc != 0 {
		t.Fatalf("status after enroll rc=%d stderr=%s", rc, errBuf.String())
	}
	var stAfter node.StatusReport
	if err := json.Unmarshal(out.Bytes(), &stAfter); err != nil {
		t.Fatalf("decode status after enroll: %v\n%s", err, out.String())
	}
	if !stAfter.Enrolled || stAfter.NodeID != enrollRes.NodeID || stAfter.Cache.CapBytes != int64(30)<<30 {
		t.Fatalf("unexpected status after enroll: %+v", stAfter)
	}
	if runtime.GOOS == "darwin" && !stAfter.LaunchAgent.Installed {
		t.Fatalf("expected LaunchAgent installed=true in status, got %+v", stAfter.LaunchAgent)
	}

	// 5. `--node uninstall` removes plist, certs, config, and node directories cleanly!
	out.Reset()
	errBuf.Reset()
	rc = run(ctx, []string{"--node", "uninstall", "--home", nodeHome, "--plist-dir", plistDir, "--json"}, &out, &errBuf)
	if rc != 0 {
		t.Fatalf("uninstall rc=%d stderr=%s", rc, errBuf.String())
	}
	layout := node.LayoutFor(nodeHome)
	for _, gone := range []string{layout.ClientKeyPath, layout.ClientCertPath, layout.ConfigPath, layout.JobsDir, layout.CacheDir} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be removed by uninstall, stat err=%v", gone, err)
		}
	}
	if runtime.GOOS == "darwin" {
		plistPath := filepath.Join(plistDir, node.LaunchAgentLabel+".plist")
		if _, err := os.Stat(plistPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected plist %s removed by uninstall, stat err=%v", plistPath, err)
		}
	}
}

func TestNodeCLIHelpAndUnenrolledRunExitCode(t *testing.T) {
	var out, errBuf bytes.Buffer
	if rc := run(context.Background(), []string{"--node", "--help"}, &out, &errBuf); rc != 0 {
		t.Fatalf("--node --help rc=%d stderr=%s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "enroll") || !strings.Contains(out.String(), "uninstall") {
		t.Fatalf("unexpected --node help output:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	emptyHome := filepath.Join(t.TempDir(), "EmptyNode")
	if rc := run(context.Background(), []string{"--node", "run", "--home", emptyHome}, &out, &errBuf); rc != 78 {
		t.Fatalf("unenrolled --node run rc=%d, want 78 (EX_CONFIG); stderr=%s", rc, errBuf.String())
	}
}

func TestInstallMacScriptEndToEndNoLoad(t *testing.T) {
	scriptPath := filepath.Join("..", "..", "..", "ops", "node", "install-mac.sh")
	if out, err := exec.Command("bash", "-n", scriptPath).CombinedOutput(); err != nil {
		t.Fatalf("bash -n install-mac.sh failed: %v\n%s", err, string(out))
	}
	if runtime.GOOS != "darwin" {
		return
	}

	mgr, _ := startLoopbackHubForCLI(t)
	tokResp, err := mgr.CreateBuildNode(context.Background(), "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Script Mac",
		Os:   v1.NodeOs_NODE_OS_MACOS,
	})
	if err != nil {
		t.Fatalf("CreateBuildNode: %v", err)
	}

	tmp := t.TempDir()
	builtBin := filepath.Join(tmp, "guild-buildd-src")
	buildCmd := exec.Command("go", "build", "-o", builtBin, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build guild-buildd: %v\n%s", err, string(out))
	}

	nodeHome := filepath.Join(tmp, "GuildHallNode")
	plistDir := filepath.Join(tmp, "LaunchAgents")

	installCmd := exec.Command("bash", scriptPath,
		"--skip-checks",
		"--no-load",
		"--binary", builtBin,
		"--home", nodeHome,
		"--plist-dir", plistDir,
		"--hub", mgr.BaseURL(),
		"--token", tokResp.GetOneTimeToken(),
		"--pin", mgr.HubPin(),
		"--name", "Script Mac",
	)
	out, err := installCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install-mac.sh failed: %v\n%s", err, string(out))
	}
	if strings.Contains(string(out), tokResp.GetOneTimeToken()) {
		t.Fatalf("install-mac.sh output leaked one-time token:\n%s", string(out))
	}
	if !strings.Contains(string(out), "Enrollment:   enrolled") {
		t.Fatalf("install-mac.sh output missing status confirmation:\n%s", string(out))
	}

	// Verify installed plist passes plutil -lint and uninstall cleans everything up!
	plistPath := filepath.Join(plistDir, node.LaunchAgentLabel+".plist")
	if pout, err := exec.Command("plutil", "-lint", plistPath).CombinedOutput(); err != nil {
		t.Fatalf("plutil -lint %s failed: %v\n%s", plistPath, err, string(pout))
	}

	uninstCmd := exec.Command("bash", scriptPath, "--uninstall", "--home", nodeHome, "--plist-dir", plistDir)
	if uout, err := uninstCmd.CombinedOutput(); err != nil {
		t.Fatalf("install-mac.sh --uninstall failed: %v\n%s", err, string(uout))
	}
	if _, err := os.Stat(plistPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected plist %s removed after --uninstall, stat err=%v", plistPath, err)
	}
	if _, err := os.Stat(node.LayoutFor(nodeHome).ClientKeyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected client.key removed after --uninstall, stat err=%v", err)
	}
}
