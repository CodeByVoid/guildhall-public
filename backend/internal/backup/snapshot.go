package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	_ "github.com/mattn/go-sqlite3"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/backup/targets"
)

// keyTables are the 10 core tables whose row counts are recorded in every backup manifest and
// verified on restore tests and monthly restore drills (Master Plan C22).
var keyTables = []string{
	"organization",
	"member",
	"project",
	"thread",
	"message",
	"event",
	"turn",
	"build_job",
	"audit",
	"backup_target",
}

// vacuumIntoSnapshot creates a point-in-time, defragmented copy of srcDBPath at dstPath using
// SQLite's VACUUM INTO statement (Master Plan 11.7, Dev Plan §3.4 store, WP-124 step 1).
// In WAL mode, VACUUM INTO reads a consistent snapshot without blocking concurrent writers.
func vacuumIntoSnapshot(ctx context.Context, srcDBPath, dstPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := os.Stat(srcDBPath); err != nil {
		return fmt.Errorf("backup: source db %s: %w", srcDBPath, err)
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		return fmt.Errorf("backup: create snapshot dir: %w", err)
	}
	// VACUUM INTO requires that the destination file does not exist yet.
	if err := os.Remove(dstPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("backup: remove stale snapshot temp %s: %w", dstPath, err)
	}

	u := url.URL{Scheme: "file", Opaque: (&url.URL{Path: srcDBPath}).EscapedPath()}
	q := u.Query()
	q.Set("_busy_timeout", "5000")
	u.RawQuery = q.Encode()

	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return fmt.Errorf("backup: open source db for VACUUM INTO: %w", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)

	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", dstPath); err != nil {
		_ = os.Remove(dstPath)
		return fmt.Errorf("backup: VACUUM INTO %s: %w", dstPath, err)
	}
	if err := os.Chmod(dstPath, 0o600); err != nil {
		_ = os.Remove(dstPath)
		return fmt.Errorf("backup: chmod snapshot %s: %w", dstPath, err)
	}
	return nil
}

// verifySQLiteIntegrity opens dbPath read-only and executes `PRAGMA integrity_check`.
// It returns ErrIntegrityFailed if any row is not "ok" or if the database cannot be opened.
func verifySQLiteIntegrity(ctx context.Context, dbPath string) error {
	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrIntegrityFailed, err)
	}
	defer func() { _ = db.Close() }()

	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return fmt.Errorf("%w: query integrity_check: %v", ErrIntegrityFailed, err)
	}
	defer func() { _ = rows.Close() }()

	var results []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return fmt.Errorf("%w: scan integrity_check: %v", ErrIntegrityFailed, err)
		}
		results = append(results, line)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("%w: integrity_check rows: %v", ErrIntegrityFailed, err)
	}
	if len(results) != 1 || results[0] != "ok" {
		return fmt.Errorf("%w: integrity_check returned %v", ErrIntegrityFailed, results)
	}
	return nil
}

// inspectSnapshotDB reads key table row counts and the audit hash-chain head from a snapshot DB.
func inspectSnapshotDB(ctx context.Context, dbPath string) (tableCounts map[string]int64, headSeq int64, headHashHex string, err error) {
	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		return nil, 0, "", err
	}
	defer func() { _ = db.Close() }()

	counts := make(map[string]int64, len(keyTables))
	for _, tbl := range keyTables {
		var n int64
		// Table names come strictly from the compiled constant slice keyTables.
		q := fmt.Sprintf("SELECT COUNT(*) FROM %s", tbl)
		if qerr := db.QueryRowContext(ctx, q).Scan(&n); qerr != nil {
			return nil, 0, "", fmt.Errorf("backup: count rows in %s: %w", tbl, qerr)
		}
		counts[tbl] = n
	}

	var seq int64
	var hashBytes []byte
	qerr := db.QueryRowContext(ctx, "SELECT seq, hash FROM audit ORDER BY seq DESC LIMIT 1").Scan(&seq, &hashBytes)
	switch {
	case errors.Is(qerr, sql.ErrNoRows):
		return counts, 0, "", nil
	case qerr != nil:
		return nil, 0, "", fmt.Errorf("backup: read audit head: %w", qerr)
	default:
		return counts, seq, hex.EncodeToString(hashBytes), nil
	}
}

