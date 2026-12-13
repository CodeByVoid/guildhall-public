package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

// DevinfoPROpenPayload is the durable JSON payload written to outbox.KindDevinfoPROpen
// (`devinfo.pr_open`) targeting a `proposal/*` branch with the `guildhall-devinfo` GitHub App
// (Master Plan Part 20.0 R10, Part 20 C6, Part 22.10).
type DevinfoPROpenPayload struct {
	AppKey        string   `json:"app_key"`
	Path          string   `json:"path"`
	Branch        string   `json:"branch"`
	Title         string   `json:"title"`
	Reason        string   `json:"reason"`
	ContentYAML   string   `json:"content_yaml"`
	PinnedCommit  string   `json:"pinned_commit,omitempty"`
	ThreadID      string   `json:"thread_id,omitempty"`
	TurnID        string   `json:"turn_id,omitempty"`
	InitiatorID   string   `json:"initiator_id"`
	CosenderIDs   []string `json:"cosender_ids,omitempty"`
	GitHubApp     string   `json:"github_app"`
	GitHubPurpose string   `json:"github_purpose"`
	Labels        []string `json:"labels"`
}

var (
	reAppKey        = regexp.MustCompile(`^[a-z][a-z0-9-]{2,30}$`)
	reMemberRef     = regexp.MustCompile(`^member:[a-z0-9_-]+$`)
	reAppleTeamID   = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	reBundleID      = regexp.MustCompile(`^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$`)
	reAndroidAppID  = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)
	reWinIdentity   = regexp.MustCompile(`^[A-Za-z0-9]+\.[A-Za-z0-9]+$`)
	reWinCert       = regexp.MustCompile(`^windows/signing/[a-z0-9-]+$`)
	reWinSignMode   = regexp.MustCompile(`^(pfx|token-on-node:[A-Za-z0-9 ._'-]+)$`)
	reSemVer        = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	reASCAppID      = regexp.MustCompile(`^[0-9]{6,12}$`)
	rePlayAccount   = regexp.MustCompile(`^[a-z0-9-]+$`)
	reSecretPathRef = regexp.MustCompile(`^(apple|android|windows|test-accounts)/[A-Za-z0-9._/-]+\.sops(\.ya?ml|\.json)?$`)
	reCapability    = regexp.MustCompile(`^(push|keychain-sharing|sign-in-with-apple|in-app-purchase|background-modes:[a-z-]+|app-groups:group\.[A-Za-z0-9.-]+|associated-domains:(applinks|webcredentials):[A-Za-z0-9.-]+|icloud:[A-Za-z0-9.-]+|healthkit|network-extensions:[a-z-]+)$`)
	reAllowedPath   = regexp.MustCompile(`^registry/(apps/[a-z][a-z0-9-]{2,30}|devices/apple-devices|environments)\.yaml$`)
	reSafeBranchSeg = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)
)

// forbiddenDevinfoPrefixes enumerates directories that agents may NEVER propose changes to
// (Master Plan Part 20 C6, Part 22.5, Part 22.10, Dev Plan WP-105).
var forbiddenDevinfoPrefixes = []string{
	"apple/",
	"android/",
	"android/keystores/",
	"windows/",
	"test-accounts/",
	"keys/",
	"schema/",
	"secrets/",
	"match/",
	".github/",
	"tools/",
}

// forbiddenDevinfoExactFiles enumerates sensitive root/registry files excluded from agent proposals.
var forbiddenDevinfoExactFiles = map[string]bool{
	".sops.yaml":                true,
	".gitattributes":            true,
	"codeowners":                true,
	"standard.md":               true,
	"readme.md":                 true,
	"registry/credentials.yaml": true,
	"registry/team.yaml":        true,
}

// forbiddenSecretExtensions enumerates secret/key/keystore file extensions strictly refused anywhere in paths.
var forbiddenSecretExtensions = []string{
	".p8", ".p12", ".pfx", ".jks", ".keystore", ".age", ".sops",
	".key", ".pem", ".cer", ".crt", ".der", ".mobileprovision",
	".provisionprofile", ".env", ".enc",
}

// secretRefFieldsInAppYAML lists fields inside registry/apps/<app>.yaml that reference encrypted secrets;
// agents may NOT introduce or modify these paths via devinfo.propose_registry_change (Master Plan 22.10).
var secretRefFieldsInAppYAML = map[string]bool{
	"upload_keystore":       true,
	"upload_keystore_props": true,
	"apns_key":              true,
	"signing_cert":          true,
	"partner_center":        true,
	"test_accounts":         true,
	"firebase":              true,
}

