package targets

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// S3Options configures S3Driver.
type S3Options struct {
	// HTTPClient overrides the default HTTP client (useful for custom TLS or test transports).
	HTTPClient *http.Client
	LookupHost LookupHostFunc
	Dial       DialFunc
	Now        func() time.Time
}

// S3Driver implements off-site backup storage against any S3-compatible endpoint using
// pure-Go AWS Signature Version 4 (R41, Master Plan C22).
type S3Driver struct {
	client     *http.Client
	lookupHost LookupHostFunc
	dial       DialFunc
	now        func() time.Time
}

// NewS3Driver creates an S3Driver.
func NewS3Driver(opts S3Options) *S3Driver {
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
				TLSHandshakeTimeout: 10 * time.Second,
				MaxIdleConns:        16,
				IdleConnTimeout:     60 * time.Second,
			},
		}
	}
	lookup := opts.LookupHost
	if lookup == nil {
		lookup = net.DefaultResolver.LookupHost
	}
	dial := opts.Dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &S3Driver{
		client:     client,
		lookupHost: lookup,
		dial:       dial,
		now:        nowFn,
	}
}

// Kind returns KindS3.
func (*S3Driver) Kind() Kind { return KindS3 }

func s3Region(cfg S3Config) string {
	r := strings.TrimSpace(cfg.Region)
	if r == "" {
		return "us-east-1"
	}
	return r
}

func usePathStyle(cfg S3Config, ep *url.URL) bool {
	if cfg.PathStyle {
		return true
	}
	host := ep.Hostname()
	if host == "localhost" || net.ParseIP(host) != nil {
		return true
	}
	// Local/custom port S3-compatible servers (MinIO, httptest.Server) expect path-style.
	if ep.Port() != "" && ep.Port() != "443" && ep.Port() != "80" {
		return true
	}
	return false
}

func (d *S3Driver) fullObjectKey(spec TargetSpec, cfg S3Config, key string) (string, error) {
	ck, err := cleanObjectKey(key)
	if err != nil {
		return "", err
	}
	parts := make([]string, 0, 3)
	if p := strings.Trim(strings.TrimSpace(cfg.Prefix), "/"); p != "" {
		parts = append(parts, p)
	}
	parts = append(parts, hubNamespace(spec.HubID), ck)
	return strings.Join(parts, "/"), nil
}

func (d *S3Driver) namespacePrefix(spec TargetSpec, cfg S3Config) string {
	parts := make([]string, 0, 2)
	if p := strings.Trim(strings.TrimSpace(cfg.Prefix), "/"); p != "" {
		parts = append(parts, p)
	}
	parts = append(parts, hubNamespace(spec.HubID))
	return strings.Join(parts, "/") + "/"
}

func (d *S3Driver) buildURL(cfg S3Config, objectKey string, query url.Values) (string, string, error) {
	ep, err := url.Parse(strings.TrimSpace(cfg.Endpoint))
	if err != nil {
		return "", "", fmt.Errorf("%w: parse s3 endpoint: %v", ErrInvalidConfig, err)
	}
	basePath := strings.TrimRight(ep.Path, "/")
	var reqURL url.URL
	reqURL.Scheme = ep.Scheme
	if usePathStyle(cfg, ep) {
		reqURL.Host = ep.Host
		if objectKey == "" {
			reqURL.Path = basePath + "/" + cfg.Bucket
		} else {
			reqURL.Path = basePath + "/" + cfg.Bucket + "/" + objectKey
		}
	} else {
		reqURL.Host = cfg.Bucket + "." + ep.Host
		if objectKey == "" {
			reqURL.Path = "/"
		} else {
			reqURL.Path = "/" + objectKey
		}
	}
	if len(query) > 0 {
		reqURL.RawQuery = encodeCanonicalQuery(query)
	}
	return reqURL.String(), reqURL.Host, nil
}