func openReadOnlySQLite(dbPath string) (*sql.DB, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("stat %s: %w", dbPath, err)
	}
	u := url.URL{Scheme: "file", Opaque: (&url.URL{Path: dbPath}).EscapedPath()}
	q := u.Query()
	q.Set("mode", "ro")
	q.Set("_query_only", "1")
	q.Set("_busy_timeout", "5000")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", dbPath, err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func hashFileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// archiveDirTarGz archives every regular file under srcDir into dstTarGz (sorted by relative path)
// and returns (fileCount, sha256Hex, sizeBytes, err). If srcDir does not exist or is empty, it
// returns (0, "", 0, nil) without creating dstTarGz.
func archiveDirTarGz(ctx context.Context, srcDir, dstTarGz string) (fileCount int, shaHex string, sizeBytes int64, err error) {
	if strings.TrimSpace(srcDir) == "" {
		return 0, "", 0, nil
	}
	fi, statErr := os.Stat(srcDir)
	if errors.Is(statErr, os.ErrNotExist) {
		return 0, "", 0, nil
	}
	if statErr != nil {
		return 0, "", 0, fmt.Errorf("backup: stat %s: %w", srcDir, statErr)
	}
	if !fi.IsDir() {
		return 0, "", 0, nil
	}

	var relFiles []string
	walkErr := filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, werr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if werr != nil {
			if errors.Is(werr, os.ErrNotExist) {
				return nil
			}
			return werr
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, rerr := filepath.Rel(srcDir, p)
		if rerr != nil {
			return rerr
		}
		relFiles = append(relFiles, filepath.ToSlash(rel))
		return nil
	})
	if walkErr != nil {
		return 0, "", 0, fmt.Errorf("backup: walk %s: %w", srcDir, walkErr)
	}
	if len(relFiles) == 0 {
		return 0, "", 0, nil
	}
	sort.Strings(relFiles)

	if err := os.MkdirAll(filepath.Dir(dstTarGz), 0o700); err != nil {
		return 0, "", 0, err
	}
	tmpPath := dstTarGz + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, "", 0, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(f, h)}
	gz := gzip.NewWriter(cw)
	tw := tar.NewWriter(gz)

	for _, rel := range relFiles {
		if err := ctx.Err(); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			_ = f.Close()
			return 0, "", 0, err
		}
		full := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := writeTarFile(tw, full, rel); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			_ = f.Close()
			return 0, "", 0, err
		}
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		_ = f.Close()
		return 0, "", 0, err
	}
	if err := gz.Close(); err != nil {
		_ = f.Close()
		return 0, "", 0, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return 0, "", 0, err
	}
	if err := f.Close(); err != nil {
		return 0, "", 0, err
	}
	if err := os.Rename(tmpPath, dstTarGz); err != nil {
		return 0, "", 0, err
	}
	keep = true
	return len(relFiles), hex.EncodeToString(h.Sum(nil)), cw.n, nil
}

// countTarGzFiles validates a gzip-compressed tar archive and returns the count of regular files.
func countTarGzFiles(ctx context.Context, tarGzPath string) (int, error) {
	f, err := os.Open(tarGzPath)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return 0, fmt.Errorf("backup: open gzip %s: %w", tarGzPath, err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	count := 0
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return count, nil
		}
		if err != nil {
			return 0, fmt.Errorf("backup: read tar %s: %w", tarGzPath, err)
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := io.Copy(io.Discard, tr); err != nil {
				return 0, fmt.Errorf("backup: read tar entry %s: %w", hdr.Name, err)
			}
			count++
		}
	}
}