func (s *Server) registerDevinfoTools() {
	s.registry.register(&ToolDef{
		Name:        "devinfo.read_registry",
		Description: "Read non-secret guild-devinfo registry metadata for an app referenced by this project's guild.yaml.",
		InputSchema: objSchema(map[string]any{
			"app_key": strProp("Application key in guild-devinfo (^[a-z][a-z0-9-]{2,30}$)"),
		}, "app_key"),
		AllowedCallers:     callersDXC,
		Effect:             EffectRead,
		RequiredPermission: "turn.build_mode",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleDevinfoReadRegistry,
	})

	s.registry.register(&ToolDef{
		Name:        "devinfo.propose_registry_change",
		Description: "Validate a non-secret registry change against guild-devinfo schemas and plan a devinfo.pr_open outbox intent targeting proposal/* with the guildhall-devinfo GitHub App. Secret paths are strictly refused.",
		InputSchema: objSchema(map[string]any{
			"app_key":    strProp("Application key in guild-devinfo (^[a-z][a-z0-9-]{2,30}$)"),
			"path":       strProp("Optional target path (defaults to registry/apps/<app_key>.yaml); only registry/apps/<app_key>.yaml, registry/devices/apple-devices.yaml, or registry/environments.yaml allowed"),
			"patch_yaml": strProp("YAML merge patch or full registry YAML document"),
			"patch":      objProp("JSON merge patch object (RFC 7396)"),
			"content":    strProp("Full replacement YAML document"),
			"title":      strProp("Optional PR title suffix (prefixed with [proposal])"),
			"reason":     strProp("Rationale for the proposed registry change"),
		}, "app_key", "reason"),
		AllowedCallers:     callersDXC,
		Effect:             EffectOutbox,
		RequiredPermission: "turn.build_mode",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleDevinfoProposeRegistryChange,
	})
}

// ValidateDevinfoPath strictly checks targetPath against the Master Plan C6 / Part 22.10 allowlist
// and forbidden secret path/extension/traversal rules BEFORE any repository fetch or outbox plan.
func ValidateDevinfoPath(rawPath, appKey string) (string, *Error) {
	if !reAppKey.MatchString(appKey) {
		return "", errInvalidArg(fmt.Sprintf("invalid app_key %q: must match ^[a-z][a-z0-9-]{2,30}$", appKey))
	}
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "registry/apps/" + appKey + ".yaml", nil
	}

	// Reject backslashes, NUL bytes, leading slashes, and any traversal segment immediately.
	if strings.ContainsAny(p, "\\\x00") || strings.HasPrefix(p, "/") || strings.Contains(p, "..") {
		return "", errPermissionDenied(
			ReasonDevinfoPathNotAllowed,
			"devinfo:path_traversal",
			fmt.Sprintf("devinfo path %q is not allowed: path traversal or absolute paths are refused", rawPath),
		)
	}
	cleaned := path.Clean(p)
	if cleaned != p && cleaned != strings.TrimPrefix(p, "./") {
		return "", errPermissionDenied(
			ReasonDevinfoPathNotAllowed,
			"devinfo:path_not_canonical",
			fmt.Sprintf("devinfo path %q is not canonical and is refused", rawPath),
		)
	}
	cleaned = strings.TrimPrefix(cleaned, "./")
	low := strings.ToLower(cleaned)

	// Explicit secret/forbidden prefix checks for crystal-clear errors.
	for _, pref := range forbiddenDevinfoPrefixes {
		if strings.HasPrefix(low, pref) || low == strings.TrimSuffix(pref, "/") {
			return "", errPermissionDenied(
				ReasonDevinfoPathNotAllowed,
				"devinfo:secret_path",
				fmt.Sprintf("devinfo path %q touches protected/secret area %q and is strictly refused; only non-secret registry files may be proposed", cleaned, pref),
			)
		}
	}
	if forbiddenDevinfoExactFiles[low] {
		return "", errPermissionDenied(
			ReasonDevinfoPathNotAllowed,
			"devinfo:forbidden_file",
			fmt.Sprintf("devinfo file %q cannot be modified via agent proposal", cleaned),
		)
	}
	// Refuse any secret/key/keystore extension anywhere in the filename (including compound like .jks.sops).
	for _, ext := range forbiddenSecretExtensions {
		if strings.HasSuffix(low, ext) || strings.Contains(low, ext+".") {
			return "", errPermissionDenied(
				ReasonDevinfoPathNotAllowed,
				"devinfo:secret_extension",
				fmt.Sprintf("devinfo path %q contains forbidden secret file extension %q and is strictly refused", cleaned, ext),
			)
		}
	}

	// Strict allowlist regex (Master Plan C6 & Part 22.10).
	if !reAllowedPath.MatchString(cleaned) {
		return "", errPermissionDenied(
			ReasonDevinfoPathNotAllowed,
			"devinfo:path_not_allowed",
			fmt.Sprintf("devinfo path %q is not in the allowed registry list (registry/apps/<app_key>.yaml, registry/devices/apple-devices.yaml, registry/environments.yaml)", cleaned),
		)
	}

	// If targeting an app registry file, it MUST match the caller's declared app_key.
	if strings.HasPrefix(cleaned, "registry/apps/") {
		expected := "registry/apps/" + appKey + ".yaml"
		if cleaned != expected {
			return "", errPermissionDenied(
				ReasonDevinfoPathNotAllowed,
				"devinfo:app_key_path_mismatch",
				fmt.Sprintf("devinfo path %q does not match app_key %q (expected %q)", cleaned, appKey, expected),
			)
		}
	}
	return cleaned, nil
}

