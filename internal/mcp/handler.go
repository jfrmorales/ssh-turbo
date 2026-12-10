// Package mcp implements the JSON-RPC 2.0 MCP server over stdio and the tool handlers.
package mcp

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"

	"github.com/jfrmorales/ssh-turbo/internal/compressor"
	"github.com/jfrmorales/ssh-turbo/internal/config"
	"github.com/jfrmorales/ssh-turbo/internal/jsonx"
	"github.com/jfrmorales/ssh-turbo/internal/pycompat"
	"github.com/jfrmorales/ssh-turbo/internal/sshrunner"
	"github.com/jfrmorales/ssh-turbo/internal/store"
)

// Content is one MCP content block.
type Content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ToolResult is the result of a tools/call.
type ToolResult struct {
	Content []Content `json:"content"`
	IsError bool      `json:"isError"`
}

// Handler dispatches MCP requests to the tools.
type Handler struct {
	Cfg        config.Turbo
	Store      *store.OutputStore
	FactsCache *store.FactsCache
	Version    string
}

// NewHandler builds a handler; nil store/facts get defaults.
func NewHandler(cfg config.Turbo, st *store.OutputStore, facts *store.FactsCache, version string) *Handler {
	if st == nil {
		st = store.NewOutputStore(50)
	}
	if facts == nil {
		facts = store.NewFactsCache("", cfg.FactsTTLSeconds)
	}
	return &Handler{Cfg: cfg, Store: st, FactsCache: facts, Version: version}
}

func result(text string, isError bool) ToolResult {
	return ToolResult{Content: []Content{{Type: "text", Text: text}}, IsError: isError}
}

// --- argument coercion (mirrors dynamic-language truthiness/int() semantics) ---

type args map[string]any

func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case string:
		return t != ""
	case bool:
		return t
	case float64:
		return t != 0
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}

func toStr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case float64:
		if t == math.Trunc(t) && math.Abs(t) < 1e15 {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'g', -1, 64)
	}
	return fmt.Sprint(v)
}

// str returns str(params.get(key) or "").strip().
func (a args) str(key string) string {
	v := a[key]
	if !truthy(v) {
		return ""
	}
	return pycompat.Strip(toStr(v))
}

// rawStr returns the value as a string when truthy, else "".
func (a args) rawStr(key string) string {
	v := a[key]
	if !truthy(v) {
		return ""
	}
	return toStr(v)
}

func (a args) boolean(key string, def bool) bool {
	v, ok := a[key]
	if !ok {
		return def
	}
	return truthy(v)
}

// integer returns int(params.get(key) or def). ok=false for non-numeric input.
func (a args) integer(key string, def int) (int, bool) {
	v := a[key]
	if !truthy(v) {
		return def, true
	}
	switch t := v.(type) {
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return 0, false
		}
		return int(t), true
	case int:
		return t, true
	case bool:
		return 1, true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(t))
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

func badArg(key string) ToolResult {
	return result(fmt.Sprintf("Invalid value for argument: %s", key), true)
}

// CallTool runs a tool by name.
func (h *Handler) CallTool(name string, params map[string]any) ToolResult {
	if params == nil {
		params = map[string]any{}
	}
	a := args(params)
	switch name {
	case "ssh_hosts":
		return h.handleHosts()
	case "ssh_host_info":
		return h.handleHostInfo(a)
	case "ssh_exec":
		return h.handleExec(a)
	case "ssh_batch":
		return h.handleBatch(a)
	case "ssh_read":
		return h.handleRead(a)
	case "ssh_output":
		return h.handleOutput(a)
	}
	return result("Unknown tool: "+name, true)
}

