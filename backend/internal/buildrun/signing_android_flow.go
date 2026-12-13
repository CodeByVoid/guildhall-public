package buildrun

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
)

const (
	// EnvAndroidSigningProperties is the canonical WP-120 environment variable passed ONLY to the
	// Gradle signing step pointing to `signing.properties` on the ephemeral RAM disk.
	EnvAndroidSigningProperties = "GUILDHALL_ANDROID_SIGNING_PROPERTIES"
	// EnvLegacyAndroidSigningProperties is the Dev Plan §21.7.5 / §21.11.3 Gradle snippet alias.
	EnvLegacyAndroidSigningProperties = "GUILD_SIGNING_PROPERTIES"
)

type androidSigningState struct {
	PropertiesPath string
	KeystorePath   string
	BuildEnv       map[string]string
}

// prepareAndroidSigning writes `signing.properties` (mode 0600) STRICTLY on the ephemeral RAM disk
// (NEVER inside the git worktree) and prepares the environment variables passed ONLY to the Gradle
// signing step (WP-120 step 2, Dev Plan §21.7.5, Master Plan Part 22.8).
func prepareAndroidSigning(
	sess *activeSigningSession,
	ws *preparedWorkspace,
	tool string,
	args []string,
) (*androidSigningState, error) {
	if sess.prepareRes == nil || strings.TrimSpace(sess.prepareRes.MountPoint) == "" {
		return nil, errors.New("buildrun: Android signing requires an active RAM disk mountpoint")
	}

	mountAbs, err := filepath.Abs(sess.prepareRes.MountPoint)
	if err != nil {
		return nil, fmt.Errorf("resolve RAM disk mountpoint: %w", err)
	}

	keystoreRel, propsRel := resolveAndroidRAMDiskFiles(sess.plan, sess.prepareRes.Files)
	if keystoreRel == "" {
		return nil, errors.New("buildrun: decrypted Android upload keystore not found in signing prepare output")
	}
	if propsRel == "" {
		return nil, errors.New("buildrun: decrypted Android keystore props YAML not found in signing prepare output")
	}

	keystoreAbs := filepath.Join(mountAbs, filepath.FromSlash(keystoreRel))
	if _, err := os.Stat(keystoreAbs); err != nil {
		return nil, fmt.Errorf("buildrun: stat decrypted Android keystore on RAM disk: %w", err)
	}

	propsSourceAbs := filepath.Join(mountAbs, filepath.FromSlash(propsRel))
	propsRaw, err := os.ReadFile(propsSourceAbs)
	if err != nil {
		return nil, fmt.Errorf("buildrun: read decrypted Android keystore props on RAM disk: %w", err)
	}
	defer secrets.ZeroBytes(propsRaw)

	storePassword, keyAlias, keyPassword, err := parseAndroidKeystoreProps(propsRaw)
	if err != nil {
		return nil, err
	}
	defer secrets.ZeroBytes(storePassword)
	defer secrets.ZeroBytes(keyPassword)

	// Defense in depth: register keystore passwords in the job's LogScrubber.
	if sess.scrubber != nil {
		rkKey, _ := signer.NewRabinKarpKey()
		var fps []signer.SecretFingerprint
		fps = append(fps, signer.ComputeFingerprints(propsRel+":storePassword", storePassword, signer.DefaultMinHashLen, rkKey)...)
		fps = append(fps, signer.ComputeFingerprints(propsRel+":keyPassword", keyPassword, signer.DefaultMinHashLen, rkKey)...)
		sess.scrubber.RegisterFingerprints(sess.plan.JobID, rkKey, fps)
	}

	// Write signing.properties STRICTLY on the RAM disk with mode 0600 — NEVER into the worktree!
	signingPropsPath := filepath.Join(mountAbs, "signing.properties")
	if ws != nil {
		for _, forbiddenRoot := range []string{ws.repoRoot, ws.execDir} {
			if forbiddenRoot != "" && pathWithinDir(signingPropsPath, forbiddenRoot) {
				return nil, errors.New("buildrun: refusing to write Android signing.properties inside git worktree")
			}
		}
	}

	var buf bytes.Buffer
	buf.WriteString("storeFile=")
	buf.WriteString(keystoreAbs)
	buf.WriteByte('\n')
	buf.WriteString("storePassword=")
	buf.Write(storePassword)
	buf.WriteByte('\n')
	buf.WriteString("keyAlias=")
	buf.WriteString(keyAlias)
	buf.WriteByte('\n')
	buf.WriteString("keyPassword=")
	buf.Write(keyPassword)
	buf.WriteByte('\n')

	propBytes := buf.Bytes()
	writeErr := os.WriteFile(signingPropsPath, propBytes, 0o600)
	secrets.ZeroBytes(propBytes)
	if writeErr != nil {
		return nil, fmt.Errorf("buildrun: write signing.properties on RAM disk: %w", writeErr)
	}
	if err := os.Chmod(signingPropsPath, 0o600); err != nil {
		return nil, fmt.Errorf("buildrun: chmod 0600 signing.properties on RAM disk: %w", err)
	}

	env := make(map[string]string)
	if sess.buildNumber > 0 {
		env["GUILD_VERSION_CODE"] = fmt.Sprintf("%d", sess.buildNumber)
	}
	if sess.plan.MarketingVersion != "" {
		env["GUILD_VERSION_NAME"] = sess.plan.MarketingVersion
	}

	// Pass signing.properties path ONLY to the Gradle signing step's process environment.
	if isAndroidGradleSigningStep(tool, args, sess.plan.Kind, sess.plan.ForceSigningStep) {
		env[EnvAndroidSigningProperties] = signingPropsPath
		env[EnvLegacyAndroidSigningProperties] = signingPropsPath
	}

	return &androidSigningState{
		PropertiesPath: signingPropsPath,
		KeystorePath:   keystoreAbs,
		BuildEnv:       env,
	}, nil
}

