// Package config loads and validates the jolang TOML configuration file.
package config

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Config is the root of jolang.toml.
type Config struct {
	// DataDir holds metadata and blocks. It must be an absolute path.
	DataDir string `toml:"data_dir"`
	// MasterKeyFile holds the key that seals access key secrets. It must be
	// an absolute path outside DataDir, so a copy of the data never carries
	// the key that opens it.
	MasterKeyFile string `toml:"master_key_file"`
	// Region is the region name clients sign requests for (SigV4 scope).
	Region      string      `toml:"region"`
	S3API       S3API       `toml:"s3_api"`
	AdminAPI    AdminAPI    `toml:"admin_api"`
	WebUI       WebUI       `toml:"web_ui"`
	Limits      Limits      `toml:"limits"`
	Maintenance Maintenance `toml:"maintenance"`
	Log         Log         `toml:"log"`
}

// AdminAPI configures the operator endpoint (keys, buckets, maintenance,
// health, metrics).
type AdminAPI struct {
	// Listen is a host:port address; empty disables the Admin API.
	Listen string `toml:"listen"`
	// TokenSHA256 is the hex SHA-256 of the admin bearer token. The token
	// itself is never stored. Empty disables the /v1 endpoints.
	TokenSHA256 string `toml:"token_sha256"`
}

// WebUI configures the browser interface for the operator, served under
// /ui/. Signing in takes the admin token.
type WebUI struct {
	// Listen is a host:port address; empty (the default) disables the UI.
	Listen string `toml:"listen"`
	// S3URL is the public S3 endpoint shown in client setup instructions.
	// Empty means http://<s3_api.listen>.
	S3URL string `toml:"s3_url"`
}

// MinGCGrace is the shortest allowed grace period. A block written by an
// upload is unreferenced until the upload commits; the grace period must
// outlast the slowest upload, or collection could delete its blocks.
const MinGCGrace = time.Hour

// Maintenance schedules background jobs. A zero interval disables a job.
type Maintenance struct {
	GCInterval       Duration `toml:"gc_interval"`
	GCGrace          Duration `toml:"gc_grace"`
	SweepInterval    Duration `toml:"sweep_interval"`
	ScrubInterval    Duration `toml:"scrub_interval"`
	ScrubRateMiB     int      `toml:"scrub_rate_mib"` // MiB/s; 0 means unlimited
	SnapshotInterval Duration `toml:"snapshot_interval"`
	SnapshotKeep     int      `toml:"snapshot_keep"`
}

// S3API configures the S3-compatible HTTP endpoint.
type S3API struct {
	// Listen is a host:port address, for example "127.0.0.1:3900".
	Listen string `toml:"listen"`
	// RootDomain enables virtual-host style requests: with "s3.example.com",
	// photos.s3.example.com/a.jpg addresses bucket "photos". Optional.
	RootDomain string `toml:"root_domain"`
}

// Limits bounds what a single client can make the server hold on to.
type Limits struct {
	// ReadHeaderTimeout caps how long a client may take to send request headers.
	ReadHeaderTimeout Duration `toml:"read_header_timeout"`
	// IdleTimeout closes keep-alive connections that stay idle this long.
	IdleTimeout Duration `toml:"idle_timeout"`
	// ShutdownTimeout is how long in-flight requests may finish on shutdown.
	ShutdownTimeout Duration `toml:"shutdown_timeout"`
	// MaxHeaderBytes caps the size of request headers.
	MaxHeaderBytes int `toml:"max_header_bytes"`
	// BodyIdleTimeout cuts a request or response body that makes no
	// progress for this long.
	BodyIdleTimeout Duration `toml:"body_idle_timeout"`
	// RequestsPerSecond and RequestsBurst limit each access key; 0
	// requests per second disables the limit.
	RequestsPerSecond float64 `toml:"requests_per_second"`
	RequestsBurst     int     `toml:"requests_burst"`
	// MaxConcurrentRequests bounds memory: every running S3 request may hold
	// a block or two of 1 MiB. 0 disables the limit.
	MaxConcurrentRequests int `toml:"max_concurrent_requests"`
	// MinFreePercent of the data disk is kept free by refusing uploads, so
	// deletes and garbage collection always have room to work. 0 disables it.
	MinFreePercent int `toml:"min_free_percent"`
}

// Log configures structured logging.
type Log struct {
	// Level is one of debug, info, warn, error.
	Level string `toml:"level"`
	// Format is text or json.
	Format string `toml:"format"`
}

// Bounds for MaxHeaderBytes: below the minimum SigV4 headers no longer fit,
// above the maximum a single client can pin too much memory.
const (
	MinHeaderBytes = 4 << 10
	MaxHeaderBytes = 1 << 20
)