func (s *Server) ensureProjectAllowsAppKey(ctx context.Context, call ToolCallContext, appKey string) error {
	if s.deps.Devinfo == nil || call.Binding.ProjectID == "" {
		return nil
	}
	allowed, err := s.deps.Devinfo.ProjectAllowsAppKey(ctx, call.Binding.ProjectID, appKey)
	if err != nil {
		return FromError(err)
	}
	if !allowed {
		return errPermissionDenied(
			ReasonRole,
			"devinfo:project_app_scope",
			fmt.Sprintf("app_key %q is not referenced by any repository in project %q (guild.yaml devinfo.app)", appKey, call.Binding.ProjectID),
		)
	}
	return nil
}

func (s *Server) handleDevinfoReadRegistry(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.Devinfo == nil {
		return nil, errPortUnavailable("devinfo.read_registry")
	}
	appKey := argString(args, "app_key")
	if !reAppKey.MatchString(appKey) {
		return nil, errInvalidArg(fmt.Sprintf("invalid app_key %q: must match ^[a-z][a-z0-9-]{2,30}$", appKey))
	}
	if err := s.ensureProjectAllowsAppKey(ctx, call, appKey); err != nil {
		return nil, err
	}
	targetPath := "registry/apps/" + appKey + ".yaml"
	raw, commit, found, err := s.deps.Devinfo.ReadRegistryFile(ctx, targetPath)
	if err != nil {
		return nil, FromError(err)
	}
	if !found {
		return nil, errNotFound(fmt.Sprintf("devinfo app registry %q not found", targetPath))
	}
	var parsed map[string]any
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("mcp: parse devinfo registry %s: %w", targetPath, err)
	}
	// Strip secret-path references if public_fields is declared, keeping only non-secret metadata.
	return map[string]any{
		"app_key":       appKey,
		"path":          targetPath,
		"pinned_commit": commit,
		"registry":      parsed,
	}, nil
}

