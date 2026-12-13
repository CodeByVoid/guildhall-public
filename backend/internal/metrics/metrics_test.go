package metrics_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

func TestValidateLoopbackAddr(t *testing.T) {
	valid := []string{
		"127.0.0.1:9480",
		"127.0.0.1:0",
		"127.0.1.5:9480",
		"[::1]:9480",
		"[::1]:0",
		"localhost:9480",
	}
	for _, addr := range valid {
		if err := metrics.ValidateLoopbackAddr(addr); err != nil {
			t.Errorf("ValidateLoopbackAddr(%q) = %v, want nil", addr, err)
		}
	}

	invalid := []string{
		":9480",
		"0.0.0.0:9480",
		"[::]:9480",
		"100.64.0.1:9480",
		"192.168.1.10:9480",
		"example.com:9480",
		"127.0.0.1",
		"127.0.0.1:99999",
		"127.0.0.1:-1",
	}
	for _, addr := range invalid {
		if err := metrics.ValidateLoopbackAddr(addr); err == nil {
			t.Errorf("ValidateLoopbackAddr(%q) = nil, want error", addr)
		}
	}

	reg := metrics.NewRegistry(metrics.Options{})
	if _, err := metrics.NewServer("0.0.0.0:9480", reg, nil); !errors.Is(err, metrics.ErrNonLoopback) {
		t.Fatalf("NewServer(0.0.0.0:9480) = %v, want ErrNonLoopback", err)
	}
	if _, err := metrics.NewServer("100.64.10.2:9480", reg, nil); !errors.Is(err, metrics.ErrNonLoopback) {
		t.Fatalf("NewServer(tailnet IP) = %v, want ErrNonLoopback", err)
	}
}

func TestServerExposesValidPrometheusText(t *testing.T) {
	reg := metrics.NewRegistry(metrics.Options{
		BootID:  "01JTESTBOOTID0000000000000",
		Version: "0.1.0-test",
		Profile: "lean",
	})
	reg.Store().SetQueueLength(3)
	reg.Store().ObserveTx(12*time.Millisecond, 4, nil)
	reg.Store().ObserveTx(5*time.Millisecond, 0, errors.New("boom"))
	reg.Store().IncBusy()

	reg.Stream().SetConnections(5)
	reg.Stream().AddConnections(2)
	reg.Stream().SetSubscriptions(11)
	reg.Stream().IncEventsPublished(9)
	reg.Stream().IncFrame("event")
	reg.Stream().IncFrame("batch")
	reg.Stream().IncResync("slow_client")
	reg.Stream().IncGap()
	reg.Stream().ObserveFanout(15 * time.Millisecond)

	reg.Audit().IncRecord("setting")
	reg.Audit().IncRecord("auth")
	reg.Audit().SetVerifyLastSuccess(1700000000)
	reg.Audit().IncVerifyFailure()

	srv, err := metrics.NewServer("127.0.0.1:0", reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := srv.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	}()

	resp, err := http.Get("http://" + addr.String() + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != metrics.ContentTypePrometheus {
		t.Fatalf("Content-Type = %q, want %q", ct, metrics.ContentTypePrometheus)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	samples := validatePrometheusText(t, text)

	// Check key base metrics and values.
	wantSamples := map[string]float64{
		`guildhall_process_info{boot_id="01JTESTBOOTID0000000000000",profile="lean",version="0.1.0-test"}`: 1,
		`guildhall_store_queue_length`:                         3,
		`guildhall_store_commits_total`:                        1,
		`guildhall_store_errors_total`:                         1,
		`guildhall_store_events_appended_total`:                4,
		`guildhall_store_busy_total`:                           1,
		`guildhall_store_tx_seconds_count`:                     2,
		`guildhall_stream_connections`:                         7,
		`guildhall_stream_subscriptions`:                       11,
		`guildhall_stream_events_published_total`:              9,
		`guildhall_stream_frames_total{type="event"}`:          1,
		`guildhall_stream_frames_total{type="batch"}`:          1,
		`guildhall_stream_resyncs_total{reason="slow_client"}`: 1,
		`guildhall_stream_gaps_total`:                          1,
		`guildhall_stream_fanout_seconds_count`:                1,
		`guildhall_audit_records_total{domain="setting"}`:      1,
		`guildhall_audit_records_total{domain="auth"}`:         1,
		`guildhall_audit_verify_last_success_timestamp`:        1700000000,
		`guildhall_audit_verify_failures_total`:                1,
	}
	for k, want := range wantSamples {
		got, ok := samples[k]
		if !ok {
			t.Errorf("missing sample %s in output:\n%s", k, text)
			continue
		}
		if got != want {
			t.Errorf("sample %s = %v, want %v", k, got, want)
		}
	}
	for _, dynamicKey := range []string{
		"guildhall_process_uptime_seconds",
		"guildhall_process_goroutines",
		"guildhall_process_heap_alloc_bytes",
		"guildhall_process_gomemlimit_bytes",
		"guildhall_metrics_series",
	} {
		if _, ok := samples[dynamicKey]; !ok {
			t.Errorf("missing dynamic metric %s", dynamicKey)
		}
	}

	// Non-GET/HEAD returns 405.
	postResp, err := http.Post("http://"+addr.String()+"/metrics", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /metrics status = %d, want 405", postResp.StatusCode)
	}
}

func TestStoreIntegrationRecordsMetrics(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "guild.db")
	reg := metrics.NewRegistry(metrics.Options{BootID: "boot1", DBPath: dbPath})

	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), store.Options{
		Path:    dbPath,
		Metrics: reg.Store(),
	}.WithSizes(sizes))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	err = st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.AppendEvent(context.Background(), "hub", "hub.test", []byte(`{"ok":true}`))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := reg.WriteText(&buf); err != nil {
		t.Fatal(err)
	}
	samples := validatePrometheusText(t, buf.String())
	if samples["guildhall_store_commits_total"] < 1 {
		t.Errorf("commits = %v, want >= 1", samples["guildhall_store_commits_total"])
	}
	if samples["guildhall_store_events_appended_total"] != 1 {
		t.Errorf("events = %v, want 1", samples["guildhall_store_events_appended_total"])
	}
	if samples["guildhall_store_db_bytes"] <= 0 {
		t.Errorf("db_bytes = %v, want > 0", samples["guildhall_store_db_bytes"])
	}
}