var (
	sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	regionPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	domainPattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// Duration is a time.Duration written as a string such as "10s" in TOML.
type Duration struct {
	time.Duration
}

// UnmarshalText parses strings accepted by time.ParseDuration.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", b, err)
	}
	d.Duration = v
	return nil
}

// MarshalText writes the duration in time.Duration's string form.
func (d Duration) MarshalText() ([]byte, error) {
	return []byte(d.String()), nil
}

// Default returns the values used for every field the file leaves out.
// It has no DataDir: that must always be chosen explicitly.
func Default() Config {
	return Config{
		Region:   "jolang",
		S3API:    S3API{Listen: "127.0.0.1:3900"},
		AdminAPI: AdminAPI{Listen: "127.0.0.1:3903"},
		Maintenance: Maintenance{
			GCInterval:       Duration{time.Hour},
			GCGrace:          Duration{24 * time.Hour},
			SweepInterval:    Duration{24 * time.Hour},
			ScrubInterval:    Duration{7 * 24 * time.Hour},
			ScrubRateMiB:     50,
			SnapshotInterval: Duration{24 * time.Hour},
			SnapshotKeep:     7,
		},
		Limits: Limits{
			ReadHeaderTimeout: Duration{10 * time.Second},
			IdleTimeout:       Duration{120 * time.Second},
			ShutdownTimeout:   Duration{30 * time.Second},
			MaxHeaderBytes:    64 << 10,
			BodyIdleTimeout:   Duration{60 * time.Second},
			RequestsPerSecond: 500,
			RequestsBurst:     1000,

			MaxConcurrentRequests: 100,
			MinFreePercent:        5,
		},
		Log: Log{Level: "info", Format: "text"},
	}
}