func (s *Server) handleDevinfoProposeRegistryChange(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	appKey := argString(args, "app_key")
	reason := argString(args, "reason")
	rawPath := argString(args, "path")
	patchYAML := argRawString(args, "patch_yaml")
	patchObj := argMap(args, "patch")
	contentYAML := argRawString(args, "content")
	title := argString(args, "title")

	// 1. Validate target path strictly BEFORE reading or touching outbox!
	targetPath, pathErr := ValidateDevinfoPath(rawPath, appKey)
	if pathErr != nil {
		return nil, pathErr
	}

	if strings.TrimSpace(patchYAML) == "" && patchObj == nil && strings.TrimSpace(contentYAML) == "" {
		return nil, errInvalidArg("one of patch_yaml, patch, or content is required")
	}

	// 2. Scan raw proposal text for plaintext secrets (Master Plan 22.11 check 3).
	if containsPlaintextSecret(patchYAML) || containsPlaintextSecret(contentYAML) {
		return nil, errFailedPrecondition(
			ReasonSecretDetected,
			"devinfo:plaintext_secret",
			"proposal contains plaintext secret material and is strictly refused",
		)
	}
	if patchObj != nil {
		if b, err := json.Marshal(patchObj); err == nil && containsPlaintextSecret(string(b)) {
			return nil, errFailedPrecondition(
				ReasonSecretDetected,
				"devinfo:plaintext_secret",
				"proposal patch contains plaintext secret material and is strictly refused",
			)
		}
	}

	// 3. Check project app_key scope (`guild.yaml devinfo.app`).
	if err := s.ensureProjectAllowsAppKey(ctx, call, appKey); err != nil {
		return nil, err
	}

	// 4. Parse incoming patch/content and inspect for embedded forbidden secret paths BEFORE merge!
	var incomingDoc any
	isPatch := false
	switch {
	case strings.TrimSpace(contentYAML) != "":
		if err := yaml.Unmarshal([]byte(contentYAML), &incomingDoc); err != nil || incomingDoc == nil {
			return nil, errInvalidArg(fmt.Sprintf("invalid content YAML: %v", err))
		}
	case strings.TrimSpace(patchYAML) != "":
		isPatch = true
		if err := yaml.Unmarshal([]byte(patchYAML), &incomingDoc); err != nil || incomingDoc == nil {
			return nil, errInvalidArg(fmt.Sprintf("invalid patch_yaml: %v", err))
		}
	case patchObj != nil:
		isPatch = true
		incomingDoc = patchObj
	}

	// Guard against embedded path redirection or secret-path keys inside patch_yaml (e.g.
	// `path: android/keystores/...` or `android/keystores/foo.jks: ...` when top-level path was omitted).
	if err := inspectIncomingForForbiddenPaths(incomingDoc, appKey, rawPath == ""); err != nil {
		return nil, err
	}

	// 5. Read current pinned file from DevinfoPort (when available) so merge patches merge onto base.
	var baseDoc any
	var pinnedCommit string
	var hasBase bool
	if s.deps.Devinfo != nil {
		baseBytes, commit, found, err := s.deps.Devinfo.ReadRegistryFile(ctx, targetPath)
		if err != nil {
			return nil, FromError(err)
		}
		pinnedCommit = commit
		if found && len(baseBytes) > 0 {
			if err := yaml.Unmarshal(baseBytes, &baseDoc); err != nil {
				return nil, fmt.Errorf("mcp: parse pinned devinfo file %s: %w", targetPath, err)
			}
			hasBase = true
		}
	}

	// For app registry files, ensure the proposal NEVER introduces or modifies secret-path references
	// (such as `android.upload_keystore`, `apple.apns_key`, `windows.signing_cert`, `android.firebase`,
	// `test_accounts`) — only release managers add/rotate secrets (Master Plan 22.10).
	if strings.HasPrefix(targetPath, "registry/apps/") {
		if err := guardAppSecretRefMutation(baseDoc, incomingDoc, isPatch); err != nil {
			return nil, err
		}
	}

	// 6. Compute resulting merged document.
	var merged any
	if isPatch && hasBase {
		merged = deepMerge(baseDoc, incomingDoc)
	} else {
		merged = incomingDoc
	}

	// 7. Validate resulting document strictly against Dev Plan §21.5 JSON Schema rules.
	schemaErrors := validateDevinfoRegistryDocument(targetPath, appKey, merged)
	if len(schemaErrors) > 0 {
		return nil, errInvalidArg(fmt.Sprintf("devinfo registry schema validation failed: %s", strings.Join(schemaErrors, "; "))).
			WithDetails(map[string]any{"schema_errors": schemaErrors})
	}

	renderedYAML, err := yaml.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("mcp: render merged registry YAML: %w", err)
	}
	if containsPlaintextSecret(string(renderedYAML)) {
		return nil, errFailedPrecondition(
			ReasonSecretDetected,
			"devinfo:plaintext_secret",
			"rendered registry YAML contains plaintext secret material and is refused",
		)
	}

	// 8. Plan durable `devinfo.pr_open` outbox intent targeting `proposal/*` with `guildhall-devinfo` App (R10).
	if title == "" {
		title = fmt.Sprintf("Update %s", targetPath)
	}
	prTitle := title
	if !strings.HasPrefix(strings.ToLower(prTitle), "[proposal]") {
		prTitle = "[proposal] " + prTitle
	}
	seq := s.devinfoSeq.Add(1)
	turnSeg := safeBranchSegment(bindingKeyID(call.Binding))
	if turnSeg == "" {
		turnSeg = appKey
	}
	branch := fmt.Sprintf("proposal/%s-%d", turnSeg, seq)

	payloadObj := DevinfoPROpenPayload{
		AppKey:        appKey,
		Path:          targetPath,
		Branch:        branch,
		Title:         s.filter.FilterText(prTitle),
		Reason:        s.filter.FilterText(reason),
		ContentYAML:   string(renderedYAML),
		PinnedCommit:  pinnedCommit,
		ThreadID:      call.Binding.ThreadID,
		TurnID:        call.Binding.TurnID,
		InitiatorID:   call.Binding.InitiatorID,
		CosenderIDs:   call.Binding.CosenderIDs,
		GitHubApp:     string(tokens.GitHubAppDevinfo),
		GitHubPurpose: string(tokens.PurposeDevinfoPROpen),
		Labels:        []string{"guild-hall", "agent-proposal"},
	}
	payloadBytes, err := json.Marshal(payloadObj)
	if err != nil {
		return nil, fmt.Errorf("mcp: marshal devinfo.pr_open payload: %w", err)
	}

	outboxRes, err := s.planAndWaitOutbox(ctx, outbox.PlanRequest{
		OriginKind:  "turn",
		OriginID:    bindingKeyID(call.Binding),
		ThreadID:    call.Binding.ThreadID,
		InitiatorID: call.Binding.InitiatorID,
		Kind:        outbox.KindDevinfoPROpen,
		Target:      "devinfo:" + appKey,
		Payload:     payloadBytes,
	})
	if err != nil {
		return nil, err
	}

	// Master Plan C6 & Part 22.13: emit `devinfo.pr_opened` audit event (never secret values).
	s.auditExtra(ctx, call.Binding, "devinfo.pr_opened", targetPath, map[string]any{
		"app_key":    appKey,
		"path":       targetPath,
		"branch":     branch,
		"github_app": string(tokens.GitHubAppDevinfo),
		"intent_id":  outboxRes["intent_id"],
		"reason":     s.filter.FilterText(reason),
	}, call.RawToken)

	outboxRes["app_key"] = appKey
	outboxRes["path"] = targetPath
	outboxRes["branch"] = branch
	outboxRes["github_app"] = string(tokens.GitHubAppDevinfo)
	return outboxRes, nil
}