// extractTarGz safely extracts a tar.gz archive into dstDir, rejecting path traversal and symlinks.
func extractTarGz(ctx context.Context, srcTarGz, dstDir string) (int, error) {
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return 0, err
	}
	cleanRoot := filepath.Clean(dstDir)
	f, err := os.Open(srcTarGz)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return 0, fmt.Errorf("backup: open gzip %s: %w", srcTarGz, err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	count := 0
	for {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return count, nil
		}
		if err != nil {
			return count, fmt.Errorf("backup: read tar header: %w", err)
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			return count, fmt.Errorf("backup: unsupported tar entry type %d for %q", hdr.Typeflag, hdr.Name)
		}
		rel := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(hdr.Name)), "/")
		if rel == "" || rel == "." || strings.HasPrefix(rel, "..") || strings.Contains(rel, "/../") {
			return count, fmt.Errorf("backup: unsafe tar entry path %q", hdr.Name)
		}
		target := filepath.Join(cleanRoot, filepath.FromSlash(rel))
		if !strings.HasPrefix(target, cleanRoot+string(filepath.Separator)) {
			return count, fmt.Errorf("backup: tar entry escapes destination: %q", hdr.Name)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return count, err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return count, err
		}
		if _, err := io.Copy(out, tr); err != nil {
			_ = out.Close()
			return count, err
		}
		if err := out.Close(); err != nil {
			return count, err
		}
		count++
	}
}

type bundleEntry struct {
	archivePath string
	diskPath    string
}

// createBundleTarGz packs manifest.json plus the named entries into a deterministic tar.gz archive.
func createBundleTarGz(ctx context.Context, dstPath string, manifest Manifest, entries []bundleEntry) error {
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("backup: marshal bundle manifest: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')

	tmpPath := dstPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()

	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)

	if err := writeTarBytes(tw, "manifest.json", manifestBytes); err != nil {
		_ = tw.Close()
		_ = gz.Close()
		_ = f.Close()
		return err
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			_ = f.Close()
			return err
		}
		if err := writeTarFile(tw, e.diskPath, e.archivePath); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			_ = f.Close()
			return err
		}
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		_ = f.Close()
		return err
	}
	if err := gz.Close(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	keep = true
	return nil
}

