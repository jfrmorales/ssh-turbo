package sshrunner

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jfrmorales/ssh-turbo/internal/config"
	"github.com/jfrmorales/ssh-turbo/internal/testutil"
)

func TestReadonlyGuard(t *testing.T) {
	cfg := config.Turbo{ReadonlyHosts: []string{"prod-*"}}
	cases := []struct {
		host, cmd string
		blocked   bool
		label     string
	}{
		{"prod-1", "rm -rf /tmp/foo", true, "filesystem modification"},
		{"prod-1", "systemctl restart nginx", true, "systemd state change"},
		{"prod-1", "echo hi > /etc/hosts", true, "shell output redirection"},
		{"prod-1", "journalctl -u nginx -n 50", false, ""},
		{"dev-1", "rm -rf /tmp/foo", false, ""},
		{"prod-1", "ls && sudo rm x", true, "filesystem modification"},
		{"prod-1", "echo x | tee out.txt", true, "tee file write"},
		{"prod-1", "sed -i s/a/b/ f", true, "in-place sed edit"},
		{"prod-1", "apt-get install foo", true, "package manager mutation"},
		{"prod-1", "docker compose up -d", true, "docker mutation"},
		{"prod-1", "reboot", true, "power/reboot operation"},
		{"prod-1", "mount /dev/sda1 /mnt", true, "disk/mount operation"},
		{"prod-1", "service nginx restart", true, "service state change"},
		// redirections that must stay allowed
		{"prod-1", "ls 2>&1", false, ""},
		{"prod-1", "ls >&2", false, ""},
		{"prod-1", "ls 2>/dev/null", false, ""},
		{"prod-1", "ls > /dev/null", false, ""},
		// the original pattern also blocks appends to /dev/null and /dev/null-prefixed names
		{"prod-1", "ls >> /dev/null", true, "shell output redirection"},
		{"prod-1", "ls > /dev/nullx", false, ""},
		{"prod-1", "ls >", false, ""},
		{"prod-1", "cat file; rmdir d", true, "filesystem modification"},
		{"prod-1", "echo rm", false, ""},
	}
	for _, c := range cases {
		got := CheckReadonlyCommand(c.host, c.cmd, cfg)
		if (got != "") != c.blocked {
			t.Errorf("%s %q: got %q, blocked want %v", c.host, c.cmd, got, c.blocked)
			continue
		}
		if c.blocked && !strings.Contains(got, c.label) {
			t.Errorf("%q: label %q not in %q", c.cmd, c.label, got)
		}
	}
	msg := CheckReadonlyCommand("prod-1", "rm x", cfg)
	if msg != "Blocked by read-only policy for host 'prod-1' (filesystem modification)." {
		t.Errorf("message %q", msg)
	}
}

func TestBatchScriptExecutedViaLocalSh(t *testing.T) {
	commands := [][2]string{{"hello", "echo hi"}, {"fail", "false"}, {"after", "echo still_runs"}}
	sentinel := "__TEST_SENTINEL__"
	script := BuildBatchScript(commands, sentinel, "", false)
	cmd := exec.Command("sh", "-s")
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	items := ParseBatchOutput(string(out), commands, sentinel)
	if len(items) != 3 {
		t.Fatalf("items %d", len(items))
	}
	if items[0].Output != "hi" || items[0].ExitCode != 0 || !items[0].Exited {
		t.Errorf("item0 %+v", items[0])
	}
	if items[1].ExitCode != 1 {
		t.Errorf("item1 %+v", items[1])
	}
	if items[2].Output != "still_runs" || items[2].ExitCode != 0 {
		t.Errorf("item2 %+v", items[2])
	}
}

func TestBatchScriptStopOnErrorAndCwd(t *testing.T) {
	commands := [][2]string{{"a", "echo one"}, {"b", "false"}, {"c", "echo never"}}
	script := BuildBatchScript(commands, "S", "/tmp", true)
	if !strings.HasPrefix(script, "cd -- /tmp || exit $?\n") {
		t.Errorf("script: %q", script)
	}
	cmd := exec.Command("sh", "-s")
	cmd.Stdin = strings.NewReader(script)
	out, _ := cmd.Output()
	items := ParseBatchOutput(string(out), commands, "S")
	if items[2].Exited || items[2].Output != "" {
		t.Errorf("third command should be skipped: %+v", items[2])
	}
	if items[0].Output != "one" || items[1].ExitCode != 1 {
		t.Errorf("items %+v", items)
	}
}

