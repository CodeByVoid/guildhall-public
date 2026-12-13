package nodes

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// RegisterRequest is the JSON body sent by a build node to POST /node/v1/register (Dev Plan §20.4).
type RegisterRequest struct {
	Token        string   `json:"token"`
	Name         string   `json:"name,omitempty"`
	OS           string   `json:"os,omitempty"`
	Arch         string   `json:"arch,omitempty"`
	Version      string   `json:"version,omitempty"`
	CSRPEM       string   `json:"csr_pem"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// RegisterResponse is the 201 Created JSON body returned on successful enrollment (Dev Plan §20.4).
type RegisterResponse struct {
	NodeID        string `json:"node_id"`
	ClientCertPEM string `json:"client_cert_pem"`
	CACertPEM     string `json:"ca_pem"`
	CertSHA256    string `json:"cert_sha256"`
	CertNotAfter  int64  `json:"cert_not_after"`
	HeartbeatS    int32  `json:"heartbeat_s"`
}

// RenewRequest is the JSON body sent by an mTLS-authenticated node to POST /node/v1/renew.
type RenewRequest struct {
	CSRPEM string `json:"csr_pem"`
}

// RenewResponse is the 200 OK JSON body returned by POST /node/v1/renew.
type RenewResponse struct {
	NodeID        string `json:"node_id"`
	ClientCertPEM string `json:"client_cert_pem"`
	CACertPEM     string `json:"ca_pem"`
	CertSHA256    string `json:"cert_sha256"`
	CertNotAfter  int64  `json:"cert_not_after"`
}

type httpErrorBody struct {
	Code    string `json:"code"`
	Reason  string `json:"reason"`
	Message string `json:"message,omitempty"`
}

func writeJSONError(w http.ResponseWriter, status int, reason, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(httpErrorBody{
		Code:    http.StatusText(status),
		Reason:  reason,
		Message: msg,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (m *Manager) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	ctx := r.Context()

	if m.peerChecker != nil {
		if err := m.peerChecker.CheckPeer(ctx, r.RemoteAddr); err != nil {
			writeJSONError(w, http.StatusForbidden, ReasonWhoisTagMissingHTTP, err.Error())
			return
		}
	}

	remoteIP := remoteIPFromAddr(r.RemoteAddr)
	if m.isEnrollBlocked(remoteIP) {
		writeJSONError(w, http.StatusTooManyRequests, ReasonRateLimit, "too many failed enrollment attempts; address blocked")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, DefaultMaxEnrollBodyBytes+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "failed to read request body")
		return
	}
	if int64(len(body)) > DefaultMaxEnrollBodyBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "body_too_large", "enrollment body too large")
		return
	}

	var req RegisterRequest
	if err := json.Unmarshal(body, &req); err != nil {
		m.recordEnrollFailure(remoteIP)
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON payload")
		return
	}

	if m.cfg.MinNodeVersion != "" && strings.TrimSpace(req.Version) != "" {
		if compareVersionStrings(strings.TrimSpace(req.Version), m.cfg.MinNodeVersion) < 0 {
			m.recordEnrollFailure(remoteIP)
			writeJSONError(w, http.StatusUpgradeRequired, ReasonNodeTooOldHTTP, "node version below hub minimum")
			return
		}
	}

	token := strings.TrimSpace(req.Token)
	if token == "" {
		m.recordEnrollFailure(remoteIP)
		writeJSONError(w, http.StatusUnauthorized, ReasonTokenInvalidHTTP, "enrollment token is required")
		return
	}
	// Validate CSR before touching SQLite or consuming the one-time token.
	if _, err := parseAndValidateCSR([]byte(req.CSRPEM)); err != nil {
		m.recordEnrollFailure(remoteIP)
		writeJSONError(w, http.StatusBadRequest, ReasonCSRInvalidHTTP, err.Error())
		return
	}

	gotHash := hashTokenHex(token)
	nowMs := m.now().UTC().UnixMilli()
	caps := SanitizeCapabilities(req.Capabilities)
	capsJSONBytes, _ := json.Marshal(caps)
	capsJSON := string(capsJSONBytes)

	var (
		resp       RegisterResponse
		httpStatus = http.StatusCreated
		errReason  string
		errMessage string
		auditEv    *AuditEvent
	)

	txErr := m.store.Tx(ctx, func(tw *store.Writer) error {
		// Scan all rows currently holding an unconsumed token_hash and compare in constant time.
		rows, err := tw.QueryContext(ctx, `
			SELECT id, state, os, token_hash, token_expires_at, version_row
			FROM build_nodes
			WHERE token_hash IS NOT NULL`)
		if err != nil {
			return fmt.Errorf("nodes: query pending tokens: %w", err)
		}
		type candidate struct {
			id         string
			state      string
			os         string
			tokenHash  string
			expiresAt  sql.NullInt64
			versionRow int64
		}
		var cands []candidate
		for rows.Next() {
			var c candidate
			if err := rows.Scan(&c.id, &c.state, &c.os, &c.tokenHash, &c.expiresAt, &c.versionRow); err != nil {
				_ = rows.Close()
				return fmt.Errorf("nodes: scan token candidate: %w", err)
			}
			cands = append(cands, c)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		var matched *candidate
		for i := range cands {
			if constantTimeEqualString(strings.ToLower(strings.TrimSpace(cands[i].tokenHash)), gotHash) {
				matched = &cands[i]
			}
		}

		if matched == nil {
			m.mu.Lock()
			_, wasUsed := m.consumedTokens[gotHash]
			m.mu.Unlock()
			if wasUsed {
				httpStatus = http.StatusConflict
				errReason = ReasonTokenUsedHTTP
				errMessage = "enrollment token has already been used"
				return nil
			}
			httpStatus = http.StatusUnauthorized
			errReason = ReasonTokenInvalidHTTP
			errMessage = "enrollment token is invalid"
			return nil
		}

		if matched.state == StateRevoked {
			httpStatus = http.StatusForbidden
			errReason = ReasonNodeRevokedHTTP
			errMessage = "build node has been revoked"
			return nil
		}
		if matched.state != StatePending {
			httpStatus = http.StatusConflict
			errReason = ReasonTokenUsedHTTP
			errMessage = "enrollment token has already been used"
			return nil
		}
		if matched.expiresAt.Valid && nowMs > matched.expiresAt.Int64 {
			httpStatus = http.StatusUnauthorized
			errReason = ReasonTokenExpiredHTTP
			errMessage = "enrollment token has expired"
			return nil
		}
		if reqOS := strings.ToLower(strings.TrimSpace(req.OS)); reqOS != "" && reqOS != matched.os {
			httpStatus = http.StatusBadRequest
			errReason = "os_mismatch"
			errMessage = fmt.Sprintf("node OS %q does not match registered OS %q", reqOS, matched.os)
			return nil
		}

		certPEM, certSHA256, certNotAfter, err := m.ca.IssueClientCert(matched.id, []byte(req.CSRPEM))
		if err != nil {
			httpStatus = http.StatusBadRequest
			errReason = ReasonCSRInvalidHTTP
			errMessage = err.Error()
			return nil
		}

		// Atomically consume token_hash (set to NULL) and transition pending -> registered.
		res, err := tw.ExecContext(ctx, `
			UPDATE build_nodes
			SET state = ?,
			    token_hash = NULL,
			    cert_sha256 = ?,
			    cert_not_after = ?,
			    arch = COALESCE(NULLIF(?, ''), arch),
			    version = COALESCE(NULLIF(?, ''), version),
			    capabilities_json = ?,
			    version_row = version_row + 1
			WHERE id = ? AND state = ? AND token_hash IS NOT NULL`,
			StateRegistered, certSHA256, certNotAfter,
			strings.TrimSpace(req.Arch), strings.TrimSpace(req.Version),
			capsJSON, matched.id, StatePending,
		)
		if err != nil {
			return fmt.Errorf("nodes: update registered node %s: %w", matched.id, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			httpStatus = http.StatusConflict
			errReason = ReasonTokenUsedHTTP
			errMessage = "enrollment token has already been consumed"
			return nil
		}

		// Read back full node record for stream event.
		row := tw.QueryRowContext(ctx, selectBuildNodeSQL+` WHERE n.id = ?`, matched.id)
		rec, err := scanBuildNodeRow(row)
		if err != nil {
			return fmt.Errorf("nodes: reload registered node %s: %w", matched.id, err)
		}

		if err := appendNodeStateEventTx(ctx, tw, rec.ToProto(), ""); err != nil {
			return err
		}

		ev := AuditEvent{
			Actor:  matched.id,
			Action: "node.registered",
			Target: matched.id,
			Details: map[string]any{
				"node_id":        matched.id,
				"cert_sha256":    certSHA256,
				"cert_not_after": certNotAfter,
				"arch":           rec.Arch,
				"version":        rec.Version,
			},
		}
		auditEv = &ev
		if m.txAudit != nil {
			if err := m.txAudit.RecordTx(ctx, tw, ev); err != nil {
				return err
			}
		}

		resp = RegisterResponse{
			NodeID:        matched.id,
			ClientCertPEM: string(certPEM),
			CACertPEM:     string(m.ca.CACertPEM()),
			CertSHA256:    certSHA256,
			CertNotAfter:  certNotAfter,
			HeartbeatS:    int32(m.cfg.HeartbeatInterval / time.Second),
		}
		return nil
	})
	if txErr != nil {
		m.logger.Error("nodes: enrollment transaction failed", "err", txErr)
		writeJSONError(w, http.StatusInternalServerError, ReasonInternal, "internal enrollment error")
		return
	}
	if errReason != "" {
		m.recordEnrollFailure(remoteIP)
		writeJSONError(w, httpStatus, errReason, errMessage)
		return
	}

	m.markTokenConsumed(gotHash, nowMs)
	m.clearEnrollFailures(remoteIP)
	if m.txAudit == nil && auditEv != nil {
		if aerr := m.audit.Record(ctx, *auditEv); aerr != nil {
			m.logger.Warn("nodes: audit node.registered failed", "node_id", resp.NodeID, "err", aerr)
		}
	}

	writeJSON(w, http.StatusCreated, resp)
}

func (m *Manager) handleRenew(w http.ResponseWriter, r *http.Request, nodeID string) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, DefaultMaxEnrollBodyBytes+1))
	if err != nil || int64(len(body)) > DefaultMaxEnrollBodyBytes {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid renew payload")
		return
	}
	var req RenewRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}

	certPEM, certSHA256, certNotAfter, err := m.ca.IssueClientCert(nodeID, []byte(req.CSRPEM))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, ReasonCSRInvalidHTTP, err.Error())
		return
	}

	ctx := r.Context()
	auditEv := AuditEvent{
		Actor:  nodeID,
		Action: "node.cert_renewed",
		Target: nodeID,
		Details: map[string]any{
			"node_id":        nodeID,
			"cert_sha256":    certSHA256,
			"cert_not_after": certNotAfter,
		},
	}

	if err := m.store.Tx(ctx, func(tw *store.Writer) error {
		res, err := tw.ExecContext(ctx, `
			UPDATE build_nodes
			SET cert_sha256 = ?, cert_not_after = ?, version_row = version_row + 1
			WHERE id = ? AND state <> ?`,
			certSHA256, certNotAfter, nodeID, StateRevoked,
		)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNodeRevoked
		}
		row := tw.QueryRowContext(ctx, selectBuildNodeSQL+` WHERE n.id = ?`, nodeID)
		rec, err := scanBuildNodeRow(row)
		if err != nil {
			return err
		}
		if err := appendNodeStateEventTx(ctx, tw, rec.ToProto(), ""); err != nil {
			return err
		}
		if m.txAudit != nil {
			if err := m.txAudit.RecordTx(ctx, tw, auditEv); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		if errors.Is(err, ErrNodeRevoked) {
			writeJSONError(w, http.StatusForbidden, ReasonNodeRevokedHTTP, "node is revoked")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, ReasonInternal, "failed to persist renewed cert")
		return
	}
	if m.txAudit == nil {
		_ = m.audit.Record(ctx, auditEv)
	}

	writeJSON(w, http.StatusOK, RenewResponse{
		NodeID:        nodeID,
		ClientCertPEM: string(certPEM),
		CACertPEM:     string(m.ca.CACertPEM()),
		CertSHA256:    certSHA256,
		CertNotAfter:  certNotAfter,
	})
}

func (m *Manager) markTokenConsumed(tokenHash string, nowMs int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Bound in-memory set to 4096 entries to respect lean hub memory budgets.
	if len(m.consumedTokens) >= 4096 {
		cutoff := nowMs - (24 * time.Hour).Milliseconds()
		for k, ts := range m.consumedTokens {
			if ts < cutoff {
				delete(m.consumedTokens, k)
			}
		}
	}
	m.consumedTokens[tokenHash] = nowMs
}

func (m *Manager) isEnrollBlocked(ip string) bool {
	if ip == "" {
		return false
	}
	nowMs := m.now().UTC().UnixMilli()
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.enrollFailures[ip]
	if rec == nil {
		return false
	}
	if rec.blockedUntil > nowMs {
		return true
	}
	if rec.blockedUntil > 0 && rec.blockedUntil <= nowMs {
		delete(m.enrollFailures, ip)
	}
	return false
}

func (m *Manager) recordEnrollFailure(ip string) {
	if ip == "" {
		return
	}
	nowMs := m.now().UTC().UnixMilli()
	windowStart := nowMs - m.cfg.EnrollFailWindow.Milliseconds()

	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.enrollFailures[ip]
	if rec == nil {
		rec = &enrollFailRec{}
		m.enrollFailures[ip] = rec
	}
	kept := rec.timestamps[:0]
	for _, ts := range rec.timestamps {
		if ts >= windowStart {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, nowMs)
	rec.timestamps = kept
	if len(rec.timestamps) >= m.cfg.MaxEnrollFailures {
		rec.blockedUntil = nowMs + m.cfg.EnrollBlockDuration.Milliseconds()
	}
}

func (m *Manager) clearEnrollFailures(ip string) {
	if ip == "" {
		return
	}
	m.mu.Lock()
	delete(m.enrollFailures, ip)
	m.mu.Unlock()
}

func remoteIPFromAddr(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return strings.TrimSpace(remoteAddr)
	}
	return strings.TrimSpace(host)
}
