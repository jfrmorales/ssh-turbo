package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jfrmorales/ssh-turbo/internal/config"
	"github.com/jfrmorales/ssh-turbo/internal/store"
	"github.com/jfrmorales/ssh-turbo/internal/testutil"
)

func newHandler(t *testing.T, cfg config.Turbo) *Handler {
	t.Helper()
	facts := store.NewFactsCache(filepath.Join(t.TempDir(), "facts.json"), 86400)
	return NewHandler(cfg, nil, facts, "test")
}

func stubHandler(t *testing.T) *Handler {
	t.Helper()
	stub, err := testutil.WriteStubSSH(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.SSHBinary = stub
	cfg.ControlPersist = 0
	return newHandler(t, cfg)
}

func TestHandlerSpilloverAndReadonlyBlock(t *testing.T) {
	cfg := config.Default()
	cfg.ReadonlyHosts = []string{"prod-*"}
	h := newHandler(t, cfg)
	oid := h.Store.Save("prod-1", "cat app.log", "info a\nERROR db down\ninfo b")
	out := h.CallTool("ssh_output", map[string]any{"output_id": oid, "grep": "ERROR"})
	if out.IsError || !strings.Contains(out.Content[0].Text, "2: ERROR db down") {
		t.Fatalf("output: %+v", out)
	}
	blocked := h.CallTool("ssh_exec", map[string]any{"host": "prod-1", "command": "rm -rf /var/log"})
	if !blocked.IsError || !strings.Contains(blocked.Content[0].Text, "read-only") {
		t.Fatalf("blocked: %+v", blocked)
	}
}

func TestToolArgumentValidation(t *testing.T) {
	h := newHandler(t, config.Default())
	cases := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"ssh_exec", map[string]any{"host": "h"}, "Missing required arguments: host and command"},
		{"ssh_batch", map[string]any{"host": "h", "commands": []any{}}, "Missing required arguments: host and non-empty commands list"},
		{"ssh_read", map[string]any{"host": "h"}, "Missing required arguments: host and path"},
		{"ssh_output", nil, "Missing required argument: output_id"},
		{"ssh_host_info", nil, "Missing required argument: host"},
		{"nope", nil, "Unknown tool: nope"},
		{"ssh_exec", map[string]any{"host": "h", "command": "c", "timeout": "abc"}, "Invalid value for argument: timeout"},
	}
	for _, c := range cases {
		r := h.CallTool(c.tool, c.args)
		if !r.IsError || r.Content[0].Text != c.want {
			t.Errorf("%s: %+v want %q", c.tool, r, c.want)
		}
	}
}

func TestExecHeaderFormatAndRawMode(t *testing.T) {
	h := stubHandler(t)
	r := h.CallTool("ssh_exec", map[string]any{"host": "x", "command": "printf 'a\\nb\\n'"})
	if r.IsError || !strings.HasPrefix(r.Content[0].Text, "[host=x exit=0 ") || !strings.Contains(r.Content[0].Text, " direct tokens=1->1]\na\nb") {
		t.Fatalf("exec: %q", r.Content[0].Text)
	}
	empty := h.CallTool("ssh_exec", map[string]any{"host": "x", "command": "true"})
	if !strings.HasSuffix(empty.Content[0].Text, "\n(no output)") {
		t.Errorf("empty: %q", empty.Content[0].Text)
	}
	fail := h.CallTool("ssh_exec", map[string]any{"host": "x", "command": "echo oops >&2; exit 3"})
	if !fail.IsError || !strings.Contains(fail.Content[0].Text, "exit=3") || !strings.Contains(fail.Content[0].Text, "[stderr]\noops") {
		t.Errorf("fail: %+v", fail)
	}
	raw := h.CallTool("ssh_exec", map[string]any{"host": "x", "command": "printf 'l%d\\n' 1 2 3 4 5 6 7 8 9 10", "raw": true, "max_lines": 2.0})
	if strings.Contains(raw.Content[0].Text, "truncated") || !strings.Contains(raw.Content[0].Text, "l10") {
		t.Errorf("raw: %q", raw.Content[0].Text)
	}
}

