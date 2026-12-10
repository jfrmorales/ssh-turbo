package cli

import (
	"fmt"
	"strconv"
	"strings"
)

// flag describes one option of a subcommand.
type flag struct {
	name  string // e.g. "--cwd"
	value bool   // takes a value
}

// parsed holds the result of parsing a subcommand's arguments.
type parsed struct {
	values      map[string]string
	bools       map[string]bool
	positionals []string
}

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func (p parsed) str(name string, def string) string {
	if v, ok := p.values[name]; ok {
		return v
	}
	return def
}

func (p parsed) integer(name string, def int) (int, error) {
	v, ok := p.values[name]
	if !ok {
		return def, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return 0, usageError{fmt.Sprintf("argument %s: invalid int value: '%s'", name, v)}
	}
	return n, nil
}

func lookup(flags []flag, tok string) (flag, string, bool, bool) {
	name, inline, hasInline := strings.Cut(tok, "=")
	for _, f := range flags {
		if f.name == name {
			if !f.value && hasInline {
				return f, "", false, false
			}
			return f, inline, hasInline, true
		}
	}
	return flag{}, "", false, false
}

// parse handles options anywhere among positionals. When remainder is true,
// the first positional after the first n fixed positionals starts a REMAINDER
// that swallows every following token verbatim (the command to run).
func parse(args []string, flags []flag, fixed int, remainder bool) (parsed, error) {
	p := parsed{values: map[string]string{}, bools: map[string]bool{}}
	i := 0
	endOpts := false
	for i < len(args) {
		tok := args[i]
		if !endOpts && tok == "--" {
			endOpts = true
			i++
			continue
		}
		if !endOpts && strings.HasPrefix(tok, "-") && len(tok) > 1 {
			f, inline, hasInline, ok := lookup(flags, tok)
			if !ok {
				if remainder && len(p.positionals) >= fixed {
					p.positionals = append(p.positionals, args[i:]...)
					return p, nil
				}
				return p, usageError{fmt.Sprintf("unrecognized arguments: %s", tok)}
			}
			switch {
			case !f.value:
				p.bools[f.name] = true
			case hasInline:
				p.values[f.name] = inline
			default:
				if i+1 >= len(args) {
					return p, usageError{fmt.Sprintf("argument %s: expected one argument", f.name)}
				}
				i++
				p.values[f.name] = args[i]
			}
			i++
			continue
		}
		if remainder && len(p.positionals) >= fixed {
			p.positionals = append(p.positionals, args[i:]...)
			return p, nil
		}
		p.positionals = append(p.positionals, tok)
		i++
	}
	return p, nil
}
