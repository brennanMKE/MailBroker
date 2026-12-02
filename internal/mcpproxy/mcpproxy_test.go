package mcpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Pipe connects an MCP client to a running proxy over in-memory stdio.
type Pipe struct {
	Client mcp.Transport // the agent's side
	Proxy  mcp.Transport // the proxy's stdin/stdout
}

// NewPipe returns a connected client/proxy stdio pair.
func NewPipe() Pipe {
	toProxyR, toProxyW := io.Pipe()
	toClientR, toClientW := io.Pipe()
	return Pipe{
		Client: &mcp.IOTransport{Reader: toClientR, Writer: toProxyW},
		Proxy:  &mcp.IOTransport{Reader: toProxyR, Writer: toClientW},
	}
}

// startProxy runs the proxy against endpoint as key and connects an MCP
// client to it. It returns the session and the proxy's exit channel.
func startProxy(t *testing.T, endpoint, key string, opts *mcp.ClientOptions, client *mcp.Client) (*mcp.ClientSession, chan error) {
	t.Helper()
	p := NewPipe()
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), Config{Endpoint: endpoint, Key: key, Stdio: p.Proxy}) }()
	if client == nil {
		client = mcp.NewClient(&mcp.Implementation{Name: "agent"}, opts)
	}
	cs, err := client.Connect(context.Background(), p.Client, nil)
	if err != nil {
		t.Fatalf("connect through proxy: %v", err)
	}
	return cs, done
}

// seen records what the fake server received.
type seen struct {
	mu        sync.Mutex
	sessions  map[string]bool
	versions  map[string]bool
	posts     int
	rootsSeen chan struct{}
}

// fakeServer is an MCP server behind a bearer check (key "mb_good"). Its
// "roundtrip" tool sends a progress notification, asks the client for its
// roots (a server → client request), and returns them.
func fakeServer(t *testing.T) (*httptest.Server, *seen) {
	t.Helper()
	s := &seen{sessions: map[string]bool{}, versions: map[string]bool{}, rootsSeen: make(chan struct{}, 1)}
	srv := mcp.NewServer(&mcp.Implementation{Name: "fake"}, &mcp.ServerOptions{
		RootsListChangedHandler: func(context.Context, *mcp.RootsListChangedRequest) {
			select {
			case s.rootsSeen <- struct{}{}:
			default:
			}
		},
	})
	type out struct {
		Roots []string `json:"roots"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "roundtrip"}, func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, out, error) {
		if tok := req.Params.GetProgressToken(); tok != nil {
			if err := req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: tok, Progress: 1, Total: 2, Message: "halfway"}); err != nil {
				return nil, out{}, err
			}
		}
		res, err := req.Session.ListRoots(ctx, nil)
		if err != nil {
			return nil, out{}, err
		}
		o := out{Roots: []string{}}
		for _, r := range res.Roots {
			o.Roots = append(o.Roots, r.URI)
		}
		return nil, o, nil
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mb_good" {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":"missing, unknown or revoked agent key"}`)
			return
		}
		if r.Method == http.MethodPost {
			s.mu.Lock()
			s.posts++
			if id := r.Header.Get("Mcp-Session-Id"); id != "" {
				s.sessions[id] = true
			}
			if v := r.Header.Get("Mcp-Protocol-Version"); v != "" {
				s.versions[v] = true
			}
			s.mu.Unlock()
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(hs.Close)
	return hs, s
}

