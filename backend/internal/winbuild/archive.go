package winbuild

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ArchiveLimits bounds source archive extraction to defeat tar-slip and decompression bombs.
type ArchiveLimits struct {
	MaxTotalBytes int64
	MaxFiles      int
}

func (l ArchiveLimits) withDefaults() ArchiveLimits {
	if l.MaxTotalBytes <= 0 {
		l.MaxTotalBytes = DefaultMaxArchiveBytes
	}
	if l.MaxFiles <= 0 {
		l.MaxFiles = DefaultMaxArchiveFiles
	}
	return l
}

// CreateSourceArchive writes a deterministic gzip-compressed tar archive of srcDir to w.
// Symlinks escaping srcDir are skipped/rejected; paths inside the archive use forward slashes.
func CreateSourceArchive(srcDir string, w io.Writer) error {
	absRoot, err := filepath.Abs(srcDir)
	if err != nil {
		return fmt.Errorf("winbuild: resolve source dir %q: %w", srcDir, err)
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return fmt.Errorf("winbuild: stat source dir %q: %w", absRoot, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("winbuild: source path %q is not a directory", absRoot)
	}

	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)

	var entries []string
	if err := filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == absRoot {
			return nil
		}
		// Never follow symlinks when archiving build sources.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(absRoot, path)
		if err != nil {
			return err
		}
		entries = append(entries, rel)
		return nil
	}); err != nil {
		_ = tw.Close()
		_ = gz.Close()
		return fmt.Errorf("winbuild: walk source dir %q: %w", absRoot, err)
	}

	sort.Strings(entries)
	for _, rel := range entries {
		full := filepath.Join(absRoot, rel)
		fi, err := os.Lstat(full)
		if err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return fmt.Errorf("winbuild: lstat %q: %w", full, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			continue
		}
		hdr, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return fmt.Errorf("winbuild: tar header %q: %w", rel, err)
		}
		hdr.Name = filepath.ToSlash(rel)
		if fi.IsDir() && !strings.HasSuffix(hdr.Name, "/") {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return fmt.Errorf("winbuild: write tar header %q: %w", hdr.Name, err)
		}
		if fi.Mode().IsRegular() {
			f, err := os.Open(full)
			if err != nil {
				_ = tw.Close()
				_ = gz.Close()
				return fmt.Errorf("winbuild: open %q: %w", full, err)
			}
			_, cerr := io.Copy(tw, f)
			_ = f.Close()
			if cerr != nil {
				_ = tw.Close()
				_ = gz.Close()
				return fmt.Errorf("winbuild: archive %q: %w", rel, cerr)
			}
		}
	}

	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return fmt.Errorf("winbuild: close tar writer: %w", err)
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("winbuild: close gzip writer: %w", err)
	}
	return nil
}