func resolveAndroidRAMDiskFiles(plan resolvedSigningPlan, preparedFiles []string) (keystoreRel, propsRel string) {
	keystoreRel = strings.TrimSpace(plan.AndroidKeyRel)
	propsRel = strings.TrimSpace(plan.AndroidPropsRel)
	for _, f := range preparedFiles {
		low := strings.ToLower(f)
		if propsRel == "" && (strings.HasSuffix(low, ".sops.yaml") || strings.HasSuffix(low, ".sops.yml")) && strings.HasPrefix(low, "android/") {
			propsRel = f
			continue
		}
		if keystoreRel == "" && strings.HasPrefix(low, "android/keystores/") && !strings.HasSuffix(low, ".yaml") && !strings.HasSuffix(low, ".yml") {
			keystoreRel = f
		}
	}
	return keystoreRel, propsRel
}

func parseAndroidKeystoreProps(raw []byte) (storePassword []byte, keyAlias string, keyPassword []byte, err error) {
	var m map[string]any
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return nil, "", nil, errors.New("buildrun: parse decrypted Android keystore props YAML failed")
	}
	readField := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k]; ok {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					return s
				}
			}
		}
		return ""
	}
	sp := readField("store_password", "storePassword", "STORE_PASSWORD")
	ka := readField("key_alias", "keyAlias", "KEY_ALIAS")
	kp := readField("key_password", "keyPassword", "KEY_PASSWORD")
	if ka == "" {
		ka = "upload"
	}
	if sp == "" {
		return nil, "", nil, errors.New("buildrun: decrypted Android keystore props missing store_password")
	}
	if kp == "" {
		kp = sp
	}
	return []byte(sp), ka, []byte(kp), nil
}

// isAndroidGradleSigningStep reports whether the invoked build command is the Android Gradle
// signing step (so signing.properties path is never leaked to unrelated non-signing steps).
func isAndroidGradleSigningStep(tool string, args []string, kind string, force bool) bool {
	if force {
		return true
	}
	nt := normalizeToolKey(tool)
	if nt != "gradle" && nt != "gradlew" {
		return false
	}
	// If it's a package/release Gradle invocation, verify it isn't a pure test/lint task.
	hasSigningTask := false
	for _, a := range args {
		low := strings.ToLower(strings.TrimSpace(a))
		if strings.Contains(low, "release") || strings.Contains(low, "assemble") || strings.Contains(low, "bundle") || strings.Contains(low, "sign") {
			hasSigningTask = true
			break
		}
	}
	if hasSigningTask {
		return true
	}
	return kind == "package" || kind == "release"
}

func pathWithinDir(target, dir string) bool {
	absDir, err1 := filepath.Abs(dir)
	absTarget, err2 := filepath.Abs(target)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(absDir, absTarget)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && rel != "..")
}
