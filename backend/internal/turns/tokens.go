package turns

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// TokenBytes is the entropy length of each per-turn MCP bearer token (Dev Plan §3.4 `turns`,
// Master Plan C6: 32 cryptographically random bytes).
const TokenBytes = 32

const maxRevokedTokenHistory = 4096

// IssueTokenRequest supplies the metadata bound to a newly issued per-turn MCP token.
// Raw tokens are opaque random bytes and NEVER encode sender identity (§0.2 item 5).
type IssueTokenRequest struct {
	TurnID       string
	RunID        string
	ThreadID     string
	ProjectID    string
	OrgID        string
	InitiatorID  string
	CosenderIDs  []string
	Profile      string
	Backend      string
	RepositoryID string
	Branch       string
	WorkDir      string
	ExpiresAt    int64 // optional ms UTC; 0 = valid until revoked at turn end
}

type revokedEntry struct {
	turnID string
	reason string
}

// TokenStore issues, narrows, revokes, and verifies 32-byte per-turn MCP tokens in memory.
// Only the SHA-256 digest of each raw token is retained; plaintext tokens are never stored,
// logged, or audited (Master Plan C6, Dev Plan §3.4 `turns`).
type TokenStore struct {
	perms PermissionResolver
	audit AuditSink
	clock Clock

	mu           sync.RWMutex
	byHash       map[[32]byte]*TurnTokenBinding
	hashByTurnID map[string][32]byte
	revoked      map[[32]byte]revokedEntry
	revokedOrder [][32]byte
}

// NewTokenStore constructs a per-turn MCP TokenStore.
func NewTokenStore(perms PermissionResolver, auditSink AuditSink, clk Clock) *TokenStore {
	if clk == nil {
		clk = realClock{}
	}
	return &TokenStore{
		perms:        perms,
		audit:        auditSink,
		clock:        clk,
		byHash:       make(map[[32]byte]*TurnTokenBinding),
		hashByTurnID: make(map[string][32]byte),
		revoked:      make(map[[32]byte]revokedEntry),
	}
}

// Issue generates a 32-byte cryptographically random bearer token (base64url, wrapped in
// secrets.Secret), stores only its SHA-256 hash mapped to the narrowed permission binding,
// and returns both the redacted Secret and a copy of the binding.
func (ts *TokenStore) Issue(ctx context.Context, req IssueTokenRequest) (secrets.Secret, TurnTokenBinding, error) {
	keyID := strings.TrimSpace(req.TurnID)
	if keyID == "" {
		keyID = strings.TrimSpace(req.RunID)
	}
	if keyID == "" {
		return secrets.Secret{}, TurnTokenBinding{}, errInvalidArg("turn_id or run_id is required to issue token")
	}

	actors := collectUniqueActors(req.InitiatorID, req.CosenderIDs)
	allowedPerms, err := ts.resolveIntersection(ctx, actors, scopeForProject(req.ProjectID))
	if err != nil {
		return secrets.Secret{}, TurnTokenBinding{}, err
	}

	rawBytes := make([]byte, TokenBytes)
	if _, err := rand.Read(rawBytes); err != nil {
		return secrets.Secret{}, TurnTokenBinding{}, fmt.Errorf("turns: generate mcp token: %w", err)
	}
	rawToken := base64.RawURLEncoding.EncodeToString(rawBytes)
	digest := sha256.Sum256([]byte(rawToken))

	// Zero the intermediate raw entropy slice promptly.
	for i := range rawBytes {
		rawBytes[i] = 0
	}

	cosenders := make([]string, 0, len(req.CosenderIDs))
	for _, id := range req.CosenderIDs {
		id = strings.TrimSpace(id)
		if id != "" && id != req.InitiatorID && !slices.Contains(cosenders, id) {
			cosenders = append(cosenders, id)
		}
	}

	binding := &TurnTokenBinding{
		TurnID:             req.TurnID,
		RunID:              req.RunID,
		ThreadID:           req.ThreadID,
		ProjectID:          req.ProjectID,
		OrgID:              req.OrgID,
		InitiatorID:        req.InitiatorID,
		CosenderIDs:        cosenders,
		ActorIDs:           actors,
		Profile:            req.Profile,
		Backend:            req.Backend,
		RepositoryID:       req.RepositoryID,
		Branch:             req.Branch,
		WorkDir:            req.WorkDir,
		AllowedPermissions: allowedPerms,
		IssuedAt:           ts.clock.Now().UTC().UnixMilli(),
		ExpiresAt:          req.ExpiresAt,
	}

	ts.mu.Lock()
	// If a prior token existed for the same turn/run ID, revoke it cleanly first.
	if oldDigest, exists := ts.hashByTurnID[keyID]; exists {
		delete(ts.byHash, oldDigest)
		ts.recordRevokedLocked(oldDigest, keyID, "replaced")
	}
	ts.byHash[digest] = binding
	ts.hashByTurnID[keyID] = digest
	snap := binding.Clone()
	ts.mu.Unlock()

	return secrets.NewSecret(rawToken), snap, nil
}

