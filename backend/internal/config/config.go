package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Paths and defaults fixed by R2, R56, Master Plan 3.3, C7, C24 and WP-015 (Q3).
const (
	DefaultPath          = "/Users/guildhall/GuildHall/config/guildd.yaml"
	DefaultRoot          = "/Users/guildhall/GuildHall"
	DefaultAddr          = "127.0.0.1:8480"
	DefaultMetricsAddr   = "127.0.0.1:9480"
	DefaultFeishuAPIBase = "https://open.feishu.cn"
	DefaultFeishuOrgSync = 30 * time.Minute
	DefaultLoginStateTTL = 10 * time.Minute
)

// Config is the parsed guildd.yaml. Relative paths are resolved against Hub.Root by Load.
type Config struct {
	Hub      Hub      `yaml:"hub"`
	HTTP     HTTP     `yaml:"http"`
	Log      Log      `yaml:"log"`
	Store    Store    `yaml:"store"`
	Metrics  Metrics  `yaml:"metrics"`
	Audit    Audit    `yaml:"audit"`
	Feishu   Feishu   `yaml:"feishu"`
	Identity Identity `yaml:"identity"`
	Backup   Backup   `yaml:"backup"`
}

// Hub holds the hub identity values guildd needs at boot.
type Hub struct {
	Root      string `yaml:"root"`       // $GH
	Profile   string `yaml:"profile"`    // auto | lean | standard | plus (C16)
	DiskClass string `yaml:"disk_class"` // auto | small | normal (C16 [DC])
}

// HTTP is the API listener (Dev Plan §3.3). It must be a loopback address: the hub has no public
// listener and is reached through Tailscale Serve.
type HTTP struct {
	Addr string `yaml:"addr"`
}

// Log configures the JSON slog output.
type Log struct {
	File   string `yaml:"file"`   // default $GH/logs/guildd.log
	Level  string `yaml:"level"`  // debug | info | warn | error
	Stderr bool   `yaml:"stderr"` // also log to stderr (development)
}

// Store locates the database.
type Store struct {
	Path      string `yaml:"path"`       // default $GH/db/guild.db
	BackupDir string `yaml:"backup_dir"` // pre-migration copies, default $GH/backups/pre-migrate
}

// Metrics configures the localhost Prometheus text server (Master Plan C24, R56).
type Metrics struct {
	Listen string `yaml:"listen"` // default 127.0.0.1:9480; loopback only
}

// Audit configures the hash-chained audit segment directory (Master Plan C11).
type Audit struct {
	Dir string `yaml:"dir"` // default $GH/audit
}

// Feishu configures the Feishu tenant and OAuth coordinates (WP-015, Q3). The default APIBase is the
// China tenant https://open.feishu.cn so switching to a Lark tenant needs only a config edit.
// App secrets are never stored here; they live under secrets/ referenced by AppSecretRef.
type Feishu struct {
	APIBase      string `yaml:"api_base"`       // default https://open.feishu.cn
	AppID        string `yaml:"app_id"`         // non-secret Feishu app identifier
	AppSecretRef string `yaml:"app_secret_ref"` // secret_ref under secrets/, never the secret value
	CallbackURL  string `yaml:"callback_url"`   // e.g. https://guildhall.<tailnet>.ts.net/auth/feishu/callback
}

// Identity configures Feishu org sync and login state lifetimes (Master Plan C7).
type Identity struct {
	FeishuOrgSync string `yaml:"feishu_org_sync"` // default 30m
	LoginStateTTL string `yaml:"login_state_ttl"` // default 10m
}

// OrgSyncInterval returns the parsed Feishu org sync interval (valid after Parse/Validate).
func (i Identity) OrgSyncInterval() time.Duration {
	if d, err := time.ParseDuration(i.FeishuOrgSync); err == nil && d > 0 {
		return d
	}
	return DefaultFeishuOrgSync
}

// LoginTTL returns the parsed login state and one-time code lifetime (valid after Parse/Validate).
func (i Identity) LoginTTL() time.Duration {
	if d, err := time.ParseDuration(i.LoginStateTTL); err == nil && d > 0 {
		return d
	}
	return DefaultLoginStateTTL
}

// Backup only exists to recognise the removed v5 key backup.offsite.target (Dev Plan §3.13).
type Backup struct {
	Offsite struct {
		Target yaml.Node `yaml:"target"`
	} `yaml:"offsite"`
}

