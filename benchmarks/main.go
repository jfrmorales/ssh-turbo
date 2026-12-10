// Command benchmarks is the reproducible, zero-dependency benchmark suite for
// ssh-turbo. Run it with `go run ./benchmarks`.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/jfrmorales/ssh-turbo/internal/compressor"
	"github.com/jfrmorales/ssh-turbo/internal/config"
	"github.com/jfrmorales/ssh-turbo/internal/jsonx"
	"github.com/jfrmorales/ssh-turbo/internal/mcp"
	"github.com/jfrmorales/ssh-turbo/internal/pycompat"
	"github.com/jfrmorales/ssh-turbo/internal/sshrunner"
	"github.com/jfrmorales/ssh-turbo/internal/store"
	"github.com/jfrmorales/ssh-turbo/internal/testutil"
)

type environment struct {
	Go      string `json:"go"`
	System  string `json:"system"`
	Machine string `json:"machine"`
}

type tokenRow struct {
	Scenario   string  `json:"scenario"`
	Tool       string  `json:"tool"`
	RawLines   int     `json:"raw_lines"`
	RawTokens  int     `json:"raw_tokens"`
	SentTokens int     `json:"sent_tokens"`
	SavedPct   float64 `json:"saved_pct"`
	SSHCalls   int     `json:"ssh_calls"`
}

type overheadRow struct {
	Operation  string  `json:"operation"`
	Iterations int     `json:"iterations"`
	MedianMS   float64 `json:"median_ms"`
	P95MS      float64 `json:"p95_ms"`
	MinMS      float64 `json:"min_ms"`
	MaxMS      float64 `json:"max_ms"`
}

type liveResult struct {
	Host                  string  `json:"host"`
	Runs                  int     `json:"runs"`
	CommandsPerRun        int     `json:"commands_per_run"`
	Direct5CmdsMedianMS   float64 `json:"direct_5_cmds_median_ms"`
	Mux5CmdsMedianMS      float64 `json:"mux_5_cmds_median_ms"`
	Batch5CmdsMedianMS    float64 `json:"batch_5_cmds_median_ms"`
	MuxSpeedupX           float64 `json:"mux_speedup_x"`
	BatchSpeedupX         float64 `json:"batch_speedup_x"`
	HostInfoColdProbeMS   float64 `json:"host_info_cold_probe_ms"`
	HostInfoCachedMedianM float64 `json:"host_info_cached_median_ms"`
}

type payload struct {
	Environment       environment   `json:"environment"`
	TokenBenchmarks   []tokenRow    `json:"token_benchmarks"`
	OverheadBenchmark []overheadRow `json:"overhead_benchmarks"`
	LiveSSH           *liveResult   `json:"live_ssh,omitempty"`
}

// --- synthetic workloads -----------------------------------------------------

func buildDeployLog() string {
	var progress []string
	for i := 10; i <= 100; i += 10 {
		progress = append(progress, fmt.Sprintf("\x1b[36mDownloading layer %d%%\x1b[0m", i))
	}
	warn := strings.Repeat("\x1b[33mWARN[0042] upstream healthcheck retry timeout=2s\x1b[0m\n", 80)
	var info []string
	for i := 1; i <= 200; i++ {
		info = append(info, fmt.Sprintf("2026-12-10T18:00:%02dZ INFO worker-%d processed job #%d duration_ms=%d", i%60, i%4, 1000+i, 12+(i%9)))
	}
	return strings.Join(progress, "\r") + "\n" +
		"\x1b[32mStarting service api-gateway...\x1b[0m\n" +
		warn +
		strings.Join(info, "\n") + "\n" +
		"2026-12-10T18:04:12Z \x1b[31mERROR\x1b[0m db_pool: connection refused on 127.0.0.1:5432\n" +
		"2026-12-10T18:04:13Z INFO fallback cache enabled\n" +
		"Service status: degraded\n"
}

func buildJournalctlLog(lines int) string {
	var out []string
	for i := 1; i < lines-2; i++ {
		switch {
		case i >= 100 && i < 250:
			out = append(out, "Dec 10 18:01:02 prod-api systemd[1]: \x1b[33mHealthcheck probe slow (204ms)\x1b[0m")
		case i >= 500 && i < 620:
			out = append(out, "Dec 10 18:02:19 prod-api nginx[812]: GET /healthz 200 OK")
		default:
			out = append(out, fmt.Sprintf("Dec 10 18:%02d:%02d prod-api api[1204]: \x1b[32mINFO\x1b[0m request_id=req-%04d status=200 latency=%dms", (i/60)%60, i%60, i, 8+(i%25)))
		}
	}
	out = append(out,
		"Dec 10 18:19:58 prod-api api[1204]: \x1b[31mERROR\x1b[0m OOM killer triggered on worker-3",
		"Dec 10 18:19:59 prod-api systemd[1]: api.service: Main process exited, code=killed, status=9/KILL",
		"Dec 10 18:20:00 prod-api systemd[1]: api.service: Failed with result 'signal'.")
	return strings.Join(out, "\n") + "\n"
}

