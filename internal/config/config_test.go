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

[limits]
read_header_timeout = "5s"
idle_timeout = "1m"
shutdown_timeout = "45s"
max_header_bytes = 8192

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
		S3API:         S3API{Listen: "0.0.0.0:9000"},
		Limits: Limits{
			ReadHeaderTimeout: Duration{5 * time.Second},
			IdleTimeout:       Duration{time.Minute},
			ShutdownTimeout:   Duration{45 * time.Second},
			MaxHeaderBytes:    8192,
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
		{"zero read header timeout", line + "[limits]\nread_header_timeout = \"0s\"", "limits.read_header_timeout must be greater than 0"},
		{"negative idle timeout", line + "[limits]\nidle_timeout = \"-1s\"", "limits.idle_timeout must be greater than 0"},
		{"zero shutdown timeout", line + "[limits]\nshutdown_timeout = \"0s\"", "limits.shutdown_timeout must be greater than 0"},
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
