package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestBenchmarkJSONOutput(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"--micro-runs", "5", "--format", "json"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	var p struct {
		Token    []map[string]any `json:"token_benchmarks"`
		Overhead []map[string]any `json:"overhead_benchmarks"`
	}
	if err := json.Unmarshal(out.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Token) != 6 || len(p.Overhead) != 4 {
		t.Fatalf("rows: %d token, %d overhead", len(p.Token), len(p.Overhead))
	}
	for _, row := range p.Token {
		if row["saved_pct"].(float64) <= 0 {
			t.Errorf("no savings in %v", row["scenario"])
		}
	}
}

func TestBenchmarkRenderersAndFlags(t *testing.T) {
	for format, want := range map[string]string{"table": "1) Token & Context Reduction", "markdown": "### Token & Context Reduction"} {
		var out, errb bytes.Buffer
		if code := run([]string{"--micro-runs", "2", "--format", format}, &out, &errb); code != 0 || !strings.Contains(out.String(), want) {
			t.Errorf("%s: code=%d out=%q err=%q", format, code, out.String(), errb.String())
		}
	}
	var out, errb bytes.Buffer
	if code := run([]string{"--format", "xml"}, &out, &errb); code != 2 {
		t.Errorf("bad format exit %d", code)
	}
}
