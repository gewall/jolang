package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/adminapi"
)

const testToken = "cmd-test-admin-token"

// writeConfig writes a config whose data_dir and master key live in a fresh
// temporary directory. adminListen "" disables the Admin API.
func writeConfig(t *testing.T, listen, adminListen string) string {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "jolang.toml")
	src := "data_dir = '" + filepath.Join(root, "data") + "'\n" +
		"master_key_file = '" + filepath.Join(root, "keys", "master.key") + "'\n" +
		"[s3_api]\nlisten = '" + listen + "'\n" +
		"[admin_api]\nlisten = '" + adminListen + "'\ntoken_sha256 = '" + adminapi.HashToken(testToken) + "'\n" +
		"[limits]\nshutdown_timeout = '10s'\n"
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

// startServer runs the server until the test ends and returns its addresses.
func startServer(t *testing.T, cfg string) (listeners, *bytes.Buffer) {
	t.Helper()
	logs := &bytes.Buffer{}
	ctx, cancel := context.WithCancel(context.Background())
	addrs := make(chan listeners, 1)
	done := make(chan error, 1)
	go func() { done <- runServer(ctx, cfg, logs, func(l listeners) { addrs <- l }) }()
	var l listeners
	select {
	case l = <-addrs:
	case err := <-done:
		t.Fatalf("server did not start: %v", err)
	}
	t.Cleanup(func() {
		// The transport may have dialed a spare connection that never carried
		// a request; Shutdown waits up to 5s for those. Close them first.
		http.DefaultTransport.(*http.Transport).CloseIdleConnections()
		cancel()
		if err := <-done; err != nil {
			t.Errorf("server stopped with %v", err)
		}
	})
	return l, logs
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
	cfg := writeConfig(t, "127.0.0.1:0", "127.0.0.1:0")
	keyFile := filepath.Join(filepath.Dir(cfg), "keys", "master.key")

	if out := mustRun(t, cfg, "init"); !strings.Contains(out, "master key created") {
		t.Fatalf("first init: %q", out)
	}
	before, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	out := mustRun(t, cfg, "init")
	after, _ := os.ReadFile(keyFile)
	if !strings.Contains(out, "left untouched") || !bytes.Equal(before, after) {
		t.Fatalf("second init changed the master key or said %q", out)
	}
}

func TestAdminToken(t *testing.T) {
	out := mustRun(t, "unused.toml", "admin-token")
	m := regexp.MustCompile(`Admin token \(shown only now\): (\S+)`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no token in %q", out)
	}
	if !strings.Contains(out, `token_sha256 = "`+adminapi.HashToken(m[1])+`"`) {
		t.Fatalf("printed hash does not match the token: %q", out)
	}
	if len(m[1]) < 40 {
		t.Fatalf("token %q is too short", m[1])
	}
}

func TestAdminCommandsNeedTheToken(t *testing.T) {
	t.Setenv(adminTokenEnv, "")
	_, err := run(t, writeConfig(t, "127.0.0.1:0", "127.0.0.1:0"), "key", "list")
	if err == nil || !strings.Contains(err.Error(), adminTokenEnv) {
		t.Fatalf("got %v, want a hint to set %s", err, adminTokenEnv)
	}
}

func TestAdminCommandsWithoutServer(t *testing.T) {
	t.Setenv(adminTokenEnv, testToken)
	cfg := writeConfig(t, "127.0.0.1:0", "127.0.0.1:1") // nothing listens on port 1
	if _, err := run(t, cfg, "status"); err == nil || !strings.Contains(err.Error(), "is the server running") {
		t.Fatalf("got %v, want a connection hint", err)
	}

	disabled := writeConfig(t, "127.0.0.1:0", "")
	if _, err := run(t, disabled, "status"); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("got %v, want the Admin API reported disabled", err)
	}
	if _, err := run(t, filepath.Join(t.TempDir(), "missing.toml"), "status"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("got %v, want the missing config reported", err)
	}
}

