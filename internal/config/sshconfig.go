package config

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jfrmorales/ssh-turbo/internal/pycompat"
)

// Host is a concrete Host entry parsed from an OpenSSH config.
type Host struct {
	Alias           string
	Hostname        *string
	User            *string
	Port            *int
	HasIdentityFile bool
}

func stripSSHComment(line string) string {
	var inQuote rune
	var out strings.Builder
	for _, ch := range line {
		if inQuote != 0 {
			if ch == inQuote {
				inQuote = 0
			}
			out.WriteRune(ch)
			continue
		}
		if ch == '"' || ch == '\'' {
			inQuote = ch
			out.WriteRune(ch)
		} else if ch == '#' {
			break
		} else {
			out.WriteRune(ch)
		}
	}
	return pycompat.Strip(out.String())
}

func tokenizeSSHLine(line string) (key string, vals []string, ok bool) {
	cleaned := stripSSHComment(line)
	if cleaned == "" {
		return "", nil, false
	}
	tokens, good := pycompat.ShlexSplit(cleaned)
	if !good {
		tokens = strings.FieldsFunc(cleaned, pycompat.IsSpace)
	}
	if len(tokens) == 0 {
		return "", nil, false
	}
	first := tokens[0]
	if i := strings.Index(first, "="); i >= 0 {
		k, v := first[:i], first[i+1:]
		if len(tokens) == 1 {
			return strings.ToLower(k), []string{v}, true
		}
		return strings.ToLower(k), append([]string{v}, tokens[1:]...), true
	}
	rest := tokens[1:]
	if len(rest) > 0 && rest[0] == "=" {
		rest = rest[1:]
	}
	return strings.ToLower(first), rest, true
}

func hasWildcard(p string) bool { return strings.ContainsAny(p, "*?!") }

func expandUser(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		return filepath.Join(homeDir(), p[1:])
	}
	return p
}

func glob(pattern string) []string {
	matches, _ := filepath.Glob(pattern)
	var out []string
	patBase := filepath.Base(pattern)
	for _, m := range matches {
		// glob.glob does not match dotfiles with a non-dot wildcard.
		if strings.HasPrefix(filepath.Base(m), ".") && !strings.HasPrefix(patBase, ".") {
			continue
		}
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// ParseSSHConfig parses an ssh config (default ~/.ssh/config), following
// Include directives, and returns concrete Host entries sorted by alias.
func ParseSSHConfig(path string) []Host {
	if path == "" {
		path = filepath.Join(homeDir(), ".ssh", "config")
	}
	root := expandUser(path)
	sshBase := filepath.Dir(root)
	visited := map[string]bool{}
	entries := map[string]*Host{}

	var walk func(string)
	walk = func(filePath string) {
		abs, err := filepath.Abs(filePath)
		if err != nil {
			return
		}
		resolved, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return
		}
		if visited[resolved] {
			return
		}
		st, err := os.Stat(resolved)
		if err != nil || !st.Mode().IsRegular() {
			return
		}
		visited[resolved] = true

		raw, err := os.ReadFile(resolved)
		if err != nil {
			return
		}
		text := raw
		if !utf8.Valid(raw) {
			text = []byte(pycompat.DecodeUTF8(raw))
		}

		var active []string
		inMatch := false
		for _, rawLine := range pycompat.SplitLines(string(text)) {
			key, vals, ok := tokenizeSSHLine(rawLine)
			if !ok || len(vals) == 0 {
				continue
			}
			switch key {
			case "include":
				for _, pattern := range vals {
					expanded := expandUser(pattern)
					if !filepath.IsAbs(expanded) {
						expanded = filepath.Join(sshBase, expanded)
					}
					for _, m := range glob(expanded) {
						walk(m)
					}
				}
				continue
			case "match":
				inMatch = true
				active = nil
				continue
			case "host":
				inMatch = false
				active = nil
				for _, v := range vals {
					if !hasWildcard(v) {
						active = append(active, v)
					}
				}
				for _, alias := range active {
					if _, exists := entries[alias]; !exists {
						entries[alias] = &Host{Alias: alias}
					}
				}
				continue
			}
			if inMatch || len(active) == 0 {
				continue
			}
			for _, alias := range active {
				rec := entries[alias]
				switch {
				case key == "hostname" && rec.Hostname == nil:
					v := vals[0]
					rec.Hostname = &v
				case key == "user" && rec.User == nil:
					v := vals[0]
					rec.User = &v
				case key == "port" && rec.Port == nil:
					if n, err := strconv.Atoi(vals[0]); err == nil {
						rec.Port = &n
					}
				case key == "identityfile":
					rec.HasIdentityFile = true
				}
			}
		}
	}
	walk(root)

	aliases := make([]string, 0, len(entries))
	for a := range entries {
		aliases = append(aliases, a)
	}
	sort.Strings(aliases)
	out := make([]Host, 0, len(aliases))
	for _, a := range aliases {
		out = append(out, *entries[a])
	}
	return out
}
