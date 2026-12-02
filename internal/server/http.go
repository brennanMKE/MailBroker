// Package server exposes the broker over REST, MCP (streamable HTTP) and a
// small web UI, all on one loopback listener.
package server

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/brennanMKE/mailbroker/internal/broker"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

//go:embed static
var static embed.FS

func Handler(b *broker.Broker, m *mcp.Server, apiKey string) http.Handler {
	mux := http.NewServeMux()

	api := http.NewServeMux()
	api.HandleFunc("GET /api/senders", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, b.Policy)
	})
	api.HandleFunc("GET /api/messages", func(w http.ResponseWriter, r *http.Request) {
		q := broker.Query{Sender: r.URL.Query().Get("sender"), UnreadOnly: r.URL.Query().Get("unread") == "true"}
		if s := r.URL.Query().Get("since"); s != "" {
			d, err := time.ParseDuration(s)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "since must be a duration like 24h"})
				return
			}
			q.Since = d
		}
		msgs, err := b.Check(r.Context(), q)
		switch {
		case errors.Is(err, broker.ErrNotWatched):
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		case err != nil:
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusOK, map[string]any{"count": len(msgs), "messages": msgs})
		}
	})

	mux.Handle("/api/", requireKey(apiKey, api))
	mux.Handle("/mcp", requireKey(apiKey, mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return m }, nil)))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })

	sub, _ := fs.Sub(static, "static")
	mux.Handle("/", http.FileServerFS(sub))

	return localOnly(mux)
}

// localOnly rejects requests whose Host isn't loopback, which blocks DNS
// rebinding attacks from web pages open in your browser.
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		switch strings.Trim(host, "[]") {
		case "localhost", "127.0.0.1", "::1":
			next.ServeHTTP(w, r)
		default:
			http.Error(w, "forbidden host", http.StatusForbidden)
		}
	})
}

func requireKey(key string, next http.Handler) http.Handler {
	want := []byte("Bearer " + key)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing or wrong API key"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
