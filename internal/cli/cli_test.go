package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jfrmorales/ssh-turbo/internal/testutil"
)

func run(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := Main(args, IO{In: strings.NewReader(stdin), Out: &out, Err: &errb})
	return code, out.String(), errb.String()
}

func TestVersionAndHelp(t *testing.T) {
	code, out, _ := run(t, "", "--version")
	if code != 0 || out != "ssh-turbo dev\n" {
		t.Errorf("version: %d %q", code, out)
	}
	code, out, _ = run(t, "", "--help")
	if code != 0 || !strings.Contains(out, "{mcp,hosts,exec,batch,info,demo,update}") {
		t.Errorf("help: %d %q", code, out)
	}
	code, out, _ = run(t, "", "exec", "-h")
	if code != 0 || !strings.HasPrefix(out, "usage: ssh-turbo exec") {
		t.Errorf("exec help: %d %q", code, out)
	}
}

func TestUsageErrorsExitTwo(t *testing.T) {
	cases := [][]string{
		{"bogus"}, {"--nope"}, {"exec"}, {"exec", "host"}, {"batch", "host"}, {"info"},
		{"exec", "--max-lines", "x", "h", "ls"}, {"demo", "extra"}, {"hosts", "--x"},
	}
	for _, c := range cases {
		code, _, errOut := run(t, "", c...)
		if code != 2 || !strings.Contains(errOut, "error:") {
			t.Errorf("%v: code=%d err=%q", c, code, errOut)
		}
	}
}

func TestMCPDefaultModeServesStdio(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	for _, args := range [][]string{nil, {"mcp"}} {
		code, out, _ := run(t, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n", args...)
		if code != 0 || strings.TrimSpace(out) != `{"jsonrpc":"2.0","id":1,"result":{}}` {
			t.Errorf("%v: %d %q", args, code, out)
		}
	}
}

func TestDemoOutput(t *testing.T) {
	code, out, _ := run(t, "", "demo")
	if code != 0 {
		t.Fatal(code)
	}
	for _, want := range []string{
		"=== DEMO OFFLINE: ssh-turbo ===",
		"   Bruto:       156 líneas | ~ 2116 tokens (8462 chars)",
		"   Comprimido:   21 líneas | ~  278 tokens (1109 chars)",
		"   Ahorro:     ~1838 tokens (86.9%)",
		"[truncated: raw=156L (~2116 tok) -> 20L (~242 tok, 88.6% saved) | id=o1 |",
		"[o1 | host=prod-vps | total=147L | grep='ERROR' matched 1 lines | showing 1]",
		"145: 2026-12-10T18:01:12Z ERROR db_pool: connection refused on 127.0.0.1:5432",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("demo missing %q", want)
		}
	}
}

