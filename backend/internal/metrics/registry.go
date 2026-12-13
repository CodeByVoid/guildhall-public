package metrics

import (
	"bufio"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// DefaultMaxSeries is the cardinality guard from Master Plan C24 (Failure modes).
const DefaultMaxSeries = 20_000

type metricType string

const (
	typeCounter   metricType = "counter"
	typeGauge     metricType = "gauge"
	typeHistogram metricType = "histogram"
)

// Registry holds Prometheus metric families and renders them in text exposition format 0.0.4.
type Registry struct {
	mu         sync.RWMutex
	families   map[string]family
	collectors []func()
	maxSeries  int
	series     atomic.Int64
	dropped    atomic.Bool // log cardinality cap once to avoid log floods
	logger     *slog.Logger

	// Base metric sets registered by NewRegistry.
	storeRec  *storeRecorder
	streamRec *streamRecorder
	auditRec  *auditRecorder
	seriesG   *Gauge
}

type family interface {
	metricName() string
	metricHelp() string
	metricType() metricType
	writeSamples(w *bufio.Writer) error
}

// Options configures a Registry. Zero values take sensible defaults.
type Options struct {
	BootID    string
	Version   string
	Profile   string
	DBPath    string
	MaxSeries int // <= 0 uses DefaultMaxSeries (20,000)
	Logger    *slog.Logger
}

// NewRegistry creates a Registry pre-populated with base process, store, stream and audit metrics.
func NewRegistry(opts Options) *Registry {
	if opts.MaxSeries <= 0 {
		opts.MaxSeries = DefaultMaxSeries
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	r := &Registry{
		families:  make(map[string]family),
		maxSeries: opts.MaxSeries,
		logger:    opts.Logger,
	}
	r.initBase(opts)
	return r
}

// AddCollector registers fn to run before every scrape (e.g. sampling runtime memory or file sizes).
func (r *Registry) AddCollector(fn func()) {
	if fn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.collectors = append(r.collectors, fn)
}

// SeriesCount returns the current number of registered time series.
func (r *Registry) SeriesCount() int64 { return r.series.Load() }

func (r *Registry) reserveSeries(n int64, metricName string) bool {
	for {
		cur := r.series.Load()
		if cur+n > int64(r.maxSeries) {
			if r.dropped.CompareAndSwap(false, true) {
				r.logger.Warn("metrics series cap reached; dropping new label sets",
					"metric", metricName, "series", cur, "max_series", r.maxSeries)
			}
			return false
		}
		if r.series.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

func (r *Registry) register(f family) error {
	name := f.metricName()
	if !validMetricName(name) {
		return fmt.Errorf("metrics: invalid metric name %q", name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.families[name]; exists {
		return fmt.Errorf("metrics: duplicate metric %q", name)
	}
	r.families[name] = f
	return nil
}

// WriteText writes all registered metrics in Prometheus text exposition format 0.0.4.
func (r *Registry) WriteText(dst io.Writer) error {
	r.mu.RLock()
	cols := append([]func(){}, r.collectors...)
	r.mu.RUnlock()
	for _, fn := range cols {
		fn()
	}
	if r.seriesG != nil {
		r.seriesG.Set(float64(r.series.Load()))
	}

	r.mu.RLock()
	names := make([]string, 0, len(r.families))
	for name := range r.families {
		names = append(names, name)
	}
	sort.Strings(names)
	fams := make([]family, len(names))
	for i, name := range names {
		fams[i] = r.families[name]
	}
	r.mu.RUnlock()

	bw := bufio.NewWriterSize(dst, 16*1024)
	for _, f := range fams {
		if _, err := fmt.Fprintf(bw, "# HELP %s %s\n# TYPE %s %s\n",
			f.metricName(), escapeHelp(f.metricHelp()), f.metricName(), f.metricType()); err != nil {
			return err
		}
		if err := f.writeSamples(bw); err != nil {
			return err
		}
	}
	return bw.Flush()
}

// Counter is a monotonically increasing float64 counter.
type Counter struct {
	name string
	help string
	bits atomic.Uint64
	noop bool
}

// RegisterCounter creates and registers an unlabeled counter.
func (r *Registry) RegisterCounter(name, help string) (*Counter, error) {
	c := &Counter{name: name, help: help}
	if err := r.register(c); err != nil {
		return nil, err
	}
	r.series.Add(1)
	return c, nil
}

// Inc increments the counter by 1.
func (c *Counter) Inc() { c.Add(1) }

// Add adds delta to the counter; negative or NaN values are ignored.
func (c *Counter) Add(delta float64) {
	if c == nil || c.noop || delta <= 0 || math.IsNaN(delta) {
		return
	}
	for {
		old := c.bits.Load()
		next := math.Float64bits(math.Float64frombits(old) + delta)
		if c.bits.CompareAndSwap(old, next) {
			return
		}
	}
}

// Value returns the counter's current value.
func (c *Counter) Value() float64 {
	if c == nil {
		return 0
	}
	return math.Float64frombits(c.bits.Load())
}

func (c *Counter) metricName() string     { return c.name }
func (c *Counter) metricHelp() string     { return c.help }
func (c *Counter) metricType() metricType { return typeCounter }
func (c *Counter) writeSamples(w *bufio.Writer) error {
	_, err := fmt.Fprintf(w, "%s %s\n", c.name, formatFloat(c.Value()))
	return err
}

// Gauge is an arbitrary float64 gauge.
type Gauge struct {
	name string
	help string
	bits atomic.Uint64
	noop bool
}

// RegisterGauge creates and registers an unlabeled gauge.
func (r *Registry) RegisterGauge(name, help string) (*Gauge, error) {
	g := &Gauge{name: name, help: help}
	if err := r.register(g); err != nil {
		return nil, err
	}
	r.series.Add(1)
	return g, nil
}

// Set sets the gauge value.
func (g *Gauge) Set(v float64) {
	if g == nil || g.noop {
		return
	}
	g.bits.Store(math.Float64bits(v))
}

// Add adds delta to the gauge.
func (g *Gauge) Add(delta float64) {
	if g == nil || g.noop || delta == 0 {
		return
	}
	for {
		old := g.bits.Load()
		next := math.Float64bits(math.Float64frombits(old) + delta)
		if g.bits.CompareAndSwap(old, next) {
			return
		}
	}
}

// Inc increments the gauge by 1.
func (g *Gauge) Inc() { g.Add(1) }

// Dec decrements the gauge by 1.
func (g *Gauge) Dec() { g.Add(-1) }

// Value returns the gauge's current value.
func (g *Gauge) Value() float64 {
	if g == nil {
		return 0
	}
	return math.Float64frombits(g.bits.Load())
}

func (g *Gauge) metricName() string     { return g.name }
func (g *Gauge) metricHelp() string     { return g.help }
func (g *Gauge) metricType() metricType { return typeGauge }
func (g *Gauge) writeSamples(w *bufio.Writer) error {
	_, err := fmt.Fprintf(w, "%s %s\n", g.name, formatFloat(g.Value()))
	return err
}

// Histogram observes float64 samples into fixed ascending cumulative buckets.
type Histogram struct {
	name   string
	help   string
	bounds []float64

	mu     sync.Mutex
	counts []uint64 // non-cumulative per-bucket counts; len == len(bounds)
	count  uint64
	sum    float64
}

// RegisterHistogram creates and registers an unlabeled histogram with strictly ascending finite bounds.
func (r *Registry) RegisterHistogram(name, help string, bounds []float64) (*Histogram, error) {
	if err := validateBounds(bounds); err != nil {
		return nil, fmt.Errorf("metrics: histogram %s: %w", name, err)
	}
	cp := append([]float64(nil), bounds...)
	h := &Histogram{name: name, help: help, bounds: cp, counts: make([]uint64, len(cp))}
	if err := r.register(h); err != nil {
		return nil, err
	}
	r.series.Add(int64(len(cp) + 3))
	return h, nil
}

// Observe records one observation v.
func (h *Histogram) Observe(v float64) {
	if h == nil || math.IsNaN(v) {
		return
	}
	idx := sort.SearchFloat64s(h.bounds, v)
	h.mu.Lock()
	if idx < len(h.counts) {
		h.counts[idx]++
	}
	h.count++
	h.sum += v
	h.mu.Unlock()
}

func (h *Histogram) metricName() string     { return h.name }
func (h *Histogram) metricHelp() string     { return h.help }
func (h *Histogram) metricType() metricType { return typeHistogram }
func (h *Histogram) writeSamples(w *bufio.Writer) error {
	h.mu.Lock()
	counts := append([]uint64(nil), h.counts...)
	total := h.count
	sum := h.sum
	h.mu.Unlock()

	var cum uint64
	for i, b := range h.bounds {
		cum += counts[i]
		if _, err := fmt.Fprintf(w, "%s_bucket{le=\"%s\"} %d\n", h.name, formatFloat(b), cum); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "%s_bucket{le=\"+Inf\"} %d\n", h.name, total); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "%s_sum %s\n", h.name, formatFloat(sum)); err != nil {
		return err
	}
	_, err := fmt.Fprintf(w, "%s_count %d\n", h.name, total)
	return err
}

// CounterVec is a family of counters partitioned by fixed label names.
type CounterVec struct {
	reg    *Registry
	name   string
	help   string
	labels []string

	mu     sync.RWMutex
	series map[string]*labeledCounter
}

type labeledCounter struct {
	vals []string
	c    *Counter
}

// RegisterCounterVec registers a labeled counter family.
func (r *Registry) RegisterCounterVec(name, help string, labelNames ...string) (*CounterVec, error) {
	if err := validateLabels(labelNames, false); err != nil {
		return nil, fmt.Errorf("metrics: counter vec %s: %w", name, err)
	}
	v := &CounterVec{
		reg:    r,
		name:   name,
		help:   help,
		labels: append([]string(nil), labelNames...),
		series: make(map[string]*labeledCounter),
	}
	if err := r.register(v); err != nil {
		return nil, err
	}
	return v, nil
}

// With returns the counter for labelValues (same order and length as registered labelNames).
// If labelValues has the wrong length or the registry series cap is exceeded, a no-op Counter is returned.
func (v *CounterVec) With(labelValues ...string) *Counter {
	if len(labelValues) != len(v.labels) {
		return &Counter{noop: true}
	}
	key := labelKey(labelValues)
	v.mu.RLock()
	if lc, ok := v.series[key]; ok {
		v.mu.RUnlock()
		return lc.c
	}
	v.mu.RUnlock()

	v.mu.Lock()
	defer v.mu.Unlock()
	if lc, ok := v.series[key]; ok {
		return lc.c
	}
	if !v.reg.reserveSeries(1, v.name) {
		return &Counter{noop: true}
	}
	lc := &labeledCounter{vals: append([]string(nil), labelValues...), c: &Counter{name: v.name}}
	v.series[key] = lc
	return lc.c
}

func (v *CounterVec) metricName() string     { return v.name }
func (v *CounterVec) metricHelp() string     { return v.help }
func (v *CounterVec) metricType() metricType { return typeCounter }
func (v *CounterVec) writeSamples(w *bufio.Writer) error {
	v.mu.RLock()
	items := make([]*labeledCounter, 0, len(v.series))
	for _, lc := range v.series {
		items = append(items, lc)
	}
	v.mu.RUnlock()
	sort.Slice(items, func(i, j int) bool { return compareStringSlices(items[i].vals, items[j].vals) < 0 })
	for _, lc := range items {
		if _, err := fmt.Fprintf(w, "%s%s %s\n", v.name, formatLabels(v.labels, lc.vals), formatFloat(lc.c.Value())); err != nil {
			return err
		}
	}
	return nil
}

// GaugeVec is a family of gauges partitioned by fixed label names.
type GaugeVec struct {
	reg    *Registry
	name   string
	help   string
	labels []string

	mu     sync.RWMutex
	series map[string]*labeledGauge
}

type labeledGauge struct {
	vals []string
	g    *Gauge
}

// RegisterGaugeVec registers a labeled gauge family.
func (r *Registry) RegisterGaugeVec(name, help string, labelNames ...string) (*GaugeVec, error) {
	if err := validateLabels(labelNames, false); err != nil {
		return nil, fmt.Errorf("metrics: gauge vec %s: %w", name, err)
	}
	v := &GaugeVec{
		reg:    r,
		name:   name,
		help:   help,
		labels: append([]string(nil), labelNames...),
		series: make(map[string]*labeledGauge),
	}
	if err := r.register(v); err != nil {
		return nil, err
	}
	return v, nil
}

// With returns the gauge for labelValues (same order and length as registered labelNames).
func (v *GaugeVec) With(labelValues ...string) *Gauge {
	if len(labelValues) != len(v.labels) {
		return &Gauge{noop: true}
	}
	key := labelKey(labelValues)
	v.mu.RLock()
	if lg, ok := v.series[key]; ok {
		v.mu.RUnlock()
		return lg.g
	}
	v.mu.RUnlock()

	v.mu.Lock()
	defer v.mu.Unlock()
	if lg, ok := v.series[key]; ok {
		return lg.g
	}
	if !v.reg.reserveSeries(1, v.name) {
		return &Gauge{noop: true}
	}
	lg := &labeledGauge{vals: append([]string(nil), labelValues...), g: &Gauge{name: v.name}}
	v.series[key] = lg
	return lg.g
}

func (v *GaugeVec) metricName() string     { return v.name }
func (v *GaugeVec) metricHelp() string     { return v.help }
func (v *GaugeVec) metricType() metricType { return typeGauge }
func (v *GaugeVec) writeSamples(w *bufio.Writer) error {
	v.mu.RLock()
	items := make([]*labeledGauge, 0, len(v.series))
	for _, lg := range v.series {
		items = append(items, lg)
	}
	v.mu.RUnlock()
	sort.Slice(items, func(i, j int) bool { return compareStringSlices(items[i].vals, items[j].vals) < 0 })
	for _, lg := range items {
		if _, err := fmt.Fprintf(w, "%s%s %s\n", v.name, formatLabels(v.labels, lg.vals), formatFloat(lg.g.Value())); err != nil {
			return err
		}
	}
	return nil
}

func validateBounds(bounds []float64) error {
	if len(bounds) == 0 {
		return fmt.Errorf("at least one bucket bound is required")
	}
	for i, b := range bounds {
		if math.IsNaN(b) || math.IsInf(b, 0) {
			return fmt.Errorf("bucket bound %v must be finite", b)
		}
		if i > 0 && b <= bounds[i-1] {
			return fmt.Errorf("bucket bounds must be strictly increasing (%v <= %v)", b, bounds[i-1])
		}
	}
	return nil
}

func validateLabels(names []string, isHistogram bool) error {
	if len(names) == 0 {
		return fmt.Errorf("at least one label name is required")
	}
	seen := make(map[string]bool, len(names))
	for _, n := range names {
		if !validLabelName(n) {
			return fmt.Errorf("invalid label name %q", n)
		}
		if strings.HasPrefix(n, "__") {
			return fmt.Errorf("label name %q uses reserved __ prefix", n)
		}
		if isHistogram && n == "le" {
			return fmt.Errorf("label name %q is reserved for histogram buckets", n)
		}
		if seen[n] {
			return fmt.Errorf("duplicate label name %q", n)
		}
		seen[n] = true
	}
	return nil
}

func validMetricName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == ':'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func validLabelName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func labelKey(vals []string) string {
	var b strings.Builder
	for i, v := range vals {
		if i > 0 {
			b.WriteByte(0)
		}
		b.WriteString(strconv.Itoa(len(v)))
		b.WriteByte(':')
		b.WriteString(v)
	}
	return b.String()
}

func compareStringSlices(a, b []string) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return 0
}

func formatLabels(names, vals []string) string {
	if len(names) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, n := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(n)
		b.WriteString(`="`)
		b.WriteString(escapeLabelValue(vals[i]))
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

func escapeHelp(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	return s
}

func escapeLabelValue(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	return s
}

func formatFloat(v float64) string {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	default:
		return strconv.FormatFloat(v, 'g', -1, 64)
	}
}
