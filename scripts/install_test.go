//go:build darwin

// Package scripts holds the install and uninstall shell scripts. These tests
// render the launchd plist and run install/uninstall against a temporary
// prefix with NO_LOAD=1, so they never touch launchd or the real install.
package scripts

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type agentPlist struct {
	Label                  string
	ProgramArguments       []string
	RunAtLoad              bool
	KeepAlive              map[string]bool
	ThrottleInterval       int
	LimitLoadToSessionType string
	WorkingDirectory       string
	StandardOutPath        string
	StandardErrorPath      string
	EnvironmentVariables   map[string]string
}

// run runs a script with a clean set of install settings plus env.
func run(t *testing.T, script string, env map[string]string, args ...string) string {
	t.Helper()
	cmd := exec.Command("sh", append([]string{script}, args...)...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", script, args, err, out)
	}
	return string(out)
}

func decodePlist(t *testing.T, xml []byte) agentPlist {
	t.Helper()
	cmd := exec.Command("plutil", "-convert", "json", "-o", "-", "-")
	cmd.Stdin = strings.NewReader(string(xml))
	js, err := cmd.Output()
	if err != nil {
		t.Fatalf("plutil -convert json: %v\n%s", err, xml)
	}
	var p agentPlist
	if err := json.Unmarshal(js, &p); err != nil {
		t.Fatalf("decode plist json: %v\n%s", err, js)
	}
	return p
}

func TestPrintPlistDefaults(t *testing.T) {
	home := t.TempDir()
	cmd := exec.Command("sh", "install.sh", "--print-plist")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	p := decodePlist(t, out)
	prefix := filepath.Join(home, "Library/Application Support/MailBroker")
	log := filepath.Join(home, "Library/Logs/MailBroker/mailbroker.log")
	want := agentPlist{
		Label:                  "com.mailbroker",
		ProgramArguments:       []string{filepath.Join(prefix, "bin/mailbroker"), "serve"},
		RunAtLoad:              true,
		KeepAlive:              map[string]bool{"SuccessfulExit": false},
		ThrottleInterval:       30,
		LimitLoadToSessionType: "Aqua",
		WorkingDirectory:       prefix,
		StandardOutPath:        log,
		StandardErrorPath:      log,
	}
	if !reflect.DeepEqual(p, want) {
		t.Errorf("plist =\n%+v\nwant\n%+v", p, want)
	}
}

func TestPrintPlistEscapesAndEnv(t *testing.T) {
	prefix := "/tmp/Mail & <Broker>"
	out := run(t, "install.sh", map[string]string{
		"LABEL":       "com.mailbroker.test",
		"PREFIX":      prefix,
		"LOG_DIR":     "/tmp/logs",
		"SERVICE_ENV": "HOME=/tmp/h FOO=a=b",
	}, "--print-plist")
	if strings.Contains(out, "Mail & <Broker>") {
		t.Fatalf("plist not XML-escaped:\n%s", out)
	}
	p := decodePlist(t, []byte(out))
	if p.Label != "com.mailbroker.test" {
		t.Errorf("Label = %q", p.Label)
	}
	if got := p.ProgramArguments[0]; got != prefix+"/bin/mailbroker" {
		t.Errorf("program = %q", got)
	}
	if p.StandardOutPath != "/tmp/logs/mailbroker.log" {
		t.Errorf("StandardOutPath = %q", p.StandardOutPath)
	}
	if want := map[string]string{"HOME": "/tmp/h", "FOO": "a=b"}; !reflect.DeepEqual(p.EnvironmentVariables, want) {
		t.Errorf("EnvironmentVariables = %v, want %v", p.EnvironmentVariables, want)
	}
}

// TestPrintPlistPorts: PORT and ADMIN_PORT become serve's -port and
// -admin-port flags, each only when set (otherwise the config file's ports
// apply).
func TestPrintPlistPorts(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		args []string
	}{
		{map[string]string{"PORT": "18025", "ADMIN_PORT": "18026"}, []string{"serve", "-port", "18025", "-admin-port", "18026"}},
		{map[string]string{"ADMIN_PORT": "18026"}, []string{"serve", "-admin-port", "18026"}},
		{map[string]string{"PORT": "18025"}, []string{"serve", "-port", "18025"}},
		{map[string]string{}, []string{"serve"}},
	} {
		p := decodePlist(t, []byte(run(t, "install.sh", tc.env, "--print-plist")))
		if got := p.ProgramArguments[1:]; !reflect.DeepEqual(got, tc.args) {
			t.Errorf("env %v: arguments %q, want %q", tc.env, got, tc.args)
		}
	}
	for _, env := range []string{"PORT=8025 ADMIN_PORT=8025", "ADMIN_PORT=80x"} {
		cmd := exec.Command("sh", "install.sh", "--print-plist")
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}, strings.Fields(env)...)
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Errorf("%s: want an error, got:\n%s", env, out)
		}
	}
}

func TestPrintPlistRejectsBadServiceEnv(t *testing.T) {
	cmd := exec.Command("sh", "install.sh", "--print-plist")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "SERVICE_ENV=JUSTANAME"}
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("want error for SERVICE_ENV without '=', got:\n%s", out)
	}
}

// TestInstallUninstallNoLoad installs a stand-in binary into a temp prefix
// (signing it ad-hoc), checks the files, then uninstalls.
func TestInstallUninstallNoLoad(t *testing.T) {
	if _, err := exec.LookPath("codesign"); err != nil {
		t.Skip("codesign not available")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "mailbroker")
	// Any Mach-O will do; copy /usr/bin/true so the test doesn't need cgo.
	b, err := os.ReadFile("/usr/bin/true")
	if err != nil {
		t.Skip(err)
	}
	if err := os.WriteFile(src, b, 0o755); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"LABEL":         "com.mailbroker.test",
		"PREFIX":        filepath.Join(dir, "prefix"),
		"LOG_DIR":       filepath.Join(dir, "logs"),
		"AGENTS_DIR":    filepath.Join(dir, "agents"),
		"NO_BUILD":      "1",
		"NO_LOAD":       "1",
		"BIN_SRC":       src,
		"SIGN_IDENTITY": "-",
	}
	out := run(t, "install.sh", env)
	bin := filepath.Join(dir, "prefix/bin/mailbroker")
	plist := filepath.Join(dir, "agents/com.mailbroker.test.plist")
	for _, p := range []string{bin, plist, filepath.Join(dir, "logs")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("after install: %v\n%s", err, out)
		}
	}
	if b, err := exec.Command("codesign", "--display", "--verbose=2", bin).CombinedOutput(); err != nil || !strings.Contains(string(b), "Identifier=com.mailbroker") {
		t.Errorf("installed binary not signed as com.mailbroker: %v\n%s", err, b)
	}
	if b, err := os.ReadFile(plist); err != nil {
		t.Error(err)
	} else if p := decodePlist(t, b); p.ProgramArguments[0] != bin {
		t.Errorf("plist program = %q, want %q", p.ProgramArguments[0], bin)
	}

	run(t, "uninstall.sh", env)
	for _, p := range []string{bin, plist} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("after uninstall %s still exists (err %v)", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "logs")); err != nil {
		t.Errorf("uninstall removed the logs: %v", err)
	}
}
