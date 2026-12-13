package nodes

import (
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
)

type artifactUploadResponse struct {
	Name      string `json:"name"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
}

// handleJobSideChannel handles mTLS HTTP side channels (Dev Plan §20.6, §20.7, §20.8, ADR 0012):
//   - GET  /node/v1/jobs/{jobID}/bundle
//   - GET  /node/v1/jobs/{jobID}/patch
//   - PUT  /node/v1/jobs/{jobID}/artifacts/{name}
func (m *Manager) handleJobSideChannel(w http.ResponseWriter, r *http.Request, nodeID string, relPath string) {
	parts := strings.Split(strings.TrimPrefix(relPath, "/"), "/")
	if len(parts) < 2 || strings.TrimSpace(parts[0]) == "" {
		writeJSONError(w, http.StatusNotFound, "not_found", "invalid job side-channel path")
		return
	}
	jobID := parts[0]
	action := parts[1]

	// Enforce strict job ownership: a node may only access bundles, patches, or artifact uploads
	// for a job currently assigned to it (or its interrupted late-result job).
	m.mu.Lock()
	aj := m.activeJobs[jobID]
	if aj == nil {
		aj = m.interruptedJobs[jobID]
	}
	m.mu.Unlock()
	if aj == nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "job not found")
		return
	}
	if aj.nodeID != nodeID {
		writeJSONError(w, http.StatusForbidden, "forbidden", "job is not assigned to this build node")
		return
	}

	switch action {
	case "bundle":
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required")
			return
		}
		m.serveJobBundle(w, r, aj)
	case "patch":
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required")
			return
		}
		m.serveJobPatch(w, r, aj)
	case "artifacts":
		if r.Method != http.MethodPut {
			writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "PUT required")
			return
		}
		if len(parts) != 3 {
			writeJSONError(w, http.StatusBadRequest, "invalid_artifact_name", "expected /artifacts/{name}")
			return
		}
		m.handleArtifactUpload(w, r, aj, parts[2])
	default:
		writeJSONError(w, http.StatusNotFound, "not_found", "unknown job side-channel endpoint")
	}
}

func (m *Manager) serveJobBundle(w http.ResponseWriter, r *http.Request, aj *activeNodeJob) {
	b := aj.getBundle()
	if b == nil || b.Path == "" {
		writeJSONError(w, http.StatusNotFound, "not_found", "no git bundle prepared for this job")
		return
	}
	f, err := os.Open(b.Path)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "bundle file unavailable")
		return
	}
	defer func() { _ = f.Close() }()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Guild-SHA256", b.SHA256)
	http.ServeContent(w, r, aj.jobID+".bundle", time.Time{}, f)
}

func (m *Manager) serveJobPatch(w http.ResponseWriter, r *http.Request, aj *activeNodeJob) {
	patchBlob := aj.getPatchBlob()
	if patchBlob == "" {
		writeJSONError(w, http.StatusNotFound, "not_found", "no patch blob attached to this job")
		return
	}
	if m.blobs == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "blob_store_unavailable", "blob store not configured")
		return
	}
	f, meta, err := m.blobs.OpenFile(r.Context(), patchBlob)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", "patch blob not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, ReasonInternal, "failed to open patch blob")
		return
	}
	defer func() { _ = f.Close() }()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Guild-SHA256", meta.SHA256)
	http.ServeContent(w, r, aj.jobID+".patch", time.UnixMilli(meta.CreatedAt), f)
}

func (m *Manager) handleArtifactUpload(w http.ResponseWriter, r *http.Request, aj *activeNodeJob, rawName string) {
	if m.blobs == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "blob_store_unavailable", "blob store not configured")
		return
	}
	name, err := SanitizeArtifactName(rawName)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_artifact_name", err.Error())
		return
	}

	expectedSHA := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Guild-SHA256")))
	if expectedSHA != "" && !blob.ValidSHA256(expectedSHA) {
		writeJSONError(w, http.StatusBadRequest, "invalid_sha256", "X-Guild-SHA256 must be 64 lowercase hex characters")
		return
	}

	remainingQuota := aj.remainingArtifactQuota(m.cfg.MaxJobArtifactsBytes)
	if remainingQuota <= 0 {
		writeJSONError(w, http.StatusRequestEntityTooLarge, ReasonArtifactTooLargeHTTP, "per-job artifact quota exceeded")
		return
	}
	maxBytes := m.cfg.MaxArtifactBytes
	if remainingQuota < maxBytes {
		maxBytes = remainingQuota
	}

	meta, err := m.blobs.Put(r.Context(), r.Body, blob.PutOptions{
		Class:          blob.ClassArtifact,
		ExpectedSHA256: expectedSHA,
		MaxBytes:       maxBytes,
	})
	if err != nil {
		switch {
		case errors.Is(err, blob.ErrHashMismatch):
			writeJSONError(w, http.StatusBadRequest, ReasonHashMismatchHTTP, "uploaded artifact SHA-256 does not match X-Guild-SHA256")
		case errors.Is(err, blob.ErrTooLarge):
			writeJSONError(w, http.StatusRequestEntityTooLarge, ReasonArtifactTooLargeHTTP, "artifact exceeds size limit")
		default:
			writeJSONError(w, http.StatusInternalServerError, ReasonInternal, "failed to store artifact")
		}
		return
	}

	aj.recordArtifact(buildq.Artifact{
		Name:           name,
		SHA256:         meta.SHA256,
		SizeBytes:      meta.Size,
		RetentionClass: blob.ClassArtifact,
	})

	writeJSON(w, http.StatusCreated, artifactUploadResponse{
		Name:      name,
		SHA256:    meta.SHA256,
		SizeBytes: meta.Size,
	})
}

func (m *Manager) handleBlobGet(w http.ResponseWriter, r *http.Request, digest string) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required")
		return
	}
	if m.blobs == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "blob_store_unavailable", "blob store not configured")
		return
	}
	digest = strings.ToLower(strings.TrimSpace(digest))
	if !blob.ValidSHA256(digest) {
		writeJSONError(w, http.StatusBadRequest, "invalid_sha256", "invalid blob sha256")
		return
	}
	f, meta, err := m.blobs.OpenFile(r.Context(), digest)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", "blob not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, ReasonInternal, "failed to open blob")
		return
	}
	defer func() { _ = f.Close() }()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Guild-SHA256", meta.SHA256)
	http.ServeContent(w, r, digest, time.UnixMilli(meta.CreatedAt), f)
}