func buildVerboseBuildOutput() string {
	lines := []string{"\x1b[1mCompiling workspace v0.14.2\x1b[0m"}
	for pct := 5; pct <= 100; pct += 5 {
		lines = append(lines, fmt.Sprintf("\r\x1b[34mBuilding crates [%3d%%]\x1b[0m", pct))
	}
	for i := 0; i < 90; i++ {
		lines = append(lines, "\x1b[33mwarning: unused import `std::collections::HashMap` in src/router.rs:14\x1b[0m")
	}
	for i := 1; i < 385; i++ {
		lines = append(lines, fmt.Sprintf("test integration::suite_%d::case_%03d ... \x1b[32mok\x1b[0m (%dms)", i/40, i, (i%15)+1))
	}
	lines = append(lines,
		"test integration::suite_9::case_385 ... \x1b[31mFAILED\x1b[0m",
		"",
		"failures:",
		"    integration::suite_9::case_385 - assertion failed: expected 200, got 503",
		"test result: \x1b[31mFAILED\x1b[0m. 384 passed; 1 failed; 0 ignored")
	return strings.Join(lines, "\n") + "\n"
}

func build5kLogFile() string {
	errIdx := map[int]bool{240: true, 890: true, 1450: true, 2100: true, 2980: true, 3550: true, 4210: true, 4875: true}
	lines := make([]string, 0, 5000)
	for i := 1; i <= 5000; i++ {
		if errIdx[i] {
			lines = append(lines, fmt.Sprintf("2026-12-10T18:10:%02dZ ERROR upstream timeout on shard-%d (attempt 3)", i%60, i%8))
		} else {
			lines = append(lines, fmt.Sprintf("2026-12-10T18:10:%02dZ INFO request completed path=/api/v1/items/%d status=200", i%60, i))
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

// --- helpers ---------------------------------------------------------------

func percentile(sorted []float64, pct float64) float64 {
	switch len(sorted) {
	case 0:
		return 0
	case 1:
		return sorted[0]
	}
	rank := pct / 100.0 * float64(len(sorted)-1)
	lo, hi := int(math.Floor(rank)), int(math.Ceil(rank))
	if lo == hi {
		return sorted[lo]
	}
	return sorted[lo] + (sorted[hi]-sorted[lo])*(rank-float64(lo))
}

func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	n := len(s)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

func round(x float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.Round(x*p) / p
}

func savedPct(raw, sent int) float64 {
	if raw <= 0 {
		return 0
	}
	return pycompat.Round1(float64(max(0, raw-sent)) / float64(raw) * 100.0)
}

func quote(s string) string { return pycompat.ShellQuote(s) }

func writeFile(path, content string) error { return os.WriteFile(path, []byte(content), 0o644) }

func text(r mcp.ToolResult) string { return r.Content[0].Text }

// --- scenarios -------------------------------------------------------------

func runTokenBenchmarks() ([]tokenRow, error) {
	tmp, err := os.MkdirTemp("", "sshturbo-bench-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	stub, err := testutil.WriteStubSSH(tmp)
	if err != nil {
		return nil, err
	}
	cfg := config.Default()
	cfg.SSHBinary = stub
	cfg.ControlPersist = 0
	facts := store.NewFactsCache(filepath.Join(tmp, "facts.json"), 86400)
	newHandler := func() *mcp.Handler { return mcp.NewHandler(cfg, nil, facts, "bench") }

	var rows []tokenRow
	add := func(scenario, tool string, rawText string, sentTokens int, rawTokens int, ssh int) {
		rows = append(rows, tokenRow{
			Scenario: scenario, Tool: tool, RawLines: len(pycompat.SplitLines(rawText)),
			RawTokens: rawTokens, SentTokens: sentTokens, SavedPct: savedPct(rawTokens, sentTokens), SSHCalls: ssh,
		})
	}

	// 1. Noisy deploy / Docker log
	deploy := buildDeployLog()
	deployFile := filepath.Join(tmp, "deploy.log")
	if err := writeFile(deployFile, deploy); err != nil {
		return nil, err
	}
	r1 := newHandler().CallTool("ssh_exec", map[string]any{"host": "bench", "command": "cat " + quote(deployFile)})
	add("Noisy deploy / Docker log", "ssh_exec", deploy, compressor.EstimateTokens(text(r1)), compressor.EstimateTokens(deploy), 1)

	// 2. Large journalctl log
	journal := buildJournalctlLog(1000)
	journalFile := filepath.Join(tmp, "journal.log")
	if err := writeFile(journalFile, journal); err != nil {
		return nil, err
	}
	h2 := newHandler()
	r2 := h2.CallTool("ssh_exec", map[string]any{"host": "bench", "command": "cat " + quote(journalFile)})
	text2 := text(r2)
	raw2 := compressor.EstimateTokens(journal)
	add("Large journalctl log (1,000 lines)", "ssh_exec", journal, compressor.EstimateTokens(text2), raw2, 1)

	// 3. Verbose build / test output
	build := buildVerboseBuildOutput()
	buildFile := filepath.Join(tmp, "build.log")
	if err := writeFile(buildFile, build); err != nil {
		return nil, err
	}
	r3 := newHandler().CallTool("ssh_exec", map[string]any{"host": "bench", "command": "cat " + quote(buildFile)})
	add("Verbose build / test output", "ssh_exec", build, compressor.EstimateTokens(text(r3)), compressor.EstimateTokens(build), 1)

	// 4. Spillover grep on the buffered journalctl output
	oid := "o1"
	if m := regexp.MustCompile(`id=(o\d+)`).FindStringSubmatch(text2); m != nil {
		oid = m[1]
	}
	r4 := h2.CallTool("ssh_output", map[string]any{"output_id": oid, "grep": "ERROR"})
	add("Spillover grep on buffered log", "ssh_output", journal, compressor.EstimateTokens(text(r4)), raw2, 0)

	// 5. Server-side remote file filter
	big := build5kLogFile()
	bigFile := filepath.Join(tmp, "app-5k.log")
	if err := writeFile(bigFile, big); err != nil {
		return nil, err
	}
	r5 := newHandler().CallTool("ssh_read", map[string]any{"host": "bench", "path": bigFile, "grep": "ERROR"})
	add("Server-side grep on 5,000-line file", "ssh_read", big, compressor.EstimateTokens(text(r5)), compressor.EstimateTokens(big), 1)

	// 6. 5-command diagnostic bundle in one round-trip
	var svc, proc []string
	for i := 1; i <= 120; i++ {
		svc = append(svc, fmt.Sprintf("unit-%03d.service loaded active running Background worker #%d", i, i))
	}
	for i := 1; i <= 200; i++ {
		proc = append(proc, fmt.Sprintf("deploy   %d  0.1  0.3 128400 24500 ?        S    18:00   0:01 python3 worker.py --id %d", 1000+i, i))
	}
	svcRaw, procRaw := strings.Join(svc, "\n"), strings.Join(proc, "\n")
	uptimeRaw := " 19:05:00 up 42 days,  3:14,  1 user,  load average: 0.24, 0.31, 0.28"
	dfRaw := "Filesystem      Size  Used Avail Use% Mounted on\n/dev/vda1        80G   29G   48G  38% /"
	freeRaw := "               total        used        free      shared  buff/cache   available\nMem:            15Gi       4.2Gi       6.1Gi       120Mi       5.2Gi        11Gi"
	files := map[string]string{"svc.txt": svcRaw, "proc.txt": procRaw, "uptime.txt": uptimeRaw, "df.txt": dfRaw, "free.txt": freeRaw}
	for name, content := range files {
		if err := writeFile(filepath.Join(tmp, name), content+"\n"); err != nil {
			return nil, err
		}
	}
	bundle := strings.Join([]string{uptimeRaw, dfRaw, freeRaw, svcRaw, procRaw}, "\n")
	cat := func(n string) string { return "cat " + quote(filepath.Join(tmp, n)) }
	r6 := newHandler().CallTool("ssh_batch", map[string]any{"host": "bench", "commands": []any{
		map[string]any{"name": "uptime", "cmd": cat("uptime.txt")},
		map[string]any{"name": "disk", "cmd": cat("df.txt")},
		map[string]any{"name": "memory", "cmd": cat("free.txt")},
		map[string]any{"name": "services", "cmd": cat("svc.txt")},
		map[string]any{"name": "processes", "cmd": cat("proc.txt")},
	}})
	add("5-command diagnostic bundle", "ssh_batch", bundle, compressor.EstimateTokens(text(r6)), compressor.EstimateTokens(bundle), 1)
	return rows, nil
}

type timing struct{ median, p95, min, max float64 }

func measureMS(fn func(), iterations int) timing {
	fn() // warmup
	samples := make([]float64, 0, iterations)
	for i := 0; i < iterations; i++ {
		t0 := time.Now()
		fn()
		samples = append(samples, float64(time.Since(t0).Nanoseconds())/1e6)
	}
	sort.Float64s(samples)
	return timing{
		median: round(median(samples), 3),
		p95:    round(percentile(samples, 95.0), 3),
		min:    round(samples[0], 3),
		max:    round(samples[len(samples)-1], 3),
	}
}

func runOverheadBenchmarks(iterations int) ([]overheadRow, error) {
	journal := buildJournalctlLog(1000)
	st := store.NewOutputStore(50)
	oid := st.Save("bench", "journalctl -n 1000", journal)

	tmp, err := os.MkdirTemp("", "sshturbo-micro-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	cache := store.NewFactsCache(filepath.Join(tmp, "facts.json"), 86400)
	f := jsonx.NewOrderedMap()
	f.Set("host", "prod-web-01")
	f.Set("os", "Ubuntu 24.04 LTS")
	f.Set("uname", "Linux 6.8.0 x86_64")
	f.Set("cpus", "4")
	f.Set("tools", []string{"docker", "systemctl", "git", "python3", "nginx"})
	cache.Set("prod-web-01", f)

	if err := os.MkdirAll(filepath.Join(tmp, "conf.d"), 0o755); err != nil {
		return nil, err
	}
	var inc, mainLines []string
	for i := 1; i <= 25; i++ {
		inc = append(inc, fmt.Sprintf("Host edge-%02d\n  HostName 10.10.0.%d\n  User deploy\n  Port 2222\n  IdentityFile ~/.ssh/id_ed25519\n", i, i))
	}
	if err := writeFile(filepath.Join(tmp, "conf.d", "edge.conf"), strings.Join(inc, "\n")); err != nil {
		return nil, err
	}
	mainLines = append(mainLines, "Include conf.d/*.conf\n")
	for i := 1; i <= 25; i++ {
		mainLines = append(mainLines, fmt.Sprintf("Host app-%02d\n  HostName 192.168.1.%d\n  User ops\n", i, i))
	}
	mainLines = append(mainLines, "Host *\n  ServerAliveInterval 60\n")
	sshCfg := filepath.Join(tmp, "config")
	if err := writeFile(sshCfg, strings.Join(mainLines, "\n")); err != nil {
		return nil, err
	}

	benches := []struct {
		name string
		fn   func()
	}{
		{"Compress() (1,000-line log)", func() { compressor.Compress(journal, 60, 4000, oid) }},
		{"OutputStore.Query(grep='ERROR') (1,000 lines)", func() { st.Query(oid, "ERROR", 1, 80, true) }},
		{"FactsCache.Get() (warm JSON cache hit)", func() { cache.Get("prod-web-01") }},
		{"ParseSSHConfig() (50 hosts + Include)", func() { config.ParseSSHConfig(sshCfg) }},
	}
	rows := make([]overheadRow, 0, len(benches))
	for _, b := range benches {
		t := measureMS(b.fn, iterations)
		rows = append(rows, overheadRow{b.name, iterations, t.median, t.p95, t.min, t.max})
	}
	return rows, nil
}

func runLiveSSH(host string, runs int) (*liveResult, error) {
	commands := []string{"uname -sr", "uptime", "df -h /", "free -h", "id"}
	direct := config.Default()
	direct.ControlPersist = 0
	mux := config.Default()
	mux.ControlPersist = 300

	sequence := func(cfg config.Turbo, label string) ([]float64, error) {
		var samples []float64
		for i := 0; i < runs; i++ {
			t0 := time.Now()
			for _, cmd := range commands {
				res := sshrunner.ExecCommand(host, cmd, cfg, "", 0)
				if res.ExitCode != 0 {
					return nil, fmt.Errorf("%s SSH failed on '%s' (%s): %s", label, host, cmd, strings.TrimSpace(res.Stderr))
				}
			}
			samples = append(samples, float64(time.Since(t0).Nanoseconds())/1e6)
		}
		return samples, nil
	}

	directSamples, err := sequence(direct, "Direct")
	if err != nil {
		return nil, err
	}
	if warm := sshrunner.ExecCommand(host, "true", mux, "", 0); warm.ExitCode != 0 {
		return nil, fmt.Errorf("Multiplexed SSH warmup failed on '%s': %s", host, strings.TrimSpace(warm.Stderr))
	}
	muxSamples, err := sequence(mux, "Multiplexed")
	if err != nil {
		return nil, err
	}

	batchCmds := make([]any, len(commands))
	for i, c := range commands {
		batchCmds[i] = c
	}
	var batchSamples []float64
	for i := 0; i < runs; i++ {
		t0 := time.Now()
		res := sshrunner.ExecBatch(host, batchCmds, mux, "", false, 0)
		if res.ExitCode != 0 {
			msg := res.Error
			if msg == "" {
				msg = "non-zero exit"
			}
			return nil, fmt.Errorf("ssh_batch failed on '%s': %s", host, msg)
		}
		batchSamples = append(batchSamples, float64(time.Since(t0).Nanoseconds())/1e6)
	}

	tmp, err := os.MkdirTemp("", "sshturbo-live-cache-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	tmpCache := store.NewFactsCache(filepath.Join(tmp, "facts.json"), 86400)
	t0 := time.Now()
	facts, errText := sshrunner.ProbeHostFacts(host, mux, 0)
	if facts == nil {
		return nil, fmt.Errorf("probe_host_facts failed on '%s': %s", host, errText)
	}
	tmpCache.Set(host, facts)
	coldMS := round(float64(time.Since(t0).Nanoseconds())/1e6, 2)
	cached := measureMS(func() { tmpCache.Get(host) }, max(10, runs*4))

	d, m, b := round(median(directSamples), 1), round(median(muxSamples), 1), round(median(batchSamples), 1)
	speed := func(x float64) float64 {
		if x <= 0 {
			return 0
		}
		return round(d/x, 2)
	}
	return &liveResult{
		Host: host, Runs: runs, CommandsPerRun: len(commands),
		Direct5CmdsMedianMS: d, Mux5CmdsMedianMS: m, Batch5CmdsMedianMS: b,
		MuxSpeedupX: speed(m), BatchSpeedupX: speed(b),
		HostInfoColdProbeMS: coldMS, HostInfoCachedMedianM: cached.median,
	}, nil
}

// --- rendering -------------------------------------------------------------

func commas(n int) string {
	s := fmt.Sprint(n)
	var out []byte
	for i, c := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, c)
	}
	return string(out)
}

func renderTable(p payload) string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	w("ssh-turbo benchmarks | Go %s | %s %s", p.Environment.Go, p.Environment.System, p.Environment.Machine)
	w("")
	w("1) Token & Context Reduction (default MCP tool limits)")
	header := fmt.Sprintf("%-38s %-11s %6s %8s %9s %7s %4s", "Scenario", "Tool", "Raw L", "Raw Tok", "Sent Tok", "Saved", "SSH")
	w("%s", header)
	w("%s", strings.Repeat("-", len(header)))
	for _, r := range p.TokenBenchmarks {
		w("%-38s %-11s %6d %8d %9d %6.1f%% %4d", r.Scenario, r.Tool, r.RawLines, r.RawTokens, r.SentTokens, r.SavedPct, r.SSHCalls)
	}
	w("")
	w("2) Local Processing Overhead")
	oh := fmt.Sprintf("%-44s %5s %12s %10s", "Operation", "Runs", "Median (ms)", "p95 (ms)")
	w("%s", oh)
	w("%s", strings.Repeat("-", len(oh)))
	for _, r := range p.OverheadBenchmark {
		w("%-44s %5d %12.3f %10.3f", r.Operation, r.Iterations, r.MedianMS, r.P95MS)
	}
	if l := p.LiveSSH; l != nil {
		w("")
		w("3) Live SSH Latency (host=%s, %d runs x %d commands)", l.Host, l.Runs, l.CommandsPerRun)
		w("   Direct SSH (5 sequential calls):      %8.1f ms (1.00x)", l.Direct5CmdsMedianMS)
		w("   ControlMaster (5 sequential calls):   %8.1f ms (%.2fx faster)", l.Mux5CmdsMedianMS, l.MuxSpeedupX)
		w("   ssh_batch (1 round-trip over mux):    %8.1f ms (%.2fx faster)", l.Batch5CmdsMedianMS, l.BatchSpeedupX)
		w("   ssh_host_info cold probe vs cached:   %8.1f ms -> %.3f ms", l.HostInfoColdProbeMS, l.HostInfoCachedMedianM)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func renderMarkdown(p payload) string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	w("Environment: Go `%s` on `%s (%s)`", p.Environment.Go, p.Environment.System, p.Environment.Machine)
	w("")
	w("### Token & Context Reduction")
	w("")
	w("| Scenario | Tool | Raw Lines | Raw Tokens | Sent Tokens | Saved | SSH Calls |")
	w("| :--- | :--- | ---: | ---: | ---: | ---: | ---: |")
	for _, r := range p.TokenBenchmarks {
		w("| %s | `%s` | %s | %s | %s | **%.1f%%** | %d |", r.Scenario, r.Tool, commas(r.RawLines), commas(r.RawTokens), commas(r.SentTokens), r.SavedPct, r.SSHCalls)
	}
	w("")
	w("### Local Processing Overhead")
	w("")
	w("| Operation | Iterations | Median | p95 |")
	w("| :--- | ---: | ---: | ---: |")
	for _, r := range p.OverheadBenchmark {
		w("| `%s` | %d | %.3f ms | %.3f ms |", r.Operation, r.Iterations, r.MedianMS, r.P95MS)
	}
	if l := p.LiveSSH; l != nil {
		w("")
		w("### Live SSH Latency (`%s`, %d runs × %d commands)", l.Host, l.Runs, l.CommandsPerRun)
		w("")
		w("| Mode | Median Total Time | Speedup | SSH Round-Trips |")
		w("| :--- | ---: | ---: | ---: |")
		w("| Direct SSH (no multiplexing) | %.1f ms | 1.00x | %d |", l.Direct5CmdsMedianMS, l.CommandsPerRun)
		w("| `ControlMaster` (5 sequential calls) | %.1f ms | %.2fx | %d |", l.Mux5CmdsMedianMS, l.MuxSpeedupX, l.CommandsPerRun)
		w("| `ssh_batch` (warm `ControlMaster`) | %.1f ms | %.2fx | 1 |", l.Batch5CmdsMedianMS, l.BatchSpeedupX)
		w("| `ssh_host_info` cold probe → cached | %.1f ms → %.3f ms | — | 1 → 0 |", l.HostInfoColdProbeMS, l.HostInfoCachedMedianM)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func platformNames() (string, string) {
	system := map[string]string{"linux": "Linux", "darwin": "Darwin", "windows": "Windows"}[runtime.GOOS]
	if system == "" {
		system = runtime.GOOS
	}
	machine := runtime.GOARCH
	switch {
	case runtime.GOARCH == "amd64":
		machine = "x86_64"
	case runtime.GOARCH == "arm64" && runtime.GOOS == "linux":
		machine = "aarch64"
	}
	return system, machine
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("benchmarks", flag.ContinueOnError)
	fs.SetOutput(stderr)
	host := fs.String("host", "", "Optional SSH host alias (or user@host) for live SSH latency benchmarks.")
	runs := fs.Int("runs", 5, "Number of iterations for live SSH benchmarks.")
	microRuns := fs.Int("micro-runs", 50, "Number of iterations for local overhead microbenchmarks.")
	format := fs.String("format", "table", "Output format: table, markdown or json.")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *format != "table" && *format != "markdown" && *format != "json" {
		fmt.Fprintf(stderr, "invalid --format %q (choose table, markdown or json)\n", *format)
		return 2
	}

	system, machine := platformNames()
	p := payload{Environment: environment{Go: strings.TrimPrefix(runtime.Version(), "go"), System: system, Machine: machine}}
	var err error
	if p.TokenBenchmarks, err = runTokenBenchmarks(); err != nil {
		fmt.Fprintln(stderr, "token benchmarks:", err)
		return 1
	}
	if p.OverheadBenchmark, err = runOverheadBenchmarks(max(1, *microRuns)); err != nil {
		fmt.Fprintln(stderr, "overhead benchmarks:", err)
		return 1
	}
	if *host != "" {
		if p.LiveSSH, err = runLiveSSH(*host, max(1, *runs)); err != nil {
			fmt.Fprintln(stderr, "live ssh benchmarks:", err)
			return 1
		}
	}

	switch *format {
	case "json":
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(p)
	case "markdown":
		fmt.Fprintln(stdout, renderMarkdown(p))
	default:
		fmt.Fprintln(stdout, renderTable(p))
	}
	return 0
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }
