// Package sshrunner drives the system OpenSSH client: ControlMaster
// multiplexing, single-command and batched execution, remote file reads and
// host fact probing, with a read-only guard.
package sshrunner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jfrmorales/ssh-turbo/internal/config"
	"github.com/jfrmorales/ssh-turbo/internal/jsonx"
	"github.com/jfrmorales/ssh-turbo/internal/pycompat"
)

// ExecResult is the outcome of a single remote command.
type ExecResult struct {
	Stdout      string
	Stderr      string
	ExitCode    int
	DurationMS  int
	Multiplexed bool
	Blocked     bool
}

// BatchItem is the result of one command of a batch.
type BatchItem struct {
	Index    int
	Name     string
	Command  string
	Output   string
	ExitCode int
	Exited   bool // false when the command never reported an exit code (skipped)
}

// BatchResult is the outcome of a batch run.
type BatchResult struct {
	Items       []BatchItem
	ExitCode    int
	DurationMS  int
	Multiplexed bool
	Blocked     bool
	Error       string
}

func baseArgs(cfg config.Turbo) []string {
	return []string{cfg.SSHBinary, "-o", "BatchMode=yes", "-o", fmt.Sprintf("ConnectTimeout=%d", cfg.ConnectTimeout)}
}

// runQuiet runs a command with all stdio detached; returns exit code or -1 on any failure.
func runQuiet(timeout time.Duration, args []string) int {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ctx.Err() == nil {
			return ee.ExitCode()
		}
		return -1
	}
	return 0
}

// CheckMasterAlive reports whether a ControlMaster is live for host.
// sockPath may be "" to use the default socket path.
func CheckMasterAlive(host string, cfg config.Turbo, sockPath string) bool {
	sock := sockPath
	if sock == "" {
		var ok bool
		if sock, ok = config.ControlSocketPath(host); !ok {
			return false
		}
	}
	if _, err := os.Stat(sock); err != nil {
		return false
	}
	return runQuiet(5*time.Second, []string{cfg.SSHBinary, "-O", "check", "-S", sock, host}) == 0
}

// ensureMaster makes sure a background ControlMaster exists.
func ensureMaster(host string, cfg config.Turbo) (sock string, multiplexed bool) {
	if cfg.ControlPersist <= 0 {
		return "", false
	}
	sock, ok := config.ControlSocketPath(host)
	if !ok {
		return "", false
	}
	if CheckMasterAlive(host, cfg, sock) {
		return sock, true
	}
	if _, err := os.Stat(sock); err == nil {
		_ = os.Remove(sock)
	}
	args := append(baseArgs(cfg), "-M", "-N", "-f", "-o", fmt.Sprintf("ControlPersist=%d", cfg.ControlPersist), "-S", sock, host)
	if runQuiet(time.Duration(max(5, cfg.ConnectTimeout+5))*time.Second, args) == 0 {
		return sock, true
	}
	return "", false
}

func buildExecArgs(host string, cfg config.Turbo, sock string) []string {
	args := baseArgs(cfg)
	if sock != "" {
		args = append(args, "-o", "ControlMaster=no", "-S", sock)
	} else {
		args = append(args, "-o", "ControlMaster=no")
	}
	return append(args, host)
}

type procResult struct {
	stdout, stderr []byte
	exitCode       int
	timedOut       bool
	startErr       error
}

// runProc runs args with the given stdin (nil means /dev/null) and timeout,
// capturing stdout and stderr concurrently.
func runProc(args []string, stdin []byte, timeout time.Duration) procResult {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	res := procResult{stdout: out.Bytes(), stderr: errb.Bytes()}
	if ctx.Err() == context.DeadlineExceeded {
		res.timedOut = true
		res.exitCode = 124
		return res
	}
	if err == nil {
		return res
	}
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee):
		res.exitCode = exitCodeOf(ee)
	case errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil:
		res.exitCode = cmd.ProcessState.ExitCode()
	default:
		res.startErr = err
	}
	return res
}

// exitCodeOf returns the exit status, or -signal when killed by a signal.
func exitCodeOf(ee *exec.ExitError) int {
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return -int(ws.Signal())
	}
	return ee.ExitCode()
}

func ms(t0 time.Time) int { return int(time.Since(t0).Milliseconds()) }

func failedToRun(cfg config.Turbo, err error) string {
	return fmt.Sprintf("Failed to run ssh binary '%s': %v", cfg.SSHBinary, err)
}