func TestProxyForwardsBothWays(t *testing.T) {
	hs, s := fakeServer(t)
	var progress []string
	var mu sync.Mutex
	client := mcp.NewClient(&mcp.Implementation{Name: "agent"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			mu.Lock()
			progress = append(progress, req.Params.Message)
			mu.Unlock()
		},
	})
	client.AddRoots(&mcp.Root{URI: "file:///first"})
	cs, done := startProxy(t, hs.URL+"/mcp", "mb_good", nil, client)

	if cs.InitializeResult().ServerInfo.Name != "fake" {
		t.Fatalf("server info through proxy = %+v", cs.InitializeResult().ServerInfo)
	}
	// Client → server notification: roots/list_changed.
	client.AddRoots(&mcp.Root{URI: "file:///second"})
	select {
	case <-s.rootsSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("roots/list_changed notification never reached the server")
	}
	// A call during which the server notifies (progress) and asks the client
	// a question (roots/list); both cross the proxy, and so does the answer.
	params := &mcp.CallToolParams{Name: "roundtrip"}
	params.SetProgressToken("p1")
	res, err := cs.CallTool(context.Background(), params)
	if err != nil || res.IsError {
		t.Fatalf("roundtrip: %v %+v", err, res)
	}
	b, _ := json.Marshal(res.StructuredContent)
	if !strings.Contains(string(b), "file:///first") || !strings.Contains(string(b), "file:///second") {
		t.Errorf("roots seen by the server = %s", b)
	}
	mu.Lock()
	if len(progress) != 1 || progress[0] != "halfway" {
		t.Errorf("progress notifications = %q", progress)
	}
	mu.Unlock()
	// Several more calls reuse the same MCP session and carry the
	// negotiated protocol version.
	for range 3 {
		if _, err := cs.ListTools(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
	}
	s.mu.Lock()
	if len(s.sessions) != 1 {
		t.Errorf("session IDs sent = %v, want exactly one", s.sessions)
	}
	if !s.versions[cs.InitializeResult().ProtocolVersion] {
		t.Errorf("protocol versions sent = %v, want %s", s.versions, cs.InitializeResult().ProtocolVersion)
	}
	s.mu.Unlock()

	// The agent closing stdin ends the proxy cleanly.
	cs.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("proxy exit = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("proxy did not exit after stdin closed")
	}
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// TestProxyPipedInput: `printf '…' | mailbroker mcp` gets every answer
// before the proxy exits, even though stdin closes right away.
func TestProxyPipedInput(t *testing.T) {
	hs, _ := fakeServer(t)
	in := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"sh","version":"1"}}}
{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}
{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}
`
	var out strings.Builder
	err := Run(context.Background(), Config{Endpoint: hs.URL + "/mcp", Key: "mb_good",
		Stdio: &mcp.IOTransport{Reader: io.NopCloser(strings.NewReader(in)), Writer: nopWriteCloser{&out}}})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `"id":1`) || !strings.Contains(lines[0], `"fake"`) ||
		!strings.Contains(lines[1], `"id":2`) || !strings.Contains(lines[1], `"roundtrip"`) {
		t.Fatalf("stdout = %s", out.String())
	}
}

func TestProxyInvalidKey(t *testing.T) {
	hs, s := fakeServer(t)
	start := time.Now()
	err := Run(context.Background(), Config{Endpoint: hs.URL + "/mcp", Key: "mb_bad", Stdio: NewPipe().Proxy})
	if !errors.Is(err, ErrUnauthorized) || !strings.Contains(err.Error(), EnvKey) {
		t.Fatalf("Run with a bad key = %v, want ErrUnauthorized", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("bad key took %s to fail", time.Since(start))
	}
	if s.posts != 0 {
		t.Errorf("%d MCP posts reached the server with a bad key", s.posts)
	}
}

func TestProxyServerDown(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close() // nothing listens here now
	start := time.Now()
	err = Run(context.Background(), Config{Endpoint: Endpoint(port), Key: "mb_good", Stdio: NewPipe().Proxy})
	if err == nil || !strings.Contains(err.Error(), "mailbroker serve") || !strings.Contains(err.Error(), Endpoint(port)) {
		t.Fatalf("Run with no server = %v, want a can't-reach error", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("server down took %s to fail", time.Since(start))
	}
}

func TestProxyWrongPort(t *testing.T) {
	// Something that isn't MailBroker's agent endpoint (e.g. the admin port).
	hs := httptest.NewServer(http.NotFoundHandler())
	defer hs.Close()
	err := Run(context.Background(), Config{Endpoint: hs.URL + "/mcp", Key: "mb_good", Stdio: NewPipe().Proxy})
	if err == nil || !strings.Contains(err.Error(), "agent port") {
		t.Fatalf("Run against a 404 = %v", err)
	}
}

func TestProxyServerStops(t *testing.T) {
	hs, _ := fakeServer(t)
	cs, done := startProxy(t, hs.URL+"/mcp", "mb_good", nil, nil)
	defer cs.Close()
	hs.CloseClientConnections()
	hs.Close()
	// The pending call gets an error instead of hanging, and the proxy
	// exits with a message.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := cs.ListTools(ctx, nil); err == nil || ctx.Err() != nil {
		t.Errorf("ListTools after the server stopped = %v (ctx %v)", err, ctx.Err())
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "MailBroker server") {
			t.Errorf("proxy exit = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("proxy did not exit after the server stopped")
	}
}

func TestKeyFromEnv(t *testing.T) {
	t.Setenv(EnvKey, "")
	if _, err := KeyFromEnv(); err == nil || !strings.Contains(err.Error(), EnvKey) {
		t.Errorf("KeyFromEnv unset = %v", err)
	}
	t.Setenv(EnvKey, " mb_x\n")
	if k, err := KeyFromEnv(); err != nil || k != "mb_x" {
		t.Errorf("KeyFromEnv = %q, %v", k, err)
	}
}

// TestNoDataImports pins the trust boundary: the stdio client must not be
// able to reach the database, the Keychain or the server's internals, even
// transitively. It may use only the standard library and the MCP SDK.
func TestNoDataImports(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}}", ".").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	const self = "github.com/brennanMKE/mailbroker/internal/mcpproxy"
	for _, p := range strings.Fields(string(out)) {
		switch {
		case p == self:
		case strings.HasPrefix(p, "github.com/brennanMKE/mailbroker/"):
			t.Errorf("mcpproxy depends on %s", p)
		case strings.Contains(p, "sqlcipher"), strings.Contains(p, "keychain"), p == "database/sql":
			t.Errorf("mcpproxy depends on %s", p)
		}
	}
}
