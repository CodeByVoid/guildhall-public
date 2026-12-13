package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
)

const (
	bundleDownloadAttempts = 3
	transferHTTPTimeout    = 5 * time.Minute
)

// CollectedArtifact describes one local file matched by JobSpec.ArtifactGlobs ready for upload.
type CollectedArtifact struct {
	UploadName string
	AbsPath    string
	SizeBytes  int64
}

// DownloadBundleResumable fetches `GET /node/v1/jobs/{jobID}/bundle` over pinned mTLS directly to
// destPath using HTTP Range resume (up to 3 attempts, Master Plan C15 / Dev Plan §20.7), enforces
// maxBytes, and verifies SHA-256 against both `X-Guild-SHA256` and expectedSHA256.
func DownloadBundleResumable(
	ctx context.Context,
	httpClient *http.Client,
	hubBaseURL string,
	jobID string,
	destPath string,
	expectedSHA256 string,
	maxBytes int64,
) (shaHex string, sizeBytes int64, err error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBundleBytes
	}
	expectedSHA256 = strings.ToLower(strings.TrimSpace(expectedSHA256))
	if err := os.MkdirAll(filepath.Dir(destPath), 0o750); err != nil {
		return "", 0, fmt.Errorf("node: create bundle dest dir: %w", err)
	}
	_ = os.Remove(destPath)

	endpoint := strings.TrimRight(hubBaseURL, "/") + nodes.PathJobsPrefix + jobID + "/bundle"
	var (
		offset    int64
		headerSHA string
		lastErr   error
	)

	for attempt := 1; attempt <= bundleDownloadAttempts; attempt++ {
		if ctx.Err() != nil {
			_ = os.Remove(destPath)
			return "", 0, ctx.Err()
		}

		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if rerr != nil {
			_ = os.Remove(destPath)
			return "", 0, fmt.Errorf("node: build bundle request: %w", rerr)
		}
		if offset > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}

		resp, derr := httpClient.Do(req)
		if derr != nil {
			lastErr = fmt.Errorf("node: bundle download attempt %d: %w", attempt, derr)
			continue
		}

		if h := strings.ToLower(strings.TrimSpace(resp.Header.Get("X-Guild-SHA256"))); h != "" {
			headerSHA = h
		}

		var flags int
		switch resp.StatusCode {
		case http.StatusOK:
			offset = 0
			flags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
		case http.StatusPartialContent:
			if offset == 0 {
				flags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
			} else {
				flags = os.O_CREATE | os.O_WRONLY | os.O_APPEND
			}
		default:
			rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
				_ = os.Remove(destPath)
				return "", 0, fmt.Errorf("node: bundle download HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawErr)))
			}
			// Reset offset on 416 or transient 5xx and retry.
			if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
				offset = 0
			}
			lastErr = fmt.Errorf("node: bundle download attempt %d HTTP %d", attempt, resp.StatusCode)
			continue
		}

		f, ferr := os.OpenFile(destPath, flags, 0o600)
		if ferr != nil {
			_ = resp.Body.Close()
			_ = os.Remove(destPath)
			return "", 0, fmt.Errorf("node: open bundle dest %q: %w", destPath, ferr)
		}

		remaining := maxBytes - offset
		if remaining < 0 {
			_ = f.Close()
			_ = resp.Body.Close()
			_ = os.Remove(destPath)
			return "", 0, nodes.ErrBundleTooLarge
		}

		written, cerr := io.Copy(f, io.LimitReader(resp.Body, remaining+1))
		closeErr := f.Close()
		_ = resp.Body.Close()
		offset += written

		if offset > maxBytes {
			_ = os.Remove(destPath)
			return "", 0, fmt.Errorf("%w: downloaded bundle exceeds %d bytes", nodes.ErrBundleTooLarge, maxBytes)
		}
		if cerr != nil {
			lastErr = fmt.Errorf("node: bundle stream attempt %d: %w", attempt, cerr)
			continue
		}
		if closeErr != nil {
			lastErr = fmt.Errorf("node: close bundle file: %w", closeErr)
			continue
		}

		// Verify full file SHA-256 against expected and response header.
		gotSHA, hashErr := hashFileSHA256(destPath)
		if hashErr != nil {
			_ = os.Remove(destPath)
			return "", 0, fmt.Errorf("node: hash bundle: %w", hashErr)
		}
		if expectedSHA256 != "" && gotSHA != expectedSHA256 {
			lastErr = fmt.Errorf("node: bundle sha256 mismatch (got %s, want %s)", gotSHA, expectedSHA256)
			offset = 0
			continue
		}
		if headerSHA != "" && gotSHA != headerSHA {
			lastErr = fmt.Errorf("node: bundle sha256 mismatch with header (got %s, header %s)", gotSHA, headerSHA)
			offset = 0
			continue
		}
		return gotSHA, offset, nil
	}

	_ = os.Remove(destPath)
	if lastErr == nil {
		lastErr = errors.New("node: bundle download failed")
	}
	return "", 0, lastErr
}