// NarrowCosender adds cosenderID to the running turn's token binding and immediately intersects
// AllowedPermissions with cosenderID's effective permissions (Master Plan 4.1 step 6, C6).
// Permissions can ONLY narrow, never widen.
func (ts *TokenStore) NarrowCosender(ctx context.Context, turnID, cosenderID string) (TurnTokenBinding, error) {
	turnID = strings.TrimSpace(turnID)
	cosenderID = strings.TrimSpace(cosenderID)
	if turnID == "" || cosenderID == "" {
		return TurnTokenBinding{}, errInvalidArg("turn_id and cosender_id are required")
	}

	ts.mu.RLock()
	digest, ok := ts.hashByTurnID[turnID]
	var projectID string
	var currentActors []string
	var existingPerms []string
	if ok {
		if b, found := ts.byHash[digest]; found {
			projectID = b.ProjectID
			currentActors = slices.Clone(b.ActorIDs)
			existingPerms = slices.Clone(b.AllowedPermissions)
		} else {
			ok = false
		}
	}
	ts.mu.RUnlock()
	if !ok {
		return TurnTokenBinding{}, ErrTokenRevoked
	}

	// Compute the cosender's effective permissions outside the lock.
	var narrowedPerms []string
	if ts.perms != nil {
		cosPerms, active, err := ts.perms.EffectiveAllowedPermissions(ctx, cosenderID, scopeForProject(projectID))
		if err != nil {
			return TurnTokenBinding{}, fmt.Errorf("turns: load cosender permissions: %w", err)
		}
		if !active {
			narrowedPerms = []string{}
		} else if len(currentActors) == 0 && len(existingPerms) == 0 {
			narrowedPerms = cosPerms
		} else {
			narrowedPerms = intersectSorted(existingPerms, cosPerms)
		}
	}

	ts.mu.Lock()
	defer ts.mu.Unlock()
	digest, ok = ts.hashByTurnID[turnID]
	if !ok {
		return TurnTokenBinding{}, ErrTokenRevoked
	}
	b, found := ts.byHash[digest]
	if !found {
		return TurnTokenBinding{}, ErrTokenRevoked
	}
	if cosenderID != b.InitiatorID && !slices.Contains(b.CosenderIDs, cosenderID) {
		b.CosenderIDs = append(b.CosenderIDs, cosenderID)
	}
	if !slices.Contains(b.ActorIDs, cosenderID) {
		b.ActorIDs = append(b.ActorIDs, cosenderID)
	}
	if ts.perms != nil {
		// Re-intersect against current b.AllowedPermissions in case another steer raced concurrently.
		b.AllowedPermissions = intersectSorted(b.AllowedPermissions, narrowedPerms)
	}
	return b.Clone(), nil
}

// Revoke invalidates the per-turn token immediately (called on turn end, member deactivation,
// or kill switch activation).
func (ts *TokenStore) Revoke(turnID, reason string) bool {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return false
	}
	if reason == "" {
		reason = "turn_ended"
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	digest, ok := ts.hashByTurnID[turnID]
	if !ok {
		return false
	}
	delete(ts.hashByTurnID, turnID)
	delete(ts.byHash, digest)
	ts.recordRevokedLocked(digest, turnID, reason)
	return true
}

// RevokeAllForMember revokes every active token initiated by memberID (V6-3 deactivation).
func (ts *TokenStore) RevokeAllForMember(memberID, reason string) int {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return 0
	}
	if reason == "" {
		reason = EndReasonMemberDeactivated
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	count := 0
	for turnID, digest := range ts.hashByTurnID {
		b, ok := ts.byHash[digest]
		if !ok {
			continue
		}
		if b.InitiatorID == memberID || slices.Contains(b.CosenderIDs, memberID) {
			delete(ts.hashByTurnID, turnID)
			delete(ts.byHash, digest)
			ts.recordRevokedLocked(digest, turnID, reason)
			count++
		}
	}
	return count
}

