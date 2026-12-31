package config

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// baseTOML returns the two required settings, with absolute paths for the
// current OS. TOML literal strings (single quotes) keep Windows backslashes.
func baseTOML(t *testing.T) (dataDir, keyFile, src string) {
	t.Helper()
	root := t.TempDir()
	dataDir = filepath.Join(root, "data")
	keyFile = filepath.Join(root, "master.key")
	return dataDir, keyFile, "data_dir = '" + dataDir + "'\nmaster_key_file = '" + keyFile + "'\n"
}

func TestParse_AppliesDefaults(t *testing.T) {
	dir, key, line := baseTOML(t)

	cfg, err := Parse(strings.NewReader(line))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	want := Default()
	want.DataDir = dir
	want.MasterKeyFile = key
	if cfg != want {
		t.Fatalf("got %+v, want %+v", cfg, want)
	}
}

func TestParse_OverridesEveryField(t *testing.T) {
	dir, key, line := baseTOML(t)
	src := line + `
region = "id-jkt-1"

[s3_api]
listen = "0.0.0.0:9000"
root_domain = "s3.example.com"

[admin_api]
listen = "127.0.0.1:9003"
token_sha256 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

[maintenance]
gc_interval = "30m"
gc_grace = "48h"
sweep_interval = "0s"
scrub_interval = "720h"
scrub_rate_mib = 10
snapshot_interval = "12h"
snapshot_keep = 14

[limits]
read_header_timeout = "5s"
idle_timeout = "1m"
shutdown_timeout = "45s"
max_header_bytes = 8192
body_idle_timeout = "30s"
requests_per_second = 50.5
requests_burst = 100
max_concurrent_requests = 20
min_free_percent = 10

[log]
level = "debug"
format = "json"
`
	cfg, err := Parse(strings.NewReader(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	want := Config{
		DataDir:       dir,
		MasterKeyFile: key,
		Region:        "id-jkt-1",
		S3API:         S3API{Listen: "0.0.0.0:9000", RootDomain: "s3.example.com"},
		AdminAPI: AdminAPI{
			Listen:      "127.0.0.1:9003",
			TokenSHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		},
		Maintenance: Maintenance{
			GCInterval: Duration{30 * time.Minute}, GCGrace: Duration{48 * time.Hour},
			ScrubInterval: Duration{720 * time.Hour}, ScrubRateMiB: 10,
			SnapshotInterval: Duration{12 * time.Hour}, SnapshotKeep: 14,
		},
		Limits: Limits{
			ReadHeaderTimeout: Duration{5 * time.Second},
			IdleTimeout:       Duration{time.Minute},
			ShutdownTimeout:   Duration{45 * time.Second},
			MaxHeaderBytes:    8192,
			BodyIdleTimeout:   Duration{30 * time.Second},
			RequestsPerSecond: 50.5,
			RequestsBurst:     100,

			MaxConcurrentRequests: 20,
			MinFreePercent:        10,
		},
		Log: Log{Level: "debug", Format: "json"},
	}
	if cfg != want {
		t.Fatalf("got %+v, want %+v", cfg, want)
	}
}

func TestParse_RejectsInvalidConfig(t *testing.T) {
	dir, _, line := baseTOML(t)
	keyLine := "data_dir = '" + dir + "'\n"
	token := "[admin_api]\ntoken_sha256 = \"" + strings.Repeat("a", 64) + "\"\n"

	tests := []struct {
		name    string
		src     string
		wantErr string
	}{
		{"malformed TOML", line + "region = ", "decode"},
		{"unknown top-level key (typo)", line + "regoin = \"x\"", "unknown keys: regoin"},
		{"unknown nested key", line + "[limits]\nmax_body = 1", "unknown keys: limits.max_body"},
		{"invalid duration", line + "[limits]\nidle_timeout = \"soon\"", "invalid duration"},
		{"missing data_dir", "", "data_dir is required"},
		{"relative data_dir", "data_dir = 'data'", "data_dir must be an absolute path"},
		{"missing master_key_file", keyLine, "master_key_file is required"},
		{"relative master_key_file", keyLine + "master_key_file = 'master.key'", "master_key_file must be an absolute path"},
		{"master key inside data_dir", keyLine + "master_key_file = '" + filepath.Join(dir, "keys", "master.key") + "'", "master_key_file must be outside data_dir"},
		{"uppercase region", line + "region = \"ID\"", "region must be"},
		{"empty region", line + "region = \"\"", "region must be"},
		{"listen without port", line + "[s3_api]\nlisten = \"localhost\"", "s3_api.listen"},
		{"root domain with a port", line + "[s3_api]\nroot_domain = \"s3.example.com:3900\"", "s3_api.root_domain"},
		{"root domain upper-case", line + "[s3_api]\nroot_domain = \"S3.Example.com\"", "s3_api.root_domain"},
		{"root domain with a scheme", line + "[s3_api]\nroot_domain = \"https://s3.example.com\"", "s3_api.root_domain"},
		{"zero read header timeout", line + "[limits]\nread_header_timeout = \"0s\"", "limits.read_header_timeout must be greater than 0"},
		{"negative idle timeout", line + "[limits]\nidle_timeout = \"-1s\"", "limits.idle_timeout must be greater than 0"},
		{"zero shutdown timeout", line + "[limits]\nshutdown_timeout = \"0s\"", "limits.shutdown_timeout must be greater than 0"},
		{"admin listen without port", line + "[admin_api]\nlisten = \"localhost\"", "admin_api.listen"},
		{"admin on the S3 address", line + "[admin_api]\nlisten = \"127.0.0.1:3900\"", "must differ from s3_api.listen"},
		{"web UI listen without port", line + token + "[web_ui]\nlisten = \"localhost\"", "web_ui.listen"},
		{"web UI on the admin address", line + token + "[web_ui]\nlisten = \"127.0.0.1:3903\"", "web_ui.listen must differ"},
		{"web UI without a token", line + "[web_ui]\nlisten = \"127.0.0.1:3904\"", "web_ui needs admin_api.token_sha256"},
		{"web UI S3 URL without scheme", line + "[web_ui]\ns3_url = \"s3.example.com\"", "web_ui.s3_url"},
		{"token hash not hex", line + "[admin_api]\ntoken_sha256 = \"secret\"", "admin_api.token_sha256"},
		{"negative gc interval", line + "[maintenance]\ngc_interval = \"-1h\"", "maintenance.gc_interval must not be negative"},
		{"grace below the minimum", line + "[maintenance]\ngc_grace = \"10m\"", "maintenance.gc_grace must be at least 1h"},
		{"negative scrub rate", line + "[maintenance]\nscrub_rate_mib = -1", "maintenance.scrub_rate_mib"},
		{"no snapshots kept", line + "[maintenance]\nsnapshot_keep = 0", "maintenance.snapshot_keep"},
		{"zero body idle timeout", line + "[limits]\nbody_idle_timeout = \"0s\"", "limits.body_idle_timeout must be greater than 0"},
		{"negative request rate", line + "[limits]\nrequests_per_second = -1.0", "limits.requests_per_second must not be negative"},
		{"zero burst", line + "[limits]\nrequests_burst = 0", "limits.requests_burst must be at least 1"},
		{"negative concurrency", line + "[limits]\nmax_concurrent_requests = -1", "limits.max_concurrent_requests must not be negative"},
		{"free space reserve too large", line + "[limits]\nmin_free_percent = 51", "limits.min_free_percent must be between"},
		{"header limit too small", line + "[limits]\nmax_header_bytes = 1024", "limits.max_header_bytes must be between"},
		{"header limit too large", line + "[limits]\nmax_header_bytes = 2097152", "limits.max_header_bytes must be between"},
		{"unknown log level", line + "[log]\nlevel = \"trace\"", "log.level must be"},
		{"unknown log format", line + "[log]\nformat = \"xml\"", "log.format must be"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse(strings.NewReader(tt.src))
			if err == nil {
				t.Fatalf("Parse succeeded, want error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %q does not contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestValidate_ReportsAllErrorsAtOnce(t *testing.T) {
	cfg := Default()
	cfg.Region = "BAD"
	cfg.Log.Format = "xml"

	err := cfg.Validate()

	for _, want := range []string{"data_dir is required", "master_key_file is required", "region must be", "log.format must be"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v does not mention %q", err, want)
		}
	}
}

func TestLoad(t *testing.T) {
	dir, _, line := baseTOML(t)
	path := filepath.Join(t.TempDir(), "jolang.toml")
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DataDir != dir {
		t.Fatalf("DataDir = %q, want %q", cfg.DataDir, dir)
	}
}

func TestLoad_MissingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "missing.toml"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("got %v, want fs.ErrNotExist", err)
	}
}

func TestLoad_InvalidFileNamesThePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jolang.toml")
	if err := os.WriteFile(path, []byte("region = \"x\""), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("error %v does not name %s", err, path)
	}
}

func TestLog_SlogLevel(t *testing.T) {
	tests := []struct {
		level string
		want  slog.Level
	}{
		{"debug", slog.LevelDebug},
		{"info", slog.LevelInfo},
		{"WARN", slog.LevelWarn},
		{"error", slog.LevelError},
	}
	for _, tt := range tests {
		t.Run(tt.level, func(t *testing.T) {
			got, err := Log{Level: tt.level}.SlogLevel()
			if err != nil || got != tt.want {
				t.Fatalf("got (%v, %v), want (%v, nil)", got, err, tt.want)
			}
		})
	}
}

func TestDuration_MarshalText(t *testing.T) {
	b, err := Duration{90 * time.Second}.MarshalText()
	if err != nil || string(b) != "1m30s" {
		t.Fatalf("got (%q, %v), want (\"1m30s\", nil)", b, err)
	}
}

func TestValidate_EphemeralPortsMayBeShared(t *testing.T) {
	cfg := Default()
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.MasterKeyFile = filepath.Join(t.TempDir(), "master.key")
	cfg.S3API.Listen, cfg.AdminAPI.Listen = "127.0.0.1:0", "127.0.0.1:0"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("port 0 for both listeners rejected: %v", err)
	}
}
