package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/secrets"
	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
)

func writeFile(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, "Library", "Application Support", "MailBroker")
	path, err := configPath("")
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(dir, "config.json") {
		t.Fatalf("default config path = %q", path)
	}
	c, err := loadConfig(path) // missing file: defaults
	if err != nil {
		t.Fatal(err)
	}
	if c.Port != 8025 || c.Database != filepath.Join(dir, "mailbroker.db") ||
		c.CredentialsFile != filepath.Join(dir, "credentials.json") ||
		time.Duration(c.SyncInterval) != mbsync.DefaultInterval {
		t.Fatalf("defaults = %+v", c)
	}
}

func TestLoadConfigFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	home, _ := os.UserHomeDir()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	writeFile(t, path, `{"port": 18999, "credentials_file": "~/creds.json", "database": "data/mb.db", "sync_interval": "90s"}`)
	c, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Port != 18999 || c.CredentialsFile != filepath.Join(home, "creds.json") ||
		c.Database != filepath.Join(dir, "data", "mb.db") || time.Duration(c.SyncInterval) != 90*time.Second {
		t.Fatalf("config = %+v", c)
	}
}

func TestConfigPathOverrides(t *testing.T) {
	t.Setenv(envConfig, "/tmp/from-env.json")
	if p, _ := configPath(""); p != "/tmp/from-env.json" {
		t.Errorf("env path = %q", p)
	}
	if p, _ := configPath("/tmp/flag.json"); p != "/tmp/flag.json" {
		t.Errorf("flag path = %q", p)
	}
}

func TestLoadConfigRejects(t *testing.T) {
	for _, tc := range []struct{ name, json, want string }{
		{"prototype config", `{"listen": "127.0.0.1:8025", "api_key": "x"}`, "prototype"},
		{"port out of range", `{"port": 70000}`, "out of range"},
		{"bad interval", `{"sync_interval": "soon"}`, "sync_interval"},
		{"numeric interval", `{"sync_interval": 300}`, "sync_interval"},
		{"too short interval", `{"sync_interval": "5s"}`, "shorter"},
		{"not json", `port = 1`, "parse"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			writeFile(t, path, tc.json)
			_, err := loadConfig(path)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one mentioning %q", err, tc.want)
			}
		})
	}
}

func TestRunCommands(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), []string{"version"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "mailbroker ") {
		t.Fatalf("version printed %q", out.String())
	}
	for _, args := range [][]string{nil, {"keygen"}, {"auth"}, {"serve", "extra"}, {"-nope", "serve"}} {
		var ue usageError
		if err := run(context.Background(), args, io.Discard, io.Discard); !errors.As(err, &ue) {
			t.Errorf("run(%q) = %v, want a usage error", args, err)
		}
	}
}

func TestMCPNeedsKeyAndDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	writeFile(t, path, `{"database": "mb.db"}`)
	t.Setenv("MAILBROKER_KEY", "")
	err := run(context.Background(), []string{"mcp", "-config", path}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "MAILBROKER_KEY") {
		t.Fatalf("mcp without key: %v", err)
	}
	// With a key but no database, mcp refuses before touching the Keychain.
	err = runMCP(context.Background(), &Config{Database: filepath.Join(dir, "mb.db")}, secrets.NewMemory(), "mb_x")
	if err == nil || !strings.Contains(err.Error(), "run `mailbroker serve` first") {
		t.Fatalf("mcp without database: %v", err)
	}
	// A database file but no key: refuses too, and creates no key.
	writeFile(t, filepath.Join(dir, "mb.db"), "")
	sec := secrets.NewMemory()
	err = runMCP(context.Background(), &Config{Database: filepath.Join(dir, "mb.db")}, sec, "mb_x")
	if err == nil || !strings.Contains(err.Error(), "no database key") {
		t.Fatalf("mcp without database key: %v", err)
	}
	if _, err := sec.Get(secrets.DatabaseKeyName); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatal("mcp created a database key")
	}
}

// syncBuffer is a bytes.Buffer safe to read while serve writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestServe runs the serve command on a free port with in-memory secrets
// and a temp database: it prints the setup code, answers /healthz, serves
// the admin sign-in page, refuses /mcp without a key, and stops on cancel.
func TestServe(t *testing.T) {
	ls, err := listen(0)
	if err != nil {
		t.Fatal(err)
	}
	port := ls[0].Addr().(*net.TCPAddr).Port
	ls.Close()
	if ls, err = listen(port); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg := &Config{Port: port, Database: filepath.Join(dir, "db", "mb.db"),
		CredentialsFile: filepath.Join(dir, "missing.json"), SyncInterval: Duration(time.Minute)}
	sec := secrets.NewMemory()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &syncBuffer{}
	done := make(chan error, 1)
	go func() { done <- serve(ctx, cfg, sec, ls, out) }()

	base := "http://localhost:" + strconv.Itoa(port)
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), "MailBroker ") {
		if time.Now().After(deadline) {
			t.Fatalf("serve did not start; output %q", out.String())
		}
		select {
		case err := <-done:
			t.Fatalf("serve exited: %v; output %q", err, out.String())
		case <-time.After(20 * time.Millisecond):
		}
	}
	if !regexp.MustCompile(`setup code: \S+`).MatchString(out.String()) ||
		!strings.Contains(out.String(), base+"/admin/setup") {
		t.Errorf("no setup code printed: %q", out.String())
	}
	if _, err := sec.Get(secrets.DatabaseKeyName); err != nil {
		t.Errorf("database key not created: %v", err)
	}

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(url string) (int, string, string) {
		t.Helper()
		resp, err := noRedirect.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Location"), string(b)
	}
	if code, _, body := get(base + "/healthz"); code != 200 || body != "ok" {
		t.Errorf("/healthz = %d %q", code, body)
	}
	if code, loc, _ := get(base + "/"); code != 302 || loc != "/admin/" {
		t.Errorf("/ = %d -> %q", code, loc)
	}
	if code, loc, _ := get(base + "/admin/"); code != 303 || loc != "/admin/login" {
		t.Errorf("/admin/ = %d -> %q", code, loc)
	}
	// With no passkey yet, sign-in is the first-run setup page.
	if code, loc, _ := get(base + "/admin/login"); code != 303 || loc != "/admin/setup" {
		t.Errorf("/admin/login = %d -> %q", code, loc)
	}
	if code, _, body := get(base + "/admin/setup"); code != 200 || !strings.Contains(body, "Register passkey") {
		t.Errorf("/admin/setup = %d, body %q", code, body)
	}
	if code, loc, _ := get("http://127.0.0.1:" + strconv.Itoa(port) + "/admin/login"); code != 302 || loc != base+"/admin/login" {
		t.Errorf("127.0.0.1 admin = %d -> %q", code, loc)
	}
	resp, err := http.Post(base+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("/mcp without key = %d, want 401", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not stop")
	}
	if _, err := os.Stat(cfg.Database); err != nil {
		t.Errorf("database not created: %v", err)
	}
}
