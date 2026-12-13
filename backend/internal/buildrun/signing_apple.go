package buildrun

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
)

// SecurityRunner abstracts macOS `security`, `fastlane match`, and `codesign` tool execution
// for Apple signing jobs (WP-120, Dev Plan §21.7.3–§21.7.4).
//
// Passwords MUST NEVER be passed in args (argv): `security -i` consumes commands on stdin,
// and `fastlane match` receives `MATCH_PASSWORD` and `MATCH_KEYCHAIN_PASSWORD` ONLY via env.
type SecurityRunner interface {
	RunSecurity(ctx context.Context, stdin []byte, args ...string) (stdout, stderr []byte, err error)
	RunFastlaneMatch(ctx context.Context, env []string, args ...string) (stdout, stderr []byte, err error)
	RunCodesign(ctx context.Context, env []string, args ...string) (stdout, stderr []byte, err error)
}

// OSSecurityRunner is the production macOS SecurityRunner invoking `security`, `fastlane`, and `codesign`.
type OSSecurityRunner struct {
	SecurityBin string
	FastlaneBin string
	CodesignBin string
}

var _ SecurityRunner = OSSecurityRunner{}

// RunSecurity executes macOS `security` passing sensitive subcommands strictly via stdin (`security -i`).
func (r OSSecurityRunner) RunSecurity(ctx context.Context, stdin []byte, args ...string) ([]byte, []byte, error) {
	bin := strings.TrimSpace(r.SecurityBin)
	if bin == "" {
		bin = "security"
	}
	return runSignedSubprocess(ctx, nil, stdin, bin, args...)
}

// RunFastlaneMatch executes `fastlane match` with isolated env carrying MATCH_* variables only for this child.
func (r OSSecurityRunner) RunFastlaneMatch(ctx context.Context, env []string, args ...string) ([]byte, []byte, error) {
	bin := strings.TrimSpace(r.FastlaneBin)
	if bin == "" {
		bin = "fastlane"
	}
	return runSignedSubprocess(ctx, env, nil, bin, args...)
}

// RunCodesign executes `codesign` (e.g. `codesign -dv --verbose=4 <app>`).
func (r OSSecurityRunner) RunCodesign(ctx context.Context, env []string, args ...string) ([]byte, []byte, error) {
	bin := strings.TrimSpace(r.CodesignBin)
	if bin == "" {
		bin = "codesign"
	}
	return runSignedSubprocess(ctx, env, nil, bin, args...)
}

func runSignedSubprocess(ctx context.Context, env []string, stdin []byte, name string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(env) > 0 {
		cmd.Env = env
	}
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.Bytes(), errBuf.Bytes(), err
}

type appleSigningState struct {
	KeychainPath          string
	KeychainCreated       bool
	SearchListBefore      []string
	SearchListModified    bool
	HomeDir               string
	InstalledProfileUUIDs []string
	BuildEnv              map[string]string
}

var reProfileUUID = regexp.MustCompile(`(?i)\b([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\b`)

