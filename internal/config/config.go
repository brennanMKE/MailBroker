// Package config loads MailBroker's settings. The watch list lives here, in a
// file only you edit: agents can query it but never change it.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type Config struct {
	// Listen is the HTTP address. Keep it on loopback.
	Listen string `json:"listen"`
	// CredentialsFile is the OAuth "Desktop app" client JSON from Google Cloud.
	CredentialsFile string `json:"credentials_file"`
	// TokenFile is where the OAuth refresh token is stored (mode 0600).
	TokenFile string `json:"token_file"`
	// APIKey is the bearer token agents and the web UI must send. Generate with `mailbroker keygen`.
	APIKey string `json:"api_key"`

	// Addresses and Domains are the only senders MailBroker will ever report.
	Addresses []string `json:"addresses"`
	Domains   []string `json:"domains"`

	// Label is the Gmail label scanned (default INBOX).
	Label string `json:"label"`
	// MaxScan caps how many recent messages one query inspects (default 200).
	MaxScan int `json:"max_scan"`
	// HideSubject omits subject lines from results, reporting only sender and time.
	HideSubject bool `json:"hide_subject"`
}

// Dir is the default config directory, ~/.config/mailbroker.
func Dir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "mailbroker")
}

func DefaultPath() string { return filepath.Join(Dir(), "config.json") }

func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w (copy config.example.json to %s)", err, path)
	}
	c := &Config{}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8025"
	}
	if c.CredentialsFile == "" {
		c.CredentialsFile = filepath.Join(Dir(), "credentials.json")
	}
	if c.TokenFile == "" {
		c.TokenFile = filepath.Join(Dir(), "token.json")
	}
	if c.Label == "" {
		c.Label = "INBOX"
	}
	if c.MaxScan <= 0 {
		c.MaxScan = 200
	}
	c.CredentialsFile = expand(c.CredentialsFile)
	c.TokenFile = expand(c.TokenFile)
	c.Addresses = normalize(c.Addresses)
	c.Domains = normalize(c.Domains)
	for i, d := range c.Domains {
		c.Domains[i] = strings.TrimPrefix(d, "@")
	}
	return c, nil
}

func expand(p string) string {
	if strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, p[2:])
	}
	return p
}

func normalize(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s = strings.ToLower(strings.TrimSpace(s)); s != "" {
			out = append(out, s)
		}
	}
	return out
}
