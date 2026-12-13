package archive

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	manifestFileName   = "manifest.json"
	checksumsFileName  = "SHA256SUMS"
	decisionsJSONName  = "decisions.json"
	decisionsMDName    = "decisions.md"
	linksJSONName      = "links.json"
	summaryMDName      = "summary.md"
	snapshotTarDirName = "snapshots"
)

type nonPrivateProjectContext struct {
	ProjectName string
	OrgID       string
	Decisions   []ManifestDecision
	Summaries   []ManifestSummary
	Links       []ManifestLink
}

// collectNonPrivateStageContext loads project metadata, shared-thread pinned decisions,
// non-private summaries/daily log entries, and non-private repository/PR links from SQLite.
//
// Invariant D2: private threads (`thread.visibility = 'private'`) are excluded directly in SQL
// before any data is read into Go structs.
func collectNonPrivateStageContext(
	ctx context.Context,
	st *store.Store,
	filter *feishu.OutputFilter,
	projectID string,
) (nonPrivateProjectContext, error) {
	if filter == nil {
		filter = feishu.NewOutputFilter(nil)
	}
	var out nonPrivateProjectContext
	err := st.Read(ctx, func(rd *store.Reader) error {
		if err := rd.QueryRowContext(ctx, `
			SELECT COALESCE(name, ''), COALESCE(org_id, '')
			  FROM project
			 WHERE id = ?`, projectID).Scan(&out.ProjectName, &out.OrgID); err != nil {
			return fmt.Errorf("archive: load project %s: %w", projectID, err)
		}

		// 1. Pinned decisions strictly from SHARED threads only (D2).
		decRows, err := rd.QueryContext(ctx, `
			SELECT d.id, d.thread_id, COALESCE(t.title, ''), COALESCE(d.message_id, ''),
			       COALESCE(d.what, ''), COALESCE(d.why, ''), COALESCE(d.who, ''), COALESCE(d.at, 0)
			  FROM decision d
			  INNER JOIN thread t ON t.id = d.thread_id
			 WHERE t.project_id = ? AND t.visibility = 'shared'
			 ORDER BY COALESCE(d.at, 0) ASC, d.id ASC`, projectID)
		if err != nil {
			return fmt.Errorf("archive: query shared decisions for %s: %w", projectID, err)
		}
		defer func() { _ = decRows.Close() }()
		for decRows.Next() {
			var d ManifestDecision
			if serr := decRows.Scan(&d.ID, &d.ThreadID, &d.ThreadTitle, &d.MessageID, &d.What, &d.Why, &d.Who, &d.At); serr != nil {
				return serr
			}
			d.ThreadTitle = filter.FilterText(d.ThreadTitle)
			d.What = filter.FilterText(d.What)
			d.Why = filter.FilterText(d.Why)
			out.Decisions = append(out.Decisions, d)
		}
		if err := decRows.Err(); err != nil {
			return err
		}
		_ = decRows.Close()

		// 2. Daily log entries strictly excluding any ref referencing a private thread (D2).
		logRows, err := rd.QueryContext(ctx, `
			SELECT dle.id, COALESCE(dle.day, ''), COALESCE(dle.kind, ''), COALESCE(dle.ref, ''), COALESCE(dle.body, '')
			  FROM daily_log_entry dle
			 WHERE dle.project_id = ?
			   AND NOT EXISTS (
			       SELECT 1 FROM thread t
			        WHERE t.visibility = 'private'
			          AND (t.id = dle.ref OR dle.ref = 'thread:' || t.id)
			   )
			 ORDER BY COALESCE(dle.day, '') ASC, dle.id ASC`, projectID)
		if err != nil {
			return fmt.Errorf("archive: query daily log for %s: %w", projectID, err)
		}
		defer func() { _ = logRows.Close() }()
		for logRows.Next() {
			var item ManifestSummary
			if serr := logRows.Scan(&item.ID, &item.Day, &item.Kind, &item.Ref, &item.Body); serr != nil {
				return serr
			}
			item.Body = filter.FilterText(item.Body)
			out.Summaries = append(out.Summaries, item)
		}
		if err := logRows.Err(); err != nil {
			return err
		}
		_ = logRows.Close()

		// 3. Ready catch-up / evening handoff reports strictly from SHARED threads (D2).
		repRows, err := rd.QueryContext(ctx, `
			SELECT r.id, COALESCE(r.day, ''), COALESCE(r.kind, ''), COALESCE(r.scope, ''), COALESCE(r.body, '')
			  FROM report r
			  INNER JOIN thread t ON r.scope = 'thread:' || t.id
			 WHERE t.project_id = ? AND t.visibility = 'shared'
			   AND r.kind IN ('catchup_card', 'evening_handoff')
			   AND r.state = 'ready'
			 ORDER BY COALESCE(r.day, '') ASC, r.id ASC`, projectID)
		if err != nil {
			return fmt.Errorf("archive: query shared reports for %s: %w", projectID, err)
		}
		defer func() { _ = repRows.Close() }()
		for repRows.Next() {
			var item ManifestSummary
			if serr := repRows.Scan(&item.ID, &item.Day, &item.Kind, &item.Ref, &item.Body); serr != nil {
				return serr
			}
			item.Body = filter.FilterText(item.Body)
			out.Summaries = append(out.Summaries, item)
		}
		if err := repRows.Err(); err != nil {
			return err
		}
		_ = repRows.Close()

		// 4. Project repositories.
		repoRows, err := rd.QueryContext(ctx, `
			SELECT id, COALESCE(remote_url, '')
			  FROM repository
			 WHERE project_id = ?
			 ORDER BY id ASC`, projectID)
		if err != nil {
			return fmt.Errorf("archive: query repositories for %s: %w", projectID, err)
		}
		defer func() { _ = repoRows.Close() }()
		for repoRows.Next() {
			var repoID, remoteURL string
			if serr := repoRows.Scan(&repoID, &remoteURL); serr != nil {
				return serr
			}
			out.Links = append(out.Links, ManifestLink{
				Kind:         "repository",
				RepositoryID: repoID,
				RemoteURL:    filter.FilterText(remoteURL),
			})
		}
		if err := repoRows.Err(); err != nil {
			return err
		}
		_ = repoRows.Close()

		// 5. Pull requests strictly from SHARED threads or repo-level PRs without a thread (D2).
		prRows, err := rd.QueryContext(ctx, `
			SELECT p.repository_id, COALESCE(r.remote_url, ''), p.number,
			       COALESCE(p.thread_id, ''), COALESCE(p.state, ''), COALESCE(p.review_check, '')
			  FROM pr_record p
			  INNER JOIN repository r ON r.id = p.repository_id
			  LEFT JOIN thread t ON t.id = p.thread_id
			 WHERE r.project_id = ?
			   AND (p.thread_id IS NULL OR p.thread_id = '' OR t.visibility = 'shared')
			 ORDER BY p.repository_id ASC, p.number ASC`, projectID)
		if err != nil {
			return fmt.Errorf("archive: query shared PRs for %s: %w", projectID, err)
		}
		defer func() { _ = prRows.Close() }()
		for prRows.Next() {
			var lnk ManifestLink
			lnk.Kind = "pr"
			if serr := prRows.Scan(&lnk.RepositoryID, &lnk.RemoteURL, &lnk.PRNumber, &lnk.ThreadID, &lnk.State, &lnk.ReviewCheck); serr != nil {
				return serr
			}
			lnk.RemoteURL = filter.FilterText(lnk.RemoteURL)
			out.Links = append(out.Links, lnk)
		}
		return prRows.Err()
	})
	if err != nil {
		return nonPrivateProjectContext{}, err
	}
	return out, nil
}