func prepareAppleSigning(
	ctx context.Context,
	sess *activeSigningSession,
	logOut, logErr *signer.ScrubWriter,
) (*appleSigningState, string, error) {
	if sess.prepareRes == nil || strings.TrimSpace(sess.prepareRes.MountPoint) == "" {
		return nil, "", errors.New("buildrun: Apple signing requires an active RAM disk mountpoint")
	}
	runner := sess.cfg.SecurityRunner
	if runner == nil {
		runner = OSSecurityRunner{}
	}
	homeDir := strings.TrimSpace(sess.cfg.AppleHomeDir)
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}

	kcName := fmt.Sprintf("guild-job-%s.keychain-db", sess.plan.JobID)
	kcPath := filepath.Join(sess.prepareRes.MountPoint, kcName)
	state := &appleSigningState{
		KeychainPath: kcPath,
		HomeDir:      homeDir,
		BuildEnv:     make(map[string]string),
	}

	// 1. Generate cryptographically random 32-byte keychain password (NEVER logged or in argv!).
	randRaw := make([]byte, 32)
	if _, err := rand.Read(randRaw); err != nil {
		return state, "prepare_failed", fmt.Errorf("generate temp keychain password: %w", err)
	}
	kcPassword := []byte(base64.RawURLEncoding.EncodeToString(randRaw))
	secrets.ZeroBytes(randRaw)
	defer secrets.ZeroBytes(kcPassword)

	// Register temp keychain password fingerprints with job scrubber immediately.
	if sess.scrubber != nil {
		rkKey, _ := signer.NewRabinKarpKey()
		fps := signer.ComputeFingerprints("apple/temp-keychain-password", kcPassword, signer.DefaultMinHashLen, rkKey)
		sess.scrubber.RegisterFingerprints(sess.plan.JobID, rkKey, fps)
	}

	// 2. Capture existing user keychain search list so teardown restores it cleanly.
	listOut, listErr, err := runner.RunSecurity(ctx, nil, "list-keychains", "-d", "user")
	if err != nil {
		writeScrubbed(logErr, listErr)
		return state, "prepare_failed", fmt.Errorf("security list-keychains failed: %w", err)
	}
	state.SearchListBefore = parseSecuritySearchList(listOut)

	// 3. Create, configure (-lut 1800), and unlock temporary keychain strictly via `security -i` stdin.
	setupStdin := buildSecurityCreateUnlockScript(kcPath, kcPassword)
	outBytes, errBytes, err := runner.RunSecurity(ctx, setupStdin, "-i")
	secrets.ZeroBytes(setupStdin)
	writeScrubbed(logOut, outBytes)
	writeScrubbed(logErr, errBytes)
	if err != nil {
		return state, "prepare_failed", fmt.Errorf("security create/unlock temp keychain failed: %w", err)
	}
	state.KeychainCreated = true

	// 4. Prepend job keychain to user search list (`security list-keychains -d user -s <kc> <existing...>`).
	setArgs := make([]string, 0, 5+len(state.SearchListBefore))
	setArgs = append(setArgs, "list-keychains", "-d", "user", "-s", kcPath)
	for _, existing := range state.SearchListBefore {
		if existing != "" && existing != kcPath {
			setArgs = append(setArgs, existing)
		}
	}
	_, setErrBytes, err := runner.RunSecurity(ctx, nil, setArgs...)
	writeScrubbed(logErr, setErrBytes)
	if err != nil {
		return state, "prepare_failed", fmt.Errorf("security prepend temp keychain to search list failed: %w", err)
	}
	state.SearchListModified = true

	// Persist keychain path & search list into local session record for crash recovery (`guild-signer recover`).
	persistAppleRecoveryMetadata(sess, state)

	// 5. Run `fastlane match <type> --readonly --git_branch match/<TEAM>` into the job keychain
	//    when match-password was decrypted (package/release/signing_maintenance).
	if sess.plan.Kind != "upload" {
		matchPassword, mpErr := readMatchPasswordFromRAMDisk(sess.prepareRes.MountPoint, sess.prepareRes.Files)
		if mpErr != nil {
			return state, "prepare_failed", mpErr
		}
		defer secrets.ZeroBytes(matchPassword)

		if len(matchPassword) > 0 && sess.scrubber != nil {
			rkKey, _ := signer.NewRabinKarpKey()
			fps := signer.ComputeFingerprints("apple/match-password.sops.yaml", matchPassword, signer.DefaultMinHashLen, rkKey)
			sess.scrubber.RegisterFingerprints(sess.plan.JobID, rkKey, fps)
		}

		preProfiles := snapshotProvisioningProfiles(state.HomeDir)

		matchType := resolveMatchType(sess.plan)
		teamID := strings.TrimSpace(sess.plan.TeamID)
		if teamID == "" {
			teamID = "DEFAULT"
		}
		matchArgs := []string{
			"match", matchType,
			"--readonly", "true",
			"--git_branch", "match/" + teamID,
			"--team_id", teamID,
			"--skip_docs", "true",
		}
		if strings.TrimSpace(sess.plan.MatchGitURL) != "" {
			matchArgs = append(matchArgs, "--git_url", strings.TrimSpace(sess.plan.MatchGitURL))
		}
		if p := resolveFastlanePlatform(sess.plan.RawPlatform); p != "" {
			matchArgs = append(matchArgs, "--platform", p)
		}

		matchEnv := []string{
			"HOME=" + state.HomeDir,
			"PATH=" + os.Getenv("PATH"),
			"FASTLANE_SKIP_UPDATE_CHECK=1",
			"FASTLANE_HIDE_TIMESTAMP=1",
			"CI=1",
			"MATCH_KEYCHAIN_NAME=" + kcPath,
			"MATCH_KEYCHAIN_PASSWORD=" + string(kcPassword),
		}
		if len(matchPassword) > 0 {
			matchEnv = append(matchEnv, "MATCH_PASSWORD="+string(matchPassword))
		}

		mOut, mErr, err := runner.RunFastlaneMatch(ctx, matchEnv, matchArgs...)
		// Clear sensitive entries from slice immediately after child exits.
		for i := range matchEnv {
			matchEnv[i] = ""
		}
		writeScrubbed(logOut, mOut)
		writeScrubbed(logErr, mErr)
		if err != nil {
			return state, signer.ReasonMatchReadonlyFailed, fmt.Errorf("fastlane match %s --readonly failed: %w", matchType, err)
		}

		postProfiles := snapshotProvisioningProfiles(state.HomeDir)
		installed := diffProvisioningProfiles(preProfiles, postProfiles)
		// Also capture any profile UUIDs printed in fastlane match output.
		for _, u := range extractProfileUUIDsFromOutput(mOut) {
			if !containsString(installed, u) {
				installed = append(installed, u)
			}
		}
		sort.Strings(installed)
		state.InstalledProfileUUIDs = installed
		persistAppleRecoveryMetadata(sess, state)
	}

	// 6. Run `set-key-partition-list -S apple-tool:,apple:,codesign: -s -k <pw> <kc>` strictly via stdin.
	partStdin := buildSecurityPartitionListScript(kcPath, kcPassword)
	pOut, pErr, err := runner.RunSecurity(ctx, partStdin, "-i")
	secrets.ZeroBytes(partStdin)
	writeScrubbed(logOut, pOut)
	writeScrubbed(logErr, pErr)
	if err != nil {
		return state, "prepare_failed", fmt.Errorf("security set-key-partition-list failed: %w", err)
	}

	// 7. Non-secret env vars for the build step (NEVER includes keychain password or MATCH_PASSWORD!).
	state.BuildEnv["GUILDHALL_APPLE_KEYCHAIN"] = kcPath
	state.BuildEnv["OTHER_CODE_SIGN_FLAGS"] = "--keychain " + kcPath
	if sess.plan.TeamID != "" {
		state.BuildEnv["GUILDHALL_APPLE_TEAM_ID"] = sess.plan.TeamID
	}
	if sess.plan.ExportMethod != "" {
		state.BuildEnv["GUILDHALL_EXPORT_METHOD"] = sess.plan.ExportMethod
	}
	return state, "", nil
}

