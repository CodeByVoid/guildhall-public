package profile_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"github.com/CodeByVoid/guildhall/backend/internal/profile"
)

// In-repo fakes for the ports WP-016 (stream), WP-018 (audit), WP-182 (alerts) and WP-013 (config)
// implement for real.

const gib = uint64(1) << 30

type fakeProbe struct {
	mem, disk       uint64
	memErr, diskErr error
	path            string
}

func (p *fakeProbe) MemBytes() (uint64, error) { return p.mem, p.memErr }

func (p *fakeProbe) VolumeBytes(path string) (uint64, error) {
	p.path = path
	return p.disk, p.diskErr
}

type fakeAudit struct {
	mu     sync.Mutex
	events []profile.AuditEvent
	err    error
}

func (a *fakeAudit) Record(_ context.Context, ev profile.AuditEvent) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return a.err
	}
	a.events = append(a.events, ev)
	return nil
}

func (a *fakeAudit) actions() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, e := range a.events {
		out = append(out, e.Action)
	}
	return out
}

type fakeAlerts struct {
	mu     sync.Mutex
	alerts []profile.Alert
}

func (a *fakeAlerts) Raise(_ context.Context, al profile.Alert) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.alerts = append(a.alerts, al)
	return nil
}

type published struct {
	topic, event string
	payload      profile.HubProfile
}

type fakePublisher struct {
	mu     sync.Mutex
	events []published
	err    error
}

func (p *fakePublisher) Publish(_ context.Context, topic, event string, payload any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	hp, ok := payload.(profile.HubProfile)
	if !ok {
		return errors.New("unexpected payload type")
	}
	p.events = append(p.events, published{topic, event, hp})
	return nil
}

func (p *fakePublisher) last(t *testing.T) published {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.events) == 0 {
		t.Fatal("nothing published")
	}
	return p.events[len(p.events)-1]
}

type fakeConfig struct {
	mu     sync.Mutex
	values map[string]string
	err    error
}

func (c *fakeConfig) SetValue(_ context.Context, key, value string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	if c.values == nil {
		c.values = map[string]string{}
	}
	c.values[key] = value
	return nil
}

type harness struct {
	probe  *fakeProbe
	audit  *fakeAudit
	alerts *fakeAlerts
	pub    *fakePublisher
	cfg    *fakeConfig
	logs   *bytes.Buffer
}

func newHarness(mem, disk uint64) *harness {
	return &harness{
		probe: &fakeProbe{mem: mem, disk: disk}, audit: &fakeAudit{}, alerts: &fakeAlerts{},
		pub: &fakePublisher{}, cfg: &fakeConfig{}, logs: &bytes.Buffer{},
	}
}

func (h *harness) deps() profile.Deps {
	return profile.Deps{
		Audit: h.audit, Alerts: h.alerts, Publisher: h.pub, ConfigWriter: h.cfg,
		Logger: slog.New(slog.NewJSONHandler(h.logs, nil)), BootID: "boot_test",
	}
}

func (h *harness) start(t *testing.T, cfg profile.Config) *profile.Manager {
	t.Helper()
	m, err := profile.Start(t.Context(), cfg, h.probe, h.deps())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return m
}