func TestServerWithAdminCLI(t *testing.T) {
	cfg := writeConfig(t, "127.0.0.1:0", "127.0.0.1:0")
	mustRun(t, cfg, "init")
	l, logs := startServer(t, cfg)
	t.Setenv(adminTokenEnv, testToken)
	admin := "--admin-url=http://" + l.Admin.String()
	cli := func(args ...string) string { t.Helper(); return mustRun(t, cfg, append([]string{admin}, args...)...) }

	out := cli("key", "create", "laptop", "--create-bucket")
	keyID := regexp.MustCompile(`Access key ID:\s+(JK[A-Z2-7]{18})`).FindStringSubmatch(out)
	if keyID == nil || !regexp.MustCompile(`Secret access key: \S{40}`).MatchString(out) {
		t.Fatalf("key create: %q", out)
	}
	owner := keyID[1]
	other := regexp.MustCompile(`JK[A-Z2-7]{18}`).FindString(cli("key", "create", "backup"))
	if out := cli("key", "list"); !strings.Contains(out, owner) || !strings.Contains(out, "backup") {
		t.Fatalf("key list: %q", out)
	}

	cli("bucket", "create", "photos", "--owner", owner)
	cli("bucket", "allow", "photos", "--key", other, "--read", "--write")
	if out := cli("bucket", "list"); !strings.Contains(out, owner+"=read+write+owner") || !strings.Contains(out, other+"=read+write") {
		t.Fatalf("bucket list: %q", out)
	}
	cli("bucket", "deny", "photos", "--key", other)
	cli("key", "delete", other)
	if out := cli("key", "list"); strings.Contains(out, other) {
		t.Fatalf("deleted key still listed: %q", out)
	}

	var gc map[string]any
	if err := json.Unmarshal([]byte(cli("gc", "--sweep")), &gc); err != nil || gc["swept"] != true {
		t.Fatalf("gc output %v (%v)", gc, err)
	}
	if out := cli("scrub"); !strings.Contains(out, `"checked"`) {
		t.Fatalf("scrub: %q", out)
	}
	var snap map[string]any
	if err := json.Unmarshal([]byte(cli("snapshot")), &snap); err != nil || !strings.HasSuffix(snap["path"].(string), ".db") {
		t.Fatalf("snapshot output %v (%v)", snap, err)
	}
	if out := cli("status"); !strings.Contains(out, `"last_snapshot"`) || !strings.Contains(out, `"Objects"`) {
		t.Fatalf("status: %q", out)
	}

	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"bucket", "create", "Bad_Name", "--owner", owner}, "InvalidBucketName"},
		{[]string{"bucket", "allow", "photos", "--key", owner}, "choose at least one"},
		{[]string{"bucket", "allow", "missing", "--key", owner, "--read"}, "BucketNotFound"},
		{[]string{"key", "delete", "JKNOPE"}, "KeyNotFound"},
	} {
		if _, err := run(t, cfg, append([]string{admin}, tt.args...)...); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("jolang %v = %v, want %q", tt.args, err, tt.want)
		}
	}

	resp, err := http.Get("http://" + l.Admin.String() + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "jolang_snapshot_last_bytes") || !strings.Contains(string(body), "jolang_buckets 1") {
		t.Fatal("metrics missing from /metrics")
	}
	resp, err = http.Get("http://" + l.S3.String() + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unsigned S3 request got %d, want 403", resp.StatusCode)
	}
	if !strings.Contains(logs.String(), "msg=admin") || !strings.Contains(logs.String(), "path=/v1/keys") {
		t.Fatal("admin calls not audited")
	}
}