// DownloadPatchVerified downloads `GET /node/v1/jobs/{jobID}/patch` over pinned mTLS and verifies
// its SHA-256 matches expectedSHA256 (when provided).
func DownloadPatchVerified(
	ctx context.Context,
	httpClient *http.Client,
	hubBaseURL string,
	jobID string,
	expectedSHA256 string,
	maxBytes int64,
) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = 64 << 20
	}
	endpoint := strings.TrimRight(hubBaseURL, "/") + nodes.PathJobsPrefix + jobID + "/patch"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("node: build patch request: %w", err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("node: download patch: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("node: download patch HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawErr)))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("node: read patch body: %w", err)
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("node: patch exceeds %d byte limit", maxBytes)
	}
	sum := sha256.Sum256(raw)
	gotSHA := hex.EncodeToString(sum[:])
	want := strings.ToLower(strings.TrimSpace(expectedSHA256))
	if want != "" && gotSHA != want {
		return nil, fmt.Errorf("node: patch sha256 mismatch (got %s, want %s)", gotSHA, want)
	}
	return raw, nil
}

// UploadArtifactFile streams filePath to `PUT /node/v1/jobs/{jobID}/artifacts/{artifactName}` over
// pinned mTLS with header `X-Guild-SHA256`, enforcing per-artifact size cap and verifying response.
func UploadArtifactFile(
	ctx context.Context,
	httpClient *http.Client,
	hubBaseURL string,
	jobID string,
	artifactName string,
	filePath string,
	maxBytes int64,
) (shaHex string, sizeBytes int64, err error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxArtifactBytes
	}
	cleanName, err := nodes.SanitizeArtifactName(artifactName)
	if err != nil {
		return "", 0, fmt.Errorf("node: invalid artifact name %q: %w", artifactName, err)
	}
	info, err := os.Stat(filePath)
	if err != nil {
		return "", 0, fmt.Errorf("node: stat artifact %q: %w", filePath, err)
	}
	if !info.Mode().IsRegular() {
		return "", 0, fmt.Errorf("node: artifact %q is not a regular file", filePath)
	}
	if info.Size() > maxBytes {
		return "", 0, fmt.Errorf("node: artifact %q (%d bytes) exceeds limit %d", cleanName, info.Size(), maxBytes)
	}

	digest, err := hashFileSHA256(filePath)
	if err != nil {
		return "", 0, fmt.Errorf("node: hash artifact %q: %w", filePath, err)
	}

	f, err := os.Open(filePath)
	if err != nil {
		return "", 0, fmt.Errorf("node: open artifact %q: %w", filePath, err)
	}
	defer func() { _ = f.Close() }()

	endpoint := strings.TrimRight(hubBaseURL, "/") + nodes.PathJobsPrefix + jobID + "/artifacts/" + cleanName
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, f)
	if err != nil {
		return "", 0, fmt.Errorf("node: build artifact upload request: %w", err)
	}
	req.ContentLength = info.Size()
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Guild-SHA256", digest)

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("node: upload artifact %q: %w", cleanName, err)
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusCreated {
		return "", 0, fmt.Errorf("node: upload artifact %q HTTP %d: %s", cleanName, resp.StatusCode, strings.TrimSpace(string(rawResp)))
	}

	var parsed struct {
		Name      string `json:"name"`
		SHA256    string `json:"sha256"`
		SizeBytes int64  `json:"size_bytes"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return "", 0, fmt.Errorf("node: decode artifact upload response: %w", err)
	}
	if strings.ToLower(strings.TrimSpace(parsed.SHA256)) != digest {
		return "", 0, fmt.Errorf("node: uploaded artifact %q sha mismatch (local %s, hub %s)", cleanName, digest, parsed.SHA256)
	}
	return digest, parsed.SizeBytes, nil
}

// CollectArtifacts expands glob patterns relative to execDir (and srcDir if distinct), strictly
// confining matched regular files inside srcDir (preventing path traversal and symlink escapes)
// and assigning safe, unique upload filenames.
func CollectArtifacts(srcDir, execDir string, globs []string) ([]CollectedArtifact, error) {
	if len(globs) == 0 {
		return nil, nil
	}
	canonRoot, err := filepath.EvalSymlinks(srcDir)
	if err != nil {
		canonRoot = filepath.Clean(srcDir)
	}

	searchRoots := []string{execDir}
	if filepath.Clean(execDir) != filepath.Clean(srcDir) {
		searchRoots = append(searchRoots, srcDir)
	}

	seenAbs := make(map[string]bool)
	usedNames := make(map[string]int)
	var out []CollectedArtifact

	for _, rawGlob := range globs {
		pat := strings.TrimSpace(rawGlob)
		if pat == "" || filepath.IsAbs(pat) || strings.Contains(pat, "..") {
			continue
		}
		var matches []string
		for _, root := range searchRoots {
			fullPat := filepath.Join(root, filepath.FromSlash(pat))
			if strings.Contains(pat, "**") {
				matches = append(matches, walkGlobDoubleStar(root, pat)...)
			} else if m, gerr := filepath.Glob(fullPat); gerr == nil {
				matches = append(matches, m...)
			}
		}
		sort.Strings(matches)
		for _, m := range matches {
			resolved, rerr := filepath.EvalSymlinks(m)
			if rerr != nil {
				continue
			}
			resolved = filepath.Clean(resolved)
			if resolved != canonRoot && !strings.HasPrefix(resolved, canonRoot+string(filepath.Separator)) {
				continue
			}
			if seenAbs[resolved] {
				continue
			}
			info, serr := os.Stat(resolved)
			if serr != nil || !info.Mode().IsRegular() {
				continue
			}
			seenAbs[resolved] = true

			base := filepath.Base(resolved)
			uploadName, nerr := nodes.SanitizeArtifactName(base)
			if nerr != nil {
				uploadName = sanitizePathID(base, "artifact")
			}
			if count := usedNames[uploadName]; count > 0 {
				ext := filepath.Ext(uploadName)
				stem := strings.TrimSuffix(uploadName, ext)
				uploadName = fmt.Sprintf("%s_%d%s", stem, count+1, ext)
			}
			usedNames[base]++

			out = append(out, CollectedArtifact{
				UploadName: uploadName,
				AbsPath:    resolved,
				SizeBytes:  info.Size(),
			})
		}
	}
	return out, nil
}

func walkGlobDoubleStar(root, pattern string) []string {
	// Support common `**/*.ext` or `dir/**/*.ext` patterns cleanly without external deps.
	parts := strings.SplitN(filepath.ToSlash(pattern), "**", 2)
	prefixDir := strings.Trim(parts[0], "/")
	suffixPat := strings.TrimPrefix(parts[1], "/")
	startDir := root
	if prefixDir != "" {
		startDir = filepath.Join(root, filepath.FromSlash(prefixDir))
	}
	var out []string
	_ = filepath.WalkDir(startDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if suffixPat == "" {
			out = append(out, path)
			return nil
		}
		if ok, merr := filepath.Match(suffixPat, filepath.Base(path)); merr == nil && ok {
			out = append(out, path)
		}
		return nil
	})
	return out
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	buf := make([]byte, 256*1024)
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
