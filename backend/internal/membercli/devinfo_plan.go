package membercli

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
)

// planRecipientRemoval inspects snap for a recipient belonging to memberID / memberName / explicitName,
// computes the updated keys/recipients.yaml and .sops.yaml, enumerates every encrypted file requiring
// `sops updatekeys`, and lists every credential in registry/credentials.yaml the member could decrypt.
func planRecipientRemoval(
	snap DevinfoSnapshot,
	memberID, memberName, explicitName string,
) (*DevinfoRecipientChange, bool, error) {
	idx := findRecipientIndex(snap.Recipients.Recipients, memberID, memberName, explicitName)
	if idx < 0 {
		return nil, false, nil
	}
	removed := snap.Recipients.Recipients[idx]
	removedKey := strings.TrimSpace(removed.Age)

	remaining := make([]devinfo.RecipientEntry, 0, len(snap.Recipients.Recipients)-1)
	remaining = append(remaining, snap.Recipients.Recipients[:idx]...)
	remaining = append(remaining, snap.Recipients.Recipients[idx+1:]...)

	updatedRecs := devinfo.RecipientsRegistry{Recipients: remaining}
	recsYAML, err := yaml.Marshal(&updatedRecs)
	if err != nil {
		return nil, false, fmt.Errorf("membercli: marshal recipients.yaml: %w", err)
	}

	// Update .sops.yaml creation rules by stripping removedKey, and track which path regexes matched.
	updatedSOPS := devinfo.SOPSConfig{
		CreationRules: make([]devinfo.SOPSCreationRule, 0, len(snap.SOPS.CreationRules)),
	}
	var impactedRegexes []*regexp.Regexp
	for _, rule := range snap.SOPS.CreationRules {
		keys := splitAgeKeys(rule.Age)
		hadKey := false
		kept := make([]string, 0, len(keys))
		for _, k := range keys {
			if k == removedKey {
				hadKey = true
				continue
			}
			kept = append(kept, k)
		}
		if hadKey && strings.TrimSpace(rule.PathRegex) != "" {
			if re, rerr := regexp.Compile(rule.PathRegex); rerr == nil {
				impactedRegexes = append(impactedRegexes, re)
			}
		}
		rule.Age = strings.Join(kept, ",")
		updatedSOPS.CreationRules = append(updatedSOPS.CreationRules, rule)
	}
	sopsYAML, err := yaml.Marshal(&updatedSOPS)
	if err != nil {
		return nil, false, fmt.Errorf("membercli: marshal .sops.yaml: %w", err)
	}

	// Determine every credential in registry/credentials.yaml that the removed recipient could read.
	affectedSet := make(map[string]bool)
	var rotations []RotationItem
	for _, cred := range snap.Credentials.Secrets {
		if pathMatchesAny(cred.Path, impactedRegexes) || (len(impactedRegexes) == 0 && strings.Contains(cred.Path, ".sops")) {
			affectedSet[cred.Path] = true
			if strings.TrimSpace(cred.Companion) != "" && strings.Contains(cred.Companion, ".sops") {
				affectedSet[cred.Companion] = true
			}
			priority := "high"
			if strings.Contains(cred.Kind, "api_key") || strings.Contains(cred.Kind, "keystore") || strings.Contains(cred.Kind, "signing") || strings.Contains(cred.Kind, "service_account") {
				priority = "immediate"
			}
			rotations = append(rotations, RotationItem{
				CredentialID: cred.ID,
				Kind:         cred.Kind,
				Path:         cred.Path,
				Owner:        cred.Owner,
				Priority:     priority,
				Reason:       fmt.Sprintf("recipient %s (%s) had decryption access", removed.Name, memberID),
			})
		}
	}

	affectedFiles := make([]string, 0, len(affectedSet))
	for f := range affectedSet {
		affectedFiles = append(affectedFiles, f)
	}
	sort.Strings(affectedFiles)
	sort.Slice(rotations, func(i, j int) bool { return rotations[i].CredentialID < rotations[j].CredentialID })

	commands := make([]string, 0, len(affectedFiles)+1)
	for _, f := range affectedFiles {
		commands = append(commands, fmt.Sprintf("sops updatekeys -y %s", f))
	}
	if len(commands) == 0 {
		commands = append(commands, "devinfo recipients update-keys")
	}

	return &DevinfoRecipientChange{
		Action:        "remove",
		RecipientName: removed.Name,
		AgeKeyMasked:  maskPublicKey(removedKey),
		UpdateKeys: SOPSUpdateKeysPlan{
			AffectedFiles:     affectedFiles,
			Commands:          commands,
			UpdatedRecipients: string(recsYAML),
			UpdatedSOPSConfig: string(sopsYAML),
		},
		RotationList: rotations,
	}, true, nil
}