func TestRestoreSnapshot(t *testing.T) {
	cfg := writeConfig(t, "127.0.0.1:0", "127.0.0.1:0")
	mustRun(t, cfg, "init")
	t.Setenv(adminTokenEnv, testToken)
	dataDir := filepath.Join(filepath.Dir(cfg), "data")

	// Take a snapshot with one key, then add a second key afterwards.
	logs := &bytes.Buffer{}
	ctx, cancel := context.WithCancel(context.Background())
	addrs := make(chan listeners, 1)
	done := make(chan error, 1)
	go func() { done <- runServer(ctx, cfg, logs, func(l listeners) { addrs <- l }) }()
	l := <-addrs
	admin := "--admin-url=http://" + l.Admin.String()
	mustRun(t, cfg, admin, "key", "create", "before")
	var snap map[string]any
	if err := json.Unmarshal([]byte(mustRun(t, cfg, admin, "snapshot")), &snap); err != nil {
		t.Fatal(err)
	}
	mustRun(t, cfg, admin, "key", "create", "after")

	snapshot := snap["path"].(string)
	if _, err := run(t, cfg, "restore-snapshot", snapshot); err == nil || !strings.Contains(err.Error(), "stop the server") {
		t.Fatalf("restore while running = %v, want a refusal", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	junk := filepath.Join(t.TempDir(), "junk.db")
	if err := os.WriteFile(junk, []byte("not a database, padded well past a page header"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, cfg, "restore-snapshot", junk); err == nil || !strings.Contains(err.Error(), "snapshot unusable") {
		t.Fatalf("restore of junk = %v", err)
	}

	out := mustRun(t, cfg, "restore-snapshot", snapshot)
	if !strings.Contains(out, "restored") || !strings.Contains(out, "jolang scrub") {
		t.Fatalf("restore output %q", out)
	}
	if matches, _ := filepath.Glob(filepath.Join(dataDir, "meta.db.before-restore-*")); len(matches) != 1 {
		t.Fatalf("previous metadata not kept aside: %v", matches)
	}

	l2, _ := startServer(t, cfg)
	keysOut := mustRun(t, cfg, "--admin-url=http://"+l2.Admin.String(), "key", "list")
	if !strings.Contains(keysOut, "before") || strings.Contains(keysOut, "after") {
		t.Fatalf("after restore, keys are %q: want the snapshot's state", keysOut)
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

	for name, cfg := range map[string]string{
		"s3":    writeConfig(t, busy.Addr().String(), "127.0.0.1:0"),
		"admin": writeConfig(t, "127.0.0.1:0", busy.Addr().String()),
	} {
		t.Run(name, func(t *testing.T) {
			mustRun(t, cfg, "init")
			err := runServer(t.Context(), cfg, io.Discard, nil)
			if err == nil || !strings.Contains(err.Error(), "listen on "+busy.Addr().String()) {
				t.Fatalf("got %v, want a listen error", err)
			}
		})
	}
}

func TestRunServer_WithoutAdminAPI(t *testing.T) {
	cfg := writeConfig(t, "127.0.0.1:0", "")
	mustRun(t, cfg, "init")
	l, logs := startServer(t, cfg)
	if l.Admin != nil {
		t.Fatalf("admin listener %v although disabled", l.Admin)
	}
	_ = logs
}

func TestRunServer_CleansCrashLeftovers(t *testing.T) {
	cfg := writeConfig(t, "127.0.0.1:0", "127.0.0.1:0")
	mustRun(t, cfg, "init")
	tmpDir := filepath.Join(filepath.Dir(cfg), "data", "tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "block-123"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, logs := startServer(t, cfg)
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logs.String(), "jolang started") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), "removed leftovers of interrupted uploads") {
		t.Fatalf("leftovers not reported: %q", logs.String())
	}
}

// Starting on an empty database would make the next sweep delete every block.
func TestRunServer_RefusesBlocksWithoutMetadata(t *testing.T) {
	cfg := writeConfig(t, "127.0.0.1:0", "127.0.0.1:0")
	mustRun(t, cfg, "init")
	data := filepath.Join(filepath.Dir(cfg), "data")
	if err := os.MkdirAll(filepath.Join(data, "blocks", "ab"), 0o700); err != nil {
		t.Fatal(err)
	}
	err := runServer(t.Context(), cfg, io.Discard, nil)
	if err == nil || !strings.Contains(err.Error(), "restore-snapshot") {
		t.Fatalf("server on blocks without meta.db: %v, want it refused with a hint", err)
	}
	if _, err := os.Stat(filepath.Join(data, "meta.db")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("an empty meta.db was created: %v", err)
	}
}

func TestRunServer_WebUI(t *testing.T) {
	cfg := writeConfig(t, "127.0.0.1:0", "127.0.0.1:0")
	f, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, werr := f.WriteString("[web_ui]\nlisten = '127.0.0.1:0'\n")
	if err := errors.Join(werr, f.Close()); err != nil {
		t.Fatal(err)
	}
	mustRun(t, cfg, "init")
	l, _ := startServer(t, cfg)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Jar: jar}
	resp, err := c.PostForm("http://"+l.UI.String()+"/ui/login", url.Values{"token": {testToken}})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Data not checked yet") {
		t.Fatalf("overview after sign in: %d %s", resp.StatusCode, body)
	}

	resp, err = c.Get("http://" + l.S3.String() + "/bucket/evil.html")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get("Content-Security-Policy") != "sandbox" {
		t.Fatal("S3 responses are not sandboxed while the UI is on")
	}
}
