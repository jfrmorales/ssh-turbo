// Package config handles runtime settings, ~/.ssh/config parsing and portable
// socket/cache paths.
package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/jfrmorales/ssh-turbo/internal/pycompat"
)

// Turbo holds runtime settings loaded from config.json and env vars.
type Turbo struct {
	ControlPersist  int
	ConnectTimeout  int
	DefaultTimeout  int
	DefaultMaxLines int
	DefaultMaxChars int
	FactsTTLSeconds int
	ReadonlyHosts   []string
	SSHBinary       string
}

// Default returns the default configuration.
func Default() Turbo {
	return Turbo{
		ControlPersist:  300,
		ConnectTimeout:  10,
		DefaultTimeout:  30,
		DefaultMaxLines: 60,
		DefaultMaxChars: 4000,
		FactsTTLSeconds: 86400,
		SSHBinary:       "ssh",
	}
}

func homeDir() string {
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return "."
}

// Dir returns the configuration directory.
func Dir() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(homeDir(), ".config")
	}
	return filepath.Join(base, "ssh-turbo")
}

// CacheDir returns (creating it) the cache directory.
func CacheDir() string {
	base := os.Getenv("XDG_CACHE_HOME")
	if base == "" {
		base = filepath.Join(homeDir(), ".cache")
	}
	p := filepath.Join(base, "ssh-turbo")
	_ = os.MkdirAll(p, 0o700)
	_ = os.Chmod(p, 0o700)
	return p
}

func pyStr(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case bool:
		if t {
			return "True"
		}
		return "False"
	case nil:
		return "None"
	default:
		return fmt.Sprint(t)
	}
}

// Load reads config.json (empty path means the default location) and applies
// environment overrides.
func Load(path string) Turbo {
	cfg := Default()
	if path == "" {
		path = filepath.Join(Dir(), "config.json")
	}
	if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
		raw, err := os.ReadFile(path)
		var data map[string]any
		if err == nil {
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			if dec.Decode(&data) != nil {
				data = nil
			}
		}
		if data != nil {
			ints := map[string]*int{
				"control_persist":   &cfg.ControlPersist,
				"connect_timeout":   &cfg.ConnectTimeout,
				"default_timeout":   &cfg.DefaultTimeout,
				"default_max_lines": &cfg.DefaultMaxLines,
				"default_max_chars": &cfg.DefaultMaxChars,
				"facts_ttl_seconds": &cfg.FactsTTLSeconds,
			}
			for key, dst := range ints {
				if n, ok := data[key].(json.Number); ok {
					if i, err := strconv.ParseInt(n.String(), 10, 64); err == nil {
						*dst = int(i)
					} else if f, err := n.Float64(); err == nil {
						*dst = int(f)
					}
				}
			}
			if list, ok := data["readonly_hosts"].([]any); ok {
				cfg.ReadonlyHosts = nil
				for _, x := range list {
					if s := pyStr(x); pycompat.Strip(s) != "" {
						cfg.ReadonlyHosts = append(cfg.ReadonlyHosts, s)
					}
				}
			}
			if s, ok := data["ssh_binary"].(string); ok && pycompat.Strip(s) != "" {
				cfg.SSHBinary = pycompat.Strip(s)
			}
		}
	}

	if env := pycompat.Strip(os.Getenv("SSH_TURBO_READONLY_HOSTS")); env != "" {
		seen := map[string]bool{}
		var merged []string
		add := func(s string) {
			if !seen[s] {
				seen[s] = true
				merged = append(merged, s)
			}
		}
		for _, h := range cfg.ReadonlyHosts {
			add(h)
		}
		for _, item := range strings.Split(env, ",") {
			if item = pycompat.Strip(item); item != "" {
				add(item)
			}
		}
		cfg.ReadonlyHosts = merged
	}
	if env := pycompat.Strip(os.Getenv("SSH_TURBO_CONTROL_PERSIST")); env != "" {
		if n, err := strconv.Atoi(env); err == nil {
			cfg.ControlPersist = max(0, n)
		}
	}
	if env := pycompat.Strip(os.Getenv("SSH_TURBO_SSH_BIN")); env != "" {
		cfg.SSHBinary = env
	}
	return cfg
}

func tempDir() string {
	for _, k := range []string{"TMPDIR", "TEMP", "TMP"} {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	if runtime.GOOS == "windows" {
		return os.TempDir()
	}
	return "/tmp"
}

// ControlSocketPath returns the short POSIX ControlPath socket path, or ""
// (ok=false) on Windows where multiplexing is unavailable.
func ControlSocketPath(host string) (string, bool) {
	if runtime.GOOS == "windows" {
		return "", false
	}
	dir := filepath.Join(tempDir(), fmt.Sprintf("ssh-turbo-%d", os.Getuid()))
	_ = os.MkdirAll(dir, 0o700)
	_ = os.Chmod(dir, 0o700)
	sum := sha256.Sum256([]byte(host))
	return filepath.Join(dir, hex.EncodeToString(sum[:])[:16]+".sock"), true
}

// IsReadonlyHost reports whether host matches any glob in patterns.
func IsReadonlyHost(host string, patterns []string) bool {
	for _, p := range patterns {
		if pycompat.FnmatchCase(host, p) {
			return true
		}
	}
	return false
}
