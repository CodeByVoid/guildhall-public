package signer

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const (
	// DefaultCarryOverBytes preserves 4 KiB across stream write chunks to catch secrets
	// split across chunk boundaries (Dev Plan §21.8).
	DefaultCarryOverBytes = 4096

	redactorPlaceholderPrefix = "[redacted:"
	redactorPlaceholderSuffix = "]"
)

// SecretFingerprint is a one-way cryptographic fingerprint of one secret encoding sent over
// the job's private mode-0600 Unix domain socket to the build log redactor (Dev Plan §21.8,
// Master Plan C17 & 22.8). It NEVER contains plaintext secret bytes.
type SecretFingerprint struct {
	CredentialID string `json:"credential_id"` // relative devinfo path, NEVER secret value
	Encoding     string `json:"encoding"`      // raw, trimmed, line, base64, base64_raw, base64url, hex_lower, hex_upper, url, json
	ByteLength   int    `json:"byte_length"`
	SHA256       string `json:"sha256"`        // hex-encoded SHA-256 of the encoded secret form
	RabinKarp64  uint64 `json:"rabin_karp_64"` // keyed 64-bit polynomial rolling hash
}

// RedactorMessage is the JSON envelope exchanged over the private mode-0600 redactor socket.
type RedactorMessage struct {
	Op           string              `json:"op"` // "register" | "clear"
	JobID        string              `json:"job_id"`
	RKKey        uint64              `json:"rk_key,omitempty"`
	Fingerprints []SecretFingerprint `json:"fingerprints,omitempty"`
}

// RedactorAck is the response returned by RedactorSocketServer.
type RedactorAck struct {
	OK    bool   `json:"ok"`
	Count int    `json:"count,omitempty"`
	Error string `json:"error,omitempty"`
}

// NewRabinKarpKey generates a cryptographically random odd non-zero 64-bit per-job rolling hash base.
func NewRabinKarpKey() (uint64, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0, fmt.Errorf("signer: generate rk64 key: %w", err)
	}
	// Ensure odd base >= 257 for good polynomial distribution mod 2^64.
	k := binary.BigEndian.Uint64(b[:]) | 1
	if k < 257 {
		k += 258
	}
	return k, nil
}

// RabinKarp64 computes the polynomial rolling hash of data using base key (mod 2^64).
func RabinKarp64(data []byte, key uint64) uint64 {
	var h uint64
	for _, b := range data {
		h = h*key + uint64(b) + 1
	}
	return h
}

func powUint64(base uint64, exp int) uint64 {
	res := uint64(1)
	b := base
	e := exp
	for e > 0 {
		if e&1 == 1 {
			res *= b
		}
		b *= b
		e >>= 1
	}
	return res
}