func teardownAppleSigning(ctx context.Context, sess *activeSigningSession) error {
	if sess == nil || sess.appleState == nil {
		return nil
	}
	st := sess.appleState
	runner := sess.cfg.SecurityRunner
	if runner == nil {
		runner = OSSecurityRunner{}
	}

	var errs []error

	// 1. Delete temporary keychain (also drops it from search list on macOS).
	if st.KeychainCreated && st.KeychainPath != "" {
		if _, stderr, err := runner.RunSecurity(ctx, nil, "delete-keychain", st.KeychainPath); err != nil {
			low := strings.ToLower(string(stderr))
			if !strings.Contains(low, "could not be found") && !strings.Contains(low, "no such file") && !strings.Contains(low, "errsecnosuchkeychain") {
				errs = append(errs, fmt.Errorf("delete temp keychain: %w", err))
			}
		}
		if rerr := os.Remove(st.KeychainPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			errs = append(errs, rerr)
		}
	}

	// 2. Restore original user keychain search list.
	if st.SearchListModified {
		args := []string{"list-keychains", "-d", "user", "-s"}
		args = append(args, st.SearchListBefore...)
		if _, _, err := runner.RunSecurity(ctx, nil, args...); err != nil {
			errs = append(errs, fmt.Errorf("restore keychain search list: %w", err))
		}
	}

	// 3. Remove job-installed provisioning profiles only (using os.Remove, never os.RemoveAll).
	if len(st.InstalledProfileUUIDs) > 0 && st.HomeDir != "" {
		for _, dir := range appleProfileDirs(st.HomeDir) {
			for _, uuid := range st.InstalledProfileUUIDs {
				if uuid == "" || strings.ContainsAny(uuid, `/\`) || strings.Contains(uuid, "..") {
					continue
				}
				for _, ext := range []string{".mobileprovision", ".provisionprofile"} {
					p := filepath.Join(dir, uuid+ext)
					if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
						errs = append(errs, err)
					}
				}
			}
		}
	}

	return errors.Join(errs...)
}

func verifyAppleArtifactIfPresent(
	ctx context.Context,
	sess *activeSigningSession,
	ws *preparedWorkspace,
	logOut, logErr *signer.ScrubWriter,
) error {
	if sess.plan.ArtifactPath == "" {
		return nil
	}
	artPath := resolveArtifactPath(ws, sess.plan.ArtifactPath)
	if _, err := os.Stat(artPath); err != nil {
		return fmt.Errorf("signed Apple artifact %s not found: %w", artPath, err)
	}
	runner := sess.cfg.SecurityRunner
	if runner == nil {
		return nil
	}
	out, errOut, err := runner.RunCodesign(ctx, nil, "-dv", "--verbose=4", artPath)
	writeScrubbed(logOut, out)
	writeScrubbed(logErr, errOut)
	if err != nil {
		return fmt.Errorf("codesign -dv verification failed for %s: %w", filepath.Base(artPath), err)
	}
	return nil
}

func buildSecurityCreateUnlockScript(kcPath string, password []byte) []byte {
	var buf bytes.Buffer
	buf.WriteString("create-keychain -p ")
	buf.Write(password)
	buf.WriteString(" ")
	buf.WriteString(kcPath)
	buf.WriteByte('\n')
	buf.WriteString("set-keychain-settings -lut 1800 ")
	buf.WriteString(kcPath)
	buf.WriteByte('\n')
	buf.WriteString("unlock-keychain -p ")
	buf.Write(password)
	buf.WriteString(" ")
	buf.WriteString(kcPath)
	buf.WriteByte('\n')
	return buf.Bytes()
}

func buildSecurityPartitionListScript(kcPath string, password []byte) []byte {
	var buf bytes.Buffer
	buf.WriteString("set-key-partition-list -S apple-tool:,apple:,codesign: -s -k ")
	buf.Write(password)
	buf.WriteString(" ")
	buf.WriteString(kcPath)
	buf.WriteByte('\n')
	return buf.Bytes()
}

func parseSecuritySearchList(out []byte) []string {
	var list []string
	for _, line := range strings.Split(string(out), "\n") {
		trimmed := strings.TrimSpace(line)
		trimmed = strings.Trim(trimmed, `"`)
		if trimmed != "" {
			list = append(list, trimmed)
		}
	}
	return list
}

func readMatchPasswordFromRAMDisk(mountPoint string, files []string) ([]byte, error) {
	targetRel := "apple/match-password.sops.yaml"
	found := false
	for _, f := range files {
		if f == targetRel || strings.HasSuffix(f, "match-password.sops.yaml") {
			targetRel = f
			found = true
			break
		}
	}
	fullPath := filepath.Join(mountPoint, filepath.FromSlash(targetRel))
	raw, err := os.ReadFile(fullPath)
	if err != nil {
		if !found && errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read decrypted match password from RAM disk: %w", err)
	}
	defer secrets.ZeroBytes(raw)

	var m map[string]any
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return nil, errors.New("parse decrypted match-password YAML failed")
	}
	for _, key := range []string{"MATCH_PASSWORD", "match_password", "password"} {
		if v, ok := m[key]; ok {
			if s, ok := v.(string); ok && s != "" {
				return []byte(s), nil
			}
		}
	}
	return nil, errors.New("decrypted match-password file missing MATCH_PASSWORD")
}

func resolveMatchType(plan resolvedSigningPlan) string {
	if strings.TrimSpace(plan.MatchType) != "" {
		return strings.TrimSpace(plan.MatchType)
	}
	switch strings.ToLower(strings.TrimSpace(plan.ExportMethod)) {
	case "app-store", "appstore":
		return "appstore"
	case "ad-hoc", "adhoc":
		return "adhoc"
	case "developer-id", "developer_id":
		return "developer_id"
	default:
		if plan.Kind == "release" {
			return "appstore"
		}
		return "development"
	}
}

func resolveFastlanePlatform(rawPlatform string) string {
	switch strings.ToLower(strings.TrimSpace(rawPlatform)) {
	case "macos":
		return "macos"
	case "tvos":
		return "tvos"
	case "ios", "apple":
		return "ios"
	default:
		return ""
	}
}

func appleProfileDirs(homeDir string) []string {
	return []string{
		filepath.Join(homeDir, "Library", "MobileDevice", "Provisioning Profiles"),
		filepath.Join(homeDir, "Library", "Developer", "Xcode", "UserData", "Provisioning Profiles"),
	}
}

func snapshotProvisioningProfiles(homeDir string) map[string]struct{} {
	out := make(map[string]struct{})
	if strings.TrimSpace(homeDir) == "" {
		return out
	}
	for _, dir := range appleProfileDirs(homeDir) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			switch {
			case strings.HasSuffix(name, ".mobileprovision"):
				out[strings.TrimSuffix(name, ".mobileprovision")] = struct{}{}
			case strings.HasSuffix(name, ".provisionprofile"):
				out[strings.TrimSuffix(name, ".provisionprofile")] = struct{}{}
			}
		}
	}
	return out
}

