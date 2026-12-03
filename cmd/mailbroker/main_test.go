package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/brennanMKE/mailbroker/internal/admin/admintest"
	"github.com/brennanMKE/mailbroker/internal/agentapi"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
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
	if c.Port != 8025 || c.AdminPort != 8026 || c.Database != filepath.Join(dir, "mailbroker.db") ||
		time.Duration(c.SyncInterval) != mbsync.DefaultInterval {
		t.Fatalf("defaults = %+v", c)
	}
}

func TestLoadConfigFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	writeFile(t, path, `{"port": 18999, "admin_port": 18998, "credentials_file": "~/creds.json", "database": "data/mb.db", "sync_interval": "90s"}`)
	c, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	// credentials_file is from the removed Gmail API source (issue 0038): an
	// older config with it still loads.
	if c.Port != 18999 || c.AdminPort != 18998 || c.LegacyCredentialsFile != "~/creds.json" ||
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
		{"admin port out of range", `{"admin_port": -1}`, "admin_port -1 is out of range"},
		{"same ports", `{"port": 9000, "admin_port": 9000}`, "must differ"},
		{"admin port on the default agent port", `{"admin_port": 8025}`, "must differ"},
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
	t.Setenv(envConfig, filepath.Join(t.TempDir(), "none.json"))
	for _, args := range [][]string{nil, {"keygen"}, {"auth"}, {"serve", "extra"}, {"-nope", "serve"},
		{"serve", "-port", "9000", "-admin-port", "9000"}, {"serve", "-admin-port", "8025"}, {"-port", "70000", "serve"}, {"mcp", "-admin-port", "9000"}} {
		var ue usageError
		if err := run(context.Background(), args, io.Discard, io.Discard); !errors.As(err, &ue) {
			t.Errorf("run(%q) = %v, want a usage error", args, err)
		}
	}
}

