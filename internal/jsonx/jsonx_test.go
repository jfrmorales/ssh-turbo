package jsonx

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDumpsCompactKeepsInsertionOrder(t *testing.T) {
	m := NewOrderedMap()
	m.Set("host", "h")
	m.Set("zeta", []string{"a", "b"})
	m.Set("alpha", true)
	m.Set("n", int64(5))
	m.Set("note", "ñ <&>")
	m.Set("zeta", []string{"c"})
	want := `{"host": "h", "zeta": ["c"], "alpha": true, "n": 5, "note": "ñ <&>"}`
	if got := Dumps(m, -1, false); got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
}

func TestDumpsIndentSorted(t *testing.T) {
	data := map[string]any{"b": map[string]any{"tools": []any{}, "x": json.Number("12")}, "a": 1.5}
	got := Dumps(data, 2, true)
	want := "{\n  \"a\": 1.5,\n  \"b\": {\n    \"tools\": [],\n    \"x\": 12\n  }\n}"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if !strings.Contains(Dumps(map[string]any{"f": 3.0}, -1, false), "3.0") {
		t.Error("floats keep .0")
	}
}