// Load reads, defaults, resolves and validates the file at path.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("config: read %s: %w", path, err)
	}
	c, err := Parse(data)
	if err != nil {
		return Config{}, fmt.Errorf("config: %s: %w", path, err)
	}
	return c, nil
}

// Parse decodes YAML (unknown keys refused), fills defaults, resolves paths and validates.
func Parse(data []byte) (Config, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("parse: %w", err)
	}
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

func (c *Config) applyDefaults() {
	setDefault(&c.Hub.Root, DefaultRoot)
	setDefault(&c.Hub.Profile, "auto")
	setDefault(&c.Hub.DiskClass, "auto")
	setDefault(&c.HTTP.Addr, DefaultAddr)
	setDefault(&c.Log.Level, "info")
	setDefault(&c.Log.File, "logs/guildd.log")
	setDefault(&c.Store.Path, "db/guild.db")
	setDefault(&c.Store.BackupDir, "backups/pre-migrate")
	setDefault(&c.Metrics.Listen, DefaultMetricsAddr)
	setDefault(&c.Audit.Dir, "audit")
	setDefault(&c.Feishu.APIBase, DefaultFeishuAPIBase)
	c.Feishu.APIBase = strings.TrimRight(c.Feishu.APIBase, "/")
	setDefault(&c.Identity.FeishuOrgSync, DefaultFeishuOrgSync.String())
	setDefault(&c.Identity.LoginStateTTL, DefaultLoginStateTTL.String())
	if filepath.IsAbs(c.Hub.Root) {
		c.Log.File = resolve(c.Hub.Root, c.Log.File)
		c.Store.Path = resolve(c.Hub.Root, c.Store.Path)
		c.Store.BackupDir = resolve(c.Hub.Root, c.Store.BackupDir)
		c.Audit.Dir = resolve(c.Hub.Root, c.Audit.Dir)
	}
}

func setDefault(field *string, value string) {
	if *field == "" {
		*field = value
	}
}

func resolve(root, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(root, p)
}

// Validate reports every invalid key at once, each error naming the key.
func (c Config) Validate() error {
	var errs []error
	if !filepath.IsAbs(c.Hub.Root) {
		errs = append(errs, fmt.Errorf("hub.root: %q must be an absolute path", c.Hub.Root))
	}
	errs = append(errs,
		oneOf("hub.profile", c.Hub.Profile, "auto", "lean", "standard", "plus"),
		oneOf("hub.disk_class", c.Hub.DiskClass, "auto", "small", "normal"),
		oneOf("log.level", c.Log.Level, "debug", "info", "warn", "error"),
		loopbackAddr("http.addr", c.HTTP.Addr),
		loopbackAddr("metrics.listen", c.Metrics.Listen),
		httpURL("feishu.api_base", c.Feishu.APIBase, true),
		httpURL("feishu.callback_url", c.Feishu.CallbackURL, false),
		positiveDuration("identity.feishu_org_sync", c.Identity.FeishuOrgSync),
		positiveDuration("identity.login_state_ttl", c.Identity.LoginStateTTL),
	)
	return errors.Join(errs...)
}

func httpURL(key, raw string, required bool) error {
	if raw == "" {
		if required {
			return fmt.Errorf("%s: must not be empty", key)
		}
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("%s: %q must be a valid http or https URL with a host", key, raw)
	}
	return nil
}

func positiveDuration(key, raw string) error {
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return fmt.Errorf("%s: %q must be a positive duration (e.g. 30m)", key, raw)
	}
	return nil
}

func oneOf(key, value string, allowed ...string) error {
	for _, a := range allowed {
		if value == a {
			return nil
		}
	}
	return fmt.Errorf("%s: %q is not one of %v", key, value, allowed)
}

func loopbackAddr(key, addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%s: %q: %w", key, addr, err)
	}
	if p, err := strconv.Atoi(port); err != nil || p < 0 || p > 65535 {
		return fmt.Errorf("%s: %q: port must be 0-65535", key, addr)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("%s: %q: guildd listens on loopback only (the hub has no public listener)", key, addr)
	}
	return nil
}

// SlogLevel returns Log.Level as a slog level.
func (c Config) SlogLevel() slog.Level {
	switch c.Log.Level {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// RemovedKeys lists keys from older releases that the file still sets and guildd ignores.
func (c Config) RemovedKeys() []string {
	var out []string
	if !c.Backup.Offsite.Target.IsZero() {
		out = append(out, "backup.offsite.target") // replaced by the backup_target table (R41)
	}
	return out
}
