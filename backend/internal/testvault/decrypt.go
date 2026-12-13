package testvault

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
)

// WireErrorReasonForbidden is the wire error reason returned when a non-upload job
// or unauthorized caller attempts to decrypt a test-account vault (WP-517).
const WireErrorReasonForbidden = "forbidden"

// ErrForbidden is returned when test-account vault decryption is denied by policy.
var ErrForbidden = errors.New(WireErrorReasonForbidden)

// ForbiddenError wraps ErrForbidden with an explanatory policy reason (never secret data).
type ForbiddenError struct {
	Detail string
}

func (e *ForbiddenError) Error() string {
	if e.Detail == "" {
		return WireErrorReasonForbidden
	}
	return WireErrorReasonForbidden + ": " + e.Detail
}

func (e *ForbiddenError) Unwrap() error { return ErrForbidden }

// Reason returns the canonical lower_snake wire reason (`forbidden`).
func (e *ForbiddenError) Reason() string { return WireErrorReasonForbidden }

// ReviewDemoAccount holds App Review demo credentials decrypted only for upload review notes.
type ReviewDemoAccount struct {
	Username string `yaml:"username" json:"username"`
	Password string `yaml:"password" json:"-"`
	Email    string `yaml:"email,omitempty" json:"email,omitempty"`
	Phone    string `yaml:"phone,omitempty" json:"phone,omitempty"`
	Notes    string `yaml:"notes,omitempty" json:"notes,omitempty"`
}

// String redacts password material so accidental logging never exposes credentials.
func (a ReviewDemoAccount) String() string {
	return fmt.Sprintf("ReviewDemoAccount{username=%q, password=[REDACTED]}", a.Username)
}

// AccountEntry represents a sandbox tester or store test user entry.
type AccountEntry struct {
	Name       string `yaml:"name,omitempty" json:"name,omitempty"`
	Email      string `yaml:"email" json:"email"`
	Password   string `yaml:"password" json:"-"`
	Storefront string `yaml:"storefront,omitempty" json:"storefront,omitempty"`
	Role       string `yaml:"role,omitempty" json:"role,omitempty"`
}

// String redacts password material.
func (a AccountEntry) String() string {
	return fmt.Sprintf("AccountEntry{email=%q, password=[REDACTED]}", a.Email)
}

// TestAccountVault represents the decrypted contents of test-accounts/<app>.sops.yaml
// (Master Plan Part 23.17, WP-517).
type TestAccountVault struct {
	AppKey         string             `yaml:"app_key,omitempty" json:"app_key,omitempty"`
	AppReview      *ReviewDemoAccount `yaml:"app_review,omitempty" json:"app_review,omitempty"`
	SandboxTesters []AccountEntry     `yaml:"sandbox_testers,omitempty" json:"sandbox_testers,omitempty"`
	StoreTestUsers []AccountEntry     `yaml:"store_test_users,omitempty" json:"store_test_users,omitempty"`
}

// String redacts all secret credentials when formatting the vault.
func (v TestAccountVault) String() string {
	hasReview := v.AppReview != nil
	return fmt.Sprintf("TestAccountVault{app=%q, has_app_review=%t, sandbox_testers=%d, store_test_users=%d}",
		v.AppKey, hasReview, len(v.SandboxTesters), len(v.StoreTestUsers))
}