// ExecCommand runs a single remote command, reusing a ControlMaster when possible.
// A zero timeout means cfg.DefaultTimeout.
func ExecCommand(host, command string, cfg config.Turbo, cwd string, timeout int) ExecResult {
	if reason := CheckReadonlyCommand(host, command, cfg); reason != "" {
		return ExecResult{Stderr: reason, ExitCode: 126, Blocked: true}
	}
	effective := command
	if cwd != "" {
		effective = fmt.Sprintf("cd -- %s && %s", pycompat.ShellQuote(cwd), command)
	}
	effTimeout := timeout
	if effTimeout == 0 {
		effTimeout = cfg.DefaultTimeout
	}

	t0 := time.Now()
	sock, mux := ensureMaster(host, cfg)
	args := append(buildExecArgs(host, cfg, sock), "--", effective)
	p := runProc(args, nil, time.Duration(effTimeout)*time.Second)
	switch {
	case p.startErr != nil:
		return ExecResult{Stderr: failedToRun(cfg, p.startErr), ExitCode: 127, DurationMS: ms(t0)}
	case p.timedOut:
		msg := fmt.Sprintf("Command timed out after %ds.", effTimeout)
		return ExecResult{
			Stdout:      pycompat.DecodeUTF8(p.stdout),
			Stderr:      pycompat.Strip(pycompat.DecodeUTF8(p.stderr) + "\n" + msg),
			ExitCode:    124,
			DurationMS:  ms(t0),
			Multiplexed: mux,
		}
	}
	return ExecResult{
		Stdout:      pycompat.DecodeUTF8(p.stdout),
		Stderr:      pycompat.DecodeUTF8(p.stderr),
		ExitCode:    p.exitCode,
		DurationMS:  ms(t0),
		Multiplexed: mux,
	}
}

