// Command mailbroker is a localhost gateway that lets AI agents ask "did I get
// mail from X?" without giving them access to the rest of a Gmail account.
//
//	mailbroker keygen   print a new API key for config.json
//	mailbroker auth     authorize Gmail (metadata scope) in the browser
//	mailbroker serve    run REST API, MCP (/mcp) and web UI on localhost
//	mailbroker mcp      run the MCP server over stdio (for agents that spawn it)
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/brennanMKE/mailbroker/internal/broker"
	"github.com/brennanMKE/mailbroker/internal/config"
	"github.com/brennanMKE/mailbroker/internal/gmailsrc"
	"github.com/brennanMKE/mailbroker/internal/server"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const version = "0.1.0"

func main() {
	cfgPath := flag.String("config", config.DefaultPath(), "path to config.json")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: mailbroker [-config path] keygen|auth|serve|mcp")
		flag.PrintDefaults()
	}
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	var err error
	switch flag.Arg(0) {
	case "keygen":
		b := make([]byte, 32)
		rand.Read(b)
		fmt.Println(hex.EncodeToString(b))
	case "auth":
		err = runAuth(ctx, *cfgPath)
	case "serve":
		err = runServe(ctx, *cfgPath)
	case "mcp":
		err = runStdio(ctx, *cfgPath)
	default:
		flag.Usage()
		os.Exit(2)
	}
	if err != nil {
		log.Fatal(err)
	}
}

func runAuth(ctx context.Context, path string) error {
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	oc, err := gmailsrc.OAuthConfig(cfg.CredentialsFile)
	if err != nil {
		return err
	}
	if err := gmailsrc.Authorize(ctx, oc, cfg.TokenFile); err != nil {
		return err
	}
	fmt.Println("Saved token to", cfg.TokenFile)
	return nil
}

func newBroker(ctx context.Context, path string) (*config.Config, *broker.Broker, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, nil, err
	}
	if len(cfg.Addresses)+len(cfg.Domains) == 0 {
		return nil, nil, fmt.Errorf("%s watches no addresses or domains", path)
	}
	oc, err := gmailsrc.OAuthConfig(cfg.CredentialsFile)
	if err != nil {
		return nil, nil, err
	}
	svc, err := gmailsrc.NewService(ctx, oc, cfg.TokenFile)
	if err != nil {
		return nil, nil, err
	}
	return cfg, &broker.Broker{
		Src:         gmailsrc.NewSource(svc),
		Policy:      broker.Policy{Addresses: cfg.Addresses, Domains: cfg.Domains},
		Label:       cfg.Label,
		MaxScan:     cfg.MaxScan,
		HideSubject: cfg.HideSubject,
	}, nil
}

func runServe(ctx context.Context, path string) error {
	cfg, b, err := newBroker(ctx, path)
	if err != nil {
		return err
	}
	if len(cfg.APIKey) < 32 {
		return fmt.Errorf("set api_key in %s (run `mailbroker keygen`)", path)
	}
	if !strings.HasPrefix(cfg.Listen, "127.0.0.1:") && !strings.HasPrefix(cfg.Listen, "localhost:") && !strings.HasPrefix(cfg.Listen, "[::1]:") {
		return fmt.Errorf("listen %q is not loopback; refusing to expose mail to the network", cfg.Listen)
	}
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           server.Handler(b, server.NewMCP(b, version), cfg.APIKey),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	log.Printf("MailBroker on http://%s  (web /, REST /api, MCP /mcp)", cfg.Listen)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}

func runStdio(ctx context.Context, path string) error {
	_, b, err := newBroker(ctx, path)
	if err != nil {
		return err
	}
	return server.NewMCP(b, version).Run(ctx, &mcp.StdioTransport{})
}