// DecryptAuditEvent records a secret-free C11 signing.decrypt audit entry for test-account access.
type DecryptAuditEvent struct {
	Event     string    `json:"event"`
	JobID     string    `json:"job_id"`
	JobKind   string    `json:"job_kind"`
	AppKey    string    `json:"app_key"`
	Path      string    `json:"path"`
	Purpose   string    `json:"purpose"`
	Allowed   bool      `json:"allowed"`
	Reason    string    `json:"reason,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// AuditRecorder optionally receives every allow/deny testvault decrypt decision.
type AuditRecorder func(ctx context.Context, ev DecryptAuditEvent)

// DecryptRequest carries the job context and encrypted test-accounts/<app>.sops.yaml bytes.
type DecryptRequest struct {
	JobID             string
	JobKind           string // MUST be "upload"
	SubmitReviewNotes bool   // MUST be true (WP-517: only upload jobs submitting review notes)
	ActorKind         string // e.g. "signer" (never "agent" or "executor")
	AppKey            string
	RelPath           string // MUST equal "test-accounts/" + AppKey + ".sops.yaml"
	Ciphertext        []byte
	Identity          secrets.Secret
}

// DecryptGate enforces the WP-517 upload-only decryption boundary and decrypts in memory
// using internal/signer's pure-Go SOPS/age codec.
type DecryptGate struct {
	codec signer.Decryptor
	audit AuditRecorder
	now   func() time.Time
}

// NewDecryptGate constructs a DecryptGate using signer.NewSOPSAGECodec() when codec is nil.
func NewDecryptGate(codec signer.Decryptor, audit AuditRecorder) *DecryptGate {
	if codec == nil {
		codec = signer.NewSOPSAGECodec()
	}
	return &DecryptGate{
		codec: codec,
		audit: audit,
		now:   time.Now,
	}
}

// Authorize checks whether req is permitted to decrypt a test-account vault without
// touching cryptographic material. Any non-upload job, agent caller, upload without
// review notes, or path outside test-accounts/<app>.sops.yaml is rejected with ErrForbidden.
func (g *DecryptGate) Authorize(req DecryptRequest) error {
	actor := strings.ToLower(strings.TrimSpace(req.ActorKind))
	if actor == "agent" || actor == "executor" || strings.HasPrefix(actor, "agent:") {
		return &ForbiddenError{Detail: "agents are never permitted to decrypt test-account vaults"}
	}

	kind := strings.ToLower(strings.TrimSpace(req.JobKind))
	if kind != "upload" {
		return &ForbiddenError{Detail: fmt.Sprintf("job kind %q cannot decrypt test-accounts (upload jobs only)", req.JobKind)}
	}
	if !req.SubmitReviewNotes {
		return &ForbiddenError{Detail: "upload job does not submit review notes; test-account vault decryption denied"}
	}

	expectedPath, err := CanonicalVaultPath(req.AppKey)
	if err != nil {
		return &ForbiddenError{Detail: err.Error()}
	}
	if strings.TrimSpace(req.RelPath) != expectedPath {
		return &ForbiddenError{Detail: fmt.Sprintf("vault path %q does not match app %q (%q)", req.RelPath, req.AppKey, expectedPath)}
	}
	return nil
}

// Decrypt enforces Authorize and, when permitted, decrypts test-accounts/<app>.sops.yaml
// strictly in memory and parses the structured TestAccountVault.
func (g *DecryptGate) Decrypt(ctx context.Context, req DecryptRequest) (*TestAccountVault, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	emitAudit := func(allowed bool, reason string) {
		if g.audit == nil {
			return
		}
		g.audit(ctx, DecryptAuditEvent{
			Event:     "signing.decrypt",
			JobID:     req.JobID,
			JobKind:   req.JobKind,
			AppKey:    req.AppKey,
			Path:      req.RelPath,
			Purpose:   "test_accounts_review_notes",
			Allowed:   allowed,
			Reason:    reason,
			Timestamp: g.now().UTC(),
		})
	}

	if err := g.Authorize(req); err != nil {
		emitAudit(false, WireErrorReasonForbidden)
		return nil, err
	}
	if len(req.Ciphertext) == 0 {
		emitAudit(false, "empty_ciphertext")
		return nil, fmt.Errorf("testvault: ciphertext is empty for %q", req.RelPath)
	}

	decrypted, err := g.codec.Decrypt(ctx, req.RelPath, req.Ciphertext, req.Identity)
	if err != nil {
		emitAudit(false, "decrypt_failed")
		return nil, fmt.Errorf("testvault: decrypt %q: %w", req.RelPath, err)
	}
	defer decrypted.Zero()

	var vault TestAccountVault
	if err := yaml.Unmarshal(decrypted.Plaintext, &vault); err != nil {
		emitAudit(false, "parse_failed")
		return nil, fmt.Errorf("testvault: parse decrypted yaml for %q: %w", req.RelPath, err)
	}
	if vault.AppKey == "" {
		vault.AppKey = req.AppKey
	}

	emitAudit(true, "ok")
	return &vault, nil
}
