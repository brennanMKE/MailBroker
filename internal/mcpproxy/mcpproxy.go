// Package mcpproxy is `mailbroker mcp`: a thin stdio client that forwards
// MCP JSON-RPC messages, unchanged and in both directions, to the running
// server's agent port (streamable HTTP at /mcp) with the agent key as a
// bearer token.
//
// It is deliberately small and holds no data: it opens no database, reads no
// Keychain item and needs no configuration beyond the agent port and the key.
// That is what lets an agent sandbox run it while still denying the agent
// MailBroker's data folder (see docs/design.md, "Trust boundary"). Keep it
// that way: this package must not import internal/store, internal/secrets or
// anything that does (TestNoDataImports checks).
package mcpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// EnvKey is the environment variable the agent key is read from.
const EnvKey = "MAILBROKER_KEY"

// KeyFromEnv returns the agent key from MAILBROKER_KEY, or an error if unset.
func KeyFromEnv() (string, error) {
	key := strings.TrimSpace(os.Getenv(EnvKey))
	if key == "" {
		return "", fmt.Errorf("%s must be set to an agent key (mb_…) for stdio MCP mode", EnvKey)
	}
	return key, nil
}

// Endpoint is the MCP URL on the agent port.
func Endpoint(agentPort int) string { return fmt.Sprintf("http://localhost:%d/mcp", agentPort) }

// Config configures Run.
type Config struct {
	// Endpoint is the server's MCP URL, normally Endpoint(agentPort).
	Endpoint string
	// Key is the agent key, sent as Authorization: Bearer <Key>.
	Key string
	// Stdio is the client side (the agent). Nil means stdin/stdout.
	Stdio mcp.Transport
	// HTTPTransport is the base HTTP transport. Nil means a default one.
	HTTPTransport http.RoundTripper
}

// ErrUnauthorized means the server refused the agent key.
var ErrUnauthorized = errors.New("the MailBroker server refused the agent key in " + EnvKey +
	" (unknown or revoked): create a key in the admin's Agent keys page")

// Run checks that the server is up and accepts the key, then forwards
// messages until the client closes stdin (a nil error), ctx is done, or the
// server connection fails. If the server isn't running, or refuses the key,
// it returns at once with an error that says so, before reading stdin.
func Run(ctx context.Context, cfg Config) error {
	base := cfg.HTTPTransport
	if base == nil {
		base = http.DefaultTransport
	}
	bt := &bearer{base: base, key: cfg.Key}
	hc := &http.Client{Transport: bt}
	if err := preflight(ctx, hc, cfg.Endpoint); err != nil {
		return err
	}

	stdio := cfg.Stdio
	if stdio == nil {
		stdio = &mcp.StdioTransport{}
	}
	client, err := stdio.Connect(ctx)
	if err != nil {
		return fmt.Errorf("stdio: %w", err)
	}
	defer client.Close()
	server, err := (&mcp.StreamableClientTransport{Endpoint: cfg.Endpoint, HTTPClient: hc, MaxRetries: -1}).Connect(ctx)
	if err != nil {
		return fmt.Errorf("connect to %s: %w", cfg.Endpoint, err)
	}
	defer server.Close() // ends the server's session (DELETE /mcp)

	p := &proxy{client: client, server: server, bt: bt}
	return p.run(ctx)
}

// preflight fails fast if nothing is listening, it isn't MailBroker's agent
// port, or the key is refused. A GET /mcp without a session passes the key
// check and is then refused by the MCP handler (400), so it changes nothing
// on the server.
func preflight(ctx context.Context, hc *http.Client, endpoint string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("can't reach the MailBroker server at %s: is `mailbroker serve` running, on this agent port? (%w)", endpoint, err)
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return ErrUnauthorized
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%s is not a MailBroker agent endpoint (404): check the agent port (the config's port, not admin_port)", endpoint)
	case resp.StatusCode >= 500:
		return fmt.Errorf("the MailBroker server at %s failed: %s", endpoint, resp.Status)
	}
	return nil
}

// bearer adds the agent key, and the negotiated MCP protocol version, to
// every request.
type bearer struct {
	base http.RoundTripper
	key  string

	mu      sync.Mutex
	version string // from the InitializeResult
}

func (b *bearer) setVersion(v string) {
	b.mu.Lock()
	b.version = v
	b.mu.Unlock()
}

func (b *bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	b.mu.Lock()
	v := b.version
	b.mu.Unlock()
	if v != "" && r.Header.Get("Mcp-Protocol-Version") == "" {
		r.Header.Set("Mcp-Protocol-Version", v)
	}
	return b.base.RoundTrip(r)
}