func TestMCPNeedsKey(t *testing.T) {
	t.Setenv("MAILBROKER_KEY", "")
	err := run(context.Background(), []string{"mcp", "-port", "9"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "MAILBROKER_KEY") {
		t.Fatalf("mcp without key: %v", err)
	}
}

func TestAgentPort(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	// Only "port" is read: unknown and invalid serve settings don't matter.
	writeFile(t, cfg, `{"port": 18111, "admin_port": 18111, "sync_interval": "1s", "listen": "x"}`)
	for _, tc := range []struct {
		name, cfg, env string
		flag, want     int
	}{
		{"config", cfg, "", 0, 18111},
		{"env beats config", cfg, "18222", 0, 18222},
		{"flag beats env", cfg, "18222", 18333, 18333},
		{"no config file", filepath.Join(dir, "none.json"), "", 0, defaultPort},
	} {
		t.Setenv(envPort, tc.env)
		got, err := agentPort(tc.cfg, tc.flag)
		if err != nil || got != tc.want {
			t.Errorf("%s: agentPort = %d, %v, want %d", tc.name, got, err, tc.want)
		}
	}
	t.Setenv(envPort, "eighty")
	if _, err := agentPort(cfg, 0); err == nil || !strings.Contains(err.Error(), envPort) {
		t.Errorf("bad %s: %v", envPort, err)
	}
	t.Setenv(envPort, "70000")
	if _, err := agentPort(cfg, 0); err == nil {
		t.Error("out-of-range port accepted")
	}
	t.Setenv(envPort, "")
	writeFile(t, cfg, `{"port": "8025"`)
	if _, err := agentPort(cfg, 0); err == nil {
		t.Error("malformed config accepted")
	}
	// A config the sandbox can't read: the error says how to avoid it, and
	// the flag or the environment skips the file entirely.
	if os.Getuid() != 0 {
		writeFile(t, cfg, `{"port": 18111}`)
		if err := os.Chmod(cfg, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := agentPort(cfg, 0); err == nil || !strings.Contains(err.Error(), "-port") {
			t.Errorf("unreadable config: %v", err)
		}
		t.Setenv(envPort, "18444")
		if got, err := agentPort(cfg, 0); err != nil || got != 18444 {
			t.Errorf("env with an unreadable config = %d, %v", got, err)
		}
		t.Setenv(envPort, "")
		if got, err := agentPort(cfg, 18555); err != nil || got != 18555 {
			t.Errorf("flag with an unreadable config = %d, %v", got, err)
		}
	}
}

// TestMCPServerDown: with nothing on the agent port, mcp fails at once with
// a message that names the URL and says to run serve.
func TestMCPServerDown(t *testing.T) {
	ls, port := freeListeners(t)
	ls.Close()
	t.Setenv("MAILBROKER_KEY", "mb_x")
	start := time.Now()
	err := run(context.Background(), []string{"mcp", "-port", strconv.Itoa(port)}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "mailbroker serve") ||
		!strings.Contains(err.Error(), "http://localhost:"+strconv.Itoa(port)+"/mcp") {
		t.Fatalf("mcp with the server down = %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("mcp took %s to fail", d)
	}
}

// TestMCPTouchesNoData runs the mcp command end to end against a real agent
// API, with an empty HOME and a Keychain service that has no items: it
// proxies the tools, and creates or opens nothing on disk.
func TestMCPTouchesNoData(t *testing.T) {
	// The agent API, on its own store.
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "server.db"), make([]byte, store.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const tok = "mb_cmd_test_key_000000000000000000000000000000000000"
	if _, err := st.CreateAgentKey(ctx, "cmd", store.HashToken(tok), nil); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(agentapi.Handler(st))
	defer srv.Close()
	port := srv.Listener.Addr().(*net.TCPAddr).Port

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(envKeychainService, "com.mailbroker.test0027-unused")
	t.Setenv(envPort, "")
	t.Setenv("MAILBROKER_KEY", tok)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	writeFile(t, cfg, `{"port": `+strconv.Itoa(port)+`, "database": "mb.db", "credentials_file": "creds.json"}`)

	toProxyR, toProxyW := io.Pipe()
	toClientR, toClientW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- runMCP(ctx, cfg, 0, &mcp.IOTransport{Reader: toProxyR, Writer: toClientW})
	}()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx,
		&mcp.IOTransport{Reader: toClientR, Writer: toProxyW}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	res, err := cs.ListTools(ctx, nil)
	if err != nil || len(res.Tools) != 6 {
		t.Fatalf("tools through mcp = %v, %v", res, err)
	}
	cs.Close()
	if err := <-done; err != nil {
		t.Fatalf("mcp exit: %v", err)
	}
	for d, allowed := range map[string]int{home: 0, dir: 1} {
		if entries, _ := os.ReadDir(d); len(entries) != allowed {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Errorf("%s holds %v after mcp, want only the config", d, names)
		}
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

// freeListeners listens on a free loopback port (IPv4 and, if available,
// IPv6) and returns the listeners and the port.
func freeListeners(t *testing.T) (listeners, int) {
	t.Helper()
	ls, err := listen(0)
	if err != nil {
		t.Fatal(err)
	}
	port := ls[0].Addr().(*net.TCPAddr).Port
	ls.Close()
	if ls, err = listen(port); err != nil {
		t.Fatal(err)
	}
	return ls, port
}

// TestServe runs the serve command on two free ports with in-memory
// secrets and a temp database: it prints both URLs and no setup code,
// answers /healthz on both ports, serves the admin on the admin port only
// and only after a login (through a fake authenticator), serves the agent
// API on the agent port only, and stops on cancel.
func TestServe(t *testing.T) {
	agentLs, port := freeListeners(t)
	adminLs, adminPort := freeListeners(t)
	dir := t.TempDir()
	cfg := &Config{Port: port, AdminPort: adminPort, Database: filepath.Join(dir, "db", "mb.db"),
		SyncInterval: Duration(time.Minute)}
	sec := secrets.NewMemory()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &syncBuffer{}
	done := make(chan error, 1)
	auth := admintest.Allow()
	go func() { done <- serve(ctx, cfg, sec, auth, agentLs, adminLs, out) }()

	base := "http://localhost:" + strconv.Itoa(adminPort)
	agent := "http://localhost:" + strconv.Itoa(port)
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
	for _, want := range []string{base + "/admin/", agent + "/mcp", agent + "/api/"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("serve output lacks %s: %q", want, out.String())
		}
	}
	if strings.Contains(strings.ToLower(out.String()), "setup code") {
		t.Errorf("serve printed a setup code: %q", out.String())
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
	for _, b := range []string{base, agent} {
		if code, _, body := get(b + "/healthz"); code != 200 || body != "ok" {
			t.Errorf("%s/healthz = %d %q", b, code, body)
		}
	}
	if code, loc, _ := get(base + "/"); code != 302 || loc != "/admin/" {
		t.Errorf("/ = %d -> %q", code, loc)
	}
	// The admin needs a login: without one, pages go to the login page and
	// show no data.
	if code, loc, body := get(base + "/admin/keys"); code != 303 || loc != "/admin/login?next=%2Fadmin%2Fkeys" || strings.Contains(body, "Agent keys") {
		t.Errorf("/admin/keys without a login = %d -> %q, body %q", code, loc, body)
	}
	if code, _, body := get(base + "/admin/login"); code != 200 || !strings.Contains(body, "Unlock with Touch ID") {
		t.Errorf("/admin/login = %d, body %q", code, body)
	}
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar, CheckRedirect: noRedirect.CheckRedirect}
	admintest.LoginClient(t, browser, base)
	if len(auth.Reasons()) != 1 {
		t.Errorf("login prompts = %q", auth.Reasons())
	}
	if resp, err := browser.Get(base + "/admin/"); err != nil {
		t.Fatal(err)
	} else {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(b), "Agent keys") {
			t.Errorf("/admin/ after login = %d, body %q", resp.StatusCode, b)
		}
	}
	if code, loc, _ := get("http://127.0.0.1:" + strconv.Itoa(adminPort) + "/admin/keys"); code != 302 || loc != base+"/admin/keys" {
		t.Errorf("127.0.0.1 admin = %d -> %q", code, loc)
	}
	// Each port is 404 for the other's routes.
	if code, _, _ := get(agent + "/admin/"); code != 404 {
		t.Errorf("agent port /admin/ = %d, want 404", code)
	}
	post := func(url string) int {
		t.Helper()
		resp, err := http.Post(url, "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post(agent + "/mcp"); code != 401 {
		t.Errorf("agent port /mcp without key = %d, want 401", code)
	}
	if code := post(base + "/mcp"); code != 404 {
		t.Errorf("admin port /mcp = %d, want 404", code)
	}
	if code, _, _ := get(base + "/api/groups"); code != 404 {
		t.Errorf("admin port /api/groups = %d, want 404", code)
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