type builtSnapshotArtifacts struct {
	Manifest        StageManifest
	InnerFiles      map[string][]byte
	TarBytes        []byte
	TarSHA256       string
	TarRepoPath     string
	TarChecksumPath string
	RepoFiles       map[string][]byte
}

// buildStageSnapshotArtifacts constructs the deterministic stage manifest, summary/decisions/links
// files, SHA256SUMS, deterministic `.tar.gz` snapshot tarball, and full Git commit file map.
func buildStageSnapshotArtifacts(
	snapshotID string,
	projectID string,
	projectName string,
	projectSlug string,
	stage string,
	closedAt int64,
	closedBy string,
	docs []StageDocument,
	docBytes map[string][]byte, // StageDocument.ID -> raw verified bytes
	pctx nonPrivateProjectContext,
) (builtSnapshotArtifacts, error) {
	inner := make(map[string][]byte)

	sortedDocs := make([]StageDocument, len(docs))
	copy(sortedDocs, docs)
	sort.Slice(sortedDocs, func(i, j int) bool {
		if sortedDocs[i].Name != sortedDocs[j].Name {
			return sortedDocs[i].Name < sortedDocs[j].Name
		}
		return sortedDocs[i].ID < sortedDocs[j].ID
	})

	manifestDocs := make([]ManifestDocument, 0, len(sortedDocs))
	for _, d := range sortedDocs {
		md := ManifestDocument{
			ID:          d.ID,
			Name:        d.Name,
			Required:    d.Required,
			WaivedBy:    d.WaivedBy,
			WaiveReason: d.WaiveReason,
		}
		if d.Blob != nil && d.Blob.SHA256 != "" {
			raw, ok := docBytes[d.ID]
			if !ok {
				return builtSnapshotArtifacts{}, fmt.Errorf("archive: missing loaded bytes for document %s (%s)", d.ID, d.Name)
			}
			gotSum := sha256Hex(raw)
			if gotSum != d.Blob.SHA256 {
				return builtSnapshotArtifacts{}, newError(ErrHashMismatch,
					fmt.Sprintf("document %s (%s) sha256 mismatch: expected %s got %s", d.ID, d.Name, d.Blob.SHA256, gotSum), nil)
			}
			archivePath := "documents/" + d.Name
			inner[archivePath] = raw
			md.SHA256 = gotSum
			md.SizeBytes = int64(len(raw))
			md.ArchivePath = archivePath
		}
		manifestDocs = append(manifestDocs, md)
	}

	decisions := pctx.Decisions
	if decisions == nil {
		decisions = []ManifestDecision{}
	}
	summaries := pctx.Summaries
	if summaries == nil {
		summaries = []ManifestSummary{}
	}
	links := pctx.Links
	if links == nil {
		links = []ManifestLink{}
	}

	decJSON, err := json.MarshalIndent(decisions, "", "  ")
	if err != nil {
		return builtSnapshotArtifacts{}, fmt.Errorf("archive: marshal decisions.json: %w", err)
	}
	decJSON = append(decJSON, '\n')
	inner[decisionsJSONName] = decJSON
	inner[decisionsMDName] = []byte(renderDecisionsMarkdown(projectName, stage, decisions))

	linksJSON, err := json.MarshalIndent(links, "", "  ")
	if err != nil {
		return builtSnapshotArtifacts{}, fmt.Errorf("archive: marshal links.json: %w", err)
	}
	linksJSON = append(linksJSON, '\n')
	inner[linksJSONName] = linksJSON

	inner[summaryMDName] = []byte(renderStageSummaryMarkdown(
		projectID, projectName, stage, snapshotID, closedAt, closedBy, manifestDocs, decisions, summaries, links,
	))

	// Compute deterministic SHA-256 inventory for every non-manifest file.
	innerPaths := sortedMapKeys(inner)
	manifestFiles := make([]ManifestFile, 0, len(innerPaths))
	for _, p := range innerPaths {
		b := inner[p]
		manifestFiles = append(manifestFiles, ManifestFile{
			Path:      p,
			SHA256:    sha256Hex(b),
			SizeBytes: int64(len(b)),
		})
	}

	manifest := StageManifest{
		SchemaVersion: 1,
		SnapshotID:    snapshotID,
		ProjectID:     projectID,
		ProjectName:   projectName,
		ProjectSlug:   projectSlug,
		Stage:         stage,
		ClosedAt:      closedAt,
		ClosedBy:      closedBy,
		Documents:     manifestDocs,
		Decisions:     decisions,
		Summaries:     summaries,
		Links:         links,
		Files:         manifestFiles,
	}

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return builtSnapshotArtifacts{}, fmt.Errorf("archive: marshal manifest.json: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')
	inner[manifestFileName] = manifestBytes

	// Generate SHA256SUMS covering every file including manifest.json.
	checksumsText := FormatSHA256SUMS(inner)
	inner[checksumsFileName] = []byte(checksumsText)

	// Pack deterministic .tar.gz snapshot tarball.
	modTime := time.Unix(closedAt/1000, 0).UTC()
	tarBytes, err := packDeterministicTarGz(inner, modTime)
	if err != nil {
		return builtSnapshotArtifacts{}, fmt.Errorf("archive: pack snapshot tarball: %w", err)
	}
	tarSHA := sha256Hex(tarBytes)

	stageSlug := StageSlug(stage)
	tarFileName := fmt.Sprintf("%s-%s.tar.gz", stageSlug, snapshotID)
	tarRepoPath := path.Join(snapshotTarDirName, tarFileName)
	tarChecksumPath := tarRepoPath + ".sha256"

	repoFiles := make(map[string][]byte, len(inner)*2+2)
	for relPath, content := range inner {
		repoFiles[path.Join("stages", stageSlug, relPath)] = content
		repoFiles[path.Join("stages", stageSlug, "snapshots", snapshotID, relPath)] = content
	}
	repoFiles[tarRepoPath] = tarBytes
	repoFiles[tarChecksumPath] = []byte(fmt.Sprintf("%s  %s\n", tarSHA, tarFileName))

	return builtSnapshotArtifacts{
		Manifest:        manifest,
		InnerFiles:      inner,
		TarBytes:        tarBytes,
		TarSHA256:       tarSHA,
		TarRepoPath:     tarRepoPath,
		TarChecksumPath: tarChecksumPath,
		RepoFiles:       repoFiles,
	}, nil
}

// packDeterministicTarGz writes files into a byte-for-byte deterministic gzip-compressed tar archive.
func packDeterministicTarGz(files map[string][]byte, modTime time.Time) ([]byte, error) {
	var buf bytes.Buffer
	gzw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	gzw.ModTime = modTime.UTC().Truncate(time.Second)
	gzw.OS = 255 // unknown OS for cross-platform determinism

	tw := tar.NewWriter(gzw)
	paths := sortedMapKeys(files)
	for _, p := range paths {
		clean := strings.TrimPrefix(path.Clean("/"+p), "/")
		if clean == "" || clean == "." || strings.HasPrefix(clean, "..") {
			return nil, fmt.Errorf("archive: unsafe tar entry path %q", p)
		}
		data := files[p]
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     clean,
			Size:     int64(len(data)),
			Mode:     0o644,
			ModTime:  modTime.UTC().Truncate(time.Second),
			Uid:      0,
			Gid:      0,
			Uname:    "",
			Gname:    "",
			Format:   tar.FormatPAX,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, fmt.Errorf("archive: write tar header %s: %w", clean, err)
		}
		if _, err := tw.Write(data); err != nil {
			return nil, fmt.Errorf("archive: write tar body %s: %w", clean, err)
		}
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("archive: close tar writer: %w", err)
	}
	if err := gzw.Close(); err != nil {
		return nil, fmt.Errorf("archive: close gzip writer: %w", err)
	}
	return buf.Bytes(), nil
}