func stubEnv(t *testing.T) {
	t.Helper()
	stub, err := testutil.WriteStubSSH(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSH_TURBO_SSH_BIN", stub)
	t.Setenv("SSH_TURBO_CONTROL_PERSIST", "0")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
}

func TestExecBatchInfoViaStub(t *testing.T) {
	stubEnv(t)

	code, out, _ := run(t, "", "exec", "h", "echo", "hello")
	if code != 0 || !strings.Contains(out, "direct | 2 -> 2 tok (0.0% ahorro)]\nhello\n") {
		t.Errorf("exec: %d %q", code, out)
	}
	// options placed after the host are honoured; the rest is the command.
	code, out, _ = run(t, "", "exec", "h", "--raw", "--max-lines", "2", "printf", "'a\\nb\\nc\\nd\\n'")
	if code != 0 || !strings.HasSuffix(out, "a\nb\nc\nd\n\n") {
		t.Errorf("exec raw: %d %q", code, out)
	}
	code, out, _ = run(t, "", "exec", "--cwd", "/", "h", "pwd")
	if code != 0 || !strings.Contains(out, "\n/\n") {
		t.Errorf("exec cwd: %d %q", code, out)
	}
	code, _, _ = run(t, "", "exec", "h", "exit 7")
	if code != 7 {
		t.Errorf("exit code propagation: %d", code)
	}

	code, out, _ = run(t, "", "batch", "h", "echo one", "false", "echo three")
	if code != 0 || !strings.Contains(out, "[batch host=h cmds=3 ") || !strings.Contains(out, "=== cmd_2 (exit=1) ===\n(sin salida)") || !strings.Contains(out, "=== cmd_3 (exit=0) ===\nthree") {
		t.Errorf("batch: %d %q", code, out)
	}

	code, out, _ = run(t, "", "info", "h")
	if code != 0 || !strings.HasPrefix(out, "{\n  \"source\": \"probed\",\n  \"host\": \"h\",") {
		t.Errorf("info probed: %d %q", code, out)
	}
	code, out, _ = run(t, "", "info", "h")
	if code != 0 || !strings.HasPrefix(out, "{\n  \"source\": \"cache\",") {
		t.Errorf("info cached: %d %q", code, out)
	}
}

func TestReadonlyExitCode126(t *testing.T) {
	stubEnv(t)
	t.Setenv("SSH_TURBO_READONLY_HOSTS", "prod-*")
	code, _, errOut := run(t, "", "exec", "prod-1", "rm", "-rf", "/x")
	if code != 126 || !strings.Contains(errOut, "read-only") {
		t.Errorf("exec: %d %q", code, errOut)
	}
	code, _, errOut = run(t, "", "batch", "prod-1", "ls", "rm x")
	if code != 126 || !strings.Contains(errOut, "read-only") {
		t.Errorf("batch: %d %q", code, errOut)
	}
}

func TestHostsCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SSH_TURBO_CONTROL_PERSIST", "0")
	code, out, _ := run(t, "", "hosts")
	if code != 0 || out != "No se encontraron hosts concretos en ~/.ssh/config.\n" {
		t.Errorf("empty: %d %q", code, out)
	}
	_ = os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)
	_ = os.WriteFile(filepath.Join(home, ".ssh", "config"), []byte("Host web\n  HostName 1.2.3.4\n  User bob\n  Port 22\n"), 0o600)
	code, out, _ = run(t, "", "hosts")
	want := "Hosts detectados en ~/.ssh/config (1):\n  - web                    -> bob@1.2.3.4:22\n"
	if code != 0 || out != want {
		t.Errorf("hosts: %d %q", code, out)
	}
}

func TestUpdateRefusesDevBuild(t *testing.T) {
	code, _, errOut := run(t, "", "update", "--quiet")
	if code != 1 || !strings.Contains(errOut, "desarrollo") {
		t.Errorf("update: %d %q", code, errOut)
	}
}

func TestRegisterDesktop(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "sub", "claude_desktop_config.json")
	if code, _, _ := run(t, "", "register-desktop", "add", cfg, "/home/u/.local/bin/ssh-turbo"); code != 0 {
		t.Fatal(code)
	}
	raw, _ := os.ReadFile(cfg)
	if !strings.Contains(string(raw), `"command": "/home/u/.local/bin/ssh-turbo"`) || !strings.Contains(string(raw), `"args": []`) {
		t.Errorf("add: %s", raw)
	}
	_ = os.WriteFile(cfg, []byte(`{"mcpServers":{"other":{"command":"x"},"ssh-turbo":{"command":"old"}},"theme":"dark"}`), 0o644)
	run(t, "", "register-desktop", "remove", cfg)
	raw, _ = os.ReadFile(cfg)
	if strings.Contains(string(raw), "ssh-turbo") || !strings.Contains(string(raw), `"other"`) || !strings.Contains(string(raw), `"theme"`) {
		t.Errorf("remove: %s", raw)
	}
	_ = os.WriteFile(cfg, []byte(`{broken`), 0o644)
	if code, _, _ := run(t, "", "register-desktop", "add", cfg, "/x"); code != 1 {
		t.Errorf("broken config must fail, got %d", code)
	}
	if code, _, _ := run(t, "", "register-desktop"); code != 2 {
		t.Errorf("usage: %d", code)
	}
}
