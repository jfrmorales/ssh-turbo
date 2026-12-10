// Package pycompat holds small text helpers that reproduce the exact
// semantics of the string handling the original implementation relied on
// (str.splitlines, str.strip, shlex, fnmatch, repr, round).
package pycompat

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// IsSpace reports whether r is whitespace using str.isspace semantics.
func IsSpace(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

// Strip trims leading and trailing whitespace (str.strip()).
func Strip(s string) string { return strings.TrimFunc(s, IsSpace) }

// SplitLines splits like str.splitlines() (without keepends).
func SplitLines(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	start := 0
	i := 0
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch r {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			out = append(out, s[start:i])
			i += size
			start = i
		case '\r':
			out = append(out, s[start:i])
			i += size
			if i < len(s) && s[i] == '\n' {
				i++
			}
			start = i
		default:
			i += size
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// DecodeUTF8 converts bytes to a string, replacing every invalid byte with U+FFFD.
func DecodeUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r == utf8.RuneError && size <= 1 {
			sb.WriteRune(utf8.RuneError)
			b = b[1:]
			continue
		}
		sb.WriteRune(r)
		b = b[size:]
	}
	return sb.String()
}

// Round1 rounds to one decimal place the way round(x, 1) does.
func Round1(x float64) float64 {
	f, _ := strconv.ParseFloat(strconv.FormatFloat(x, 'f', 1, 64), 64)
	return f
}

// FormatFloat1 formats an already-rounded value with one decimal ("86.9", "100.0").
func FormatFloat1(x float64) string { return strconv.FormatFloat(x, 'f', 1, 64) }

var shellUnsafe = regexp.MustCompile(`[^A-Za-z0-9_@%+=:,./-]`)

// ShellQuote mirrors shlex.quote.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !shellUnsafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// ShlexSplit mirrors shlex.split(s) in POSIX mode. ok is false on unbalanced
// quotes or a trailing escape (shlex raises ValueError).
func ShlexSplit(s string) (tokens []string, ok bool) {
	var cur strings.Builder
	inToken := false
	const (
		stNone = iota
		stSingle
		stDouble
	)
	state := stNone
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch state {
		case stSingle:
			if c == '\'' {
				state = stNone
			} else {
				cur.WriteRune(c)
			}
		case stDouble:
			switch {
			case c == '"':
				state = stNone
			case c == '\\':
				if i+1 >= len(rs) {
					return nil, false
				}
				n := rs[i+1]
				if n == '"' || n == '\\' {
					cur.WriteRune(n)
				} else {
					cur.WriteRune('\\')
					cur.WriteRune(n)
				}
				i++
			default:
				cur.WriteRune(c)
			}
		default:
			switch {
			case c == ' ' || c == '\t' || c == '\r' || c == '\n':
				if inToken {
					tokens = append(tokens, cur.String())
					cur.Reset()
					inToken = false
				}
			case c == '\'':
				state = stSingle
				inToken = true
			case c == '"':
				state = stDouble
				inToken = true
			case c == '\\':
				if i+1 >= len(rs) {
					return nil, false
				}
				cur.WriteRune(rs[i+1])
				i++
				inToken = true
			default:
				cur.WriteRune(c)
				inToken = true
			}
		}
	}
	if state != stNone {
		return nil, false
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens, true
}

// Repr mirrors repr() for strings.
func Repr(s string) string {
	quote := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		quote = '"'
	}
	var sb strings.Builder
	sb.WriteByte(quote)
	for _, r := range s {
		switch {
		case r == rune(quote) || r == '\\':
			sb.WriteByte('\\')
			sb.WriteRune(r)
		case r == '\n':
			sb.WriteString(`\n`)
		case r == '\r':
			sb.WriteString(`\r`)
		case r == '\t':
			sb.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			sb.WriteString(`\x` + hex2(int(r)))
		case r > 0x7f && !unicode.IsPrint(r):
			if r <= 0xff {
				sb.WriteString(`\x` + hex2(int(r)))
			} else if r <= 0xffff {
				sb.WriteString(`\u` + pad(strconv.FormatInt(int64(r), 16), 4))
			} else {
				sb.WriteString(`\U` + pad(strconv.FormatInt(int64(r), 16), 8))
			}
		default:
			sb.WriteRune(r)
		}
	}
	sb.WriteByte(quote)
	return sb.String()
}

func hex2(v int) string { return pad(strconv.FormatInt(int64(v), 16), 2) }

func pad(s string, n int) string {
	for len(s) < n {
		s = "0" + s
	}
	return s
}

// FnmatchCase mirrors fnmatch.fnmatchcase.
func FnmatchCase(name, pattern string) bool {
	re, err := regexp.Compile(translate(pattern))
	if err != nil {
		return false
	}
	return re.MatchString(name)
}

func translate(pat string) string {
	rs := []rune(pat)
	var sb strings.Builder
	sb.WriteString(`(?s)\A`)
	i := 0
	for i < len(rs) {
		c := rs[i]
		i++
		switch c {
		case '*':
			sb.WriteString(`.*`)
		case '?':
			sb.WriteString(`.`)
		case '[':
			j := i
			if j < len(rs) && rs[j] == '!' {
				j++
			}
			if j < len(rs) && rs[j] == ']' {
				j++
			}
			for j < len(rs) && rs[j] != ']' {
				j++
			}
			if j >= len(rs) {
				sb.WriteString(`\[`)
				break
			}
			stuff := string(rs[i:j])
			stuff = strings.ReplaceAll(stuff, `\`, `\\`)
			i = j + 1
			if strings.HasPrefix(stuff, "!") {
				stuff = "^" + stuff[1:]
			} else if strings.HasPrefix(stuff, "^") {
				stuff = `\` + stuff
			}
			sb.WriteString("[" + stuff + "]")
		default:
			sb.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	sb.WriteString(`\z`)
	return sb.String()
}