func (d *S3Driver) newSignedRequest(
	ctx context.Context,
	cfg S3Config,
	creds Credentials,
	method string,
	objectKey string,
	query url.Values,
	body io.Reader,
	contentLength int64,
) (*http.Request, error) {
	if creds.Value.IsEmpty() {
		return nil, fmt.Errorf("%w: s3 secret access key is required", ErrSecretRequired)
	}
	rawURL, host, err := d.buildURL(cfg, objectKey, query)
	if err != nil {
		return nil, err
	}

	payloadHash, preparedBody, resolvedLen, err := prepareS3Payload(body, contentLength)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, method, rawURL, preparedBody)
	if err != nil {
		return nil, fmt.Errorf("targets: s3 request: %w", err)
	}
	req.Host = host
	if resolvedLen >= 0 {
		req.ContentLength = resolvedLen
	}

	now := d.now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	region := s3Region(cfg)

	req.Header.Set("Host", host)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	canonicalURI := canonicalS3Path(req.URL.Path)
	canonicalQuery := encodeCanonicalQuery(query)
	canonicalHeaders := fmt.Sprintf("host:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n",
		strings.ToLower(host), payloadHash, amzDate)
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"

	canonicalReq := strings.Join([]string{
		method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	crSum := sha256.Sum256([]byte(canonicalReq))
	credentialScope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, region)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		hex.EncodeToString(crSum[:]),
	}, "\n")

	signingKey := deriveSigV4Key(creds.Value.Value(), dateStamp, region, "s3")
	sig := hex.EncodeToString(hmacSHA256(signingKey, []byte(stringToSign)))

	authHeader := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		cfg.AccessKeyID, credentialScope, signedHeaders, sig)
	req.Header.Set("Authorization", authHeader)
	return req, nil
}

func prepareS3Payload(body io.Reader, contentLength int64) (payloadHash string, out io.Reader, resolvedLen int64, err error) {
	if body == nil {
		empty := sha256.Sum256(nil)
		return hex.EncodeToString(empty[:]), nil, 0, nil
	}
	if rs, ok := body.(io.ReadSeeker); ok {
		start, serr := rs.Seek(0, io.SeekCurrent)
		if serr == nil {
			h := sha256.New()
			n, cerr := io.Copy(h, rs)
			if cerr != nil {
				return "", nil, 0, fmt.Errorf("targets: hash s3 payload: %w", cerr)
			}
			if _, rerr := rs.Seek(start, io.SeekStart); rerr != nil {
				return "", nil, 0, fmt.Errorf("targets: rewind s3 payload: %w", rerr)
			}
			return hex.EncodeToString(h.Sum(nil)), rs, n, nil
		}
	}
	// Non-seekable stream: stream directly with UNSIGNED-PAYLOAD to stay within the lean memory budget.
	return "UNSIGNED-PAYLOAD", body, contentLength, nil
}

func deriveSigV4Key(secretKey, dateStamp, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secretKey), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte(service))
	return hmacSHA256(kService, []byte("aws4_request"))
}

func hmacSHA256(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write(data)
	return m.Sum(nil)
}

func canonicalS3Path(p string) string {
	if p == "" {
		return "/"
	}
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = awsURIEncode(s)
	}
	out := strings.Join(segs, "/")
	if !strings.HasPrefix(out, "/") {
		out = "/" + out
	}
	return out
}

func encodeCanonicalQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		ek := awsURIEncode(k)
		for _, v := range vals {
			parts = append(parts, ek+"="+awsURIEncode(v))
		}
	}
	return strings.Join(parts, "&")
}

func awsURIEncode(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func classifyS3HTTPError(op string, resp *http.Response, creds Credentials) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	msg := creds.Scrub(strings.TrimSpace(string(raw)))
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%w: s3 %s returned HTTP %d: %s", ErrAuthFailed, op, resp.StatusCode, msg)
	case http.StatusNotFound:
		return fmt.Errorf("%w: s3 %s returned HTTP 404: %s", ErrNotFound, op, msg)
	default:
		return fmt.Errorf("%w: s3 %s returned HTTP %d: %s", ErrUnreachable, op, resp.StatusCode, msg)
	}
}

func (d *S3Driver) headBucket(ctx context.Context, cfg S3Config, creds Credentials) error {
	req, err := d.newSignedRequest(ctx, cfg, creds, http.MethodHead, "", nil, nil, 0)
	if err != nil {
		return err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: s3 head bucket: %s", ErrUnreachable, creds.Scrub(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return classifyS3HTTPError("HeadBucket", resp, creds)
}

func (d *S3Driver) getBucketVersioning(ctx context.Context, cfg S3Config, creds Credentials) (string, error) {
	q := url.Values{"versioning": {""}}
	req, err := d.newSignedRequest(ctx, cfg, creds, http.MethodGet, "", q, nil, 0)
	if err != nil {
		return "", err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: s3 versioning: %s", ErrUnreachable, creds.Scrub(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", classifyS3HTTPError("GetBucketVersioning", resp, creds)
	}
	var out struct {
		Status string `xml:"Status"`
	}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&out); err != nil {
		return "unknown", nil
	}
	if out.Status == "" {
		return "Disabled", nil
	}
	return out.Status, nil
}

