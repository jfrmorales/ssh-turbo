package compressor

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func TestStripANSIAndProgressOverwrites(t *testing.T) {
	raw := "\x1b[31mError\x1b[0m\nDownloading 10%\rDownloading 50%\rDownloading 100%\n\x1b]0;title\x07ok\n"
	want := "Error\nDownloading 100%\nok\n"
	if got := StripANSI(raw); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestCollapseRepeatedLines(t *testing.T) {
	in := []string{"a", "a", "a", "a", "", "", "", "b", "b", "c"}
	want := []string{"a", "[... repeated 3 more times]", "", "b", "b", "c"}
	if got := CollapseRepeatedLines(in); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestCompressHeadTailAndHint(t *testing.T) {
	var lines []string
	for i := 1; i <= 150; i++ {
		lines = append(lines, fmt.Sprintf("line %03d payload data here", i))
	}
	res := Compress(strings.Join(lines, "\n"), 20, 900, "o7")
	if !res.Truncated {
		t.Error("expected truncated")
	}
	if res.OutTokens >= res.RawTokens {
		t.Errorf("out tokens %d not below raw %d", res.OutTokens, res.RawTokens)
	}
	for _, s := range []string{"line 001", "line 150", "id=o7", "ssh_output"} {
		if !strings.Contains(res.Text, s) {
			t.Errorf("missing %q in output", s)
		}
	}
	if res.SavedPct() <= 50.0 {
		t.Errorf("saved pct %v too low", res.SavedPct())
	}
}

func TestEstimateTokens(t *testing.T) {
	for in, want := range map[string]int{"": 0, "abcd": 1, "abcde": 2, "ñññññ": 2} {
		if got := EstimateTokens(in); got != want {
			t.Errorf("EstimateTokens(%q)=%d want %d", in, got, want)
		}
	}
}

func TestCompressNoTruncationKeepsText(t *testing.T) {
	res := Compress("one\ntwo\nthree", 60, 4000, "o1")
	if res.Text != "one\ntwo\nthree" || res.Truncated {
		t.Fatalf("unexpected: %+v", res)
	}
	if res.SavedPct() != 0 {
		t.Errorf("saved pct %v", res.SavedPct())
	}
}

func TestCharBudgetOnly(t *testing.T) {
	res := Compress(strings.Repeat("x", 10000), 0, 500, "o2")
	if !strings.Contains(res.Text, "middle truncated to fit char budget") || !strings.Contains(res.Text, "id=o2") {
		t.Fatalf("missing marker/hint: %q", res.Text[:80])
	}
}

func BenchmarkCompress1000Lines(b *testing.B) {
	var sb strings.Builder
	for i := 1; i <= 1000; i++ {
		fmt.Fprintf(&sb, "Dec 10 18:%02d:%02d prod-api api[1204]: \x1b[32mINFO\x1b[0m request_id=req-%04d status=200 latency=%dms\n", (i/60)%60, i%60, i, 8+(i%25))
	}
	raw := sb.String()
	b.ReportAllocs()
	for b.Loop() {
		Compress(raw, 60, 4000, "o1")
	}
}

// TestStripANSIMatchesReferenceRegexes checks the hand-written scanner against
// the three reference regular expressions on randomised escape-heavy input.
func TestStripANSIMatchesReferenceRegexes(t *testing.T) {
	csi := regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	osc := regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	esc := regexp.MustCompile(`\x1b[@-Z\\-_]`)
	ref := func(s string) string {
		s = esc.ReplaceAllString(csi.ReplaceAllString(osc.ReplaceAllString(s, ""), ""), "")
		return s
	}
	alphabet := []string{"\x1b", "[", "]", "\\", "\x07", "0", ";", "m", "?", " ", "/", "~", "@", "Z", "_", "a", "é", "1"}
	rng := rand.New(rand.NewPCG(1, 2))
	for n := 0; n < 20000; n++ {
		var sb strings.Builder
		for i, l := 0, rng.IntN(14); i < l; i++ {
			sb.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		in := sb.String()
		if got, want := removeSingleESC(removeCSI(removeOSC(in))), ref(in); got != want {
			t.Fatalf("input %q: got %q want %q", in, got, want)
		}
	}
}