// FormatSHA256SUMS formats a deterministic sorted sha256sum file for files (excluding SHA256SUMS itself).
func FormatSHA256SUMS(files map[string][]byte) string {
	paths := sortedMapKeys(files)
	var b strings.Builder
	for _, p := range paths {
		if p == checksumsFileName {
			continue
		}
		fmt.Fprintf(&b, "%s  %s\n", sha256Hex(files[p]), p)
	}
	return b.String()
}

// ParseSHA256SUMS parses standard `<64-hex>  <path>` lines and returns path -> sha256.
func ParseSHA256SUMS(raw []byte) (map[string]string, error) {
	out := make(map[string]string)
	sc := bufio.NewScanner(bytes.NewReader(raw))
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		idx := strings.IndexAny(line, " \t")
		if idx <= 0 {
			return nil, newError(ErrSnapshotCorrupted, fmt.Sprintf("malformed SHA256SUMS line %d", lineNo), nil)
		}
		digest := strings.ToLower(strings.TrimSpace(line[:idx]))
		relPath := strings.TrimSpace(line[idx:])
		if !blob.ValidSHA256(digest) || relPath == "" {
			return nil, newError(ErrSnapshotCorrupted, fmt.Sprintf("invalid SHA256SUMS entry at line %d", lineNo), nil)
		}
		if _, dup := out[relPath]; dup {
			return nil, newError(ErrSnapshotCorrupted, fmt.Sprintf("duplicate SHA256SUMS entry %q", relPath), nil)
		}
		out[relPath] = digest
	}
	if err := sc.Err(); err != nil {
		return nil, newError(ErrSnapshotCorrupted, fmt.Sprintf("read SHA256SUMS: %v", err), err)
	}
	return out, nil
}