// ComputeFingerprints produces one-way (sha256, byte_length, rk64) fingerprints for raw
// and its derived encodings (trimmed, per-line, base64, raw-base64, base64url, hex,
// URL-encoded, JSON-escaped) per Dev Plan §21.8 & Master Plan Part 22.8.
// Values shorter than minLen (default 8) are skipped to avoid false log redaction hits.
func ComputeFingerprints(credID string, raw []byte, minLen int, rkKey uint64) []SecretFingerprint {
	if minLen <= 0 {
		minLen = DefaultMinHashLen
	}
	if rkKey == 0 {
		rkKey = 0x9e3779b97f4a7c15
	}
	if len(raw) == 0 {
		return nil
	}

	type dedupeKey struct {
		length int
		sha    string
	}
	seen := make(map[dedupeKey]struct{})
	var out []SecretFingerprint

	add := func(encoding string, variant []byte) {
		if len(variant) < minLen {
			return
		}
		sum := sha256.Sum256(variant)
		sumHex := hex.EncodeToString(sum[:])
		dk := dedupeKey{length: len(variant), sha: sumHex}
		if _, dup := seen[dk]; dup {
			return
		}
		seen[dk] = struct{}{}
		out = append(out, SecretFingerprint{
			CredentialID: credID,
			Encoding:     encoding,
			ByteLength:   len(variant),
			SHA256:       sumHex,
			RabinKarp64:  RabinKarp64(variant, rkKey),
		})
	}

	addForms := func(prefix string, val []byte) {
		if len(val) < minLen {
			return
		}
		add(prefix+"raw", val)

		b64Std := make([]byte, base64.StdEncoding.EncodedLen(len(val)))
		base64.StdEncoding.Encode(b64Std, val)
		add(prefix+"base64", b64Std)
		secrets.ZeroBytes(b64Std)

		b64Raw := make([]byte, base64.RawStdEncoding.EncodedLen(len(val)))
		base64.RawStdEncoding.Encode(b64Raw, val)
		add(prefix+"base64_raw", b64Raw)
		secrets.ZeroBytes(b64Raw)

		b64URL := make([]byte, base64.RawURLEncoding.EncodedLen(len(val)))
		base64.RawURLEncoding.Encode(b64URL, val)
		add(prefix+"base64url", b64URL)
		secrets.ZeroBytes(b64URL)

		hexLow := make([]byte, hex.EncodedLen(len(val)))
		hex.Encode(hexLow, val)
		add(prefix+"hex_lower", hexLow)
		hexUp := bytes.ToUpper(hexLow)
		add(prefix+"hex_upper", hexUp)
		secrets.ZeroBytes(hexLow)
		secrets.ZeroBytes(hexUp)

		urlEsc := []byte(url.QueryEscape(string(val)))
		add(prefix+"url", urlEsc)
		secrets.ZeroBytes(urlEsc)

		if jBytes, err := json.Marshal(string(val)); err == nil && len(jBytes) >= 2 {
			inner := jBytes[1 : len(jBytes)-1]
			add(prefix+"json", inner)
			secrets.ZeroBytes(jBytes)
		}
	}

	addForms("", raw)

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) >= minLen && !bytes.Equal(trimmed, raw) {
		addForms("trimmed_", trimmed)
	}

	// Multi-line secrets (e.g. PEM private keys): fingerprint each non-header body line.
	if bytes.ContainsRune(raw, '\n') {
		for _, line := range bytes.Split(raw, []byte("\n")) {
			lt := bytes.TrimSpace(line)
			if len(lt) < minLen || bytes.HasPrefix(lt, []byte("-----")) {
				continue
			}
			addForms("line_", lt)
		}
	}

	return out
}

// Layer 3 pattern rules (Dev Plan §21.8, Master Plan Part 22.8).
var (
	rePatternPEM        = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	rePatternAgeSecret  = regexp.MustCompile(`AGE-SECRET-KEY-1[0-9A-Z]{58}`)
	rePatternMatchPwd   = regexp.MustCompile(`(MATCH_PASSWORD\s*=\s*)([^\s'"]+)`)
	rePatternStorePwd   = regexp.MustCompile(`((?:storePassword|keyPassword)\s*=\s*)([^\s'"]+)`)
	rePatternStorepass  = regexp.MustCompile(`(-storepass\s+)([^\s'"]+)`)
	rePatternSigntoolPW = regexp.MustCompile(`(signtool(?:\.exe)?\b[^\n]*?\s+/p\s+)([^\s'"]+)`)
	rePatternPFXPWEnv   = regexp.MustCompile(`(GUILD_PFX_PW\s*=\s*)([^\s'"]+)`)
	rePatternPrivateKey = regexp.MustCompile(`("private_key"\s*:\s*")([^"]+)(")`)
)

type jobScrubSet struct {
	rkKey      uint64
	byLen      map[int]map[uint64][]SecretFingerprint
	lengths    []int // sorted descending so longest matches replace first
	totalCount int
}

// LogScrubber scrubs build logs using Layer 2 exact Rabin-Karp + SHA-256 fingerprints
// (never holding plaintext secrets!) and Layer 3 pattern rules (Dev Plan §21.8).
type LogScrubber struct {
	mu             sync.RWMutex
	jobs           map[string]*jobScrubSet
	redactionCount int64
}

// NewLogScrubber creates an empty LogScrubber.
func NewLogScrubber() *LogScrubber {
	return &LogScrubber{
		jobs: make(map[string]*jobScrubSet),
	}
}

// RegisterFingerprints installs or appends secret fingerprints for jobID.
func (s *LogScrubber) RegisterFingerprints(jobID string, rkKey uint64, fps []SecretFingerprint) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	set, ok := s.jobs[jobID]
	if !ok || (rkKey != 0 && set.rkKey != rkKey) {
		set = &jobScrubSet{
			rkKey: rkKey,
			byLen: make(map[int]map[uint64][]SecretFingerprint),
		}
		s.jobs[jobID] = set
	}
	if set.rkKey == 0 {
		set.rkKey = rkKey
	}

	added := 0
	for _, fp := range fps {
		if fp.ByteLength <= 0 || len(fp.SHA256) != 64 {
			continue
		}
		byHash, exists := set.byLen[fp.ByteLength]
		if !exists {
			byHash = make(map[uint64][]SecretFingerprint)
			set.byLen[fp.ByteLength] = byHash
		}
		byHash[fp.RabinKarp64] = append(byHash[fp.RabinKarp64], fp)
		set.totalCount++
		added++
	}

	lengths := make([]int, 0, len(set.byLen))
	for l := range set.byLen {
		lengths = append(lengths, l)
	}
	// Longest first so full values match before shorter substrings.
	sort.Slice(lengths, func(i, j int) bool { return lengths[i] > lengths[j] })
	set.lengths = lengths
	return added
}