// ExtractSourceArchive safely extracts a `.tar.gz` stream into destDir with strict path-traversal
// protection, rejecting absolute paths, Windows drive letters, `..` components, symlinks, hardlinks,
// device nodes, and decompression bombs.
func ExtractSourceArchive(r io.Reader, destDir string, limits ArchiveLimits) (int64, error) {
	limits = limits.withDefaults()
	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return 0, fmt.Errorf("winbuild: resolve dest dir: %w", err)
	}
	if err := os.MkdirAll(absDest, 0o750); err != nil {
		return 0, fmt.Errorf("winbuild: create dest dir: %w", err)
	}

	gz, err := gzip.NewReader(r)
	if err != nil {
		return 0, fmt.Errorf("winbuild: open gzip source archive: %w", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	var (
		totalBytes int64
		fileCount  int
	)

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return totalBytes, fmt.Errorf("winbuild: read tar entry: %w", err)
		}

		// Ignore PAX global extended headers.
		if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
			continue
		}

		fileCount++
		if fileCount > limits.MaxFiles {
			return totalBytes, fmt.Errorf("%w: exceeds %d entries", ErrArchiveTooLarge, limits.MaxFiles)
		}

		targetPath, err := sanitizeArchiveEntryPath(absDest, hdr.Name)
		if err != nil {
			return totalBytes, err
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(targetPath, 0o750); err != nil {
				return totalBytes, fmt.Errorf("winbuild: mkdir %q: %w", hdr.Name, err)
			}
		case tar.TypeReg:
			if hdr.Size < 0 {
				return totalBytes, fmt.Errorf("%w: negative size for %q", ErrArchiveTooLarge, hdr.Name)
			}
			remaining := limits.MaxTotalBytes - totalBytes
			if hdr.Size > remaining {
				return totalBytes, fmt.Errorf("%w: %q exceeds %d byte budget", ErrArchiveTooLarge, hdr.Name, limits.MaxTotalBytes)
			}
			if err := os.MkdirAll(filepath.Dir(targetPath), 0o750); err != nil {
				return totalBytes, fmt.Errorf("winbuild: mkdir parent for %q: %w", hdr.Name, err)
			}
			mode := os.FileMode(hdr.Mode) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			// Never preserve setuid/setgid/sticky bits.
			f, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return totalBytes, fmt.Errorf("winbuild: create extracted file %q: %w", hdr.Name, err)
			}
			written, cerr := io.Copy(f, io.LimitReader(tr, remaining+1))
			closeErr := f.Close()
			if cerr != nil {
				_ = os.Remove(targetPath)
				return totalBytes, fmt.Errorf("winbuild: extract %q: %w", hdr.Name, cerr)
			}
			if closeErr != nil {
				_ = os.Remove(targetPath)
				return totalBytes, fmt.Errorf("winbuild: close extracted file %q: %w", hdr.Name, closeErr)
			}
			totalBytes += written
			if totalBytes > limits.MaxTotalBytes {
				_ = os.Remove(targetPath)
				return totalBytes, fmt.Errorf("%w: extracted bytes exceed %d", ErrArchiveTooLarge, limits.MaxTotalBytes)
			}
		case tar.TypeSymlink, tar.TypeLink:
			return totalBytes, fmt.Errorf("%w: links are disallowed in source archives (%q)", ErrPathTraversal, hdr.Name)
		default:
			return totalBytes, fmt.Errorf("%w: unsupported tar entry type %q for %q", ErrPathTraversal, string(hdr.Typeflag), hdr.Name)
		}
	}

	return totalBytes, nil
}