// planRecipientAddition appends a new release manager recipient to keys/recipients.yaml and .sops.yaml.
func planRecipientAddition(
	snap DevinfoSnapshot,
	memberID, recipientName, agePubKey, addedDate string,
) (*DevinfoRecipientChange, error) {
	name := strings.TrimSpace(recipientName)
	key := strings.TrimSpace(agePubKey)
	if name == "" || key == "" {
		return nil, fmt.Errorf("membercli: recipient name and age public key are required")
	}
	updatedRecs := devinfo.RecipientsRegistry{
		Recipients: append([]devinfo.RecipientEntry(nil), snap.Recipients.Recipients...),
	}
	exists := false
	for _, r := range updatedRecs.Recipients {
		if r.Name == name || r.Age == key {
			exists = true
			break
		}
	}
	if !exists {
		updatedRecs.Recipients = append(updatedRecs.Recipients, devinfo.RecipientEntry{
			Name:   name,
			Age:    key,
			Role:   "release_manager",
			Member: memberID,
			Added:  addedDate,
		})
	}
	recsYAML, err := yaml.Marshal(&updatedRecs)
	if err != nil {
		return nil, fmt.Errorf("membercli: marshal recipients.yaml: %w", err)
	}

	updatedSOPS := devinfo.SOPSConfig{
		CreationRules: make([]devinfo.SOPSCreationRule, 0, len(snap.SOPS.CreationRules)),
	}
	for _, rule := range snap.SOPS.CreationRules {
		keys := splitAgeKeys(rule.Age)
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
		rule.Age = strings.Join(keys, ",")
		updatedSOPS.CreationRules = append(updatedSOPS.CreationRules, rule)
	}
	sopsYAML, err := yaml.Marshal(&updatedSOPS)
	if err != nil {
		return nil, fmt.Errorf("membercli: marshal .sops.yaml: %w", err)
	}

	affectedFiles := make([]string, 0, len(snap.Credentials.Secrets))
	for _, c := range snap.Credentials.Secrets {
		if strings.TrimSpace(c.Path) != "" {
			affectedFiles = append(affectedFiles, c.Path)
		}
	}
	sort.Strings(affectedFiles)
	commands := make([]string, 0, len(affectedFiles)+1)
	for _, f := range affectedFiles {
		commands = append(commands, fmt.Sprintf("sops updatekeys -y %s", f))
	}
	if len(commands) == 0 {
		commands = append(commands, "devinfo recipients update-keys")
	}

	return &DevinfoRecipientChange{
		Action:        "add",
		RecipientName: name,
		AgeKeyMasked:  maskPublicKey(key),
		UpdateKeys: SOPSUpdateKeysPlan{
			AffectedFiles:     affectedFiles,
			Commands:          commands,
			UpdatedRecipients: string(recsYAML),
			UpdatedSOPSConfig: string(sopsYAML),
		},
	}, nil
}

func findRecipientIndex(recs []devinfo.RecipientEntry, memberID, memberName, explicitName string) int {
	for i, r := range recs {
		if explicitName != "" && strings.EqualFold(strings.TrimSpace(r.Name), strings.TrimSpace(explicitName)) {
			return i
		}
		if memberID != "" && strings.EqualFold(strings.TrimSpace(r.Member), strings.TrimSpace(memberID)) {
			return i
		}
		if memberName != "" && strings.EqualFold(strings.TrimSpace(r.Holder), strings.TrimSpace(memberName)) {
			return i
		}
	}
	return -1
}

func splitAgeKeys(csv string) []string {
	parts := strings.Split(csv, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func pathMatchesAny(path string, regexes []*regexp.Regexp) bool {
	for _, re := range regexes {
		if re.MatchString(path) {
			return true
		}
	}
	return false
}

func maskPublicKey(key string) string {
	if len(key) <= 16 {
		return key
	}
	return key[:12] + "..." + key[len(key)-6:]
}