// ClearJob drops all registered fingerprints for jobID (called during cleanup).
func (s *LogScrubber) ClearJob(jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.jobs, jobID)
}

// FingerprintCount returns the number of registered fingerprints for jobID.
func (s *LogScrubber) FingerprintCount(jobID string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if set, ok := s.jobs[jobID]; ok {
		return set.totalCount
	}
	return 0
}

// RedactionCount returns total replacements performed across all scrubbed chunks.
func (s *LogScrubber) RedactionCount() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.redactionCount
}

// Scrub scrubs data for jobID using exact Layer 2 fingerprints and Layer 3 pattern rules.
func (s *LogScrubber) Scrub(jobID string, data []byte) []byte {
	if len(data) == 0 {
		return data
	}

	s.mu.RLock()
	set := s.jobs[jobID]
	s.mu.RUnlock()

	out := make([]byte, len(data))
	copy(out, data)

	var hits int64
	if set != nil {
		out, hits = scrubExactFingerprints(out, set)
	}

	// Layer 3 pattern rules (defense in depth).
	var patHits int64
	out, patHits = scrubPatternRules(out)
	hits += patHits

	if hits > 0 {
		s.mu.Lock()
		s.redactionCount += hits
		s.mu.Unlock()
	}
	return out
}

func scrubExactFingerprints(data []byte, set *jobScrubSet) ([]byte, int64) {
	cur := data
	var hits int64
	key := set.rkKey

	for _, L := range set.lengths {
		if len(cur) < L {
			continue
		}
		bucket := set.byLen[L]
		if len(bucket) == 0 {
			continue
		}

		highestPow := powUint64(key, L-1)
		var rolling uint64
		for i := 0; i < L; i++ {
			rolling = rolling*key + uint64(cur[i]) + 1
		}

		var rebuilt bytes.Buffer
		lastCopied := 0
		matchedAny := false

		for i := 0; i <= len(cur)-L; {
			cands, ok := bucket[rolling]
			if ok {
				window := cur[i : i+L]
				sum := sha256.Sum256(window)
				sumHex := hex.EncodeToString(sum[:])
				var matchedCred string
				for _, c := range cands {
					if c.SHA256 == sumHex {
						matchedCred = c.CredentialID
						break
					}
				}
				if matchedCred != "" {
					if !matchedAny {
						rebuilt.Grow(len(cur))
						matchedAny = true
					}
					rebuilt.Write(cur[lastCopied:i])
					rebuilt.WriteString(redactorPlaceholderPrefix)
					rebuilt.WriteString(matchedCred)
					rebuilt.WriteString(redactorPlaceholderSuffix)
					hits++
					i += L
					lastCopied = i
					if i <= len(cur)-L {
						rolling = 0
						for j := 0; j < L; j++ {
							rolling = rolling*key + uint64(cur[i+j]) + 1
						}
					}
					continue
				}
			}

			if i < len(cur)-L {
				outByte := uint64(cur[i]) + 1
				inByte := uint64(cur[i+L]) + 1
				rolling = (rolling-outByte*highestPow)*key + inByte
			}
			i++
		}

		if matchedAny {
			rebuilt.Write(cur[lastCopied:])
			cur = rebuilt.Bytes()
		}
	}
	return cur, hits
}