func diffProvisioningProfiles(before, after map[string]struct{}) []string {
	var installed []string
	for uuid := range after {
		if _, existed := before[uuid]; !existed {
			installed = append(installed, uuid)
		}
	}
	sort.Strings(installed)
	return installed
}

func extractProfileUUIDsFromOutput(out []byte) []string {
	var uuids []string
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(strings.ToLower(line), "profile") && !strings.Contains(strings.ToLower(line), "uuid") {
			continue
		}
		for _, m := range reProfileUUID.FindAllString(line, -1) {
			if !containsString(uuids, m) {
				uuids = append(uuids, m)
			}
		}
	}
	return uuids
}

func persistAppleRecoveryMetadata(sess *activeSigningSession, st *appleSigningState) {
	if sess == nil || sess.cfg == nil || sess.cfg.Sessions == nil || st == nil {
		return
	}
	rec, err := sess.cfg.Sessions.Load(sess.plan.JobID)
	if err != nil || rec == nil {
		return
	}
	rec.KeychainPath = st.KeychainPath
	rec.SearchListBefore = append([]string(nil), st.SearchListBefore...)
	rec.ProfileUUIDs = append([]string(nil), st.InstalledProfileUUIDs...)
	_ = sess.cfg.Sessions.Save(*rec)
}

func writeScrubbed(w *signer.ScrubWriter, data []byte) {
	if w == nil || len(data) == 0 {
		return
	}
	_, _ = w.Write(data)
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

func resolveArtifactPath(ws *preparedWorkspace, rawPath string) string {
	p := strings.TrimSpace(rawPath)
	if filepath.IsAbs(p) || ws == nil {
		return filepath.Clean(p)
	}
	if ws.execDir != "" {
		cand := filepath.Join(ws.execDir, p)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	if ws.repoRoot != "" {
		return filepath.Join(ws.repoRoot, p)
	}
	return filepath.Clean(p)
}