// VerifySnapshotTarball verifies a complete `.tar.gz` snapshot byte slice:
//  1. Outer `.tar.gz` SHA-256 matches expectedTarSHA256 (when non-empty).
//  2. Every entry inside the tarball is a safe regular file with no duplicates or traversal.
//  3. Both `manifest.json` and `SHA256SUMS` exist inside the tarball.
//  4. Every entry's SHA-256 matches `SHA256SUMS` (with no missing or extra entries).
//  5. Every file in `manifest.json` exists with matching SHA-256 and byte size (no missing or extra files).
//  6. Every uploaded document in `manifest.Documents` exists with matching SHA-256 and size.
func VerifySnapshotTarball(tarBytes []byte, expectedTarSHA256 string) (VerifySnapshotResult, error) {
	return VerifySnapshotReader(bytes.NewReader(tarBytes), expectedTarSHA256)
}

// VerifySnapshotReader streams a `.tar.gz` snapshot from r and verifies both the outer archive
// SHA-256 digest and every internal file digest against `manifest.json` and `SHA256SUMS`.
func VerifySnapshotReader(r io.Reader, expectedTarSHA256 string) (VerifySnapshotResult, error) {
	if r == nil {
		return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted, "snapshot reader is nil", nil)
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted, fmt.Sprintf("read snapshot stream: %v", err), err)
	}
	actualTarSHA := sha256Hex(raw)
	if exp := strings.ToLower(strings.TrimSpace(expectedTarSHA256)); exp != "" && actualTarSHA != exp {
		return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted,
			fmt.Sprintf("snapshot tarball sha256 mismatch: expected %s got %s", exp, actualTarSHA), nil)
	}

	gzr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted, fmt.Sprintf("invalid gzip stream: %v", err), err)
	}
	defer func() { _ = gzr.Close() }()

	tr := tar.NewReader(gzr)
	type extractedFile struct {
		sha256 string
		size   int64
		raw    []byte
	}
	entries := make(map[string]extractedFile)

	for {
		hdr, herr := tr.Next()
		if errors.Is(herr, io.EOF) {
			break
		}
		if herr != nil {
			return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted, fmt.Sprintf("corrupt tar stream: %v", herr), herr)
		}
		if hdr.Typeflag != tar.TypeReg {
			return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted,
				fmt.Sprintf("unexpected non-regular tar entry %q (type %d)", hdr.Name, hdr.Typeflag), nil)
		}
		clean := path.Clean(hdr.Name)
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "../") || strings.Contains(hdr.Name, "\\") {
			return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted, fmt.Sprintf("unsafe tar entry path %q", hdr.Name), nil)
		}
		if _, dup := entries[clean]; dup {
			return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted, fmt.Sprintf("duplicate tar entry %q", clean), nil)
		}
		body, rerr := io.ReadAll(tr)
		if rerr != nil {
			return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted, fmt.Sprintf("read tar entry %q: %v", clean, rerr), rerr)
		}
		entries[clean] = extractedFile{
			sha256: sha256Hex(body),
			size:   int64(len(body)),
			raw:    body,
		}
	}

	manifestEntry, ok := entries[manifestFileName]
	if !ok {
		return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted, "snapshot missing manifest.json", nil)
	}
	sumsEntry, ok := entries[checksumsFileName]
	if !ok {
		return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted, "snapshot missing SHA256SUMS", nil)
	}

	sumsMap, err := ParseSHA256SUMS(sumsEntry.raw)
	if err != nil {
		return VerifySnapshotResult{}, err
	}

	// Verify exact 1:1 correspondence between SHA256SUMS and tarball files (excluding SHA256SUMS itself).
	for relPath, expectedDigest := range sumsMap {
		ef, exists := entries[relPath]
		if !exists {
			return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted, fmt.Sprintf("file %q listed in SHA256SUMS is missing from snapshot", relPath), nil)
		}
		if ef.sha256 != expectedDigest {
			return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted,
				fmt.Sprintf("file %q sha256 mismatch against SHA256SUMS: expected %s got %s", relPath, expectedDigest, ef.sha256), nil)
		}
	}
	for relPath := range entries {
		if relPath == checksumsFileName {
			continue
		}
		if _, listed := sumsMap[relPath]; !listed {
			return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted, fmt.Sprintf("unlisted file %q found in snapshot tarball", relPath), nil)
		}
	}

	var manifest StageManifest
	if err := json.Unmarshal(manifestEntry.raw, &manifest); err != nil {
		return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted, fmt.Sprintf("parse manifest.json: %v", err), err)
	}

	// Verify exact 1:1 correspondence between manifest.Files and non-meta tarball files.
	manifestFileMap := make(map[string]ManifestFile, len(manifest.Files))
	for _, mf := range manifest.Files {
		if _, dup := manifestFileMap[mf.Path]; dup {
			return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted, fmt.Sprintf("duplicate manifest file entry %q", mf.Path), nil)
		}
		manifestFileMap[mf.Path] = mf
		ef, exists := entries[mf.Path]
		if !exists {
			return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted, fmt.Sprintf("manifest file %q missing from tarball", mf.Path), nil)
		}
		if ef.sha256 != mf.SHA256 {
			return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted,
				fmt.Sprintf("manifest file %q sha256 mismatch: expected %s got %s", mf.Path, mf.SHA256, ef.sha256), nil)
		}
		if ef.size != mf.SizeBytes {
			return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted,
				fmt.Sprintf("manifest file %q size mismatch: expected %d got %d", mf.Path, mf.SizeBytes, ef.size), nil)
		}
	}
	for relPath := range entries {
		if relPath == manifestFileName || relPath == checksumsFileName {
			continue
		}
		if _, listed := manifestFileMap[relPath]; !listed {
			return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted, fmt.Sprintf("file %q missing from manifest.json", relPath), nil)
		}
	}

	// Verify every uploaded document in manifest.Documents matches its tarball payload.
	for _, doc := range manifest.Documents {
		if doc.ArchivePath == "" {
			continue
		}
		ef, exists := entries[doc.ArchivePath]
		if !exists {
			return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted,
				fmt.Sprintf("archived document %q (%s) missing from tarball", doc.Name, doc.ArchivePath), nil)
		}
		if ef.sha256 != doc.SHA256 || ef.size != doc.SizeBytes {
			return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted,
				fmt.Sprintf("archived document %q integrity mismatch", doc.Name), nil)
		}
	}

	return VerifySnapshotResult{
		SnapshotID:    manifest.SnapshotID,
		TarSHA256:     actualTarSHA,
		TarSizeBytes:  int64(len(raw)),
		VerifiedFiles: len(sumsMap),
		Manifest:      manifest,
	}, nil
}