type proxy struct {
	client mcp.Connection // the agent, over stdio
	server mcp.Connection // MailBroker, over streamable HTTP
	bt     *bearer

	mu      sync.Mutex
	initID  any // the ID of the client's initialize call, until answered
	hasID   bool
	pending map[any]bool // IDs of the agent's calls not yet answered
}

// drainTimeout bounds how long the proxy waits, after the agent closes
// stdin, for answers to the calls it already sent.
const drainTimeout = 30 * time.Second

func (p *proxy) track(id any, add bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pending == nil {
		p.pending = map[any]bool{}
	}
	if add {
		p.pending[id] = true
	} else {
		delete(p.pending, id)
	}
}

func (p *proxy) outstanding() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.pending)
}

// drain waits until every call the agent sent has been answered, so that
// `printf '…' | mailbroker mcp` gets its responses before the proxy exits.
func (p *proxy) drain(ctx context.Context) {
	deadline := time.Now().Add(drainTimeout)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for p.outstanding() > 0 && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (p *proxy) run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errc := make(chan error, 2)
	go func() { errc <- p.upstream(ctx) }()
	go func() { errc <- p.downstream(ctx) }()
	err := <-errc
	cancel()
	p.client.Close()
	p.server.Close()
	<-errc
	if ctx.Err() != nil && err == nil {
		return nil
	}
	return err
}

// upstream forwards agent → server. Writes are sequential, so the server
// sees messages in the order the agent sent them (initialize, then
// notifications/initialized, then calls).
func (p *proxy) upstream(ctx context.Context) error {
	for {
		msg, err := p.client.Read(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				p.drain(ctx) // the agent closed stdin: answer what it asked, then stop
				return nil
			}
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("read stdin: %w", err)
		}
		req, isReq := msg.(*jsonrpc.Request)
		if isReq && req.Method == "initialize" && req.IsCall() {
			p.mu.Lock()
			p.initID, p.hasID = req.ID.Raw(), true
			p.mu.Unlock()
		}
		isCall := isReq && req.IsCall()
		if isCall {
			p.track(req.ID.Raw(), true)
		}
		if err := p.server.Write(ctx, msg); err != nil {
			if isCall {
				p.track(req.ID.Raw(), false)
			}
			if ctx.Err() != nil {
				return nil
			}
			fatal := !isRetryable(err)
			if isCall {
				// Answer the call so the agent isn't left waiting.
				resp := &jsonrpc.Response{ID: req.ID, Error: &jsonrpc.Error{
					Code: jsonrpc.CodeInternalError, Message: "mailbroker: " + describe(err)}}
				if werr := p.client.Write(ctx, resp); werr != nil {
					return werr
				}
			}
			if fatal {
				return fmt.Errorf("forward to the MailBroker server: %s", describe(err))
			}
		}
	}
}

// downstream forwards server → agent: responses, and the server's
// notifications and requests.
func (p *proxy) downstream(ctx context.Context) error {
	for {
		msg, err := p.server.Read(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("the MailBroker server connection failed: %s", describe(err))
		}
		resp, isResp := msg.(*jsonrpc.Response)
		if isResp {
			p.noteInitialize(resp)
		}
		err = p.client.Write(ctx, msg)
		if isResp {
			p.track(resp.ID.Raw(), false)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("write stdout: %w", err)
		}
	}
}

// noteInitialize records the negotiated protocol version from the response
// to the agent's initialize call, so later requests carry it in the
// Mcp-Protocol-Version header as the spec requires.
func (p *proxy) noteInitialize(resp *jsonrpc.Response) {
	p.mu.Lock()
	match := p.hasID && resp.ID.Raw() == p.initID
	if match {
		p.hasID = false
	}
	p.mu.Unlock()
	if !match || resp.Error != nil {
		return
	}
	var res struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if json.Unmarshal(resp.Result, &res) == nil && res.ProtocolVersion != "" {
		p.bt.setVersion(res.ProtocolVersion)
	}
}

// isRetryable reports whether a failed write left the server connection
// usable: the SDK marks those "rejected by transport" (for example a 503)
// rather than breaking the connection. A refused connection is also marked
// so, but it means the server stopped and the session is gone with it.
func isRetryable(err error) bool {
	s := err.Error()
	return strings.Contains(s, "rejected by transport") && !strings.Contains(s, "connection refused")
}

// describe turns an HTTP-level failure into something an agent's user can
// act on.
func describe(err error) string {
	s := err.Error()
	switch {
	case strings.Contains(s, "Unauthorized") || strings.Contains(s, "Forbidden"):
		return ErrUnauthorized.Error()
	case strings.Contains(s, "connection refused"):
		return "the MailBroker server stopped (connection refused): restart `mailbroker serve`"
	}
	return s
}