func writeTarBytes(tw *tar.Writer, name string, data []byte) error {
	hdr := &tar.Header{
		Name:     name,
		Mode:     0o600,
		Size:     int64(len(data)),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

func writeTarFile(tw *tar.Writer, diskPath, archiveName string) error {
	fi, err := os.Stat(diskPath)
	if err != nil {
		return err
	}
	f, err := os.Open(diskPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	hdr := &tar.Header{
		Name:     archiveName,
		Mode:     0o600,
		Size:     fi.Size(),
		ModTime:  fi.ModTime().UTC(),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

func listAuditSegments(ctx context.Context, auditDir string) ([]string, error) {
	if strings.TrimSpace(auditDir) == "" {
		return nil, nil
	}
	if _, err := os.Stat(auditDir); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var segs []string
	err := filepath.WalkDir(auditDir, func(p string, d fs.DirEntry, werr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if werr != nil {
			if errors.Is(werr, os.ErrNotExist) {
				return nil
			}
			return werr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		rel, err := filepath.Rel(auditDir, p)
		if err != nil {
			return err
		}
		segs = append(segs, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(segs)
	return segs, nil
}

func writeJSONFileAtomic(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	keep = true
	return nil
}

func readManifestFile(path string) (Manifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, fmt.Errorf("backup: parse manifest %s: %w", path, err)
	}
	return m, nil
}

// removeOwnedTree removes files and empty directories bottom-up using single-file os.Remove
// (NEVER calling os.RemoveAll). Used for pruning expired backup sets under $GH/backups/<tier>/
// and as a fallback when no cleanup.Deleter is wired.
func removeOwnedTree(root string) error {
	cleanRoot := filepath.Clean(root)
	if cleanRoot == "" || cleanRoot == "." || cleanRoot == string(filepath.Separator) {
		return fmt.Errorf("backup: refusing to remove unsafe path %q", root)
	}
	var paths []string
	err := filepath.WalkDir(cleanRoot, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			if errors.Is(werr, os.ErrNotExist) {
				return nil
			}
			return werr
		}
		if d.Type()&os.ModeSymlink != 0 {
			paths = append(paths, p)
			return nil
		}
		paths = append(paths, p)
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var firstErr error
	for i := len(paths) - 1; i >= 0; i-- {
		if rerr := os.Remove(paths[i]); rerr != nil && !errors.Is(rerr, os.ErrNotExist) && firstErr == nil {
			firstErr = rerr
		}
	}
	return firstErr
}

// verifyRestoredDir runs full manifest SHA-256 verification, SQLite PRAGMA integrity_check,
// 10-table row count comparison, audit hash-chain verification (DB + segments), and Hermes snapshot check.
func verifyRestoredDir(ctx context.Context, restoredDir string, m Manifest) (checks []targets.CheckResult, auditChecked int64, err error) {
	// 1. Verify SHA-256 of every file listed in manifest.
	for _, mf := range m.Files {
		fp := filepath.Join(restoredDir, filepath.FromSlash(mf.Path))
		gotHash, gotSize, herr := hashFileSHA256(fp)
		if herr != nil {
			checks = append(checks, targets.CheckResult{
				Check:   "checksum:" + mf.Path,
				Status:  targets.CheckFail,
				Message: "missing or unreadable file",
				Detail:  herr.Error(),
			})
			return checks, 0, fmt.Errorf("%w: %s: %v", ErrChecksumMismatch, mf.Path, herr)
		}
		if gotHash != mf.SHA256 || gotSize != mf.Size {
			checks = append(checks, targets.CheckResult{
				Check:   "checksum:" + mf.Path,
				Status:  targets.CheckFail,
				Message: "SHA-256 or size mismatch",
				Detail:  fmt.Sprintf("want sha256=%s size=%d, got sha256=%s size=%d", mf.SHA256, mf.Size, gotHash, gotSize),
			})
			return checks, 0, fmt.Errorf("%w: %s checksum mismatch", ErrChecksumMismatch, mf.Path)
		}
	}
	checks = append(checks, targets.CheckResult{
		Check:   "checksums",
		Status:  targets.CheckPass,
		Message: fmt.Sprintf("verified %d manifest file checksums", len(m.Files)),
	})

	// 2. SQLite PRAGMA integrity_check.
	dbPath := filepath.Join(restoredDir, "guild.db")
	if ierr := verifySQLiteIntegrity(ctx, dbPath); ierr != nil {
		checks = append(checks, targets.CheckResult{
			Check:   "sqlite_integrity",
			Status:  targets.CheckFail,
			Message: "PRAGMA integrity_check failed",
			Detail:  ierr.Error(),
		})
		return checks, 0, ierr
	}
	checks = append(checks, targets.CheckResult{
		Check:   "sqlite_integrity",
		Status:  targets.CheckPass,
		Message: "PRAGMA integrity_check ok",
	})

	// 3. Key table row counts comparison against manifest.
	gotCounts, gotSeq, gotHashHex, cerr := inspectSnapshotDB(ctx, dbPath)
	if cerr != nil {
		checks = append(checks, targets.CheckResult{
			Check:   "table_counts",
			Status:  targets.CheckFail,
			Message: "failed reading table counts",
			Detail:  cerr.Error(),
		})
		return checks, 0, cerr
	}
	for tbl, want := range m.TableCounts {
		if got := gotCounts[tbl]; got != want {
			msg := fmt.Sprintf("table %s count %d != manifest %d", tbl, got, want)
			checks = append(checks, targets.CheckResult{
				Check:   "table_counts",
				Status:  targets.CheckFail,
				Message: msg,
			})
			return checks, 0, fmt.Errorf("%w: %s", ErrRowCountMismatch, msg)
		}
	}
	checks = append(checks, targets.CheckResult{
		Check:   "table_counts",
		Status:  targets.CheckPass,
		Message: fmt.Sprintf("verified %d key table row counts", len(m.TableCounts)),
	})

	// 4. Audit hash-chain verification (DB + extracted segments when present).
	auditOpts := audit.VerifyOptions{}
	restoredAuditDir := filepath.Join(restoredDir, "audit")
	if m.AuditSegCount > 0 {
		auditOpts.AuditDir = restoredAuditDir
		auditOpts.RequireSegments = true
	}
	if m.AuditHeadSeq > 0 && m.AuditHeadHash != "" {
		if hb, derr := hex.DecodeString(m.AuditHeadHash); derr == nil && len(hb) == 32 {
			var head audit.ChainHead
			head.Seq = m.AuditHeadSeq
			copy(head.Hash[:], hb)
			auditOpts.ExpectedHead = &head
		}
	}
	rep, aerr := audit.VerifyDBPath(ctx, dbPath, "", auditOpts)
	if aerr != nil || !rep.OK {
		detail := ""
		if aerr != nil {
			detail = aerr.Error()
		} else if rep.Mismatch != nil {
			detail = fmt.Sprintf("seq %d (%s): %s", rep.Mismatch.Seq, rep.Mismatch.Kind, rep.Mismatch.Detail)
		}
		checks = append(checks, targets.CheckResult{
			Check:   "audit_chain",
			Status:  targets.CheckFail,
			Message: "audit hash-chain verification failed",
			Detail:  detail,
		})
		return checks, rep.Checked, fmt.Errorf("%w: %s", ErrAuditVerifyFailed, detail)
	}
	if m.AuditHeadSeq > 0 && (gotSeq != m.AuditHeadSeq || gotHashHex != m.AuditHeadHash) {
		msg := fmt.Sprintf("audit head mismatch: got seq=%d want seq=%d", gotSeq, m.AuditHeadSeq)
		checks = append(checks, targets.CheckResult{
			Check:   "audit_chain",
			Status:  targets.CheckFail,
			Message: msg,
		})
		return checks, rep.Checked, fmt.Errorf("%w: %s", ErrAuditVerifyFailed, msg)
	}
	checks = append(checks, targets.CheckResult{
		Check:   "audit_chain",
		Status:  targets.CheckPass,
		Message: fmt.Sprintf("verified %d audit records (%d segments)", rep.Checked, rep.SegmentsChecked),
	})

	// 5. Hermes snapshot file count verification (when included in the set).
	if m.HermesFileCount > 0 {
		hermesArchive := filepath.Join(restoredDir, "hermes.tar.gz")
		gotFiles, herr := countTarGzFiles(ctx, hermesArchive)
		if herr != nil || gotFiles != m.HermesFileCount {
			detail := fmt.Sprintf("got %d files, want %d", gotFiles, m.HermesFileCount)
			if herr != nil {
				detail = herr.Error()
			}
			checks = append(checks, targets.CheckResult{
				Check:   "hermes_snapshot",
				Status:  targets.CheckFail,
				Message: "hermes snapshot verification failed",
				Detail:  detail,
			})
			return checks, rep.Checked, fmt.Errorf("%w: hermes snapshot: %s", ErrIntegrityFailed, detail)
		}
		checks = append(checks, targets.CheckResult{
			Check:   "hermes_snapshot",
			Status:  targets.CheckPass,
			Message: fmt.Sprintf("verified hermes snapshot (%d files)", gotFiles),
		})
	}

	return checks, rep.Checked, nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func copyFileAtomic(src, dst string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	keep = true
	return nil
}