// RevokeByScope revokes active tokens matching projectID (or all tokens when projectID is "" or "all").
func (ts *TokenStore) RevokeByScope(projectID, reason string) int {
	projectID = strings.TrimSpace(projectID)
	if reason == "" {
		reason = EndReasonKillSwitch
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	count := 0
	for turnID, digest := range ts.hashByTurnID {
		b, ok := ts.byHash[digest]
		if !ok {
			continue
		}
		if projectID == "" || projectID == "all" || b.ProjectID == projectID {
			delete(ts.hashByTurnID, turnID)
			delete(ts.byHash, digest)
			ts.recordRevokedLocked(digest, turnID, reason)
			count++
		}
	}
	return count
}

// VerifyTurnToken authenticates a presented per-turn MCP bearer token (usable by WP-105 MCP
// and WP-022 guild-shim). Refused tokens return an unauthenticated error wrapping ErrTokenRevoked
// or ErrTokenInvalid and emit audit `mcp.token_refused` without ever logging the raw token.
func (ts *TokenStore) VerifyTurnToken(ctx context.Context, rawToken string) (TurnTokenBinding, error) {
	trimmed := strings.TrimSpace(rawToken)
	if trimmed == "" {
		ts.auditRefused(ctx, "", "missing_token")
		return TurnTokenBinding{}, errUnauthenticatedToken(ErrTokenInvalid, "missing turn token")
	}
	digest := sha256.Sum256([]byte(trimmed))

	ts.mu.RLock()
	b, found := ts.byHash[digest]
	var snap TurnTokenBinding
	if found {
		snap = b.Clone()
	}
	rev, wasRevoked := ts.revoked[digest]
	ts.mu.RUnlock()

	if !found {
		if wasRevoked {
			ts.auditRefused(ctx, rev.turnID, rev.reason)
			return TurnTokenBinding{}, errUnauthenticatedToken(ErrTokenRevoked, "turn token revoked ("+rev.reason+")")
		}
		ts.auditRefused(ctx, "", "unknown_token")
		return TurnTokenBinding{}, errUnauthenticatedToken(ErrTokenInvalid, "unknown turn token")
	}

	nowMs := ts.clock.Now().UTC().UnixMilli()
	if snap.ExpiresAt > 0 && nowMs > snap.ExpiresAt {
		keyID := snap.TurnID
		if keyID == "" {
			keyID = snap.RunID
		}
		ts.Revoke(keyID, "expired")
		ts.auditRefused(ctx, keyID, "expired")
		return TurnTokenBinding{}, errUnauthenticatedToken(ErrTokenRevoked, "turn token expired")
	}

	// Master Plan C6 [V6]: live re-evaluation reflects role revocations or deactivation immediately.
	if ts.perms != nil && len(snap.ActorIDs) > 0 {
		livePerms, err := ts.resolveIntersection(ctx, snap.ActorIDs, scopeForProject(snap.ProjectID))
		if err != nil {
			keyID := snap.TurnID
			if keyID == "" {
				keyID = snap.RunID
			}
			ts.Revoke(keyID, EndReasonMemberDeactivated)
			ts.auditRefused(ctx, keyID, EndReasonMemberDeactivated)
			return TurnTokenBinding{}, errUnauthenticatedToken(ErrTokenRevoked, "turn actor no longer active")
		}
		// Never widen beyond previously narrowed permissions.
		snap.AllowedPermissions = intersectSorted(snap.AllowedPermissions, livePerms)
	}

	return snap, nil
}

// ActiveCount returns the number of currently active (unrevoked) per-turn tokens.
func (ts *TokenStore) ActiveCount() int {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return len(ts.byHash)
}

func (ts *TokenStore) resolveIntersection(ctx context.Context, actorIDs []string, scope string) ([]string, error) {
	if ts.perms == nil || len(actorIDs) == 0 {
		return nil, nil
	}
	var result []string
	for i, id := range actorIDs {
		// System/reporter runs without a member ID carry no member role intersection.
		if id == "" || id == "system" {
			continue
		}
		perms, active, err := ts.perms.EffectiveAllowedPermissions(ctx, id, scope)
		if err != nil {
			return nil, fmt.Errorf("turns: resolve permissions for %s: %w", id, err)
		}
		if !active {
			return nil, fmt.Errorf("turns: actor %s is not active: %w", id, ErrTokenRevoked)
		}
		if i == 0 || result == nil {
			result = slices.Clone(perms)
		} else {
			result = intersectSorted(result, perms)
		}
	}
	if result == nil {
		return []string{}, nil
	}
	slices.Sort(result)
	return slices.Compact(result), nil
}

func (ts *TokenStore) recordRevokedLocked(digest [32]byte, turnID, reason string) {
	if _, exists := ts.revoked[digest]; !exists {
		if len(ts.revokedOrder) >= maxRevokedTokenHistory {
			oldest := ts.revokedOrder[0]
			ts.revokedOrder = ts.revokedOrder[1:]
			delete(ts.revoked, oldest)
		}
		ts.revokedOrder = append(ts.revokedOrder, digest)
	}
	ts.revoked[digest] = revokedEntry{turnID: turnID, reason: reason}
}

func (ts *TokenStore) auditRefused(ctx context.Context, turnID, reason string) {
	if ts.audit == nil {
		return
	}
	_ = ts.audit.Record(ctx, "system", "mcp.token_refused", turnID, map[string]any{
		"turn_id": turnID,
		"reason":  reason,
	})
}

func collectUniqueActors(initiator string, cosenders []string) []string {
	out := make([]string, 0, 1+len(cosenders))
	if id := strings.TrimSpace(initiator); id != "" {
		out = append(out, id)
	}
	for _, c := range cosenders {
		c = strings.TrimSpace(c)
		if c != "" && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

func scopeForProject(projectID string) string {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return policy.ScopeAll
	}
	return "project:" + projectID
}

// intersectSorted computes the sorted set intersection of two slices (deterministic, deduplicated).
func intersectSorted(a, b []string) []string {
	if len(a) == 0 || len(b) == 0 {
		return []string{}
	}
	setB := make(map[string]struct{}, len(b))
	for _, s := range b {
		setB[s] = struct{}{}
	}
	out := make([]string, 0, min(len(a), len(b)))
	for _, s := range a {
		if _, ok := setB[s]; ok {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