// TestConnection runs the Master Plan C22 S3 checks in order:
// 1. dns: resolve endpoint host
// 2. tcp_tls: TCP dial + TLS handshake when https
// 3. auth: HeadBucket with SigV4
// 4. list: ListObjectsV2 under prefix
// 5. write_probe: Put, Get + SHA-256 verify, Delete a probe object
// 6. versioning: GetBucketVersioning (informational)
func (d *S3Driver) TestConnection(ctx context.Context, spec TargetSpec, creds Credentials, opts ProbeOptions) TestResult {
	res := TestResult{CheckedAt: d.now().UTC().UnixMilli()}
	if err := ParseConfig(&spec); err != nil {
		res.Checks = []CheckResult{{Check: "dns", Status: CheckFail, Message: err.Error()}}
		res.Summary = err.Error()
		return res
	}
	cfg := *spec.S3
	ep, err := url.Parse(strings.TrimSpace(cfg.Endpoint))
	if err != nil {
		res.Checks = []CheckResult{{Check: "dns", Status: CheckFail, Message: err.Error()}}
		res.Summary = err.Error()
		return res
	}
	host := ep.Hostname()
	port := ep.Port()
	if port == "" {
		if ep.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}

	// 1. DNS
	t0 := time.Now()
	if net.ParseIP(host) == nil {
		if _, err := d.lookupHost(ctx, host); err != nil {
			msg := creds.Scrub(err.Error())
			res.Checks = []CheckResult{
				{Check: "dns", Status: CheckFail, DurationMs: time.Since(t0).Milliseconds(), Message: "DNS lookup failed", Detail: msg},
				{Check: "tcp_tls", Status: CheckSkipped},
				{Check: "auth", Status: CheckSkipped},
				{Check: "list", Status: CheckSkipped},
				{Check: "write_probe", Status: CheckSkipped},
				{Check: "versioning", Status: CheckSkipped},
			}
			res.Summary = msg
			return res
		}
	}
	res.Checks = append(res.Checks, CheckResult{
		Check:      "dns",
		Status:     CheckPass,
		DurationMs: time.Since(t0).Milliseconds(),
		Message:    "resolved " + host,
	})

	// 2. TCP & TLS
	t1 := time.Now()
	addr := net.JoinHostPort(host, port)
	conn, err := d.dial(ctx, "tcp", addr)
	if err != nil {
		msg := creds.Scrub(err.Error())
		res.Checks = append(res.Checks,
			CheckResult{Check: "tcp_tls", Status: CheckFail, DurationMs: time.Since(t1).Milliseconds(), Message: "TCP connection failed", Detail: msg},
			CheckResult{Check: "auth", Status: CheckSkipped},
			CheckResult{Check: "list", Status: CheckSkipped},
			CheckResult{Check: "write_probe", Status: CheckSkipped},
			CheckResult{Check: "versioning", Status: CheckSkipped},
		)
		res.Summary = msg
		return res
	}
	if ep.Scheme == "https" {
		var tlsCfg *tls.Config
		if tr, ok := d.client.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
			tlsCfg = tr.TLSClientConfig.Clone()
		} else {
			tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		if tlsCfg.ServerName == "" {
			tlsCfg.ServerName = host
		}
		tconn := tls.Client(conn, tlsCfg)
		if herr := tconn.HandshakeContext(ctx); herr != nil {
			_ = tconn.Close()
			msg := creds.Scrub(herr.Error())
			res.Checks = append(res.Checks,
				CheckResult{Check: "tcp_tls", Status: CheckFail, DurationMs: time.Since(t1).Milliseconds(), Message: "TLS handshake failed", Detail: msg},
				CheckResult{Check: "auth", Status: CheckSkipped},
				CheckResult{Check: "list", Status: CheckSkipped},
				CheckResult{Check: "write_probe", Status: CheckSkipped},
				CheckResult{Check: "versioning", Status: CheckSkipped},
			)
			res.Summary = msg
			return res
		}
		_ = tconn.Close()
		res.Checks = append(res.Checks, CheckResult{
			Check:      "tcp_tls",
			Status:     CheckPass,
			DurationMs: time.Since(t1).Milliseconds(),
			Message:    "TCP and TLS verified for " + host,
		})
	} else {
		_ = conn.Close()
		status := CheckPass
		msg := "TCP connected to " + addr + " (HTTP)"
		if host != "localhost" && (net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback()) {
			status = CheckWarn
			msg = "TCP connected without TLS (plain HTTP)"
		}
		res.Checks = append(res.Checks, CheckResult{
			Check:      "tcp_tls",
			Status:     status,
			DurationMs: time.Since(t1).Milliseconds(),
			Message:    msg,
		})
	}

	// 3. Auth (HeadBucket)
	t2 := time.Now()
	if err := d.headBucket(ctx, cfg, creds); err != nil {
		msg := creds.Scrub(err.Error())
		res.Checks = append(res.Checks,
			CheckResult{Check: "auth", Status: CheckFail, DurationMs: time.Since(t2).Milliseconds(), Message: "bucket access failed", Detail: msg},
			CheckResult{Check: "list", Status: CheckSkipped},
			CheckResult{Check: "write_probe", Status: CheckSkipped},
			CheckResult{Check: "versioning", Status: CheckSkipped},
		)
		res.Summary = msg
		return res
	}
	res.Checks = append(res.Checks, CheckResult{
		Check:      "auth",
		Status:     CheckPass,
		DurationMs: time.Since(t2).Milliseconds(),
		Message:    "authenticated to bucket " + cfg.Bucket,
	})

	// 4. List
	t3 := time.Now()
	if _, err := d.ListObjects(ctx, spec, creds, ""); err != nil {
		msg := creds.Scrub(err.Error())
		res.Checks = append(res.Checks,
			CheckResult{Check: "list", Status: CheckFail, DurationMs: time.Since(t3).Milliseconds(), Message: "list objects failed", Detail: msg},
			CheckResult{Check: "write_probe", Status: CheckSkipped},
			CheckResult{Check: "versioning", Status: CheckSkipped},
		)
		res.Summary = msg
		return res
	}
	res.Checks = append(res.Checks, CheckResult{
		Check:      "list",
		Status:     CheckPass,
		DurationMs: time.Since(t3).Milliseconds(),
		Message:    "list under prefix succeeded",
	})

	// 5. Write probe
	t4 := time.Now()
	probeBytes := safeProbeBytes(opts)
	payload := make([]byte, probeBytes)
	if _, err := rand.Read(payload); err != nil {
		msg := err.Error()
		res.Checks = append(res.Checks,
			CheckResult{Check: "write_probe", Status: CheckFail, DurationMs: time.Since(t4).Milliseconds(), Message: "generate probe failed", Detail: msg},
			CheckResult{Check: "versioning", Status: CheckSkipped},
		)
		res.Summary = msg
		return res
	}
	wantSum := sha256.Sum256(payload)
	probeKey := fmt.Sprintf(".probe/probe-%d.bin", d.now().UTC().UnixNano())
	if err := d.PutObject(ctx, spec, creds, probeKey, bytes.NewReader(payload), int64(len(payload))); err != nil {
		msg := creds.Scrub(err.Error())
		res.Checks = append(res.Checks,
			CheckResult{Check: "write_probe", Status: CheckFail, DurationMs: time.Since(t4).Milliseconds(), Message: "probe upload failed", Detail: msg},
			CheckResult{Check: "versioning", Status: CheckSkipped},
		)
		res.Summary = msg
		return res
	}
	var got bytes.Buffer
	getErr := d.GetObject(ctx, spec, creds, probeKey, &got)
	delErr := d.DeleteObject(context.WithoutCancel(ctx), spec, creds, probeKey)
	if getErr != nil {
		msg := creds.Scrub(getErr.Error())
		res.Checks = append(res.Checks,
			CheckResult{Check: "write_probe", Status: CheckFail, DurationMs: time.Since(t4).Milliseconds(), Message: "probe read-back failed", Detail: msg},
			CheckResult{Check: "versioning", Status: CheckSkipped},
		)
		res.Summary = msg
		return res
	}
	if sha256.Sum256(got.Bytes()) != wantSum {
		msg := "probe checksum mismatch after read-back"
		res.Checks = append(res.Checks,
			CheckResult{Check: "write_probe", Status: CheckFail, DurationMs: time.Since(t4).Milliseconds(), Message: msg},
			CheckResult{Check: "versioning", Status: CheckSkipped},
		)
		res.Summary = msg
		return res
	}
	if delErr != nil {
		msg := creds.Scrub(delErr.Error())
		res.Checks = append(res.Checks,
			CheckResult{Check: "write_probe", Status: CheckFail, DurationMs: time.Since(t4).Milliseconds(), Message: "probe delete failed", Detail: msg},
			CheckResult{Check: "versioning", Status: CheckSkipped},
		)
		res.Summary = msg
		return res
	}
	res.Checks = append(res.Checks, CheckResult{
		Check:      "write_probe",
		Status:     CheckPass,
		DurationMs: time.Since(t4).Milliseconds(),
		Message:    "probe put, get and delete succeeded",
	})

	// 6. Bucket versioning (informational)
	t5 := time.Now()
	if vstat, verr := d.getBucketVersioning(ctx, cfg, creds); verr != nil {
		res.Checks = append(res.Checks, CheckResult{
			Check:      "versioning",
			Status:     CheckPass,
			DurationMs: time.Since(t5).Milliseconds(),
			Message:    "bucket versioning status unavailable (informational)",
		})
	} else {
		res.Checks = append(res.Checks, CheckResult{
			Check:      "versioning",
			Status:     CheckPass,
			DurationMs: time.Since(t5).Milliseconds(),
			Message:    "bucket versioning: " + vstat,
		})
	}

	res.OK = true
	res.Summary = "s3 checks passed"
	return res
}