// inspectIncomingForForbiddenPaths catches attempts to smuggle forbidden file paths (such as
// `android/keystores/...` or `*.p8`/`*.jks`/`*.age`) inside patch_yaml keys or embedded path fields.
func inspectIncomingForForbiddenPaths(doc any, appKey string, pathWasOmitted bool) *Error {
	m, ok := doc.(map[string]any)
	if !ok {
		return nil
	}
	// If top-level keys look like file paths (e.g. `android/keystores/foo.jks:` or `files: {"android/keystores/...": ...}`):
	for k, v := range m {
		kl := strings.ToLower(strings.TrimSpace(k))
		if strings.Contains(kl, "/") || looksLikeSecretFilePath(kl) {
			if _, err := ValidateDevinfoPath(k, appKey); err != nil {
				return err
			}
		}
		if (kl == "path" || kl == "target_path" || kl == "file") && pathWasOmitted {
			if ps, ok := v.(string); ok && strings.TrimSpace(ps) != "" {
				if _, err := ValidateDevinfoPath(ps, appKey); err != nil {
					return err
				}
			}
		}
		if kl == "files" {
			if fm, ok := v.(map[string]any); ok {
				for fk := range fm {
					if _, err := ValidateDevinfoPath(fk, appKey); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func looksLikeSecretFilePath(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	if low == "" {
		return false
	}
	for _, pref := range forbiddenDevinfoPrefixes {
		if strings.HasPrefix(low, pref) {
			return true
		}
	}
	for _, ext := range forbiddenSecretExtensions {
		if strings.HasSuffix(low, ext) || strings.Contains(low, ext+".") {
			return true
		}
	}
	return false
}

// guardAppSecretRefMutation refuses any proposal that introduces or mutates secret file path
// fields (e.g., `android.upload_keystore`, `apple.apns_key`, `windows.signing_cert`, `firebase`,
// `test_accounts`) compared to the existing pinned app registry entry. Unchanged existing `.sops`
// references carried verbatim from the pinned base are preserved.
func guardAppSecretRefMutation(baseDoc, incomingDoc any, isPatch bool) *Error {
	inMap, ok := incomingDoc.(map[string]any)
	if !ok {
		return nil
	}
	baseMap, _ := baseDoc.(map[string]any)
	return checkSecretFieldsRecursive(baseMap, inMap, isPatch, "")
}

func checkSecretFieldsRecursive(base, inc map[string]any, isPatch bool, prefix string) *Error {
	for k, v := range inc {
		fullKey := k
		if prefix != "" {
			fullKey = prefix + "." + k
		}
		if secretRefFieldsInAppYAML[k] {
			var baseVal any
			if base != nil {
				baseVal = base[k]
			}
			// If this value differs from the pinned base (or there is no base), refuse touching secret paths!
			if !reflect.DeepEqual(baseVal, v) {
				// Always refuse touching secret paths like android/keystores/, *.p8, *.jks, *.pfx, etc.
				return errPermissionDenied(
					ReasonDevinfoPathNotAllowed,
					"devinfo:secret_field_mutation",
					fmt.Sprintf("proposal cannot add or modify secret path field %q; only a release manager may manage secret entries", fullKey),
				)
			}
			continue
		}
		// Any arbitrary string field whose value points into a forbidden secret prefix/extension (except unchanged secret fields handled above):
		if strVal, isStr := v.(string); isStr {
			if looksLikeSecretFilePath(strVal) {
				var baseVal any
				if base != nil {
					baseVal = base[k]
				}
				if !reflect.DeepEqual(baseVal, v) {
					return errPermissionDenied(
						ReasonDevinfoPathNotAllowed,
						"devinfo:secret_path_value",
						fmt.Sprintf("proposal field %q references forbidden secret path %q and is refused", fullKey, strVal),
					)
				}
			}
		}
		if subInc, isMap := v.(map[string]any); isMap {
			var subBase map[string]any
			if base != nil {
				subBase, _ = base[k].(map[string]any)
			}
			if err := checkSecretFieldsRecursive(subBase, subInc, isPatch, fullKey); err != nil {
				return err
			}
		}
		if subSlice, isSlice := v.([]any); isSlice {
			for idx, elem := range subSlice {
				elemKey := fmt.Sprintf("%s[%d]", fullKey, idx)
				if s, ok := elem.(string); ok && looksLikeSecretFilePath(s) {
					return errPermissionDenied(
						ReasonDevinfoPathNotAllowed,
						"devinfo:secret_path_value",
						fmt.Sprintf("proposal field %q references forbidden secret path %q and is refused", elemKey, s),
					)
				}
				if em, ok := elem.(map[string]any); ok {
					if err := checkSecretFieldsRecursive(nil, em, isPatch, elemKey); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// deepMerge performs RFC 7396 JSON/YAML merge patch (null deletes keys, nested maps merge recursively).
func deepMerge(base, patch any) any {
	pm, ok := patch.(map[string]any)
	if !ok {
		return patch
	}
	bm, ok := base.(map[string]any)
	out := make(map[string]any)
	if ok {
		for k, v := range bm {
			out[k] = v
		}
	}
	for k, v := range pm {
		if v == nil {
			delete(out, k)
			continue
		}
		if subPatch, isMap := v.(map[string]any); isMap {
			out[k] = deepMerge(out[k], subPatch)
		} else {
			out[k] = v
		}
	}
	return out
}

// =========================================================================
// Dev Plan §21.5 JSON Schema Validators
// =========================================================================

func validateDevinfoRegistryDocument(targetPath, appKey string, doc any) []string {
	switch {
	case strings.HasPrefix(targetPath, "registry/apps/"):
		m, ok := doc.(map[string]any)
		if !ok {
			return []string{"app registry document must be a YAML object"}
		}
		return validateAppRegistryDoc(m, appKey)
	case targetPath == "registry/devices/apple-devices.yaml":
		return validateDevicesRegistryDoc(doc)
	case targetPath == "registry/environments.yaml":
		m, ok := doc.(map[string]any)
		if !ok {
			return []string{"environments.yaml must be a YAML object"}
		}
		return validateEnvironmentsRegistryDoc(m)
	default:
		return []string{"unsupported registry path"}
	}
}

var allowedAppTopKeys = map[string]bool{
	"key":               true,
	"display_name":      true,
	"owners":            true,
	"apple":             true,
	"android":           true,
	"windows":           true,
	"versioning":        true,
	"environments":      true,
	"heavy_clean_build": true,
	"test_accounts":     true,
	"public_fields":     true,
}

func validateAppRegistryDoc(doc map[string]any, expectedAppKey string) []string {
	var errs []string
	for k := range doc {
		if !allowedAppTopKeys[k] {
			errs = append(errs, fmt.Sprintf("unknown property %q", k))
		}
	}

	// key
	keyStr, ok := doc["key"].(string)
	if !ok || !reAppKey.MatchString(keyStr) {
		errs = append(errs, "key must match ^[a-z][a-z0-9-]{2,30}$")
	} else if expectedAppKey != "" && keyStr != expectedAppKey {
		errs = append(errs, fmt.Sprintf("key %q must equal app_key %q", keyStr, expectedAppKey))
	}

	// display_name
	dn, ok := doc["display_name"].(map[string]any)
	if !ok {
		errs = append(errs, "display_name object is required")
	} else {
		for k := range dn {
			if k != "en" && k != "zh-Hans" {
				errs = append(errs, fmt.Sprintf("display_name has unknown property %q", k))
			}
		}
		for _, lang := range []string{"en", "zh-Hans"} {
			v, ok := dn[lang].(string)
			if !ok || len(strings.TrimSpace(v)) == 0 || len([]rune(v)) > 30 {
				errs = append(errs, fmt.Sprintf("display_name.%s must be a non-empty string (<= 30 chars)", lang))
			}
		}
	}

	// owners
	owners, ok := asStringSlice(doc["owners"])
	if !ok || len(owners) == 0 {
		errs = append(errs, "owners must be a non-empty array of member:<id>")
	} else {
		seen := make(map[string]bool, len(owners))
		for _, o := range owners {
			if !reMemberRef.MatchString(o) {
				errs = append(errs, fmt.Sprintf("invalid owner %q (must match ^member:[a-z0-9_-]+$)", o))
			}
			if seen[o] {
				errs = append(errs, fmt.Sprintf("duplicate owner %q", o))
			}
			seen[o] = true
		}
	}

	// versioning
	ver, ok := doc["versioning"].(map[string]any)
	if !ok {
		errs = append(errs, "versioning object is required")
	} else {
		for k := range ver {
			if k != "marketing" && k != "build_counter" {
				errs = append(errs, fmt.Sprintf("versioning has unknown property %q", k))
			}
		}
		mkt, ok := ver["marketing"].(string)
		if !ok || !reSemVer.MatchString(mkt) {
			errs = append(errs, "versioning.marketing must be valid SemVer MAJOR.MINOR.PATCH")
		}
		bc, ok := ver["build_counter"].(string)
		if !ok || !reAppKey.MatchString(bc) {
			errs = append(errs, "versioning.build_counter must match ^[a-z][a-z0-9-]{2,30}$")
		}
	}

	// environments
	envs, ok := asStringSlice(doc["environments"])
	if !ok || len(envs) == 0 {
		errs = append(errs, "environments must be a non-empty array of dev|staging|prod")
	} else {
		seen := make(map[string]bool, len(envs))
		for _, e := range envs {
			if e != "dev" && e != "staging" && e != "prod" {
				errs = append(errs, fmt.Sprintf("invalid environment %q", e))
			}
			if seen[e] {
				errs = append(errs, fmt.Sprintf("duplicate environment %q", e))
			}
			seen[e] = true
		}
	}

	// anyOf: apple | android | windows
	_, hasApple := doc["apple"]
	_, hasAndroid := doc["android"]
	_, hasWindows := doc["windows"]
	if !hasApple && !hasAndroid && !hasWindows {
		errs = append(errs, "at least one of apple, android, or windows must be configured")
	}

	if hasApple {
		errs = append(errs, validateAppleSection(doc["apple"])...)
	}
	if hasAndroid {
		errs = append(errs, validateAndroidSection(doc["android"])...)
	}
	if hasWindows {
		errs = append(errs, validateWindowsSection(doc["windows"])...)
	}
	if hb, exists := doc["heavy_clean_build"]; exists {
		if _, ok := hb.(bool); !ok {
			errs = append(errs, "heavy_clean_build must be a boolean")
		}
	}
	if ta, exists := doc["test_accounts"]; exists {
		if s, ok := ta.(string); !ok || !reSecretPathRef.MatchString(s) {
			errs = append(errs, "test_accounts must be a valid encrypted .sops path")
		}
	}

	sort.Strings(errs)
	return errs
}

func validateAppleSection(v any) []string {
	m, ok := v.(map[string]any)
	if !ok {
		return []string{"apple must be an object"}
	}
	allowed := map[string]bool{
		"team_id": true, "bundle_ids": true, "extensions": true, "capabilities": true,
		"asc_app_id": true, "match_types": true, "export_methods": true,
		"apns_key": true, "macos_distribution": true,
	}
	var errs []string
	for k := range m {
		if !allowed[k] {
			errs = append(errs, fmt.Sprintf("apple has unknown property %q", k))
		}
	}
	if tid, ok := m["team_id"].(string); !ok || !reAppleTeamID.MatchString(tid) {
		errs = append(errs, "apple.team_id must match ^[A-Z0-9]{10}$")
	}
	bids, ok := m["bundle_ids"].(map[string]any)
	if !ok || len(bids) == 0 {
		errs = append(errs, "apple.bundle_ids must be a non-empty object")
	} else {
		validPlatforms := map[string]bool{"ios": true, "macos": true, "tvos": true, "watchos": true, "visionos": true}
		for plat, rawID := range bids {
			if !validPlatforms[plat] {
				errs = append(errs, fmt.Sprintf("apple.bundle_ids has unknown platform %q", plat))
				continue
			}
			idStr, ok := rawID.(string)
			if !ok || len(idStr) > 155 || !reBundleID.MatchString(idStr) {
				errs = append(errs, fmt.Sprintf("apple.bundle_ids.%s %q is not a valid bundle ID", plat, idStr))
			}
		}
	}
	mts, ok := asStringSlice(m["match_types"])
	if !ok || len(mts) == 0 {
		errs = append(errs, "apple.match_types must be a non-empty array")
	} else {
		validMT := []string{"development", "adhoc", "appstore", "enterprise", "developer_id"}
		for _, mt := range mts {
			if !slices.Contains(validMT, mt) {
				errs = append(errs, fmt.Sprintf("apple.match_types has invalid value %q", mt))
			}
		}
	}
	if caps, exists := m["capabilities"]; exists {
		list, ok := asStringSlice(caps)
		if !ok {
			errs = append(errs, "apple.capabilities must be an array of strings")
		} else {
			for _, c := range list {
				if !reCapability.MatchString(c) {
					errs = append(errs, fmt.Sprintf("apple.capabilities entry %q is invalid", c))
				}
			}
		}
	}
	if asc, exists := m["asc_app_id"]; exists {
		if s, ok := asc.(string); !ok || !reASCAppID.MatchString(s) {
			errs = append(errs, "apple.asc_app_id must match ^[0-9]{6,12}$")
		}
	}
	if apns, exists := m["apns_key"]; exists {
		if s, ok := apns.(string); !ok || !reSecretPathRef.MatchString(s) {
			errs = append(errs, "apple.apns_key must be a valid encrypted .sops path")
		}
	}
	return errs
}

func validateAndroidSection(v any) []string {
	m, ok := v.(map[string]any)
	if !ok {
		return []string{"android must be an object"}
	}
	allowed := map[string]bool{
		"application_id": true, "upload_keystore": true, "upload_keystore_props": true,
		"play_app_signing": true, "play_account": true, "play_track_staging": true,
		"play_track_prod": true, "firebase": true,
	}
	var errs []string
	for k := range m {
		if !allowed[k] {
			errs = append(errs, fmt.Sprintf("android has unknown property %q", k))
		}
	}
	if appID, ok := m["application_id"].(string); !ok || !reAndroidAppID.MatchString(appID) {
		errs = append(errs, "android.application_id must be a valid lowercase dotted package ID")
	}
	if ks, ok := m["upload_keystore"].(string); !ok || !reSecretPathRef.MatchString(ks) {
		errs = append(errs, "android.upload_keystore must be a valid encrypted .sops path")
	}
	if pa, exists := m["play_account"]; exists {
		if s, ok := pa.(string); !ok || !rePlayAccount.MatchString(s) {
			errs = append(errs, "android.play_account must match ^[a-z0-9-]+$")
		}
	}
	if pas, exists := m["play_app_signing"]; exists {
		if s, ok := pas.(string); !ok || (s != "enrolled" && s != "pending") {
			errs = append(errs, "android.play_app_signing must be enrolled or pending")
		}
	}
	if pts, exists := m["play_track_staging"]; exists {
		if s, ok := pts.(string); !ok || (s != "internal" && s != "alpha" && s != "beta") {
			errs = append(errs, "android.play_track_staging must be internal, alpha, or beta")
		}
	}
	if ptp, exists := m["play_track_prod"]; exists {
		if s, ok := ptp.(string); !ok || s != "production" {
			errs = append(errs, "android.play_track_prod must be production")
		}
	}
	return errs
}

func validateWindowsSection(v any) []string {
	m, ok := v.(map[string]any)
	if !ok {
		return []string{"windows must be an object"}
	}
	allowed := map[string]bool{
		"identity_name": true, "signing_cert": true, "signing_mode": true,
		"distribution": true, "partner_center": true,
	}
	var errs []string
	for k := range m {
		if !allowed[k] {
			errs = append(errs, fmt.Sprintf("windows has unknown property %q", k))
		}
	}
	if idName, ok := m["identity_name"].(string); !ok || !reWinIdentity.MatchString(idName) {
		errs = append(errs, "windows.identity_name must match ^[A-Za-z0-9]+\\.[A-Za-z0-9]+$")
	}
	if dist, ok := m["distribution"].(string); !ok || (dist != "sideload" && dist != "store") {
		errs = append(errs, "windows.distribution must be sideload or store")
	}
	if cert, exists := m["signing_cert"]; exists {
		if s, ok := cert.(string); !ok || !reWinCert.MatchString(s) {
			errs = append(errs, "windows.signing_cert must match ^windows/signing/[a-z0-9-]+$")
		}
	}
	if sm, exists := m["signing_mode"]; exists {
		if s, ok := sm.(string); !ok || !reWinSignMode.MatchString(s) {
			errs = append(errs, "windows.signing_mode is invalid")
		}
	}
	if pc, exists := m["partner_center"]; exists {
		if s, ok := pc.(string); !ok || !reSecretPathRef.MatchString(s) {
			errs = append(errs, "windows.partner_center must be a valid encrypted .sops path")
		}
	}
	return errs
}

func validateDevicesRegistryDoc(doc any) []string {
	var list []any
	switch x := doc.(type) {
	case map[string]any:
		raw, ok := x["devices"].([]any)
		if !ok {
			return []string{"devices.yaml must contain a devices array"}
		}
		list = raw
	case []any:
		list = x
	default:
		return []string{"apple-devices.yaml must be an object with devices[] or a YAML list"}
	}
	var errs []string
	seenUDID := make(map[string]bool, len(list))
	for i, item := range list {
		dm, ok := item.(map[string]any)
		if !ok {
			errs = append(errs, fmt.Sprintf("devices[%d] must be an object", i))
			continue
		}
		udid, _ := dm["udid"].(string)
		if strings.TrimSpace(udid) == "" {
			errs = append(errs, fmt.Sprintf("devices[%d].udid is required", i))
		} else if seenUDID[udid] {
			errs = append(errs, fmt.Sprintf("devices[%d].udid %q is duplicated", i, udid))
		} else {
			seenUDID[udid] = true
		}
		if name, _ := dm["name"].(string); strings.TrimSpace(name) == "" {
			errs = append(errs, fmt.Sprintf("devices[%d].name is required", i))
		}
		if model, _ := dm["model"].(string); strings.TrimSpace(model) == "" {
			errs = append(errs, fmt.Sprintf("devices[%d].model is required", i))
		}
		if owner, _ := dm["owner"].(string); !reMemberRef.MatchString(owner) {
			errs = append(errs, fmt.Sprintf("devices[%d].owner must match ^member:[a-z0-9_-]+$", i))
		}
	}
	return errs
}

func validateEnvironmentsRegistryDoc(doc map[string]any) []string {
	envMap := doc
	if nested, ok := doc["environments"].(map[string]any); ok {
		envMap = nested
	}
	if len(envMap) == 0 {
		return []string{"environments.yaml must define at least one environment (dev, staging, prod)"}
	}
	var errs []string
	for envName, raw := range envMap {
		if envName != "dev" && envName != "staging" && envName != "prod" {
			errs = append(errs, fmt.Sprintf("unknown environment %q", envName))
			continue
		}
		em, ok := raw.(map[string]any)
		if !ok {
			errs = append(errs, fmt.Sprintf("environment %q must be an object", envName))
			continue
		}
		apiURL, _ := em["api_base_url"].(string)
		u, err := url.Parse(strings.TrimSpace(apiURL))
		if err != nil || u.Scheme != "https" || u.Host == "" {
			errs = append(errs, fmt.Sprintf("environments.%s.api_base_url must be a valid https URL", envName))
		}
		pushEnv := argString(em, "push_environment", "apns_environment")
		if pushEnv != "development" && pushEnv != "production" {
			errs = append(errs, fmt.Sprintf("environments.%s.push_environment must be development or production", envName))
		}
	}
	sort.Strings(errs)
	return errs
}

func asStringSlice(v any) ([]string, bool) {
	switch x := v.(type) {
	case []string:
		return x, true
	case []any:
		out := make([]string, 0, len(x))
		for _, elem := range x {
			s, ok := elem.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	default:
		return nil, false
	}
}

func safeBranchSegment(s string) string {
	clean := reSafeBranchSeg.ReplaceAllString(strings.TrimSpace(s), "-")
	clean = strings.Trim(clean, "-.")
	if len(clean) > 48 {
		clean = clean[:48]
	}
	return clean
}
