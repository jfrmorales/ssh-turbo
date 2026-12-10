package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jfrmorales/ssh-turbo/internal/jsonx"
)

func TestOutputStoreGrepPaginationAndEviction(t *testing.T) {
	st := NewOutputStore(2)
	id1 := st.Save("h1", "cmd1", "alpha\nbeta ERROR 1\ngamma\ndelta error 2")
	id2 := st.Save("h1", "cmd2", "line1\nline2\nline3")
	id3 := st.Save("h1", "cmd3", "only")

	msg, isErr := st.Query(id1, "", 1, 80, true)
	if !isErr || !strings.Contains(msg, "not found") {
		t.Fatalf("expected eviction error, got %q (%v)", msg, isErr)
	}

	page, isErr := st.Query(id2, "", 2, 2, true)
	if isErr {
		t.Fatal("unexpected error")
	}
	for _, s := range []string{"2: line2", "3: line3"} {
		if !strings.Contains(page, s) {
			t.Errorf("missing %q in %q", s, page)
		}
	}
	if strings.Contains(page, "1: line1") {
		t.Error("page should not contain line 1")
	}
	if id3 != "o3" {
		t.Errorf("id3=%s", id3)
	}

	id4 := st.Save("h2", "logs", "ok 1\nERROR boom\nok 2\nerror second\nok 3")
	grep, isErr := st.Query(id4, "error", 1, 80, true)
	if isErr || !strings.Contains(grep, "2: ERROR boom") || !strings.Contains(grep, "4: error second") || strings.Contains(grep, "ok 1") {
		t.Fatalf("bad grep output: %q", grep)
	}
	if !strings.Contains(grep, "grep='error' matched 2 lines | showing 2]") {
		t.Errorf("header mismatch: %q", grep)
	}
}

func TestQueryEdgeCases(t *testing.T) {
	st := NewOutputStore(50)
	empty := st.Save("h", "c", "")
	if out, _ := st.Query(empty, "", 1, 80, true); out != "[o1 | host=h | empty output]" {
		t.Errorf("empty: %q", out)
	}
	id := st.Save("h", "c", "a\nb")
	if out, _ := st.Query(id, "", 5, 80, true); !strings.Contains(out, "start_line=5 is past EOF") {
		t.Errorf("eof: %q", out)
	}
	if out, _ := st.Query(id, "zzz", 1, 80, true); !strings.HasSuffix(out, "(no matches)") {
		t.Errorf("no matches: %q", out)
	}
	// invalid regex falls back to a literal substring
	lit := st.Save("h", "c", "a(b\nplain")
	if out, isErr := st.Query(lit, "a(", 1, 80, true); isErr || !strings.Contains(out, "1: a(b") {
		t.Errorf("literal fallback: %q", out)
	}
	if out, isErr := st.Query("o99", "", 1, 80, true); !isErr || !strings.Contains(out, "available: o1, o2, o3") {
		t.Errorf("missing id: %q", out)
	}
}

func TestStatsAndMaxEntries(t *testing.T) {
	st := NewOutputStore(0)
	for i := 0; i < 60; i++ {
		st.Save("h", "c", "x")
	}
	if got := st.Stats().StoredOutputs; got != 50 {
		t.Errorf("stored=%d want 50", got)
	}
	st.RecordUsage(1000, 100, 3)
	s := st.Stats()
	if s.SavedTokens != 900 || s.SavedPct != 90.0 || s.BatchCommands != 3 || s.Calls != 1 {
		t.Errorf("stats %+v", s)
	}
}

func TestFactsCacheRoundtripAndTTL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "facts.json")
	cache := NewFactsCache(path, 60)
	if cache.Get("vps1") != nil {
		t.Fatal("expected miss")
	}
	facts := jsonx.NewOrderedMap()
	facts.Set("os", "Ubuntu 24.04")
	facts.Set("cpus", "4")
	facts.Set("tools", []string{"git", "docker"})
	cache.Set("vps1", facts)
	got := cache.Get("vps1")
	if got == nil {
		t.Fatal("expected hit")
	}
	if v, _ := got.Get("os"); v != "Ubuntu 24.04" {
		t.Errorf("os=%v", v)
	}
	if _, ok := got.Get("cached_at"); !ok {
		t.Error("cached_at missing")
	}

	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), "\n  \"vps1\": {") {
		t.Errorf("unexpected JSON layout:\n%s", raw)
	}

	// Expired entries are ignored (ttl 1s against an old timestamp).
	old := `{"vps1": {"cached_at": 1000, "facts": {"os": "x"}}}`
	_ = os.WriteFile(path, []byte(old), 0o644)
	if NewFactsCache(path, 60).Get("vps1") != nil {
		t.Error("expected expiry")
	}
	if NewFactsCache(path, 0).Get("vps1") == nil {
		t.Error("ttl 0 must never expire")
	}

	// Corrupt JSON degrades cleanly.
	_ = os.WriteFile(path, []byte("{bad json"), 0o644)
	if cache.Get("vps1") != nil {
		t.Error("expected nil on corrupt cache")
	}
}

func BenchmarkQueryGrep1000Lines(b *testing.B) {
	var lines []string
	for i := 1; i <= 1000; i++ {
		if i%250 == 0 {
			lines = append(lines, fmt.Sprintf("ERROR something %d", i))
		} else {
			lines = append(lines, fmt.Sprintf("INFO request %d status=200", i))
		}
	}
	st := NewOutputStore(50)
	id := st.Save("bench", "journalctl", strings.Join(lines, "\n"))
	b.ReportAllocs()
	for b.Loop() {
		st.Query(id, "ERROR", 1, 80, true)
	}
}

func BenchmarkFactsCacheGet(b *testing.B) {
	cache := NewFactsCache(filepath.Join(b.TempDir(), "facts.json"), 86400)
	facts := jsonx.NewOrderedMap()
	facts.Set("host", "prod-web-01")
	facts.Set("os", "Ubuntu 24.04 LTS")
	facts.Set("tools", []string{"docker", "systemctl", "git"})
	cache.Set("prod-web-01", facts)
	b.ReportAllocs()
	for b.Loop() {
		cache.Get("prod-web-01")
	}
}