// PutObject uploads r to S3 under <prefix>/guildhall/<hub_id>/<key>.
func (d *S3Driver) PutObject(ctx context.Context, spec TargetSpec, creds Credentials, key string, r io.Reader, size int64) error {
	if err := ParseConfig(&spec); err != nil {
		return err
	}
	cfg := *spec.S3
	fullKey, err := d.fullObjectKey(spec, cfg, key)
	if err != nil {
		return err
	}
	req, err := d.newSignedRequest(ctx, cfg, creds, http.MethodPut, fullKey, nil, r, size)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: s3 put %s: %s", ErrUnreachable, key, creds.Scrub(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return classifyS3HTTPError("PutObject", resp, creds)
}

// GetObject streams <prefix>/guildhall/<hub_id>/<key> from S3 directly into w.
func (d *S3Driver) GetObject(ctx context.Context, spec TargetSpec, creds Credentials, key string, w io.Writer) error {
	if err := ParseConfig(&spec); err != nil {
		return err
	}
	cfg := *spec.S3
	fullKey, err := d.fullObjectKey(spec, cfg, key)
	if err != nil {
		return err
	}
	req, err := d.newSignedRequest(ctx, cfg, creds, http.MethodGet, fullKey, nil, nil, 0)
	if err != nil {
		return err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: s3 get %s: %s", ErrUnreachable, key, creds.Scrub(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return classifyS3HTTPError("GetObject", resp, creds)
	}
	if _, err := copyContext(ctx, w, resp.Body); err != nil {
		return fmt.Errorf("targets: s3 stream %s: %w", key, err)
	}
	return nil
}

