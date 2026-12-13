package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDefaultsFromEmptyFile(t *testing.T) {
	c, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Hub:      Hub{Root: DefaultRoot, Profile: "auto", DiskClass: "auto"},
		HTTP:     HTTP{Addr: "127.0.0.1:8480"},
		Log:      Log{File: DefaultRoot + "/logs/guildd.log", Level: "info"},
		Store:    Store{Path: DefaultRoot + "/db/guild.db", BackupDir: DefaultRoot + "/backups/pre-migrate"},
		Metrics:  Metrics{Listen: "127.0.0.1:9480"},
		Audit:    Audit{Dir: DefaultRoot + "/audit"},
		Feishu:   Feishu{APIBase: DefaultFeishuAPIBase},
		Identity: Identity{FeishuOrgSync: "30m0s", LoginStateTTL: "10m0s"},
	}
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("defaults = %+v\nwant %+v", c, want)
	}
	if c.Identity.OrgSyncInterval() != 30*time.Minute || c.Identity.LoginTTL() != 10*time.Minute {
		t.Fatalf("identity intervals = %v / %v", c.Identity.OrgSyncInterval(), c.Identity.LoginTTL())
	}
	if c.SlogLevel() != slog.LevelInfo || len(c.RemovedKeys()) != 0 {
		t.Fatalf("level %v removed %v", c.SlogLevel(), c.RemovedKeys())
	}
}

func TestFullFileAndPathResolution(t *testing.T) {
	c, err := Parse([]byte(`
hub:
  root: /tmp/gh
  profile: standard
  disk_class: small
http:
  addr: "[::1]:9000"
log:
  file: /var/log/guildd.json
  level: debug
  stderr: true
store:
  path: data/x.db
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Hub.Profile != "standard" || c.Hub.DiskClass != "small" || c.HTTP.Addr != "[::1]:9000" || !c.Log.Stderr {
		t.Fatalf("parsed %+v", c)
	}
	if c.Log.File != "/var/log/guildd.json" || c.Store.Path != "/tmp/gh/data/x.db" || c.Store.BackupDir != "/tmp/gh/backups/pre-migrate" {
		t.Fatalf("paths: log %s store %s backup %s", c.Log.File, c.Store.Path, c.Store.BackupDir)
	}
	if c.SlogLevel() != slog.LevelDebug {
		t.Fatalf("level = %v", c.SlogLevel())
	}
}

func TestInvalidValuesNameTheKey(t *testing.T) {
	cases := map[string]string{
		"hub:\n  profile: huge":                  "hub.profile",
		"hub:\n  disk_class: tiny":               "hub.disk_class",
		"hub:\n  root: relative/dir":             "hub.root",
		"log:\n  level: loud":                    "log.level",
		"http:\n  addr: 0.0.0.0:8480":            "http.addr",
		"http:\n  addr: 100.64.0.1:8480":         "http.addr",
		"http:\n  addr: 127.0.0.1:99999":         "http.addr",
		"http:\n  addr: nonsense":                "http.addr",
		"hub:\n  profle: lean":                   "field profle not found",
		"metrics:\n  addr: 127.0.0.1:9480":       "field addr not found",
		"metrics:\n  listen: 0.0.0.0:9480":       "metrics.listen",
		"metrics:\n  listen: 100.64.0.1:9480":    "metrics.listen",
		"unknown_section:\n  x: 1":               "field unknown_section not found",
		"feishu:\n  api_base: ftp://open.feishu": "feishu.api_base",
		"feishu:\n  callback_url: not-a-url":     "feishu.callback_url",
		"feishu:\n  app_secret: leaked":          "field app_secret not found",
		"identity:\n  feishu_org_sync: -5m":      "identity.feishu_org_sync",
		"identity:\n  login_state_ttl: bogus":    "identity.login_state_ttl",
	}
	for doc, wantKey := range cases {
		_, err := Parse([]byte(doc))
		if err == nil || !strings.Contains(err.Error(), wantKey) {
			t.Errorf("Parse(%q) error = %v, want one naming %s", doc, err, wantKey)
		}
	}
}

func TestRemovedOffsiteKeyIsReported(t *testing.T) {
	c, err := Parse([]byte("backup:\n  offsite:\n    target: s3://bucket/prefix\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.RemovedKeys(); !reflect.DeepEqual(got, []string{"backup.offsite.target"}) {
		t.Fatalf("RemovedKeys = %v", got)
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "guildd.yaml")
	if err := os.WriteFile(p, []byte("hub:\n  root: "+dir+"\n  profile: lean\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Store.Path != filepath.Join(dir, "db", "guild.db") {
		t.Fatalf("store path = %s", c.Store.Path)
	}
	if _, err := Load(filepath.Join(dir, "missing.yaml")); err == nil || !strings.Contains(err.Error(), "missing.yaml") {
		t.Fatalf("Load(missing) error = %v", err)
	}
}

func TestExampleConfigParses(t *testing.T) {
	c, err := Load(filepath.Join("..", "..", "..", "ops", "config", "guildd.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Hub.Root != DefaultRoot || c.HTTP.Addr != DefaultAddr || c.Feishu.APIBase != DefaultFeishuAPIBase {
		t.Fatalf("example config = %+v", c)
	}
}

func TestFeishuTenantOverride(t *testing.T) {
	c, err := Parse([]byte(`
feishu:
  api_base: https://open.larksuite.com/
  app_id: cli_test123
  app_secret_ref: feishu/app_secret
  callback_url: https://guildhall.example.ts.net/auth/feishu/callback
identity:
  feishu_org_sync: 15m
  login_state_ttl: 5m
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Feishu.APIBase != "https://open.larksuite.com" {
		t.Fatalf("api_base = %q, want trailing slash trimmed", c.Feishu.APIBase)
	}
	if c.Identity.OrgSyncInterval() != 15*time.Minute || c.Identity.LoginTTL() != 5*time.Minute {
		t.Fatalf("identity = %+v", c.Identity)
	}
}
