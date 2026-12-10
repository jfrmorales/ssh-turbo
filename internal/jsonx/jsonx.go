// Package jsonx provides an insertion-ordered map and a JSON writer that
// reproduces json.dumps (ensure_ascii=False) formatting, so host facts keep
// a stable key order.
package jsonx

import (
	"bytes"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
)

// OrderedMap is a string-keyed map that remembers insertion order.
type OrderedMap struct {
	keys []string
	m    map[string]any
}

// NewOrderedMap returns an empty map.
func NewOrderedMap() *OrderedMap { return &OrderedMap{m: map[string]any{}} }

// FromMapSorted builds an ordered map with keys in sorted order.
func FromMapSorted(src map[string]any) *OrderedMap {
	o := NewOrderedMap()
	keys := make([]string, 0, len(src))
	for k := range src {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		o.Set(k, src[k])
	}
	return o
}

// Set stores v under k, keeping the original position for existing keys.
func (o *OrderedMap) Set(k string, v any) {
	if _, ok := o.m[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.m[k] = v
}

// Get returns the value for k.
func (o *OrderedMap) Get(k string) (any, bool) { v, ok := o.m[k]; return v, ok }

// Keys returns keys in insertion order.
func (o *OrderedMap) Keys() []string { return append([]string(nil), o.keys...) }

// Clone copies the map.
func (o *OrderedMap) Clone() *OrderedMap {
	c := NewOrderedMap()
	for _, k := range o.keys {
		c.Set(k, o.m[k])
	}
	return c
}

// ToMap returns a plain map copy.
func (o *OrderedMap) ToMap() map[string]any {
	out := make(map[string]any, len(o.m))
	for k, v := range o.m {
		out[k] = v
	}
	return out
}

// Dumps serialises v like json.dumps(v, ensure_ascii=False). indent < 0 uses
// the compact "a, b" / "k: v" separators; indent >= 0 pretty-prints with that
// many spaces. sortKeys sorts plain-map keys (OrderedMaps keep their order).
func Dumps(v any, indent int, sortKeys bool) string {
	var buf bytes.Buffer
	write(&buf, v, indent, 0, sortKeys)
	return buf.String()
}

func write(buf *bytes.Buffer, v any, indent, level int, sortKeys bool) {
	nl := func(l int) {
		if indent >= 0 {
			buf.WriteString("\n" + strings.Repeat(" ", indent*l))
		}
	}
	itemSep := ", "
	if indent >= 0 {
		itemSep = ","
	}
	switch t := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		buf.WriteString(strconv.FormatBool(t))
	case string:
		buf.WriteString(quote(t))
	case int:
		buf.WriteString(strconv.Itoa(t))
	case int64:
		buf.WriteString(strconv.FormatInt(t, 10))
	case float64:
		buf.WriteString(formatFloat(t))
	case json.Number:
		buf.WriteString(t.String())
	case []string:
		a := make([]any, len(t))
		for i, s := range t {
			a[i] = s
		}
		write(buf, a, indent, level, sortKeys)
	case []any:
		if len(t) == 0 {
			buf.WriteString("[]")
			return
		}
		buf.WriteString("[")
		for i, e := range t {
			if i > 0 {
				buf.WriteString(itemSep)
			}
			nl(level + 1)
			write(buf, e, indent, level+1, sortKeys)
		}
		nl(level)
		buf.WriteString("]")
	case map[string]any:
		write(buf, FromMapSorted(t), indent, level, sortKeys)
	case *OrderedMap:
		keys := t.keys
		if sortKeys {
			keys = FromMapSorted(t.m).keys
		}
		if len(keys) == 0 {
			buf.WriteString("{}")
			return
		}
		buf.WriteString("{")
		for i, k := range keys {
			if i > 0 {
				buf.WriteString(itemSep)
			}
			nl(level + 1)
			buf.WriteString(quote(k))
			buf.WriteString(": ")
			write(buf, t.m[k], indent, level+1, sortKeys)
		}
		nl(level)
		buf.WriteString("}")
	default:
		b, _ := json.Marshal(t)
		buf.Write(b)
	}
}

func formatFloat(f float64) string {
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsAny(s, ".") {
		s += ".0"
	}
	return s
}

func quote(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(buf.String(), "\n")
}
