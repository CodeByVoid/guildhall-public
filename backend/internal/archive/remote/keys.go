package remote

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// generateEd25519DeployKey generates a fresh ed25519 SSH deploy key pair.
// The private key is encoded in OpenSSH PEM format and returned as a secrets.Secret
// (with intermediate key buffers zeroed); the public key is returned in OpenSSH authorized_keys format.
func generateEd25519DeployKey() (priv secrets.Secret, pubAuthorized string, err error) {
	pubKey, privKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return secrets.Secret{}, "", fmt.Errorf("archive/remote: generate ed25519 key: %w", err)
	}
	defer func() {
		for i := range privKey {
			privKey[i] = 0
		}
	}()

	sshPub, err := ssh.NewPublicKey(pubKey)
	if err != nil {
		return secrets.Secret{}, "", fmt.Errorf("archive/remote: convert ssh public key: %w", err)
	}
	pemBlock, err := ssh.MarshalPrivateKey(privKey, "guildhall-archive-deploy-key")
	if err != nil {
		return secrets.Secret{}, "", fmt.Errorf("archive/remote: marshal ssh private key: %w", err)
	}
	defer func() {
		for i := range pemBlock.Bytes {
			pemBlock.Bytes[i] = 0
		}
	}()

	var buf bytes.Buffer
	if err := pem.Encode(&buf, pemBlock); err != nil {
		return secrets.Secret{}, "", fmt.Errorf("archive/remote: encode ssh private key pem: %w", err)
	}
	rawPEM := buf.Bytes()
	sec := secrets.NewSecretBytes(rawPEM)
	for i := range rawPEM {
		rawPEM[i] = 0
	}

	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " guildhall-archive"
	return sec, pubLine, nil
}

// fingerprintForPin returns the SHA256:... fingerprint for a stored host_key_pin.
// host_key_pin may be either an OpenSSH authorized_keys line ("ssh-ed25519 AAAA...")
// or an already-formatted "SHA256:..." fingerprint.
func fingerprintForPin(pin string) string {
	p := strings.TrimSpace(pin)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "SHA256:") {
		return p
	}
	if pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(p)); err == nil {
		return ssh.FingerprintSHA256(pub)
	}
	return p
}

// hostKeyMatchesPin reports whether the server's presented public key matches the stored pin.
func hostKeyMatchesPin(presented ssh.PublicKey, pin string) bool {
	p := strings.TrimSpace(pin)
	if p == "" {
		return false
	}
	if strings.HasPrefix(p, "SHA256:") {
		return ssh.FingerprintSHA256(presented) == p
	}
	pinnedKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(p))
	if err != nil {
		return false
	}
	return bytes.Equal(pinnedKey.Marshal(), presented.Marshal())
}

// formatKnownHostsLine formats a single OpenSSH UserKnownHostsFile entry for host:port.
func formatKnownHostsLine(host, port string, pubKey ssh.PublicKey) string {
	hostToken := host
	if port != "" && port != "22" {
		hostToken = fmt.Sprintf("[%s]:%s", host, port)
	}
	return fmt.Sprintf("%s %s\n", hostToken, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pubKey))))
}

// formatKnownHostsFromPin builds a UserKnownHostsFile line when pin is an authorized key line.
func formatKnownHostsFromPin(host, port, pin string) (string, bool) {
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(pin)))
	if err != nil {
		return "", false
	}
	return formatKnownHostsLine(host, port, pub), true
}

// parsedGitURL holds normalized transport details of a Git remote URL.
type parsedGitURL struct {
	Raw     string
	Scheme  string // "https", "http", "ssh", "file"
	User    string
	Host    string
	Port    string
	Path    string
	IsSSH   bool
	IsLocal bool
}

