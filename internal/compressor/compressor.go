// Package compressor cleans command output, collapses repetition and applies
// token-aware head+tail truncation.
package compressor

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jfrmorales/ssh-turbo/internal/pycompat"
)

// Result is the outcome of compressing a raw command output.
type Result struct {
	Text        string
	CleanedText string
	RawChars    int
	OutChars    int
	RawLines    int
	OutLines    int
	RawTokens   int
	OutTokens   int
	Truncated   bool
}

// SavedTokens is the number of tokens removed.
func (r Result) SavedTokens() int {
	if r.RawTokens > r.OutTokens {
		return r.RawTokens - r.OutTokens
	}
	return 0
}

// SavedPct is the percentage of tokens removed, rounded to one decimal.
func (r Result) SavedPct() float64 {
	if r.RawTokens <= 0 {
		return 0
	}
	return pycompat.Round1(float64(r.SavedTokens()) / float64(r.RawTokens) * 100.0)
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

// EstimateTokens is a fast token heuristic (~4 chars/token).
func EstimateTokens(text string) int {
	if text == "" {
		return 0
	}
	return (runeLen(text) + 3) / 4
}

// removeOSC deletes OSC sequences: ESC ] <non BEL/ESC>* (BEL | ESC \).
func removeOSC(s string) string {
	return removeEscapes(s, func(s string, i int) int {
		if i+1 >= len(s) || s[i+1] != ']' {
			return 0
		}
		j := i + 2
		for j < len(s) && s[j] != 0x07 && s[j] != 0x1b {
			j++
		}
		switch {
		case j < len(s) && s[j] == 0x07:
			return j + 1 - i
		case j+1 < len(s) && s[j] == 0x1b && s[j+1] == '\\':
			return j + 2 - i
		}
		return 0
	})
}

// removeCSI deletes CSI sequences: ESC [ [0-?]* [ -/]* [@-~].
func removeCSI(s string) string {
	return removeEscapes(s, func(s string, i int) int {
		if i+1 >= len(s) || s[i+1] != '[' {
			return 0
		}
		j := i + 2
		for j < len(s) && s[j] >= 0x30 && s[j] <= 0x3f {
			j++
		}
		for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
			j++
		}
		if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
			return j + 1 - i
		}
		return 0
	})
}

// removeSingleESC deletes two-byte escapes: ESC [@-Z\\-_].
func removeSingleESC(s string) string {
	return removeEscapes(s, func(s string, i int) int {
		if i+1 >= len(s) {
			return 0
		}
		if c := s[i+1]; (c >= '@' && c <= 'Z') || (c >= '\\' && c <= '_') {
			return 2
		}
		return 0
	})
}

// removeEscapes drops every match reported by matchLen (length in bytes, 0 for none).
func removeEscapes(s string, matchLen func(string, int) int) string {
	first := strings.IndexByte(s, 0x1b)
	if first < 0 {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s))
	last := 0
	for i := first; i >= 0 && i < len(s); {
		if n := matchLen(s, i); n > 0 {
			sb.WriteString(s[last:i])
			i += n
			last = i
		} else {
			i++
		}
		next := strings.IndexByte(s[i:], 0x1b)
		if next < 0 {
			break
		}
		i += next
	}
	sb.WriteString(s[last:])
	return sb.String()
}

// StripANSI removes ANSI escape sequences and collapses carriage-return overwrites.
func StripANSI(text string) string {
	if text == "" {
		return ""
	}
	cleaned := removeSingleESC(removeCSI(removeOSC(text)))
	cleaned = strings.ReplaceAll(cleaned, "\r\n", "\n")
	if strings.Contains(cleaned, "\r") {
		parts := strings.Split(cleaned, "\n")
		for i, p := range parts {
			if idx := strings.LastIndex(p, "\r"); idx >= 0 {
				parts[i] = p[idx+1:]
			}
		}
		cleaned = strings.Join(parts, "\n")
	}
	return cleaned
}

// CollapseRepeatedLines collapses 3+ identical consecutive lines and blank runs.
func CollapseRepeatedLines(lines []string) []string {
	if len(lines) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(lines))
	i, n := 0, len(lines)
	for i < n {
		line := lines[i]
		j := i + 1
		for j < n && lines[j] == line {
			j++
		}
		count := j - i
		switch {
		case line == "":
			out = append(out, "")
		case count >= 3:
			out = append(out, line, fmt.Sprintf("[... repeated %d more times]", count-1))
		default:
			for k := 0; k < count; k++ {
				out = append(out, line)
			}
		}
		i = j
	}
	return out
}