func stubCfg(t *testing.T) (config.Turbo, string) {
	t.Helper()
	dir := t.TempDir()
	stub, err := testutil.WriteStubSSH(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.SSHBinary = stub
	cfg.ControlPersist = 0
	return cfg, dir
}

func TestRunnerWithStubSSHBinary(t *testing.T) {
	cfg, dir := stubCfg(t)
	target := filepath.Join(dir, "sample.log")
	if err := os.WriteFile(target, []byte("line one\nERROR critical\nline three\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := ExecCommand("localstub", "echo hello_stub", cfg, "", 0)
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "hello_stub" || res.Multiplexed {
		t.Fatalf("exec: %+v", res)
	}

	res = ExecCommand("localstub", "pwd", cfg, dir, 0)
	if real, _ := filepath.EvalSymlinks(dir); strings.TrimSpace(res.Stdout) != real && strings.TrimSpace(res.Stdout) != dir {
		t.Errorf("cwd not applied: %q", res.Stdout)
	}

	batch := ExecBatch("localstub", []any{"echo one", map[string]any{"name": "two", "cmd": "echo two"}}, cfg, "", false, 0)
	if len(batch.Items) != 2 || batch.Items[0].Output != "one" || batch.Items[1].Name != "two" || batch.Items[1].Output != "two" {
		t.Fatalf("batch: %+v", batch)
	}

	read := ReadRemoteFile("localstub", target, cfg, 1, 120, "error", 0)
	if read.ExitCode != 0 || !strings.Contains(read.Stdout, "2:ERROR critical") {
		t.Fatalf("read: %+v", read)
	}
	missing := ReadRemoteFile("localstub", filepath.Join(dir, "nope"), cfg, 1, 120, "", 0)
	if missing.ExitCode != 2 || !strings.Contains(missing.Stderr, "File not found") {
		t.Fatalf("missing: %+v", missing)
	}

	facts, errText := ProbeHostFacts("localstub", cfg, 0)
	if errText != "" || facts == nil {
		t.Fatalf("probe: %v", errText)
	}
	if _, ok := facts.Get("uname"); !ok {
		t.Error("uname missing")
	}
	if keys := facts.Keys(); keys[0] != "host" || keys[len(keys)-1] != "multiplexed" {
		t.Errorf("key order %v", keys)
	}
}

func TestExecBlockedTimeoutAndMissingBinary(t *testing.T) {
	cfg, _ := stubCfg(t)
	cfg.ReadonlyHosts = []string{"prod-*"}
	if r := ExecCommand("prod-1", "rm -rf /", cfg, "", 0); !r.Blocked || r.ExitCode != 126 {
		t.Errorf("blocked: %+v", r)
	}
	if b := ExecBatch("prod-1", []any{"echo ok", "rm x"}, cfg, "", false, 0); !b.Blocked || b.ExitCode != 126 {
		t.Errorf("batch blocked: %+v", b)
	}
	if b := ExecBatch("h", []any{"  ", 5}, cfg, "", false, 0); b.ExitCode != 2 || b.Error != "No valid commands provided." {
		t.Errorf("empty batch: %+v", b)
	}

	slow := ExecCommand("localstub", "echo before; sleep 5", cfg, "", 1)
	if slow.ExitCode != 124 || !strings.Contains(slow.Stderr, "Command timed out after 1s.") {
		t.Errorf("timeout: %+v", slow)
	}

	cfg.SSHBinary = "/definitely/not/ssh"
	r := ExecCommand("h", "true", cfg, "", 0)
	if r.ExitCode != 127 || !strings.Contains(r.Stderr, "Failed to run ssh binary '/definitely/not/ssh'") {
		t.Errorf("missing binary: %+v", r)
	}
}

func TestBatchTimeoutKeepsPartialOutput(t *testing.T) {
	cfg, _ := stubCfg(t)
	b := ExecBatch("h", []any{"echo first", "sleep 5"}, cfg, "", false, 1)
	if b.ExitCode != 124 || !strings.Contains(b.Error, "Batch timed out after 1s.") {
		t.Fatalf("batch: %+v", b)
	}
	if len(b.Items) != 2 || b.Items[0].Output != "first" || b.Items[1].Exited {
		t.Errorf("items: %+v", b.Items)
	}
}

func TestNormalizeBatch(t *testing.T) {
	got := normalizeBatch([]any{
		" echo a ", "", map[string]any{"cmd": "echo b"}, map[string]any{"command": "echo c", "name": " named "},
		map[string]any{"name": "nocmd"}, 7.0,
	})
	want := [][2]string{{"cmd_1", "echo a"}, {"cmd_3", "echo b"}, {"named", "echo c"}}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: %v want %v", i, got[i], want[i])
		}
	}
}
