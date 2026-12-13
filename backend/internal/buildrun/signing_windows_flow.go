package buildrun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
)

// finalizeWindowsSigning delegates Windows artifact signing to signer.WindowsSigner (`none`,
// `self_signed_test`, or `local_pfx`), delivering PFX + password strictly from the job's ephemeral
// RAM disk / private channel and populating SignedWith + SigningSummary on report (WP-120 + WP-193).
func finalizeWindowsSigning(
	ctx context.Context,
	sess *activeSigningSession,
	ws *preparedWorkspace,
	report *buildq.FinishReport,
	logOut, logErr *signer.ScrubWriter,
) error {
	prov := signer.NormalizeWindowsProvider(sess.plan.WindowsProvider)
	if prov == "" {
		prov = signer.WindowsProviderNone
	}

	var artifactPath string
	if sess.plan.ArtifactPath != "" {
		artifactPath = resolveArtifactPath(ws, sess.plan.ArtifactPath)
	}

	var loader signer.WindowsPFXLoader
	if prov == signer.WindowsProviderSelfSignedTest || prov == signer.WindowsProviderLocalPFX {
		if sess.prepareRes == nil || strings.TrimSpace(sess.prepareRes.MountPoint) == "" {
			return fmt.Errorf("buildrun: Windows provider %q requires an active RAM disk with decrypted PFX material", prov)
		}
		loader = ramDiskWindowsPFXLoader(sess)
	}

	winSigner, err := signer.NewWindowsSigner(signer.WindowsSignerConfig{
		Provider:         prov,
		PublisherSubject: sess.plan.PublisherSubject,
		TimestampURL:     sess.plan.TimestampURL,
		Description:      sess.plan.AppKey,
	}, signer.WindowsSignerDeps{
		MaterialLoader: loader,
		SignTool:       sess.cfg.WindowsSignTool,
		Scrubber:       sess.scrubber,
		ScrubJobID:     sess.plan.JobID,
		Now:            sess.cfg.Now,
	})
	if err != nil {
		return err
	}

	signRes, err := winSigner.Sign(ctx, artifactPath)
	if err != nil {
		writeScrubbed(logErr, []byte(err.Error()+"\n"))
		return err
	}
	if signRes.Detail != "" {
		writeScrubbed(logOut, []byte("guild-buildd: windows signing: "+signRes.Detail+"\n"))
	}

	sess.summary.WindowsSignResult = &signRes

	info := &buildq.SigningInfo{
		AppKey:        sess.plan.AppKey,
		Platform:      "windows",
		Channel:       sess.plan.Channel,
		Method:        prov,
		DevinfoCommit: sess.plan.DevinfoCommit,
		Label:         signRes.Label,
	}
	report.SignedWith = info
	report.SigningSummary = formatWindowsSigningSummary(info, signRes)
	return nil
}

func formatWindowsSigningSummary(info *buildq.SigningInfo, res signer.WindowsSignResult) string {
	shortSHA := info.DevinfoCommit
	if len(shortSHA) > 7 {
		shortSHA = shortSHA[:7]
	}
	switch res.Provider {
	case signer.WindowsProviderNone:
		if info.AppKey != "" {
			return fmt.Sprintf("%s · %s · provider none", signer.WindowsLabelDisplayUnsignedEN, info.AppKey)
		}
		return fmt.Sprintf("%s · Windows · provider none", signer.WindowsLabelDisplayUnsignedEN)
	case signer.WindowsProviderSelfSignedTest:
		parts := []string{signer.WindowsLabelDisplayTestSignedEN}
		if info.AppKey != "" {
			parts = append(parts, info.AppKey)
		}
		if shortSHA != "" {
			parts = append(parts, "devinfo "+shortSHA)
		}
		return strings.Join(parts, " · ")
	default:
		if s := info.FormatSummary(); s != "" {
			return s
		}
		return fmt.Sprintf("%s · Windows · %s", res.LabelDisplayEN, res.Provider)
	}
}

// ramDiskWindowsPFXLoader reads the decrypted PFX + password strictly from the job's ephemeral
// RAM disk created by `signer.Engine.Prepare`. Plaintext bytes are wiped by WindowsPFXMaterial.Zero().
func ramDiskWindowsPFXLoader(sess *activeSigningSession) signer.WindowsPFXLoader {
	return signer.WindowsPFXLoaderFunc(func(_ context.Context, _ string) (*signer.WindowsPFXMaterial, error) {
		mountAbs, err := filepath.Abs(sess.prepareRes.MountPoint)
		if err != nil {
			return nil, fmt.Errorf("resolve RAM disk mountpoint: %w", err)
		}

		var pfxRel, propsRel string
		for _, f := range sess.prepareRes.Files {
			low := strings.ToLower(f)
			if !strings.HasPrefix(low, "windows/") {
				continue
			}
			if propsRel == "" && (strings.HasSuffix(low, ".sops.yaml") || strings.HasSuffix(low, ".sops.yml")) {
				propsRel = f
				continue
			}
			if pfxRel == "" && strings.HasSuffix(low, ".sops") {
				pfxRel = f
			}
		}
		if pfxRel == "" {
			return nil, errors.New("buildrun: decrypted Windows PFX not found on RAM disk")
		}
		if propsRel == "" {
			return nil, errors.New("buildrun: decrypted Windows PFX password file not found on RAM disk")
		}

		pfxPath := filepath.Join(mountAbs, filepath.FromSlash(pfxRel))
		pfxBytes, err := os.ReadFile(pfxPath)
		if err != nil {
			return nil, fmt.Errorf("buildrun: read decrypted Windows PFX from RAM disk: %w", err)
		}

		propsPath := filepath.Join(mountAbs, filepath.FromSlash(propsRel))
		propsRaw, err := os.ReadFile(propsPath)
		if err != nil {
			secrets.ZeroBytes(pfxBytes)
			return nil, fmt.Errorf("buildrun: read decrypted Windows PFX props from RAM disk: %w", err)
		}
		defer secrets.ZeroBytes(propsRaw)

		pw, err := extractWindowsPFXPassword(propsRaw)
		if err != nil {
			secrets.ZeroBytes(pfxBytes)
			return nil, err
		}

		return &signer.WindowsPFXMaterial{
			PFXPath:      pfxPath,
			PFXBytes:     pfxBytes,
			Password:     pw,
			CertPath:     pfxRel,
			TimestampURL: sess.plan.TimestampURL,
			Roots:        sess.cfg.WindowsRoots,
		}, nil
	})
}

func extractWindowsPFXPassword(raw []byte) (secrets.Secret, error) {
	var m map[string]any
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return secrets.Secret{}, errors.New("buildrun: parse decrypted Windows PFX props YAML failed")
	}
	for _, k := range []string{"pfx_password", "password", "PFX_PASSWORD", "pfxPassword"} {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && s != "" {
				return secrets.NewSecret(s), nil
			}
		}
	}
	return secrets.Secret{}, errors.New("buildrun: decrypted Windows PFX props missing pfx_password")
}