// Load reads the TOML file at path on top of Default and validates it.
func Load(path string) (Config, error) {
	f, err := os.Open(path) // #nosec G304 -- the path is chosen by the operator.
	if err != nil {
		return Config{}, fmt.Errorf("open config: %w", err)
	}
	defer f.Close()
	cfg, err := Parse(f)
	if err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes TOML from r on top of Default and validates the result.
// Unknown keys are rejected so a typo in a setting is never silently ignored.
func Parse(r io.Reader) (Config, error) {
	cfg := Default()
	md, err := toml.NewDecoder(r).Decode(&cfg)
	if err != nil {
		return Config{}, fmt.Errorf("decode: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return Config{}, fmt.Errorf("unknown keys: %s", strings.Join(keys, ", "))
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate reports every invalid field at once.
func (c Config) Validate() error {
	var errs []error
	switch {
	case c.DataDir == "":
		errs = append(errs, errors.New("data_dir is required"))
	case !filepath.IsAbs(c.DataDir):
		errs = append(errs, fmt.Errorf("data_dir must be an absolute path, got %q", c.DataDir))
	}
	switch {
	case c.MasterKeyFile == "":
		errs = append(errs, errors.New("master_key_file is required"))
	case !filepath.IsAbs(c.MasterKeyFile):
		errs = append(errs, fmt.Errorf("master_key_file must be an absolute path, got %q", c.MasterKeyFile))
	case c.DataDir != "" && isWithin(c.MasterKeyFile, c.DataDir):
		errs = append(errs, fmt.Errorf("master_key_file must be outside data_dir, got %q", c.MasterKeyFile))
	}
	if !regionPattern.MatchString(c.Region) {
		errs = append(errs, fmt.Errorf("region must be 1-32 lowercase letters, digits or '-', got %q", c.Region))
	}
	if _, _, err := net.SplitHostPort(c.S3API.Listen); err != nil {
		errs = append(errs, fmt.Errorf("s3_api.listen: %w", err))
	}
	if l := c.AdminAPI.Listen; l != "" {
		if _, port, err := net.SplitHostPort(l); err != nil {
			errs = append(errs, fmt.Errorf("admin_api.listen: %w", err))
		} else if l == c.S3API.Listen && port != "0" { // port 0 picks a free port for each
			errs = append(errs, errors.New("admin_api.listen must differ from s3_api.listen"))
		}
	}
	if t := c.AdminAPI.TokenSHA256; t != "" && !sha256Pattern.MatchString(t) {
		errs = append(errs, errors.New("admin_api.token_sha256 must be 64 lower-case hex characters (see `jolang admin-token`)"))
	}
	errs = append(errs, c.validateWebUI()...)
	errs = append(errs, c.Maintenance.validate()...)
	if d := c.S3API.RootDomain; d != "" && !domainPattern.MatchString(d) {
		errs = append(errs, fmt.Errorf("s3_api.root_domain must be a lower-case host name without port, got %q", d))
	}
	errs = append(errs, c.Limits.validate()...)
	errs = append(errs, c.Log.validate()...)
	return errors.Join(errs...)
}

func (c Config) validateWebUI() []error {
	var errs []error
	if l := c.WebUI.Listen; l != "" {
		if _, port, err := net.SplitHostPort(l); err != nil {
			errs = append(errs, fmt.Errorf("web_ui.listen: %w", err))
		} else if port != "0" && (l == c.S3API.Listen || l == c.AdminAPI.Listen) {
			errs = append(errs, errors.New("web_ui.listen must differ from s3_api.listen and admin_api.listen"))
		}
		if c.AdminAPI.TokenSHA256 == "" {
			errs = append(errs, errors.New("web_ui needs admin_api.token_sha256 (see `jolang admin-token`)"))
		}
	}
	if s := c.WebUI.S3URL; s != "" {
		if u, err := url.Parse(s); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf("web_ui.s3_url must be an http(s) URL, got %q", s))
		}
	}
	return errs
}

// isWithin reports whether path is dir or lies below it.
func isWithin(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (m Maintenance) validate() []error {
	var errs []error
	for _, d := range []struct {
		name string
		v    Duration
	}{
		{"maintenance.gc_interval", m.GCInterval},
		{"maintenance.sweep_interval", m.SweepInterval},
		{"maintenance.scrub_interval", m.ScrubInterval},
		{"maintenance.snapshot_interval", m.SnapshotInterval},
	} {
		if d.v.Duration < 0 {
			errs = append(errs, fmt.Errorf("%s must not be negative (0 disables the job), got %s", d.name, d.v))
		}
	}
	if m.GCGrace.Duration < MinGCGrace {
		errs = append(errs, fmt.Errorf("maintenance.gc_grace must be at least %s, got %s", MinGCGrace, m.GCGrace))
	}
	if m.ScrubRateMiB < 0 {
		errs = append(errs, fmt.Errorf("maintenance.scrub_rate_mib must not be negative, got %d", m.ScrubRateMiB))
	}
	if m.SnapshotKeep < 1 {
		errs = append(errs, fmt.Errorf("maintenance.snapshot_keep must be at least 1, got %d", m.SnapshotKeep))
	}
	return errs
}

func (l Limits) validate() []error {
	var errs []error
	positive := []struct {
		name string
		d    Duration
	}{
		{"limits.read_header_timeout", l.ReadHeaderTimeout},
		{"limits.idle_timeout", l.IdleTimeout},
		{"limits.shutdown_timeout", l.ShutdownTimeout},
		{"limits.body_idle_timeout", l.BodyIdleTimeout},
	}
	for _, p := range positive {
		if p.d.Duration <= 0 {
			errs = append(errs, fmt.Errorf("%s must be greater than 0, got %s", p.name, p.d))
		}
	}
	if l.RequestsPerSecond < 0 {
		errs = append(errs, fmt.Errorf("limits.requests_per_second must not be negative, got %v", l.RequestsPerSecond))
	}
	if l.RequestsBurst < 1 {
		errs = append(errs, fmt.Errorf("limits.requests_burst must be at least 1, got %d", l.RequestsBurst))
	}
	if l.MaxConcurrentRequests < 0 {
		errs = append(errs, fmt.Errorf("limits.max_concurrent_requests must not be negative, got %d", l.MaxConcurrentRequests))
	}
	if l.MinFreePercent < 0 || l.MinFreePercent > 50 {
		errs = append(errs, fmt.Errorf("limits.min_free_percent must be between 0 and 50, got %d", l.MinFreePercent))
	}
	if l.MaxHeaderBytes < MinHeaderBytes || l.MaxHeaderBytes > MaxHeaderBytes {
		errs = append(errs, fmt.Errorf("limits.max_header_bytes must be between %d and %d, got %d",
			MinHeaderBytes, MaxHeaderBytes, l.MaxHeaderBytes))
	}
	return errs
}

func (l Log) validate() []error {
	var errs []error
	if _, err := l.SlogLevel(); err != nil {
		errs = append(errs, err)
	}
	if l.Format != "text" && l.Format != "json" {
		errs = append(errs, fmt.Errorf("log.format must be text or json, got %q", l.Format))
	}
	return errs
}

var logLevels = map[string]slog.Level{
	"debug": slog.LevelDebug,
	"info":  slog.LevelInfo,
	"warn":  slog.LevelWarn,
	"error": slog.LevelError,
}

// SlogLevel converts Level to a slog.Level.
func (l Log) SlogLevel() (slog.Level, error) {
	lvl, ok := logLevels[strings.ToLower(l.Level)]
	if !ok {
		return 0, fmt.Errorf("log.level must be debug, info, warn or error, got %q", l.Level)
	}
	return lvl, nil
}
