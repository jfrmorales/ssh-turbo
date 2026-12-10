package pycompat

import (
	"reflect"
	"testing"
)

func TestSplitLines(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"a\nb", []string{"a", "b"}},
		{"a\nb\n", []string{"a", "b"}},
		{"a\r\nb\rc", []string{"a", "b", "c"}},
		{"a\n\nb", []string{"a", "", "b"}},
		{"a\x0bb\x0cc", []string{"a", "b", "c"}},
	}
	for _, c := range cases {
		if got := SplitLines(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("SplitLines(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"":        "''",
		"abc/d.e": "abc/d.e",
		"a b":     "'a b'",
		"it's":    `'it'"'"'s'`,
		"$HOME":   "'$HOME'",
	}
	for in, want := range cases {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestShlexSplit(t *testing.T) {
	cases := []struct {
		in   string
		want []string
		ok   bool
	}{
		{`a b  c`, []string{"a", "b", "c"}, true},
		{`Host "my host" 'x y'`, []string{"Host", "my host", "x y"}, true},
		{`a\ b`, []string{"a b"}, true},
		{`"a\"b" "c\d"`, []string{`a"b`, `c\d`}, true},
		{`""`, []string{""}, true},
		{`"unterminated`, nil, false},
		{`trailing\`, nil, false},
	}
	for _, c := range cases {
		got, ok := ShlexSplit(c.in)
		if ok != c.ok || (ok && !reflect.DeepEqual(got, c.want)) {
			t.Errorf("ShlexSplit(%q) = %q,%v want %q,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestFnmatchCase(t *testing.T) {
	cases := []struct {
		name, pat string
		want      bool
	}{
		{"prod-api", "prod-*", true},
		{"prod-api", "db-?", false},
		{"db-1", "db-?", true},
		{"db-12", "db-?", false},
		{"Prod-api", "prod-*", false},
		{"web.prod", "*.prod", true},
		{"a1", "a[0-9]", true},
		{"ab", "a[!0-9]", true},
		{"a[", "a[", true},
		{"a/b", "a*", true},
	}
	for _, c := range cases {
		if got := FnmatchCase(c.name, c.pat); got != c.want {
			t.Errorf("FnmatchCase(%q,%q)=%v want %v", c.name, c.pat, got, c.want)
		}
	}
}

func TestRepr(t *testing.T) {
	cases := map[string]string{
		"ERROR": "'ERROR'",
		"it's":  `"it's"`,
		"a\nb":  `'a\nb'`,
		`a\b`:   `'a\\b'`,
		"x'\"y": `'x\'"y'`,
		"\x01":  `'\x01'`,
		"ñ":     "'ñ'",
	}
	for in, want := range cases {
		if got := Repr(in); got != want {
			t.Errorf("Repr(%q)=%s want %s", in, got, want)
		}
	}
}

func TestRound1AndStrip(t *testing.T) {
	if Round1(86.949) != 86.9 || FormatFloat1(Round1(100)) != "100.0" || FormatFloat1(0) != "0.0" {
		t.Error("rounding mismatch")
	}
	if Strip(" \t\x1cx\n ") != "x" {
		t.Error("strip mismatch")
	}
}