func (h *Handler) handleHosts() ToolResult {
	hosts := config.ParseSSHConfig("")
	if len(hosts) == 0 {
		return result("No concrete hosts found in ~/.ssh/config.", false)
	}
	// Probe ControlMaster sockets concurrently; output order stays deterministic.
	mux := make([]bool, len(hosts))
	var wg sync.WaitGroup
	for i, host := range hosts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mux[i] = sshrunner.CheckMasterAlive(host.Alias, h.Cfg, "")
		}()
	}
	wg.Wait()

	lines := []string{fmt.Sprintf("Discovered %d SSH host(s):", len(hosts))}
	for i, host := range hosts {
		target := host.Alias
		if host.Hostname != nil && *host.Hostname != "" {
			target = *host.Hostname
		}
		userPart, portPart, muxTag := "", "", ""
		if host.User != nil && *host.User != "" {
			userPart = *host.User + "@"
		}
		if host.Port != nil && *host.Port != 0 {
			portPart = fmt.Sprintf(":%d", *host.Port)
		}
		if mux[i] {
			muxTag = " [mux:active]"
		}
		lines = append(lines, fmt.Sprintf("- %s -> %s%s%s%s", host.Alias, userPart, target, portPart, muxTag))
	}
	return result(strings.Join(lines, "\n"), false)
}

func (h *Handler) handleHostInfo(a args) ToolResult {
	host := a.str("host")
	if host == "" {
		return result("Missing required argument: host", true)
	}
	if !a.boolean("refresh", false) {
		if cached := h.FactsCache.Get(host); cached != nil {
			return result("[cached] "+jsonx.Dumps(cached, -1, false), false)
		}
	}
	facts, errText := sshrunner.ProbeHostFacts(host, h.Cfg, 0)
	if facts == nil {
		return result(fmt.Sprintf("Failed to probe host '%s': %s", host, errText), true)
	}
	saved := h.FactsCache.Set(host, facts)
	return result("[probed] "+jsonx.Dumps(saved, -1, false), false)
}

func (h *Handler) handleExec(a args) ToolResult {
	host := a.str("host")
	command := a.str("command")
	if host == "" || command == "" {
		return result("Missing required arguments: host and command", true)
	}
	cwd := a.rawStr("cwd")
	maxLines, ok := a.integer("max_lines", h.Cfg.DefaultMaxLines)
	if !ok {
		return badArg("max_lines")
	}
	maxChars, ok := a.integer("max_chars", h.Cfg.DefaultMaxChars)
	if !ok {
		return badArg("max_chars")
	}
	timeout, ok := a.integer("timeout", h.Cfg.DefaultTimeout)
	if !ok {
		return badArg("timeout")
	}
	raw := a.boolean("raw", false)

	res := sshrunner.ExecCommand(host, command, h.Cfg, cwd, timeout)
	if res.Blocked {
		return result(res.Stderr, true)
	}

	combined := res.Stdout
	if pycompat.Strip(res.Stderr) != "" {
		if combined != "" {
			combined = pycompat.Strip(combined + "\n[stderr]\n" + res.Stderr)
		} else {
			combined = "[stderr]\n" + pycompat.Strip(res.Stderr)
		}
	}

	var comp compressor.Result
	var body string
	if raw {
		comp = compressor.Compress(combined, 0, 0, "")
		body = comp.CleanedText
	} else {
		id := h.Store.Save(host, command, compressor.StripANSI(combined))
		comp = compressor.Compress(combined, maxLines, maxChars, id)
		body = comp.Text
	}
	h.Store.RecordUsage(comp.RawTokens, comp.OutTokens, 0)

	muxTag := "direct"
	if res.Multiplexed {
		muxTag = "mux"
	}
	header := fmt.Sprintf("[host=%s exit=%d %dms %s tokens=%d->%d]", host, res.ExitCode, res.DurationMS, muxTag, comp.RawTokens, comp.OutTokens)
	text := header + "\n(no output)"
	if body != "" {
		text = header + "\n" + body
	}
	return result(text, res.ExitCode != 0 && pycompat.Strip(res.Stdout) == "")
}

