package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestParseSSHConfigWithIncludesAndWildcards(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "conf.d", "homelab.conf"),
		"Host nas-01\n  HostName 10.0.0.10\n  User admin\n  Port 2222\n  IdentityFile ~/.ssh/id_ed25519\n")
	main := filepath.Join(dir, "config")
	write(t, main,
		"Include conf.d/*.conf\n\nHost prod-web prod-api\n  HostName 203.0.113.5\n  User deploy\n\nHost *\n  ServerAliveInterval 60\n")

	hosts := ParseSSHConfig(main)
	var aliases []string
	for _, h := range hosts {
		aliases = append(aliases, h.Alias)
	}
	if !reflect.DeepEqual(aliases, []string{"nas-01", "prod-api", "prod-web"}) {
		t.Fatalf("aliases %v", aliases)
	}
	nas := hosts[0]
	if *nas.Hostname != "10.0.0.10" || *nas.User != "admin" || *nas.Port != 2222 || !nas.HasIdentityFile {
		t.Errorf("nas: %+v", nas)
	}
}

func TestParseSSHConfigSyntaxVariants(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "config")
	write(t, main, strings.Join([]string{
		"# comment",
		"Host=eq-host",
		"  HostName=1.2.3.4   # trailing comment",
		"  Port notanumber",
		"Host quoted",
		`  HostName "my host.example"`,
		"Match host foo",
		"  User ignored",
		"Host after-match",
		"  User kept",
		"  User second",
	}, "\n"))
	hosts := ParseSSHConfig(main)
	got := map[string]Host{}
	for _, h := range hosts {
		got[h.Alias] = h
	}
	if h := got["eq-host"]; h.Hostname == nil || *h.Hostname != "1.2.3.4" || h.Port != nil {
		t.Errorf("eq-host: %+v", h)
	}
	if h := got["quoted"]; h.Hostname == nil || *h.Hostname != "my host.example" || h.User != nil {
		t.Errorf("quoted: %+v", h)
	}
	if h := got["after-match"]; h.User == nil || *h.User != "kept" {
		t.Errorf("after-match: %+v", h)
	}
}

func TestParseSSHConfigMissingAndIncludeLoop(t *testing.T) {
	dir := t.TempDir()
	if hosts := ParseSSHConfig(filepath.Join(dir, "nope")); len(hosts) != 0 {
		t.Errorf("expected none, got %v", hosts)
	}
	main := filepath.Join(dir, "config")
	write(t, main, "Include config\nHost a\n  HostName x\n")
	if hosts := ParseSSHConfig(main); len(hosts) != 1 {
		t.Errorf("loop: %v", hosts)
	}
}

func TestSocketPathLengthAndReadonlyGlob(t *testing.T) {
	sock, ok := ControlSocketPath("very-long-hostname.internal.cluster.example.com")
	if runtime.GOOS != "windows" {
		if !ok || len(sock) >= 100 {
			t.Errorf("sock %q ok=%v", sock, ok)
		}
		if !strings.Contains(sock, fmt.Sprintf("ssh-turbo-%d", os.Getuid())) || !strings.HasSuffix(sock, ".sock") {
			t.Errorf("unexpected layout: %s", sock)
		}
		if base := filepath.Base(sock); len(base) != 16+len(".sock") {
			t.Errorf("digest length: %s", base)
		}
	}
	if !IsReadonlyHost("prod-api", []string{"prod-*", "db-?"}) {
		t.Error("prod-api should be readonly")
	}
	if IsReadonlyHost("staging-api", []string{"prod-*"}) {
		t.Error("staging-api should not be readonly")
	}
}

func TestLoadConfigFileAndEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	write(t, path, `{"control_persist": 120, "default_max_lines": 10.9, "readonly_hosts": ["prod-*", "  ", "db-1"], "ssh_binary": " /opt/ssh ", "connect_timeout": "x"}`)
	t.Setenv("SSH_TURBO_READONLY_HOSTS", "db-1, extra-*")
	t.Setenv("SSH_TURBO_CONTROL_PERSIST", "0")
	cfg := Load(path)
	if cfg.ControlPersist != 0 || cfg.DefaultMaxLines != 10 || cfg.ConnectTimeout != 10 || cfg.SSHBinary != "/opt/ssh" {
		t.Errorf("cfg %+v", cfg)
	}
	if !reflect.DeepEqual(cfg.ReadonlyHosts, []string{"prod-*", "db-1", "extra-*"}) {
		t.Errorf("readonly %v", cfg.ReadonlyHosts)
	}
	t.Setenv("SSH_TURBO_SSH_BIN", "/env/ssh")
	if Load(filepath.Join(dir, "missing.json")).SSHBinary != "/env/ssh" {
		t.Error("env ssh bin override")
	}
	if d := Default(); d.DefaultTimeout != 30 || d.FactsTTLSeconds != 86400 || d.SSHBinary != "ssh" {
		t.Errorf("defaults %+v", d)
	}
}

func TestXDGDirs(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/x/cfg")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if Dir() != "/x/cfg/ssh-turbo" {
		t.Errorf("Dir=%s", Dir())
	}
	if st, err := os.Stat(CacheDir()); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("cache dir: %v %v", st, err)
	}
}

func BenchmarkParseSSHConfig50Hosts(b *testing.B) {
	dir := b.TempDir()
	var inc, main []string
	for i := 1; i <= 25; i++ {
		inc = append(inc, fmt.Sprintf("Host edge-%02d\n  HostName 10.10.0.%d\n  User deploy\n  Port 2222\n  IdentityFile ~/.ssh/id_ed25519\n", i, i))
		main = append(main, fmt.Sprintf("Host app-%02d\n  HostName 192.168.1.%d\n  User ops\n", i, i))
	}
	_ = os.MkdirAll(filepath.Join(dir, "conf.d"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "conf.d", "edge.conf"), []byte(strings.Join(inc, "\n")), 0o644)
	cfgPath := filepath.Join(dir, "config")
	_ = os.WriteFile(cfgPath, []byte("Include conf.d/*.conf\n\n"+strings.Join(main, "\n")+"\nHost *\n  ServerAliveInterval 60\n"), 0o644)
	b.ReportAllocs()
	for b.Loop() {
		ParseSSHConfig(cfgPath)
	}
}