func trimCharsHeadTail(text string, maxChars int) (string, bool) {
	if maxChars <= 0 || runeLen(text) <= maxChars {
		return text, false
	}
	rs := []rune(text)
	marker := "\n[... middle truncated to fit char budget ...]\n"
	if maxChars <= len(marker)+40 {
		return string(rs[:maxChars]), true
	}
	budget := maxChars - len(marker)
	headBudget := int(float64(budget) * 0.65)
	tailBudget := budget - headBudget

	head := rs[:headBudget]
	var tail []rune
	if tailBudget > 0 {
		tail = rs[len(rs)-tailBudget:]
	}

	if nl := lastIndexRune(head, '\n'); nl >= int(float64(headBudget)*0.6) {
		head = head[:nl]
	}
	if nl := indexRune(tail, '\n'); nl != -1 && (len(tail)-nl) >= int(float64(tailBudget)*0.6) {
		tail = tail[nl+1:]
	}
	return string(head) + marker + string(tail), true
}

func lastIndexRune(rs []rune, r rune) int {
	for i := len(rs) - 1; i >= 0; i-- {
		if rs[i] == r {
			return i
		}
	}
	return -1
}

func indexRune(rs []rune, r rune) int {
	for i, c := range rs {
		if c == r {
			return i
		}
	}
	return -1
}

// Compress cleans, deduplicates and truncates output keeping head and tail.
// maxLines/maxChars <= 0 disable the respective limit; outputID "" omits the hint.
func Compress(rawText string, maxLines, maxChars int, outputID string) Result {
	rawChars := runeLen(rawText)
	rawLinesList := pycompat.SplitLines(rawText)
	rawLines := len(rawLinesList)
	rawTokens := EstimateTokens(rawText)

	cleaned := StripANSI(rawText)
	var cleanedLines []string
	if cleaned != "" {
		cleanedLines = CollapseRepeatedLines(pycompat.SplitLines(cleaned))
	}
	cleanedJoined := strings.Join(cleanedLines, "\n")

	truncated := len(cleanedLines) != rawLines || cleanedJoined != rawText
	selected := cleanedLines
	lineTruncated := false

	if maxLines > 0 && len(cleanedLines) > maxLines {
		lineTruncated = true
		if maxLines <= 3 {
			selected = cleanedLines[:maxLines]
		} else {
			headN := max(1, int(float64(maxLines-1)*0.65))
			tailN := max(1, (maxLines-1)-headN)
			omitted := len(cleanedLines) - headN - tailN
			selected = make([]string, 0, headN+tailN+1)
			selected = append(selected, cleanedLines[:headN]...)
			selected = append(selected, fmt.Sprintf("[... omitted %d lines ...]", omitted))
			selected = append(selected, cleanedLines[len(cleanedLines)-tailN:]...)
		}
	}

	body := strings.Join(selected, "\n")
	body, charTruncated := trimCharsHeadTail(body, maxChars)
	wasCut := lineTruncated || charTruncated

	outLinesCount := len(pycompat.SplitLines(body))
	outTokensEst := EstimateTokens(body)

	if wasCut && outputID != "" {
		pct := 0.0
		if rawTokens > 0 {
			pct = pycompat.Round1(float64(max(0, rawTokens-outTokensEst)) / float64(rawTokens) * 100.0)
		}
		hint := fmt.Sprintf("\n[truncated: raw=%dL (~%d tok) -> %dL (~%d tok, %s%% saved) | id=%s | use ssh_output(output_id=\"%s\", grep=..., start_line=...) to inspect]",
			rawLines, rawTokens, outLinesCount, outTokensEst, pycompat.FormatFloat1(pct), outputID, outputID)
		if body != "" {
			body += hint
		} else {
			body = strings.TrimPrefix(hint, "\n")
		}
	}

	return Result{
		Text:        body,
		CleanedText: cleaned,
		RawChars:    rawChars,
		OutChars:    runeLen(body),
		RawLines:    rawLines,
		OutLines:    len(pycompat.SplitLines(body)),
		RawTokens:   rawTokens,
		OutTokens:   EstimateTokens(body),
		Truncated:   wasCut || truncated,
	}
}