func TestSSHReadFormats(t *testing.T) {
	h := stubHandler(t)
	f := filepath.Join(t.TempDir(), "f.log")
	_ = os.WriteFile(f, []byte("a\nERROR b\nc\n"), 0o644)
	r := h.CallTool("ssh_read", map[string]any{"host": "x", "path": f, "grep": "error"})
	if r.IsError || !strings.Contains(r.Content[0].Text, " total_lines=3 ") || !strings.Contains(r.Content[0].Text, "2:ERROR b") {
		t.Fatalf("read: %q", r.Content[0].Text)
	}
	none := h.CallTool("ssh_read", map[string]any{"host": "x", "path": f, "grep": "zzz"})
	if !strings.HasSuffix(none.Content[0].Text, "\n(no lines matched)") {
		t.Errorf("none: %q", none.Content[0].Text)
	}
	miss := h.CallTool("ssh_read", map[string]any{"host": "x", "path": f + ".nope"})
	if !miss.IsError || !strings.HasPrefix(miss.Content[0].Text, "File not found") {
		t.Errorf("missing: %+v", miss)
	}
}

func TestHostInfoCaching(t *testing.T) {
	h := stubHandler(t)
	first := h.CallTool("ssh_host_info", map[string]any{"host": "stubhost"})
	if first.IsError || !strings.HasPrefix(first.Content[0].Text, "[probed] {\"host\": \"stubhost\", \"uname\": ") {
		t.Fatalf("first: %q", first.Content[0].Text)
	}
	second := h.CallTool("ssh_host_info", map[string]any{"host": "stubhost"})
	if !strings.HasPrefix(second.Content[0].Text, "[cached] {") {
		t.Errorf("second: %q", second.Content[0].Text)
	}
	again := h.CallTool("ssh_host_info", map[string]any{"host": "stubhost", "refresh": true})
	if !strings.HasPrefix(again.Content[0].Text, "[probed] ") {
		t.Errorf("refresh: %q", again.Content[0].Text)
	}
}

func TestBatchKeepsMediumOutputIntactAndTruncatesHuge(t *testing.T) {
	h := stubHandler(t)
	med := "i=1; while [ $i -le 30 ]; do printf 'svc-%02d active running unit description\\n' $i; i=$((i+1)); done"
	huge := "i=1; while [ $i -le 200 ]; do printf 'proc-%03d python worker\\n' $i; i=$((i+1)); done"
	resp := h.CallTool("ssh_batch", map[string]any{
		"host": "localstub",
		"commands": []any{
			map[string]any{"name": "c1", "cmd": "echo one"},
			map[string]any{"name": "c2", "cmd": "echo two"},
			map[string]any{"name": "c3", "cmd": "echo three"},
			map[string]any{"name": "medium", "cmd": med},
			map[string]any{"name": "huge", "cmd": huge},
		},
	})
	if resp.IsError {
		t.Fatalf("error: %+v", resp)
	}
	text := resp.Content[0].Text
	medSection := strings.SplitN(strings.SplitN(text, "## medium (exit=0)\n", 2)[1], "\n\n## huge", 2)[0]
	hugeSection := strings.SplitN(text, "## huge (exit=0)\n", 2)[1]
	if !strings.Contains(medSection, "svc-01") || !strings.Contains(medSection, "svc-30") || strings.Contains(medSection, "truncated") {
		t.Errorf("medium section mangled: %q", medSection)
	}
	if !strings.Contains(hugeSection, "id=o5") || !strings.Contains(hugeSection, "truncated") {
		t.Errorf("huge section: %q", hugeSection)
	}
	if !strings.HasPrefix(text, "[batch host=localstub cmds=5 exit=0 ") {
		t.Errorf("header: %q", text)
	}
	if got := h.Store.Stats(); got.BatchCommands != 5 || got.Calls != 1 {
		t.Errorf("stats: %+v", got)
	}
}

func TestBatchSkippedAndStderrSection(t *testing.T) {
	h := stubHandler(t)
	resp := h.CallTool("ssh_batch", map[string]any{
		"host": "x", "stop_on_error": true,
		"commands": []any{"echo a", "false", "echo never"},
	})
	text := resp.Content[0].Text
	if !strings.Contains(text, "## cmd_2 (exit=1)\n(no output)") || !strings.Contains(text, "## cmd_3 (exit=skipped)\n(no output)") {
		t.Errorf("sections: %q", text)
	}
	if !strings.Contains(text, " exit=1 ") {
		t.Errorf("overall exit: %q", text)
	}
}

