package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// writeConfig writes a config whose data_dir and master key live in a
// fresh temporary directory.
func writeConfig(t *testing.T, listen string) string {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "jolang.toml")
	src := "data_dir = '" + filepath.Join(root, "data") + "'\n" +
		"master_key_file = '" + filepath.Join(root, "keys", "master.key") + "'\n" +
		"[s3_api]\nlisten = '" + listen + "'\n" +
		"[limits]\nshutdown_timeout = '1s'\n"
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// run executes the CLI with args and returns what it printed.
func run(t *testing.T, cfg string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := newRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(append([]string{"--config", cfg}, args...))
	err := cmd.Execute()
	return out.String(), err
}

func mustRun(t *testing.T, cfg string, args ...string) string {
	t.Helper()
	out, err := run(t, cfg, args...)
	if err != nil {
		t.Fatalf("jolang %s: %v", strings.Join(args, " "), err)
	}
	return out
}

func TestVersionCommand(t *testing.T) {
	if out := mustRun(t, "unused.toml", "version"); out != "jolang dev\n" {
		t.Fatalf("output = %q, want \"jolang dev\\n\"", out)
	}
}

func TestDefaultConfigPath(t *testing.T) {
	t.Setenv("JOLANG_CONFIG", "")
	if got := defaultConfigPath(); got != "jolang.toml" {
		t.Fatalf("got %q, want jolang.toml", got)
	}
	t.Setenv("JOLANG_CONFIG", "/etc/jolang/jolang.toml")
	if got := defaultConfigPath(); got != "/etc/jolang/jolang.toml" {
		t.Fatalf("got %q, want the $JOLANG_CONFIG value", got)
	}
}

func TestInit_CreatesMasterKeyOnce(t *testing.T) {
	cfg := writeConfig(t, "127.0.0.1:0")
	keyFile := filepath.Join(filepath.Dir(cfg), "keys", "master.key")

	out := mustRun(t, cfg, "init")
	if !strings.Contains(out, "master key created") {
		t.Fatalf("first init: %q", out)
	}
	before, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}

	out = mustRun(t, cfg, "init")
	after, _ := os.ReadFile(keyFile)
	if !strings.Contains(out, "left untouched") || !bytes.Equal(before, after) {
		t.Fatalf("second init changed the master key or said %q", out)
	}
}

func TestCommandsNeedTheMasterKey(t *testing.T) {
	cfg := writeConfig(t, "127.0.0.1:0")

	_, err := run(t, cfg, "key", "list")
	if err == nil || !strings.Contains(err.Error(), "jolang init") {
		t.Fatalf("got %v, want a hint to run jolang init", err)
	}
}

func TestKeyAndBucketCommands(t *testing.T) {
	cfg := writeConfig(t, "127.0.0.1:0")
	mustRun(t, cfg, "init")

	out := mustRun(t, cfg, "key", "create", "laptop", "--create-bucket")
	id := regexp.MustCompile(`Access key ID:\s+(JK[A-Z2-7]{18})`).FindStringSubmatch(out)
	if id == nil || !regexp.MustCompile(`Secret access key: \S{40}`).MatchString(out) {
		t.Fatalf("key create output: %q", out)
	}
	keyID := id[1]
	if out := mustRun(t, cfg, "key", "list"); !strings.Contains(out, keyID) || !strings.Contains(out, "laptop") {
		t.Fatalf("key list: %q", out)
	}

	mustRun(t, cfg, "bucket", "create", "photos", "--owner", keyID)
	if out := mustRun(t, cfg, "bucket", "list"); !strings.Contains(out, "photos") || !strings.Contains(out, keyID+"=read+write+owner") {
		t.Fatalf("bucket list: %q", out)
	}

	other := regexp.MustCompile(`JK[A-Z2-7]{18}`).FindString(mustRun(t, cfg, "key", "create", "backup"))
	if out := mustRun(t, cfg, "bucket", "allow", "photos", "--key", other, "--read"); !strings.Contains(out, "read") {
		t.Fatalf("allow: %q", out)
	}
	if out := mustRun(t, cfg, "bucket", "list"); !strings.Contains(out, other+"=read") {
		t.Fatalf("grant not listed: %q", out)
	}
	if out := mustRun(t, cfg, "bucket", "deny", "photos", "--key", other); !strings.Contains(out, "no access") {
		t.Fatalf("deny: %q", out)
	}
	if out := mustRun(t, cfg, "bucket", "list"); strings.Contains(out, other) {
		t.Fatalf("revoked key still listed: %q", out)
	}
}

func TestAdminCommandRejections(t *testing.T) {
	cfg := writeConfig(t, "127.0.0.1:0")
	mustRun(t, cfg, "init")
	keyID := regexp.MustCompile(`JK[A-Z2-7]{18}`).FindString(mustRun(t, cfg, "key", "create", "k"))

	tests := []struct {
		name string
		args []string
		want string
	}{
		{"bucket for an unknown owner", []string{"bucket", "create", "photos", "--owner", "JKNOPE"}, "access key not found"},
		{"invalid bucket name", []string{"bucket", "create", "Bad_Name", "--owner", keyID}, "invalid bucket name"},
		{"allow without a permission", []string{"bucket", "allow", "photos", "--key", keyID}, "choose at least one"},
		{"allow an unknown key", []string{"bucket", "allow", "photos", "--key", "JKNOPE", "--read"}, "access key not found"},
		{"allow on a missing bucket", []string{"bucket", "allow", "missing", "--key", keyID, "--write", "--owner"}, "bucket not found"},
		{"invalid key name", []string{"key", "create", ""}, "invalid key name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := run(t, cfg, tt.args...)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want an error containing %q", err, tt.want)
			}
		})
	}
}

func TestRunServer_MissingConfig(t *testing.T) {
	err := runServer(t.Context(), filepath.Join(t.TempDir(), "missing.toml"), io.Discard, nil)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("got %v, want fs.ErrNotExist", err)
	}
}

func TestRunServer_AddressInUse(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	cfg := writeConfig(t, busy.Addr().String())
	mustRun(t, cfg, "init")

	err = runServer(t.Context(), cfg, io.Discard, nil)
	if err == nil || !strings.Contains(err.Error(), "listen on") {
		t.Fatalf("got %v, want a listen error", err)
	}
}

func TestRunServer_ServesS3UntilCancelled(t *testing.T) {
	cfg := writeConfig(t, "127.0.0.1:0")
	mustRun(t, cfg, "init")
	// A leftover of an upload interrupted by a crash.
	tmpDir := filepath.Join(filepath.Dir(cfg), "data", "tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "block-123"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	addrc := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() { done <- runServer(ctx, cfg, &logs, func(a net.Addr) { addrc <- a }) }()

	addr := <-addrc
	resp, err := http.Get("http://" + addr.String() + "/")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unsigned request got %d, want 403", resp.StatusCode)
	}
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runServer = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runServer did not stop after cancel")
	}
	for _, want := range []string{"removed leftovers of interrupted uploads", "jolang started", "op=ListBuckets", "status=403", "jolang stopped"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs lack %q: %q", want, logs.String())
		}
	}
}
