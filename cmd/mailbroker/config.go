package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
)

// Environment variables.
const (
	// envConfig overrides the config file path (the -config flag wins).
	envConfig = "MAILBROKER_CONFIG"
	// envKeychainService overrides the Keychain service MailBroker's
	// secrets are stored under. It exists for testing a build without
	// touching the real com.mailbroker items; don't set it otherwise.
	envKeychainService = "MAILBROKER_KEYCHAIN_SERVICE"
	// envPort sets the agent port for mcp (the -port flag wins). It lets an
	// agent sandbox that denies MailBroker's data folder skip the config file.
	envPort = "MAILBROKER_PORT"
)

// Default loopback ports when the config sets none. The agent port serves
// MCP and REST; the admin port serves the web admin. Agent sandboxes allow
// the agent port and must not allow the admin port.
const (
	defaultPort      = 8025
	defaultAdminPort = 8026
)

// Config is the server's file configuration. Everything else (accounts,
// groups, keys, time zone, holidays) lives in the encrypted database and is
// managed in the web admin. The file is optional: with none, every field
// takes its default.
//
//	{
//	  "port": 8025,
//	  "admin_port": 8026,
//	  "credentials_file": "~/Library/Application Support/MailBroker/credentials.json",
//	  "database": "~/Library/Application Support/MailBroker/mailbroker.db",
//	  "sync_interval": "5m"
//	}
//
// Paths may start with ~/ and relative paths are resolved against the
// config file's folder. The server always listens on loopback only.
type Config struct {
	// Port is the agent port: the loopback port for /mcp and /api/.
	Port int `json:"port,omitempty"`
	// AdminPort is the loopback port for the web admin (/admin/). It has no
	// login: agent sandboxes must not be allowed to reach it.
	AdminPort int `json:"admin_port,omitempty"`
	// CredentialsFile is the Google OAuth "Desktop app" client JSON.
	CredentialsFile string `json:"credentials_file,omitempty"`
	// Database is the SQLCipher database file.
	Database string `json:"database,omitempty"`
	// SyncInterval is how often Gmail history is polled, as a Go duration
	// ("5m", "90s").
	SyncInterval Duration `json:"sync_interval,omitempty"`
}

// Duration is a time.Duration written as a string such as "5m".
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New(`sync_interval must be a string such as "5m"`)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("sync_interval: %w", err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// minSyncInterval keeps a typo like "5s" from hammering Gmail's quota.
const minSyncInterval = 30 * time.Second

// dataDir is MailBroker's folder, ~/Library/Application Support/MailBroker.
func dataDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "Application Support", "MailBroker"), nil
}

// configPath picks the config file: the -config flag, then
// $MAILBROKER_CONFIG, then config.json in the data folder.
func configPath(flagValue string) (string, error) {
	if flagValue != "" {
		return expandHome(flagValue)
	}
	if v := os.Getenv(envConfig); v != "" {
		return expandHome(v)
	}
	dir, err := dataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// loadConfig reads the config at path, applies defaults and validates it.
// A missing file is not an error: the defaults apply.
func loadConfig(path string) (*Config, error) {
	c := &Config{}
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("read config: %w", err)
	default:
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(c); err != nil {
			hint := ""
			if strings.Contains(err.Error(), "unknown field") {
				hint = " (the prototype's listen, api_key, token_file, addresses and domains settings are gone:" +
					" groups, keys and accounts are managed in the web admin)"
			}
			return nil, fmt.Errorf("parse %s: %w%s", path, err, hint)
		}
	}
	if err := c.resolve(filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return c, nil
}

func (c *Config) resolve(base string) error {
	if c.Port == 0 {
		c.Port = defaultPort
	}
	if c.AdminPort == 0 {
		c.AdminPort = defaultAdminPort
	}
	if err := c.checkPorts(); err != nil {
		return err
	}
	dir, err := dataDir()
	if err != nil {
		return err
	}
	if c.CredentialsFile == "" {
		c.CredentialsFile = filepath.Join(dir, "credentials.json")
	}
	if c.Database == "" {
		c.Database = filepath.Join(dir, "mailbroker.db")
	}
	for _, p := range []*string{&c.CredentialsFile, &c.Database} {
		v, err := expandHome(*p)
		if err != nil {
			return err
		}
		if !filepath.IsAbs(v) {
			v = filepath.Join(base, v)
		}
		*p = filepath.Clean(v)
	}
	switch d := time.Duration(c.SyncInterval); {
	case d == 0:
		c.SyncInterval = Duration(mbsync.DefaultInterval)
	case d < minSyncInterval:
		return fmt.Errorf("sync_interval %s is shorter than %s", d, minSyncInterval)
	}
	return nil
}

// checkPorts validates the agent and admin ports.
func (c *Config) checkPorts() error {
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("port %d is out of range", c.Port)
	}
	if c.AdminPort < 1 || c.AdminPort > 65535 {
		return fmt.Errorf("admin_port %d is out of range", c.AdminPort)
	}
	if c.Port == c.AdminPort {
		return fmt.Errorf("port and admin_port must differ (both %d): the admin must not share the agent port", c.Port)
	}
	return nil
}

// overridePorts applies the serve command's -port and -admin-port flags
// (zero means "use the config").
func (c *Config) overridePorts(port, adminPort int) error {
	if port != 0 {
		c.Port = port
	}
	if adminPort != 0 {
		c.AdminPort = adminPort
	}
	return c.checkPorts()
}

// agentPort is the agent port for mcp: the -port flag, then $MAILBROKER_PORT,
// then the config file's port, then the default. Only "port" is read from the
// file (other settings, and unknown ones, are ignored), and the file isn't
// read at all when the flag or the environment gives the port.
func agentPort(cfgFlag string, portFlag int) (int, error) {
	port := portFlag
	if port == 0 {
		if v := strings.TrimSpace(os.Getenv(envPort)); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				return 0, fmt.Errorf("%s=%q is not a port number", envPort, v)
			}
			port = n
		}
	}
	if port == 0 {
		path, err := configPath(cfgFlag)
		if err != nil {
			return 0, err
		}
		b, err := os.ReadFile(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return 0, fmt.Errorf("read config: %w (pass -port or set %s instead, e.g. inside an agent sandbox)", err, envPort)
		default:
			var c struct {
				Port int `json:"port"`
			}
			if err := json.Unmarshal(b, &c); err != nil {
				return 0, fmt.Errorf("parse %s: %w", path, err)
			}
			port = c.Port
		}
	}
	if port == 0 {
		port = defaultPort
	}
	if port < 1 || port > 65535 {
		return 0, fmt.Errorf("port %d is out of range", port)
	}
	return port, nil
}

func expandHome(p string) (string, error) {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, strings.TrimPrefix(p, "~")), nil
}
