package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	buildOnce sync.Once
	binPath   string
	buildErr  error
)

// buildBinary compiles the CLI once per test run, stamping a known version.
func buildBinary(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "ssh-turbo-e2e-")
		if err != nil {
			buildErr = err
			return
		}
		binPath = filepath.Join(dir, "ssh-turbo")
		if runtime.GOOS == "windows" {
			binPath += ".exe"
		}
		cmd := exec.Command("go", "build", "-ldflags", "-X github.com/jfrmorales/ssh-turbo/internal/version.Version=v1.2.3-test", "-o", binPath, ".")
		if out, err := cmd.CombinedOutput(); err != nil {
			buildErr = &buildError{err, string(out)}
		}
	})
	if buildErr != nil {
		t.Fatalf("build failed: %v", buildErr)
	}
	return binPath
}

type buildError struct {
	err error
	out string
}

func (e *buildError) Error() string { return e.err.Error() + ": " + e.out }

func TestMain(m *testing.M) {
	code := m.Run()
	if binPath != "" {
		_ = os.RemoveAll(filepath.Dir(binPath))
	}
	os.Exit(code)
}

func TestMCPStdioEndToEnd(t *testing.T) {
	bin := buildBinary(t)
	requests := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ssh_hosts","arguments":{}}}`,
	}
	cmd := exec.Command(bin)
	cmd.Stdin = strings.NewReader(strings.Join(requests, "\n") + "\n")
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir(), "XDG_CACHE_HOME="+t.TempDir(), "XDG_CONFIG_HOME="+t.TempDir())
	done := make(chan struct{})
	var out []byte
	var err error
	go func() { out, err = cmd.Output(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("server did not exit on stdin EOF")
	}
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	var resp []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("bad line %q: %v", l, err)
		}
		resp = append(resp, m)
	}
	// 4 responses: the notification has no id and gets no reply.
	if len(resp) != 4 {
		t.Fatalf("got %d responses: %s", len(resp), out)
	}
	for i, want := range []float64{1, 2, 3, 4} {
		if resp[i]["id"] != want {
			t.Errorf("response %d id=%v", i, resp[i]["id"])
		}
	}
	info := resp[0]["result"].(map[string]any)["serverInfo"].(map[string]any)
	if info["name"] != "ssh-turbo" || info["version"] != "v1.2.3-test" {
		t.Errorf("serverInfo %v", info)
	}
	var names []string
	for _, tl := range resp[2]["result"].(map[string]any)["tools"].([]any) {
		names = append(names, tl.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "ssh_hosts,ssh_host_info,ssh_exec,ssh_batch,ssh_read,ssh_output" {
		t.Errorf("tools %v", names)
	}
	if _, ok := resp[3]["result"].(map[string]any)["content"]; !ok {
		t.Errorf("tools/call result: %v", resp[3])
	}
}

func TestSymlinkInvocationAndInstallSyntax(t *testing.T) {
	bin := buildBinary(t)
	if runtime.GOOS != "windows" {
		link := filepath.Join(t.TempDir(), "ssh-turbo")
		if err := os.Symlink(bin, link); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(link, "--version")
		cmd.Dir = t.TempDir()
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "ssh-turbo v1.2.3-test") {
			t.Fatalf("symlink --version: %v %q", err, out)
		}
	}

	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	script, _ := filepath.Abs("../../install.sh")
	if out, err := exec.Command("bash", "-n", script).CombinedOutput(); err != nil {
		t.Fatalf("bash -n install.sh: %v %s", err, out)
	}
}

func TestDemoAndHelpExitCodes(t *testing.T) {
	bin := buildBinary(t)
	if out, err := exec.Command(bin, "demo").Output(); err != nil || !strings.Contains(string(out), "Ahorro:     ~1838 tokens (86.9%)") {
		t.Errorf("demo: %v", err)
	}
	err := exec.Command(bin, "bogus").Run()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 2 {
		t.Errorf("bogus subcommand exit: %v", err)
	}
}