type listBucketResultXML struct {
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
}

// ListObjects lists all objects under <prefix>/guildhall/<hub_id>/<prefix> using ListObjectsV2.
func (d *S3Driver) ListObjects(ctx context.Context, spec TargetSpec, creds Credentials, prefix string) ([]ObjectInfo, error) {
	if err := ParseConfig(&spec); err != nil {
		return nil, err
	}
	cfg := *spec.S3
	basePrefix := d.namespacePrefix(spec, cfg)
	fullPrefix := basePrefix + strings.TrimPrefix(strings.TrimSpace(prefix), "/")

	var out []ObjectInfo
	var contToken string
	for {
		q := url.Values{
			"list-type": {"2"},
			"prefix":    {fullPrefix},
		}
		if contToken != "" {
			q.Set("continuation-token", contToken)
		}
		req, err := d.newSignedRequest(ctx, cfg, creds, http.MethodGet, "", q, nil, 0)
		if err != nil {
			return nil, err
		}
		resp, err := d.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("%w: s3 list: %s", ErrUnreachable, creds.Scrub(err.Error()))
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			err := classifyS3HTTPError("ListObjectsV2", resp, creds)
			_ = resp.Body.Close()
			return nil, err
		}
		var page listBucketResultXML
		decErr := xml.NewDecoder(resp.Body).Decode(&page)
		_ = resp.Body.Close()
		if decErr != nil {
			return nil, fmt.Errorf("targets: decode s3 list xml: %w", decErr)
		}
		for _, item := range page.Contents {
			relKey := strings.TrimPrefix(item.Key, basePrefix)
			if relKey == "" || relKey == item.Key {
				continue
			}
			var modMs int64
			if item.LastModified != "" {
				if ts, perr := time.Parse(time.RFC3339, item.LastModified); perr == nil {
					modMs = ts.UTC().UnixMilli()
				}
			}
			out = append(out, ObjectInfo{
				Key:        relKey,
				Size:       item.Size,
				ModifiedAt: modMs,
			})
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			break
		}
		contToken = page.NextContinuationToken
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// DeleteObject removes <prefix>/guildhall/<hub_id>/<key> from S3.
func (d *S3Driver) DeleteObject(ctx context.Context, spec TargetSpec, creds Credentials, key string) error {
	if err := ParseConfig(&spec); err != nil {
		return err
	}
	cfg := *spec.S3
	fullKey, err := d.fullObjectKey(spec, cfg, key)
	if err != nil {
		return err
	}
	req, err := d.newSignedRequest(ctx, cfg, creds, http.MethodDelete, fullKey, nil, nil, 0)
	if err != nil {
		return err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: s3 delete %s: %s", ErrUnreachable, key, creds.Scrub(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return classifyS3HTTPError("DeleteObject", resp, creds)
}

// VerifySigV4Signature validates an incoming AWS SigV4 Authorization header (useful for tests).
func VerifySigV4Signature(r *http.Request, expectedAccessKey, expectedSecretKey, region string, body []byte) error {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") {
		return errors.New("missing AWS4-HMAC-SHA256 authorization")
	}
	fields := map[string]string{}
	for _, part := range strings.Split(strings.TrimPrefix(auth, "AWS4-HMAC-SHA256 "), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok {
			fields[k] = v
		}
	}
	credParts := strings.Split(fields["Credential"], "/")
	if len(credParts) != 5 || credParts[0] != expectedAccessKey || credParts[3] != "s3" || credParts[4] != "aws4_request" {
		return errors.New("invalid credential scope or access key")
	}
	dateStamp := credParts[1]
	reqRegion := credParts[2]
	if region != "" && reqRegion != region {
		return fmt.Errorf("region mismatch: got %s want %s", reqRegion, region)
	}
	amzDate := r.Header.Get("X-Amz-Date")
	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	if payloadHash != "UNSIGNED-PAYLOAD" {
		sum := sha256.Sum256(body)
		if payloadHash != hex.EncodeToString(sum[:]) {
			return errors.New("payload sha256 mismatch")
		}
	}
	signedHeaders := fields["SignedHeaders"]
	var canonHeaders strings.Builder
	for _, h := range strings.Split(signedHeaders, ";") {
		var val string
		if h == "host" {
			val = strings.ToLower(r.Host)
		} else {
			val = strings.TrimSpace(r.Header.Get(h))
		}
		canonHeaders.WriteString(h + ":" + val + "\n")
	}
	canonReq := strings.Join([]string{
		r.Method,
		canonicalS3Path(r.URL.Path),
		encodeCanonicalQuery(r.URL.Query()),
		canonHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")
	crSum := sha256.Sum256([]byte(canonReq))
	scope := strings.Join(credParts[1:], "/")
	sts := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(crSum[:]),
	}, "\n")
	key := deriveSigV4Key(expectedSecretKey, dateStamp, reqRegion, "s3")
	wantSig := hex.EncodeToString(hmacSHA256(key, []byte(sts)))
	if !hmac.Equal([]byte(wantSig), []byte(fields["Signature"])) {
		return errors.New("signature mismatch")
	}
	return nil
}

// Helper used by S3Driver tests to avoid unused strconv warning if needed.
var _ = strconv.Itoa