func rpc(t *testing.T, h *Handler, lines ...string) []map[string]any {
	t.Helper()
	var out bytes.Buffer
	if err := h.Serve(strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	var resp []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("bad json %q: %v", l, err)
		}
		resp = append(resp, m)
	}
	return resp
}

func TestProtocolHandshakeAndRouting(t *testing.T) {
	h := newHandler(t, config.Default())
	resp := rpc(t, h,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","id":"x","method":"initialize","params":{"protocolVersion":"1999-01-01"}}`,
		`{"jsonrpc":"2.0","id":7,"method":"initialize"}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"nope"}`,
		`[1,2]`,
		`not json`,
		``,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ssh_output","arguments":"bad"}}`,
	)
	if len(resp) != 7 {
		t.Fatalf("got %d responses: %v", len(resp), resp)
	}
	res := func(i int) map[string]any { return resp[i]["result"].(map[string]any) }
	if res(0)["protocolVersion"] != "2025-03-26" || res(1)["protocolVersion"] != "2024-11-05" || res(2)["protocolVersion"] != "2024-11-05" {
		t.Errorf("protocol negotiation: %v", resp[:3])
	}
	if resp[1]["id"] != "x" {
		t.Errorf("string id lost: %v", resp[1])
	}
	info := res(0)["serverInfo"].(map[string]any)
	if info["name"] != "ssh-turbo" || info["version"] != "test" || res(0)["instructions"] != serverInstructions {
		t.Errorf("serverInfo: %v", info)
	}
	if caps := res(0)["capabilities"].(map[string]any); caps["tools"] == nil {
		t.Errorf("capabilities: %v", caps)
	}
	if len(res(3)) != 0 {
		t.Errorf("ping: %v", resp[3])
	}
	errObj := resp[4]["error"].(map[string]any)
	if errObj["code"].(float64) != -32601 || errObj["message"] != "Method not found: nope" {
		t.Errorf("method not found: %v", errObj)
	}
	if resp[5]["id"] != nil || resp[5]["error"].(map[string]any)["code"].(float64) != -32700 {
		t.Errorf("parse error: %v", resp[5])
	}
	if !strings.Contains(res(6)["content"].([]any)[0].(map[string]any)["text"].(string), "Missing required argument: output_id") {
		t.Errorf("non-object arguments: %v", resp[6])
	}
}

func TestToolsListMatchesContract(t *testing.T) {
	h := newHandler(t, config.Default())
	resp := rpc(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	tools := resp[0]["result"].(map[string]any)["tools"].([]any)
	var names []string
	for _, tl := range tools {
		names = append(names, tl.(map[string]any)["name"].(string))
	}
	if fmt.Sprint(names) != "[ssh_hosts ssh_host_info ssh_exec ssh_batch ssh_read ssh_output]" {
		t.Errorf("names %v", names)
	}
	raw := string(ToolsSchema())
	if !strings.HasPrefix(raw, `[{"name":"ssh_hosts","description":`) {
		t.Errorf("key order lost: %s", raw[:60])
	}
}

func TestSSHHostsFromConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	_ = os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)
	_ = os.WriteFile(filepath.Join(home, ".ssh", "config"), []byte("Host web\n  HostName 1.2.3.4\n  User bob\n  Port 2200\nHost bare\n"), 0o600)
	h := newHandler(t, config.Default())
	r := h.CallTool("ssh_hosts", nil)
	want := "Discovered 2 SSH host(s):\n- bare -> bare\n- web -> bob@1.2.3.4:2200"
	if r.Content[0].Text != want {
		t.Errorf("hosts: %q", r.Content[0].Text)
	}
	_ = os.Remove(filepath.Join(home, ".ssh", "config"))
	if r := h.CallTool("ssh_hosts", nil); r.Content[0].Text != "No concrete hosts found in ~/.ssh/config." {
		t.Errorf("empty hosts: %q", r.Content[0].Text)
	}
}
