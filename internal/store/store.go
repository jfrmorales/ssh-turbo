// Package store provides the in-memory spillover output buffer with session
// stats, and the persistent host facts cache.
package store

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jfrmorales/ssh-turbo/internal/compressor"
	"github.com/jfrmorales/ssh-turbo/internal/pycompat"
)

// Stored is a saved command output.
type Stored struct {
	OutputID  string
	Host      string
	Command   string
	Lines     []string
	CreatedAt time.Time
}

// Stats is a snapshot of session usage.
type Stats struct {
	Calls         int
	BatchCommands int
	RawTokens     int
	SentTokens    int
	SavedTokens   int
	SavedPct      float64
	StoredOutputs int
}

// OutputStore is a bounded LRU store of full SSH outputs.
type OutputStore struct {
	maxEntries int
	order      []string // least recently used first
	entries    map[string]*Stored
	seq        int

	calls, batchCommands, rawTokens, sentTokens int
}

// NewOutputStore creates a store; maxEntries <= 0 means 50 (min 1 otherwise).
func NewOutputStore(maxEntries int) *OutputStore {
	if maxEntries <= 0 {
		maxEntries = 50
	}
	return &OutputStore{maxEntries: maxEntries, entries: map[string]*Stored{}}
}

// RecordUsage accumulates token accounting for one tool call.
func (s *OutputStore) RecordUsage(rawTokens, sentTokens, batchCmds int) {
	s.calls++
	s.batchCommands += batchCmds
	s.rawTokens += max(0, rawTokens)
	s.sentTokens += max(0, sentTokens)
}

// Stats returns usage totals.
func (s *OutputStore) Stats() Stats {
	saved := max(0, s.rawTokens-s.sentTokens)
	pct := 0.0
	if s.rawTokens > 0 {
		pct = pycompat.Round1(float64(saved) / float64(s.rawTokens) * 100.0)
	}
	return Stats{s.calls, s.batchCommands, s.rawTokens, s.sentTokens, saved, pct, len(s.entries)}
}

// Save stores a cleaned output and returns its id (o1, o2, ...).
func (s *OutputStore) Save(host, command, cleanedOutput string) string {
	s.seq++
	id := fmt.Sprintf("o%d", s.seq)
	var lines []string
	if cleanedOutput != "" {
		lines = pycompat.SplitLines(cleanedOutput)
	}
	s.entries[id] = &Stored{OutputID: id, Host: host, Command: command, Lines: lines, CreatedAt: time.Now()}
	s.order = append(s.order, id)
	for len(s.entries) > s.maxEntries {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.entries, oldest)
	}
	return id
}

// Get returns an entry and marks it most recently used.
func (s *OutputStore) Get(id string) *Stored {
	e, ok := s.entries[id]
	if !ok {
		return nil
	}
	for i, v := range s.order {
		if v == id {
			s.order = append(append(s.order[:i:i], s.order[i+1:]...), id)
			break
		}
	}
	return e
}

func sliceClamp(a []string, from, to int) []string {
	if from < 0 {
		from = 0
	}
	if from > len(a) {
		from = len(a)
	}
	if to > len(a) {
		to = len(a)
	}
	if to < from {
		to = from
	}
	return a[from:to]
}

// Query inspects a saved output by regex grep or line range. The bool is true on error.
func (s *OutputStore) Query(outputID, grep string, startLine, lines int, ignoreCase bool) (string, bool) {
	entry := s.Get(outputID)
	if entry == nil {
		available := "none"
		if len(s.order) > 0 {
			available = strings.Join(s.order, ", ")
		}
		return fmt.Sprintf("Error: output_id '%s' not found (available: %s).", outputID, available), true
	}

	total := len(entry.Lines)
	start := max(1, startLine)
	limit := max(1, min(400, lines))

	if grep != "" {
		match := compileMatcher(grep, ignoreCase)
		var matches []string
		for i, line := range entry.Lines {
			if match(line) {
				matches = append(matches, fmt.Sprintf("%d: %s", i+1, line))
			}
		}
		slice := sliceClamp(matches, start-1, start-1+limit)
		header := fmt.Sprintf("[%s | host=%s | total=%dL | grep=%s matched %d lines | showing %d]",
			outputID, entry.Host, total, pycompat.Repr(grep), len(matches), len(slice))
		if len(slice) == 0 {
			return header + "\n(no matches)", false
		}
		return header + "\n" + strings.Join(slice, "\n"), false
	}

	end := min(total, start+limit-1)
	if start > total && total > 0 {
		return fmt.Sprintf("[%s | host=%s | total=%dL | start_line=%d is past EOF]", outputID, entry.Host, total, start), false
	}
	var chunk []string
	for i, line := range sliceClamp(entry.Lines, start-1, end) {
		chunk = append(chunk, fmt.Sprintf("%d: %s", start+i, line))
	}
	var header string
	if total > 0 {
		header = fmt.Sprintf("[%s | host=%s | lines %d-%d of %d]", outputID, entry.Host, start, end, total)
	} else {
		header = fmt.Sprintf("[%s | host=%s | empty output]", outputID, entry.Host)
	}
	if len(chunk) > 0 {
		return header + "\n" + strings.Join(chunk, "\n"), false
	}
	return header, false
}

// compileMatcher returns a line matcher for grep: a regular expression, or a
// literal substring when the pattern is not a valid regex. Plain literals
// skip the regex engine entirely.
func compileMatcher(grep string, ignoreCase bool) func(string) bool {
	if regexp.QuoteMeta(grep) == grep {
		if !ignoreCase {
			return func(line string) bool { return strings.Contains(line, grep) }
		}
		lower := strings.ToLower(grep)
		return func(line string) bool { return strings.Contains(strings.ToLower(line), lower) }
	}
	prefix := ""
	if ignoreCase {
		prefix = "(?i)"
	}
	pattern, err := regexp.Compile(prefix + grep)
	if err != nil {
		pattern = regexp.MustCompile(prefix + regexp.QuoteMeta(grep))
	}
	return pattern.MatchString
}

// StripAndSave is a convenience used by callers that hold raw output.
func (s *OutputStore) StripAndSave(host, command, raw string) string {
	return s.Save(host, command, compressor.StripANSI(raw))
}