// parseGitURL parses https://, http://, ssh://, scp-style user@host:path, or file:// URLs.
func parseGitURL(raw string) (parsedGitURL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return parsedGitURL{}, newError(ErrURLInvalid, "archive remote URL is required", nil)
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return parsedGitURL{}, newError(ErrURLInvalid, "archive remote URL must not contain whitespace", nil)
	}

	// Replace {project} temporarily with a safe token so net/url validates the host and path syntax.
	probe := strings.ReplaceAll(s, "{project}", "project-placeholder")

	switch {
	case strings.HasPrefix(probe, "https://"), strings.HasPrefix(probe, "http://"), strings.HasPrefix(probe, "ssh://"):
		u, err := url.Parse(probe)
		if err != nil || u.Hostname() == "" {
			return parsedGitURL{}, newError(ErrURLInvalid, fmt.Sprintf("invalid %s URL %q", uScheme(probe), s), err)
		}
		if strings.Trim(u.Path, "/") == "" {
			return parsedGitURL{}, newError(ErrURLInvalid, "archive remote URL must include a repository path", nil)
		}
		port := u.Port()
		if port == "" {
			switch u.Scheme {
			case "https":
				port = "443"
			case "http":
				port = "80"
			case "ssh":
				port = "22"
			}
		}
		user := ""
		if u.User != nil {
			user = u.User.Username()
		}
		if u.Scheme == "ssh" && user == "" {
			user = "git"
		}
		return parsedGitURL{
			Raw:    s,
			Scheme: u.Scheme,
			User:   user,
			Host:   u.Hostname(),
			Port:   port,
			Path:   u.Path,
			IsSSH:  u.Scheme == "ssh",
		}, nil

	case strings.HasPrefix(probe, "file://"):
		u, err := url.Parse(probe)
		if err != nil || u.Path == "" {
			return parsedGitURL{}, newError(ErrURLInvalid, fmt.Sprintf("invalid file URL %q", s), err)
		}
		return parsedGitURL{
			Raw:     s,
			Scheme:  "file",
			Path:    u.Path,
			IsLocal: true,
		}, nil

	case strings.Contains(probe, ":") && !strings.Contains(probe, "://") && !filepath.IsAbs(probe):
		// SCP-style SSH URL: git@git.example.com:org/archive.git
		hostPart, repoPath, ok := strings.Cut(probe, ":")
		if !ok || strings.TrimSpace(hostPart) == "" || strings.TrimSpace(repoPath) == "" {
			return parsedGitURL{}, newError(ErrURLInvalid, fmt.Sprintf("invalid SSH Git URL %q", s), nil)
		}
		user := "git"
		host := hostPart
		if u, h, hasAt := strings.Cut(hostPart, "@"); hasAt {
			if strings.TrimSpace(u) == "" || strings.TrimSpace(h) == "" {
				return parsedGitURL{}, newError(ErrURLInvalid, fmt.Sprintf("invalid SSH Git URL %q", s), nil)
			}
			user = u
			host = h
		}
		return parsedGitURL{
			Raw:    s,
			Scheme: "ssh",
			User:   user,
			Host:   host,
			Port:   "22",
			Path:   repoPath,
			IsSSH:  true,
		}, nil

	default:
		return parsedGitURL{}, newError(ErrURLInvalid, fmt.Sprintf("archive remote URL %q must use ssh://, https://, http://, or scp-style git@host:path", s), nil)
	}
}

func uScheme(s string) string {
	if sch, _, ok := strings.Cut(s, "://"); ok {
		return sch
	}
	return "git"
}

// ValidateArchiveConfig validates URL syntax, auth_kind/URL transport compatibility,
// layout rules ({project} required for repo_per_project), and branch_template.
func ValidateArchiveConfig(rawURL string, authKind AuthKind, layout Layout, branchTemplate string) (parsedGitURL, string, error) {
	if !authKind.Valid() {
		return parsedGitURL{}, "", newError(ErrInvalidArgument, fmt.Sprintf("invalid auth_kind %q", authKind), nil)
	}
	if !layout.Valid() {
		return parsedGitURL{}, "", newError(ErrInvalidArgument, fmt.Sprintf("invalid layout %q", layout), nil)
	}
	if layout == LayoutRepoPerProject && !strings.Contains(rawURL, "{project}") {
		return parsedGitURL{}, "", newError(ErrTemplateMissingProject, "repo_per_project URL template must contain {project}", nil)
	}

	parsed, err := parseGitURL(rawURL)
	if err != nil {
		return parsedGitURL{}, "", err
	}
	if authKind == AuthSSHDeployKey && !parsed.IsSSH && !parsed.IsLocal {
		return parsedGitURL{}, "", newError(ErrURLInvalid, "ssh_deploy_key requires an ssh:// or scp-style Git URL", nil)
	}
	if authKind == AuthHTTPSToken && parsed.Scheme != "https" && parsed.Scheme != "http" {
		return parsedGitURL{}, "", newError(ErrURLInvalid, "https_token requires an https:// (or local test http://) Git URL", nil)
	}

	bt := strings.TrimSpace(branchTemplate)
	if bt == "" {
		bt = DefaultBranchTemplate
	}
	if layout == LayoutSingleRepo {
		if !strings.Contains(bt, "{project}") {
			return parsedGitURL{}, "", newError(ErrInvalidArgument, "single_repo branch_template must contain {project}", nil)
		}
		if strings.HasPrefix(bt, "/") || strings.Contains(bt, "..") || strings.ContainsAny(bt, " \t\r\n~^:?*[\\") {
			return parsedGitURL{}, "", newError(ErrInvalidArgument, fmt.Sprintf("invalid branch_template %q", bt), nil)
		}
	}
	return parsed, bt, nil
}

// ProjectSlug normalizes a project name or ID into a Git-safe repository/branch segment.
func ProjectSlug(nameOrID string) string {
	s := strings.ToLower(strings.TrimSpace(nameOrID))
	if s == "" {
		return "project"
	}
	var b strings.Builder
	b.Grow(len(s))
	lastDash := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '.' {
			b.WriteByte(c)
			lastDash = false
		} else if c == '-' || c == ' ' || c == '/' {
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-.")
	if out == "" {
		return "project"
	}
	return out
}

// ExpandRepoURL substitutes {project} in a repo_per_project URL template.
func ExpandRepoURL(urlTemplate, projectSlug string) string {
	slug := ProjectSlug(projectSlug)
	return strings.ReplaceAll(urlTemplate, "{project}", slug)
}

// ExpandBranch substitutes {project} in a single_repo branch template (default archive/{project}).
func ExpandBranch(branchTemplate, projectSlug string) string {
	bt := strings.TrimSpace(branchTemplate)
	if bt == "" {
		bt = DefaultBranchTemplate
	}
	slug := ProjectSlug(projectSlug)
	return strings.TrimPrefix(strings.ReplaceAll(bt, "{project}", slug), "refs/heads/")
}