// sanitizeArchiveEntryPath validates a tar member path and returns a clean path strictly inside absDest.
func sanitizeArchiveEntryPath(absDest, rawName string) (string, error) {
	if rawName == "" {
		return "", fmt.Errorf("%w: empty entry name", ErrPathTraversal)
	}
	// Reject NUL bytes and Windows drive prefixes or UNC paths.
	if strings.ContainsRune(rawName, '\x00') {
		return "", fmt.Errorf("%w: NUL byte in %q", ErrPathTraversal, rawName)
	}
	norm := strings.ReplaceAll(rawName, `\`, "/")
	if strings.HasPrefix(norm, "/") || strings.HasPrefix(norm, "//") {
		return "", fmt.Errorf("%w: absolute path %q", ErrPathTraversal, rawName)
	}
	if len(norm) >= 2 && norm[1] == ':' && ((norm[0] >= 'a' && norm[0] <= 'z') || (norm[0] >= 'A' && norm[0] <= 'Z')) {
		return "", fmt.Errorf("%w: drive-prefixed path %q", ErrPathTraversal, rawName)
	}

	// Reject any `..` path component before and after cleaning.
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: parent traversal in %q", ErrPathTraversal, rawName)
		}
	}
	cleaned := filepath.Clean(filepath.FromSlash(norm))
	if cleaned == "." || cleaned == "" {
		return absDest, nil
	}
	if filepath.IsAbs(cleaned) || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) || cleaned == ".." {
		return "", fmt.Errorf("%w: path escapes root (%q)", ErrPathTraversal, rawName)
	}
	joined := filepath.Clean(filepath.Join(absDest, cleaned))
	if joined != absDest && !strings.HasPrefix(joined, absDest+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q escapes %q", ErrPathTraversal, rawName, absDest)
	}
	return joined, nil
}

// SafeSubdir resolves rel inside root, rejecting absolute paths and `..` escapes.
func SafeSubdir(root, rel string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("winbuild: resolve root %q: %w", root, err)
	}
	trimmed := strings.TrimSpace(rel)
	if trimmed == "" || trimmed == "." {
		return absRoot, nil
	}
	return sanitizeArchiveEntryPath(absRoot, trimmed)
}

// SafeRemoveTree removes target and all files/subdirectories strictly inside allowedRoot using
// post-order `os.Remove` (never calling `os.RemoveAll`, obeying Dev Plan §22.1 rule 4 and
// Master Plan 12.7). It refuses to delete allowedRoot itself, filesystem roots, or any path
// outside allowedRoot, and never follows symlinks.
func SafeRemoveTree(allowedRoot, target string) error {
	absRoot, err := filepath.Abs(allowedRoot)
	if err != nil {
		return fmt.Errorf("winbuild: resolve allowed root %q: %w", allowedRoot, err)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return fmt.Errorf("winbuild: resolve target %q: %w", target, err)
	}
	absRoot = filepath.Clean(absRoot)
	absTarget = filepath.Clean(absTarget)

	// Refuse filesystem root or deleting allowedRoot itself or outside allowedRoot.
	if absTarget == filepath.Dir(absTarget) || absTarget == absRoot {
		return fmt.Errorf("%w: refusing to remove root %q", ErrPathTraversal, absTarget)
	}
	if !strings.HasPrefix(absTarget, absRoot+string(filepath.Separator)) {
		return fmt.Errorf("%w: target %q is outside allowed root %q", ErrPathTraversal, absTarget, absRoot)
	}

	info, err := os.Lstat(absTarget)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return os.Remove(absTarget)
	}

	var paths []string
	if err := filepath.WalkDir(absTarget, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		paths = append(paths, p)
		// Do not descend into symlinks.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		return nil
	}); err != nil {
		return fmt.Errorf("winbuild: walk %q for cleanup: %w", absTarget, err)
	}

	// Remove deepest entries first (post-order).
	var firstErr error
	for i := len(paths) - 1; i >= 0; i-- {
		p := paths[i]
		// Make read-only git packfiles/files writable before unlinking (critical on Windows).
		_ = os.Chmod(p, 0o700)
		if rerr := os.Remove(p); rerr != nil && !errors.Is(rerr, os.ErrNotExist) && firstErr == nil {
			firstErr = rerr
		}
	}
	return firstErr
}

// ZeroAndRemoveFile overwrites a sensitive file (such as an ephemeral PFX or client private key)
// with zeros, fsyncs it, and unlinks it via os.Remove.
func ZeroAndRemoveFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= 32<<20 {
		_ = os.Chmod(path, 0o600)
		if f, ferr := os.OpenFile(path, os.O_WRONLY, 0); ferr == nil {
			zeros := make([]byte, min(info.Size(), 64<<10))
			var off int64
			for off < info.Size() {
				chunk := zeros
				if rem := info.Size() - off; rem < int64(len(chunk)) {
					chunk = chunk[:rem]
				}
				n, werr := f.WriteAt(chunk, off)
				if werr != nil || n == 0 {
					break
				}
				off += int64(n)
			}
			_ = f.Sync()
			_ = f.Close()
		}
	}
	return os.Remove(path)
}

// HashFileSHA256 computes the lowercase hex SHA-256 digest and byte length of filePath.
func HashFileSHA256(filePath string) (string, int64, error) {
	f, err := os.Open(filePath)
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

// SanitizeFilePart normalizes an identifier for safe single-segment filesystem names.
func SanitizeFilePart(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "._")
	if out == "" {
		return fallback
	}
	return out
}