func (h *Handler) handleBatch(a args) ToolResult {
	host := a.str("host")
	commands, isList := a["commands"].([]any)
	if host == "" || !isList || len(commands) == 0 {
		return result("Missing required arguments: host and non-empty commands list", true)
	}
	cwd := a.rawStr("cwd")
	stopOnError := a.boolean("stop_on_error", false)
	maxLines, ok := a.integer("max_lines_per_cmd", 40)
	if !ok {
		return badArg("max_lines_per_cmd")
	}
	maxChars, ok := a.integer("max_chars_per_cmd", 2400)
	if !ok {
		return badArg("max_chars_per_cmd")
	}
	timeout, ok := a.integer("timeout", max(h.Cfg.DefaultTimeout, 60))
	if !ok {
		return badArg("timeout")
	}

	res := sshrunner.ExecBatch(host, commands, h.Cfg, cwd, stopOnError, timeout)
	if res.Blocked || (res.Error != "" && len(res.Items) == 0) {
		msg := res.Error
		if msg == "" {
			msg = "Batch failed"
		}
		return result(msg, true)
	}

	var sections []string
	rawSum, outSum := 0, 0
	for _, item := range res.Items {
		oid := h.Store.Save(host, item.Command, compressor.StripANSI(item.Output))
		comp := compressor.Compress(item.Output, maxLines, maxChars, oid)
		rawSum += comp.RawTokens
		outSum += comp.OutTokens
		rc := "skipped"
		if item.Exited {
			rc = strconv.Itoa(item.ExitCode)
		}
		body := comp.Text
		if body == "" {
			body = "(no output)"
		}
		sections = append(sections, fmt.Sprintf("## %s (exit=%s)\n%s", item.Name, rc, body))
	}
	h.Store.RecordUsage(rawSum, outSum, len(res.Items))

	muxTag := "direct"
	if res.Multiplexed {
		muxTag = "mux"
	}
	header := fmt.Sprintf("[batch host=%s cmds=%d exit=%d %dms %s tokens=%d->%d]", host, len(res.Items), res.ExitCode, res.DurationMS, muxTag, rawSum, outSum)
	if res.Error != "" {
		sections = append(sections, "[stderr]\n"+res.Error)
	}
	return result(header+"\n"+strings.Join(sections, "\n\n"), false)
}

func (h *Handler) handleRead(a args) ToolResult {
	host := a.str("host")
	path := a.str("path")
	if host == "" || path == "" {
		return result("Missing required arguments: host and path", true)
	}
	startLine, ok := a.integer("start_line", 1)
	if !ok {
		return badArg("start_line")
	}
	lines, ok := a.integer("lines", 120)
	if !ok {
		return badArg("lines")
	}
	timeout, ok := a.integer("timeout", h.Cfg.DefaultTimeout)
	if !ok {
		return badArg("timeout")
	}
	grep := a.rawStr("grep")

	res := sshrunner.ReadRemoteFile(host, path, h.Cfg, startLine, lines, grep, timeout)
	if res.ExitCode != 0 && pycompat.Strip(res.Stdout) == "" {
		msg := pycompat.Strip(res.Stderr)
		if msg == "" {
			msg = fmt.Sprintf("ssh exited %d", res.ExitCode)
		}
		return result(msg, true)
	}

	outLines := pycompat.SplitLines(res.Stdout)
	totalInfo := ""
	if len(outLines) > 0 && strings.HasPrefix(outLines[0], "__META__:total=") {
		_, totalInfo, _ = strings.Cut(outLines[0], "=")
		outLines = outLines[1:]
	}
	body := strings.Join(outLines, "\n")
	total := totalInfo
	if total == "" {
		total = "?"
	}
	header := fmt.Sprintf("[host=%s file=%s total_lines=%s %dms]", host, path, total, res.DurationMS)
	if body != "" {
		return result(header+"\n"+body, false)
	}
	return result(header+"\n(no lines matched)", false)
}

func (h *Handler) handleOutput(a args) ToolResult {
	id := a.str("output_id")
	if id == "" {
		return result("Missing required argument: output_id", true)
	}
	startLine, ok := a.integer("start_line", 1)
	if !ok {
		return badArg("start_line")
	}
	lines, ok := a.integer("lines", 80)
	if !ok {
		return badArg("lines")
	}
	text, isErr := h.Store.Query(id, a.rawStr("grep"), startLine, lines, a.boolean("ignore_case", true))
	return result(text, isErr)
}