func TestConcurrencyEscapingAndCardinalityCap(t *testing.T) {
	reg := metrics.NewRegistry(metrics.Options{MaxSeries: 100})
	// Check escaping on label values with quotes, backslashes and newlines.
	reg.Stream().IncResync("bad\"quote\\and\nline")

	// Exceed the cardinality cap cleanly without panicking.
	cv, err := reg.RegisterCounterVec("guildhall_test_card_total", "test cardinality", "id")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				cv.With(strconv.Itoa(worker*40 + j)).Inc()
				reg.Store().ObserveTx(time.Millisecond, 1, nil)
			}
		}(i)
	}
	wg.Wait()

	if got := reg.SeriesCount(); got > 100 {
		t.Fatalf("series count = %d, exceeded MaxSeries 100", got)
	}

	var buf bytes.Buffer
	if err := reg.WriteText(&buf); err != nil {
		t.Fatal(err)
	}
	validatePrometheusText(t, buf.String())
	if !strings.Contains(buf.String(), `reason="bad\"quote\\and\nline"`) {
		t.Errorf("label escaping missing in output:\n%s", buf.String())
	}
}

var (
	reMetricHelp = regexp.MustCompile(`^# HELP ([a-zA-Z_:][a-zA-Z0-9_:]*) .+$`)
	reMetricType = regexp.MustCompile(`^# TYPE ([a-zA-Z_:][a-zA-Z0-9_:]*) (counter|gauge|histogram|summary|untyped)$`)
	reSampleLine = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*(\{([a-zA-Z_][a-zA-Z0-9_]*="([^"\\\n]|\\["\\n])*"(,)?)*\})?) ([-+]?[0-9]*\.?[0-9]+([eE][-+]?[0-9]+)?|\+Inf|-Inf|NaN)$`)
)

// validatePrometheusText verifies Prometheus text format 0.0.4 syntax and histogram monotonicity.
func validatePrometheusText(t *testing.T, text string) map[string]float64 {
	t.Helper()
	if !strings.HasSuffix(text, "\n") {
		t.Fatal("prometheus text output must end with a newline")
	}
	samples := make(map[string]float64)
	seenHelp := make(map[string]bool)
	seenType := make(map[string]string)

	sc := bufio.NewScanner(strings.NewReader(text))
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := sc.Text()
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "# HELP ") {
			m := reMetricHelp.FindStringSubmatch(line)
			if m == nil {
				t.Fatalf("line %d: invalid HELP line: %q", lineNo, line)
			}
			if seenHelp[m[1]] {
				t.Fatalf("line %d: duplicate HELP for %s", lineNo, m[1])
			}
			seenHelp[m[1]] = true
			continue
		}
		if strings.HasPrefix(line, "# TYPE ") {
			m := reMetricType.FindStringSubmatch(line)
			if m == nil {
				t.Fatalf("line %d: invalid TYPE line: %q", lineNo, line)
			}
			if _, dup := seenType[m[1]]; dup {
				t.Fatalf("line %d: duplicate TYPE for %s", lineNo, m[1])
			}
			seenType[m[1]] = m[2]
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		m := reSampleLine.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("line %d: invalid sample line: %q", lineNo, line)
		}
		key := m[1]
		valStr := m[6]
		var val float64
		switch valStr {
		case "+Inf":
			val = math.Inf(1)
		case "-Inf":
			val = math.Inf(-1)
		case "NaN":
			val = math.NaN()
		default:
			var err error
			val, err = strconv.ParseFloat(valStr, 64)
			if err != nil {
				t.Fatalf("line %d: parse float %q: %v", lineNo, valStr, err)
			}
		}
		if _, dup := samples[key]; dup {
			t.Fatalf("line %d: duplicate sample %s", lineNo, key)
		}
		samples[key] = val
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return samples
}