func scrubPatternRules(data []byte) ([]byte, int64) {
	var hits int64
	out := data
	if bytes.Contains(out, []byte("PRIVATE KEY")) {
		next := rePatternPEM.ReplaceAll(out, []byte("[redacted:private_key]"))
		if !bytes.Equal(next, out) {
			hits++
			out = next
		}
	}
	if bytes.Contains(out, []byte("AGE-SECRET-KEY-1")) {
		next := rePatternAgeSecret.ReplaceAll(out, []byte("[redacted:age_identity]"))
		if !bytes.Equal(next, out) {
			hits++
			out = next
		}
	}
	if bytes.Contains(out, []byte("MATCH_PASSWORD")) {
		next := rePatternMatchPwd.ReplaceAll(out, []byte("${1}[redacted:signing]"))
		if !bytes.Equal(next, out) {
			hits++
			out = next
		}
	}
	if bytes.Contains(out, []byte("storePassword")) || bytes.Contains(out, []byte("keyPassword")) {
		next := rePatternStorePwd.ReplaceAll(out, []byte("${1}[redacted:signing]"))
		if !bytes.Equal(next, out) {
			hits++
			out = next
		}
	}
	if bytes.Contains(out, []byte("-storepass")) {
		next := rePatternStorepass.ReplaceAll(out, []byte("${1}[redacted:signing]"))
		if !bytes.Equal(next, out) {
			hits++
			out = next
		}
	}
	if bytes.Contains(out, []byte("signtool")) && bytes.Contains(out, []byte("/p")) {
		next := rePatternSigntoolPW.ReplaceAll(out, []byte("${1}[redacted:signing]"))
		if !bytes.Equal(next, out) {
			hits++
			out = next
		}
	}
	if bytes.Contains(out, []byte("GUILD_PFX_PW")) {
		next := rePatternPFXPWEnv.ReplaceAll(out, []byte("${1}[redacted:signing]"))
		if !bytes.Equal(next, out) {
			hits++
			out = next
		}
	}
	if bytes.Contains(out, []byte(`"private_key"`)) {
		next := rePatternPrivateKey.ReplaceAll(out, []byte("${1}[redacted:private_key]${3}"))
		if !bytes.Equal(next, out) {
			hits++
			out = next
		}
	}
	return out, hits
}

// ScrubWriter wraps an io.Writer (such as a job log file under `logs/`) and scrubs every
// written chunk with a 4 KiB carry-over window so secrets split across chunk boundaries
// never reach the underlying log sink (Dev Plan §21.8).
type ScrubWriter struct {
	mu        sync.Mutex
	scrubber  *LogScrubber
	jobID     string
	dst       io.Writer
	carrySize int
	pending   []byte
}

// NewScrubWriter creates a streaming ScrubWriter for jobID writing scrubbed output to dst.
func NewScrubWriter(dst io.Writer, scrubber *LogScrubber, jobID string) *ScrubWriter {
	return &ScrubWriter{
		scrubber:  scrubber,
		jobID:     jobID,
		dst:       dst,
		carrySize: DefaultCarryOverBytes,
	}
}

// Write appends p, scrubs the combined buffer, flushes everything except the trailing carry-over
// window to dst, and retains the carry-over bytes for boundary safety.
func (w *ScrubWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if len(p) == 0 {
		return 0, nil
	}
	combined := append(w.pending, p...)
	scrubbed := w.scrubber.Scrub(w.jobID, combined)

	if len(scrubbed) <= w.carrySize {
		w.pending = scrubbed
		return len(p), nil
	}
	flushLen := len(scrubbed) - w.carrySize
	if _, err := w.dst.Write(scrubbed[:flushLen]); err != nil {
		return 0, err
	}
	tail := make([]byte, w.carrySize)
	copy(tail, scrubbed[flushLen:])
	w.pending = tail
	return len(p), nil
}

// Flush scrubs and writes all remaining buffered bytes to dst.
func (w *ScrubWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) == 0 {
		return nil
	}
	scrubbed := w.scrubber.Scrub(w.jobID, w.pending)
	w.pending = nil
	_, err := w.dst.Write(scrubbed)
	return err
}

// RedactorSocketServer listens on a private mode-0600 Unix domain socket to receive
// secret fingerprints from `guild-signer prepare` and load them into a LogScrubber.
type RedactorSocketServer struct {
	path     string
	listener net.Listener
	scrubber *LogScrubber

	closeOnce sync.Once
	wg        sync.WaitGroup
}

// ListenRedactorSocket starts a mode-0600 Unix domain socket server at socketPath.
func ListenRedactorSocket(socketPath string, scrubber *LogScrubber) (*RedactorSocketServer, error) {
	if strings.TrimSpace(socketPath) == "" {
		return nil, wrapWireError(ErrInvalidArgument, "redactor socket path is required", nil)
	}
	if scrubber == nil {
		scrubber = NewLogScrubber()
	}
	clean := filepath.Clean(socketPath)
	if err := os.MkdirAll(filepath.Dir(clean), 0o700); err != nil {
		return nil, fmt.Errorf("signer: create redactor socket dir: %w", err)
	}
	if info, err := os.Lstat(clean); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("signer: redactor socket path %s exists and is not a Unix socket", clean)
		}
		if err := os.Remove(clean); err != nil {
			return nil, fmt.Errorf("signer: remove stale redactor socket %s: %w", clean, err)
		}
	}

	ln, err := net.Listen("unix", clean)
	if err != nil {
		return nil, fmt.Errorf("signer: listen redactor socket %s: %w", clean, err)
	}
	if err := os.Chmod(clean, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(clean)
		return nil, fmt.Errorf("signer: chmod 0600 redactor socket %s: %w", clean, err)
	}

	srv := &RedactorSocketServer{
		path:     clean,
		listener: ln,
		scrubber: scrubber,
	}
	srv.wg.Add(1)
	go srv.acceptLoop()
	return srv, nil
}