// VerifySnapshot verifies a stored stage snapshot by ID: checks the blob stored in `blob.Store`,
// verifies every internal file's SHA-256 digest against `manifest.json` and `SHA256SUMS`, and
// cross-verifies the tarball committed in `$GH/archive/<project>.git` when present.
func (s *Service) VerifySnapshot(ctx context.Context, snapshotID string) (VerifySnapshotResult, error) {
	snap, err := s.loadSnapshot(ctx, snapshotID)
	if err != nil {
		return VerifySnapshotResult{}, err
	}
	f, _, err := s.blobs.OpenFile(ctx, snap.Tar.SHA256)
	if err != nil {
		return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted, fmt.Sprintf("open snapshot blob %s: %v", snap.Tar.SHA256, err), err)
	}
	defer func() { _ = f.Close() }()

	res, err := VerifySnapshotReader(f, snap.Tar.SHA256)
	if err != nil {
		return VerifySnapshotResult{}, err
	}
	if res.SnapshotID != "" && res.SnapshotID != snap.ID {
		return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted,
			fmt.Sprintf("snapshot id mismatch: row %s manifest %s", snap.ID, res.SnapshotID), nil)
	}

	// Cross-verify the archived tarball committed inside `$GH/archive/<project>.git`.
	if snap.ArchiveCommit != "" && s.archiveDir != "" {
		slug := s.resolveProjectSlug(ctx, snap.ProjectID)
		repoPath := s.LocalArchiveRepoPath(slug)
		tarRepoPath := path.Join(snapshotTarDirName, fmt.Sprintf("%s-%s.tar.gz", StageSlug(snap.Stage), snap.ID))
		gitTarBytes, gerr := s.readBareRepoFile(ctx, repoPath, snap.ArchiveCommit, tarRepoPath)
		if gerr != nil {
			return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted,
				fmt.Sprintf("verify git archive copy %s@%s: %v", tarRepoPath, snap.ArchiveCommit, gerr), gerr)
		}
		if got := sha256Hex(gitTarBytes); got != snap.Tar.SHA256 {
			return VerifySnapshotResult{}, newError(ErrSnapshotCorrupted,
				fmt.Sprintf("git archive tarball sha256 mismatch: expected %s got %s", snap.Tar.SHA256, got), nil)
		}
		res.GitVerified = true
	}

	return res, nil
}