// BuildBatchScript builds a POSIX sh script that runs commands with framed output markers.
func BuildBatchScript(commands [][2]string, sentinel, cwd string, stopOnError bool) string {
	var lines []string
	if cwd != "" {
		lines = append(lines, fmt.Sprintf("cd -- %s || exit $?", pycompat.ShellQuote(cwd)))
	}
	for idx, c := range commands {
		lines = append(lines,
			fmt.Sprintf(`printf '%%s\n' %s`, pycompat.ShellQuote(fmt.Sprintf("%s:START:%d", sentinel, idx))),
			"{",
			c[1],
			"} 2>&1",
			"_ssht_rc=$?",
			fmt.Sprintf(`printf '\n%%s:%%d\n' %s "$_ssht_rc"`, pycompat.ShellQuote(fmt.Sprintf("%s:END:%d", sentinel, idx))),
		)
		if stopOnError {
			lines = append(lines, `if [ "$_ssht_rc" -ne 0 ]; then exit "$_ssht_rc"; fi`)
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

// ParseBatchOutput splits sentinel-framed stdout back into per-command results.
// commands holds (name, cmd) pairs.
func ParseBatchOutput(rawStdout string, commands [][2]string, sentinel string) []BatchItem {
	q := regexp.QuoteMeta(sentinel)
	startRe := regexp.MustCompile(`^` + q + `:START:(\d+)$`)
	endRe := regexp.MustCompile(`^` + q + `:END:(\d+):(-?\d+)$`)

	sections := make(map[int][]string, len(commands))
	codes := map[int]int{}
	cur := -1
	for _, line := range pycompat.SplitLines(rawStdout) {
		if m := startRe.FindStringSubmatch(line); m != nil {
			cur, _ = strconv.Atoi(m[1])
			continue
		}
		if m := endRe.FindStringSubmatch(line); m != nil {
			idx, _ := strconv.Atoi(m[1])
			code, _ := strconv.Atoi(m[2])
			codes[idx] = code
			if cur == idx {
				cur = -1
			}
			continue
		}
		if cur >= 0 && cur < len(commands) {
			sections[cur] = append(sections[cur], line)
		}
	}

	items := make([]BatchItem, 0, len(commands))
	for idx, c := range commands {
		code, exited := codes[idx]
		items = append(items, BatchItem{
			Index:    idx,
			Name:     c[0],
			Command:  c[1],
			Output:   strings.Trim(strings.Join(sections[idx], "\n"), "\n"),
			ExitCode: code,
			Exited:   exited,
		})
	}
	return items
}

func pyStr(v any) string {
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
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'g', -1, 64)
	default:
		return fmt.Sprint(t)
	}
}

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

func normalizeBatch(commands []any) [][2]string {
	var out [][2]string
	for i, item := range commands {
		idx := i + 1
		switch t := item.(type) {
		case string:
			if cmd := pycompat.Strip(t); cmd != "" {
				out = append(out, [2]string{fmt.Sprintf("cmd_%d", idx), cmd})
			}
		case map[string]any:
			raw := t["cmd"]
			if !truthy(raw) {
				raw = t["command"]
			}
			cmd := ""
			if truthy(raw) {
				cmd = pycompat.Strip(pyStr(raw))
			}
			name := fmt.Sprintf("cmd_%d", idx)
			if truthy(t["name"]) {
				name = pyStr(t["name"])
			}
			name = pycompat.Strip(name)
			if cmd != "" {
				out = append(out, [2]string{name, cmd})
			}
		}
	}
	return out
}

// ExecBatch runs multiple commands in a single SSH round-trip via `sh -s`.
// commands items are strings or map[string]any{"name","cmd"}.
func ExecBatch(host string, commands []any, cfg config.Turbo, cwd string, stopOnError bool, timeout int) BatchResult {
	norm := normalizeBatch(commands)
	if len(norm) == 0 {
		return BatchResult{ExitCode: 2, Error: "No valid commands provided."}
	}
	for _, c := range norm {
		if reason := CheckReadonlyCommand(host, c[1], cfg); reason != "" {
			return BatchResult{ExitCode: 126, Blocked: true, Error: reason}
		}
	}

	var tok [8]byte
	_, _ = rand.Read(tok[:])
	sentinel := "__SSHTURBO_" + hex.EncodeToString(tok[:]) + "__"
	script := BuildBatchScript(norm, sentinel, cwd, stopOnError)
	effTimeout := timeout
	if effTimeout == 0 {
		effTimeout = max(cfg.DefaultTimeout, 60)
	}

	t0 := time.Now()
	sock, mux := ensureMaster(host, cfg)
	args := append(buildExecArgs(host, cfg, sock), "--", "sh -s")
	p := runProc(args, []byte(script), time.Duration(effTimeout)*time.Second)
	switch {
	case p.startErr != nil:
		return BatchResult{ExitCode: 127, DurationMS: ms(t0), Error: failedToRun(cfg, p.startErr)}
	case p.timedOut:
		return BatchResult{
			Items:       ParseBatchOutput(pycompat.DecodeUTF8(p.stdout), norm, sentinel),
			ExitCode:    124,
			DurationMS:  ms(t0),
			Multiplexed: mux,
			Error:       fmt.Sprintf("Batch timed out after %ds.", effTimeout),
		}
	}
	return BatchResult{
		Items:       ParseBatchOutput(pycompat.DecodeUTF8(p.stdout), norm, sentinel),
		ExitCode:    p.exitCode,
		DurationMS:  ms(t0),
		Multiplexed: mux,
		Error:       pycompat.Strip(pycompat.DecodeUTF8(p.stderr)),
	}
}

// ReadRemoteFile filters or paginates a remote file server-side.
func ReadRemoteFile(host, path string, cfg config.Turbo, startLine, lines int, grep string, timeout int) ExecResult {
	qPath := pycompat.ShellQuote(path)
	start := max(1, startLine)
	count := max(1, min(400, lines))
	end := start + count - 1

	head := fmt.Sprintf("if [ ! -f %s ]; then echo 'File not found: '%s >&2; exit 2; fi; "+
		"total=$(wc -l < %s | tr -d ' '); "+
		`echo "__META__:total=$total"; `, qPath, qPath, qPath)
	var remote string
	if grep != "" {
		remote = head + fmt.Sprintf("grep -nE -i -- %s %s | sed -n '%d,%dp'", pycompat.ShellQuote(grep), qPath, start, end)
	} else {
		remote = head + fmt.Sprintf("nl -ba %s | sed -n '%d,%dp'", qPath, start, end)
	}
	return ExecCommand(host, remote, cfg, "", timeout)
}

const probeCmd = `printf "uname=%s\n" "$(uname -srm 2>/dev/null || echo unknown)"; ` +
	`if [ -r /etc/os-release ]; then ` +
	`. /etc/os-release 2>/dev/null; ` +
	`printf "os=%s\nid=%s\n" "${PRETTY_NAME:-unknown}" "${ID:-unknown}"; ` +
	`fi; ` +
	`printf "cpus=%s\n" "$(nproc 2>/dev/null || getconf _NPROCESSORS_ONLN 2>/dev/null || echo unknown)"; ` +
	`printf "mem=%s\n" "$(free -h 2>/dev/null | awk 'NR==2{print $2" total, "$7" avail"}' || echo unknown)"; ` +
	`printf "disk_root=%s\n" "$(df -h / 2>/dev/null | awk 'NR==2{print $2" total, "$4" free ("$5" used)"}' || echo unknown)"; ` +
	`tools=""; ` +
	`for t in docker podman systemctl git python3 apt dnf pacman nginx caddy; do ` +
	`command -v "$t" >/dev/null 2>&1 && tools="$tools $t"; ` +
	`done; ` +
	`printf "tools=%s\n" "${tools# }"`

// ProbeHostFacts gathers OS, CPU, RAM, disk and tool availability in one SSH call.
// On failure it returns a nil map and the error text.
func ProbeHostFacts(host string, cfg config.Turbo, timeout int) (*jsonx.OrderedMap, string) {
	if timeout == 0 {
		timeout = 20
	}
	res := ExecCommand(host, probeCmd, cfg, "", timeout)
	if res.ExitCode != 0 {
		errText := pycompat.Strip(res.Stderr)
		if errText == "" {
			errText = pycompat.Strip(res.Stdout)
		}
		if errText == "" {
			errText = fmt.Sprintf("ssh exited %d", res.ExitCode)
		}
		return nil, errText
	}
	facts := jsonx.NewOrderedMap()
	facts.Set("host", host)
	for _, line := range pycompat.SplitLines(res.Stdout) {
		if k, v, ok := strings.Cut(line, "="); ok {
			facts.Set(pycompat.Strip(k), pycompat.Strip(v))
		}
	}
	if v, ok := facts.Get("tools"); ok {
		tools := []string{}
		if s, isStr := v.(string); isStr {
			tools = append(tools, strings.FieldsFunc(s, pycompat.IsSpace)...)
		}
		facts.Set("tools", tools)
	}
	facts.Set("multiplexed", res.Multiplexed)
	return facts, ""
}