// Path returns the bound Unix socket path.
func (s *RedactorSocketServer) Path() string { return s.path }

// Scrubber returns the server's LogScrubber.
func (s *RedactorSocketServer) Scrubber() *LogScrubber { return s.scrubber }

func (s *RedactorSocketServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer func() { _ = c.Close() }()
			s.handleConn(c)
		}(conn)
	}
}

func (s *RedactorSocketServer) handleConn(c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))
	dec := json.NewDecoder(io.LimitReader(c, 4<<20))
	enc := json.NewEncoder(c)

	var msg RedactorMessage
	if err := dec.Decode(&msg); err != nil {
		_ = enc.Encode(RedactorAck{OK: false, Error: "invalid json payload"})
		return
	}
	if err := ValidateJobID(msg.JobID); err != nil {
		_ = enc.Encode(RedactorAck{OK: false, Error: "invalid job_id"})
		return
	}

	switch msg.Op {
	case "", "register":
		n := s.scrubber.RegisterFingerprints(msg.JobID, msg.RKKey, msg.Fingerprints)
		_ = enc.Encode(RedactorAck{OK: true, Count: n})
	case "clear":
		s.scrubber.ClearJob(msg.JobID)
		_ = enc.Encode(RedactorAck{OK: true})
	default:
		_ = enc.Encode(RedactorAck{OK: false, Error: "unknown op"})
	}
}

// Close shuts down the Unix socket listener and removes the socket file.
func (s *RedactorSocketServer) Close() error {
	var retErr error
	s.closeOnce.Do(func() {
		if err := s.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			retErr = errors.Join(retErr, err)
		}
		s.wg.Wait()
		if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			retErr = errors.Join(retErr, err)
		}
	})
	return retErr
}

// SendRedactorFingerprints transmits one-way secret fingerprints (NEVER plaintext!) to the
// job's private mode-0600 Unix domain socket. It refuses sockets accessible to group or others.
func SendRedactorFingerprints(ctx context.Context, socketPath string, jobID string, rkKey uint64, fps []SecretFingerprint) error {
	return sendRedactorMessage(ctx, socketPath, RedactorMessage{
		Op:           "register",
		JobID:        jobID,
		RKKey:        rkKey,
		Fingerprints: fps,
	})
}

// SendRedactorClear notifies the build log redactor to drop fingerprints for jobID.
func SendRedactorClear(ctx context.Context, socketPath string, jobID string) error {
	return sendRedactorMessage(ctx, socketPath, RedactorMessage{
		Op:    "clear",
		JobID: jobID,
	})
}

func sendRedactorMessage(ctx context.Context, socketPath string, msg RedactorMessage) error {
	clean := filepath.Clean(strings.TrimSpace(socketPath))
	if clean == "" || clean == "." {
		return wrapWireError(ErrInvalidArgument, "redactor socket path is empty", nil)
	}
	info, err := os.Lstat(clean)
	if err != nil {
		return fmt.Errorf("signer: stat redactor socket %s: %w", clean, err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("signer: %s is not a Unix domain socket", clean)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("signer: refusing insecure redactor socket %s with mode %04o (want 0600)", clean, info.Mode().Perm())
	}

	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", clean)
	if err != nil {
		return fmt.Errorf("signer: dial redactor socket %s: %w", clean, err)
	}
	defer func() { _ = conn.Close() }()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	}

	if err := json.NewEncoder(conn).Encode(msg); err != nil {
		return fmt.Errorf("signer: send redactor message: %w", err)
	}
	var ack RedactorAck
	if err := json.NewDecoder(io.LimitReader(conn, 64*1024)).Decode(&ack); err != nil {
		return fmt.Errorf("signer: read redactor ack: %w", err)
	}
	if !ack.OK {
		return fmt.Errorf("signer: redactor rejected payload: %s", ack.Error)
	}
	return nil
}