func renderDecisionsMarkdown(projectName, stage string, decisions []ManifestDecision) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Stage Decisions — %s / %s\n\n", projectName, stage)
	if len(decisions) == 0 {
		b.WriteString("No pinned shared-thread decisions recorded.\n")
		return b.String()
	}
	for _, d := range decisions {
		ts := time.UnixMilli(d.At).UTC().Format(time.RFC3339)
		fmt.Fprintf(&b, "- **[%s]** %s", ts, d.What)
		if d.Why != "" {
			fmt.Fprintf(&b, " — _Why:_ %s", d.Why)
		}
		if d.ThreadID != "" {
			fmt.Fprintf(&b, " (thread `%s`)", d.ThreadID)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func renderStageSummaryMarkdown(
	projectID, projectName, stage, snapshotID string,
	closedAt int64,
	closedBy string,
	docs []ManifestDocument,
	decisions []ManifestDecision,
	summaries []ManifestSummary,
	links []ManifestLink,
) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Stage Archive: %s — %s\n\n", projectName, stage)
	fmt.Fprintf(&b, "- **Project ID**: `%s`\n", projectID)
	fmt.Fprintf(&b, "- **Stage**: %s\n", stage)
	if snapshotID != "" {
		fmt.Fprintf(&b, "- **Snapshot ID**: `%s`\n", snapshotID)
	}
	if closedAt > 0 {
		fmt.Fprintf(&b, "- **Closed At**: %s\n", time.UnixMilli(closedAt).UTC().Format(time.RFC3339))
	}
	if closedBy != "" {
		fmt.Fprintf(&b, "- **Closed By**: `%s`\n", closedBy)
	}

	b.WriteString("\n## Stage Documents\n\n")
	if len(docs) == 0 {
		b.WriteString("No documents attached.\n")
	} else {
		for _, d := range docs {
			reqLabel := "optional"
			if d.Required {
				reqLabel = "required"
			}
			switch {
			case d.SHA256 != "":
				fmt.Fprintf(&b, "- **%s** (%s) — `%s` (%d bytes)\n", d.Name, reqLabel, d.SHA256, d.SizeBytes)
			case d.WaivedBy != "":
				fmt.Fprintf(&b, "- **%s** (%s) — _Waived by `%s`_ (%s)\n", d.Name, reqLabel, d.WaivedBy, d.WaiveReason)
			default:
				fmt.Fprintf(&b, "- **%s** (%s) — _Missing_\n", d.Name, reqLabel)
			}
		}
	}

	b.WriteString("\n## Decisions (Shared Threads Only)\n\n")
	if len(decisions) == 0 {
		b.WriteString("None.\n")
	} else {
		for _, d := range decisions {
			fmt.Fprintf(&b, "- %s", d.What)
			if d.Why != "" {
				fmt.Fprintf(&b, " (%s)", d.Why)
			}
			b.WriteString("\n")
		}
	}

	b.WriteString("\n## Summaries\n\n")
	if len(summaries) == 0 {
		b.WriteString("None.\n")
	} else {
		for _, s := range summaries {
			fmt.Fprintf(&b, "- [%s %s] %s\n", s.Day, s.Kind, s.Body)
		}
	}

	b.WriteString("\n## Links\n\n")
	if len(links) == 0 {
		b.WriteString("None.\n")
	} else {
		for _, l := range links {
			if l.Kind == "pr" {
				fmt.Fprintf(&b, "- PR #%d in `%s` (%s)\n", l.PRNumber, l.RepositoryID, l.State)
			} else {
				fmt.Fprintf(&b, "- Repository `%s`: %s\n", l.RepositoryID, l.RemoteURL)
			}
		}
	}

	return b.String()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
