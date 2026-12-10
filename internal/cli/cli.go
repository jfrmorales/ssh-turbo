// Package cli implements the ssh-turbo command line: the stdio MCP server
// (default) and the local subcommands.
package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jfrmorales/ssh-turbo/internal/compressor"
	"github.com/jfrmorales/ssh-turbo/internal/config"
	"github.com/jfrmorales/ssh-turbo/internal/jsonx"
	"github.com/jfrmorales/ssh-turbo/internal/mcp"
	"github.com/jfrmorales/ssh-turbo/internal/pycompat"
	"github.com/jfrmorales/ssh-turbo/internal/sshrunner"
	"github.com/jfrmorales/ssh-turbo/internal/store"
	"github.com/jfrmorales/ssh-turbo/internal/update"
	"github.com/jfrmorales/ssh-turbo/internal/version"
)

const mainUsage = "usage: ssh-turbo [-h] [--version] {mcp,hosts,exec,batch,info,demo,update} ..."

const mainHelp = mainUsage + `

Optimizador SSH y servidor MCP sin dependencias externas.

positional arguments:
  {mcp,hosts,exec,batch,info,demo,update}
    mcp                 Inicia el servidor MCP por stdio (modo por defecto).
    hosts               Lista hosts de ~/.ssh/config y sockets ControlMaster.
    exec                Ejecuta un comando SSH con compresión.
    batch               Ejecuta varios comandos en 1 round-trip SSH.
    info                Muestra o sondea la ficha cacheada del host.
    demo                Benchmark offline de compresión y consulta spillover.
    update              Descarga la última release y reemplaza el binario.

options:
  -h, --help            show this help message and exit
  --version             show program's version number and exit
`

var subUsage = map[string]string{
	"exec":   "usage: ssh-turbo exec [-h] [--cwd CWD] [--max-lines MAX_LINES] [--max-chars MAX_CHARS] [--timeout TIMEOUT] [--raw] host command ...",
	"batch":  "usage: ssh-turbo batch [-h] [--cwd CWD] host commands [commands ...]",
	"info":   "usage: ssh-turbo info [-h] [--refresh] host",
	"update": "usage: ssh-turbo update [-h] [--quiet] [--check]",
	"hosts":  "usage: ssh-turbo hosts [-h]",
	"demo":   "usage: ssh-turbo demo [-h]",
	"mcp":    "usage: ssh-turbo mcp [-h]",
}

var subFlags = map[string][]flag{
	"exec":   {{"--cwd", true}, {"--max-lines", true}, {"--max-chars", true}, {"--timeout", true}, {"--raw", false}},
	"batch":  {{"--cwd", true}},
	"info":   {{"--refresh", false}},
	"update": {{"--quiet", false}, {"--check", false}},
}

// IO bundles the standard streams so the CLI can be driven from tests.
type IO struct {
	In  io.Reader
	Out io.Writer
	Err io.Writer
}

// Main runs the CLI and returns the process exit code.
func Main(args []string, s IO) int {
	if len(args) == 0 {
		return runMCP(s)
	}
	first := args[0]
	switch first {
	case "-h", "--help":
		fmt.Fprint(s.Out, mainHelp)
		return 0
	case "--version":
		fmt.Fprintf(s.Out, "ssh-turbo %s\n", version.Version)
		return 0
	}
	if strings.HasPrefix(first, "-") {
		return usageFail(s, mainUsage, "ssh-turbo", "unrecognized arguments: "+first)
	}
	sub, rest := first, args[1:]
	if _, ok := subUsage[sub]; !ok && sub != "register-desktop" {
		return usageFail(s, mainUsage, "ssh-turbo",
			fmt.Sprintf("argument subcommand: invalid choice: '%s' (choose from 'mcp', 'hosts', 'exec', 'batch', 'info', 'demo', 'update')", sub))
	}
	if sub == "register-desktop" {
		return cmdRegisterDesktop(rest, s)
	}
	for _, a := range rest {
		if a == "-h" || a == "--help" {
			fmt.Fprintln(s.Out, subUsage[sub])
			return 0
		}
		if sub == "exec" && !strings.HasPrefix(a, "-") {
			break
		}
	}

	var p parsed
	var err error
	switch sub {
	case "exec":
		p, err = parse(rest, subFlags[sub], 1, true)
	case "batch":
		p, err = parse(rest, subFlags[sub], 0, false)
	default:
		p, err = parse(rest, subFlags[sub], 0, false)
	}
	if err != nil {
		return usageFail(s, subUsage[sub], "ssh-turbo "+sub, err.Error())
	}

	switch sub {
	case "mcp":
		if len(p.positionals) > 0 {
			return usageFail(s, subUsage[sub], "ssh-turbo", "unrecognized arguments: "+strings.Join(p.positionals, " "))
		}
		return runMCP(s)
	case "hosts":
		return cmdHosts(s)
	case "exec":
		if len(p.positionals) == 0 {
			return usageFail(s, subUsage[sub], "ssh-turbo exec", "the following arguments are required: host, command")
		}
		if len(p.positionals) < 2 {
			return usageFail(s, mainUsage, "ssh-turbo", "exec requiere al menos un comando")
		}
		return cmdExec(p, s)
	case "batch":
		if len(p.positionals) < 2 {
			return usageFail(s, subUsage[sub], "ssh-turbo batch", "the following arguments are required: host, commands")
		}
		return cmdBatch(p, s)
	case "info":
		if len(p.positionals) != 1 {
			return usageFail(s, subUsage[sub], "ssh-turbo info", "the following arguments are required: host")
		}
		return cmdInfo(p, s)
	case "demo", "update":
		if len(p.positionals) > 0 {
			return usageFail(s, subUsage[sub], "ssh-turbo", "unrecognized arguments: "+strings.Join(p.positionals, " "))
		}
		if sub == "demo" {
			return cmdDemo(s)
		}
		return cmdUpdate(p, s)
	}
	return 1
}

func usageFail(s IO, usage, prog, msg string) int {
	fmt.Fprintln(s.Err, usage)
	fmt.Fprintf(s.Err, "%s: error: %s\n", prog, msg)
	return 2
}

func runMCP(s IO) int {
	h := mcp.NewHandler(config.Load(""), nil, nil, version.Version)
	in := s.In
	if in == nil {
		in = os.Stdin
	}
	if err := h.Serve(in, s.Out); err != nil {
		fmt.Fprintln(s.Err, err)
		return 1
	}
	return 0
}

func padRight(s string, width int) string {
	if n := utf8.RuneCountInString(s); n < width {
		return s + strings.Repeat(" ", width-n)
	}
	return s
}

func muxLabel(m bool) string {
	if m {
		return "mux"
	}
	return "direct"
}

func cmdHosts(s IO) int {
	cfg := config.Load("")
	hosts := config.ParseSSHConfig("")
	if len(hosts) == 0 {
		fmt.Fprintln(s.Out, "No se encontraron hosts concretos en ~/.ssh/config.")
		return 0
	}
	fmt.Fprintf(s.Out, "Hosts detectados en ~/.ssh/config (%d):\n", len(hosts))
	for _, h := range hosts {
		target := h.Alias
		if h.Hostname != nil && *h.Hostname != "" {
			target = *h.Hostname
		}
		user, port, mux := "", "", ""
		if h.User != nil && *h.User != "" {
			user = *h.User + "@"
		}
		if h.Port != nil && *h.Port != 0 {
			port = fmt.Sprintf(":%d", *h.Port)
		}
		if sshrunner.CheckMasterAlive(h.Alias, cfg, "") {
			mux = " [ControlMaster ACTIVO]"
		}
		fmt.Fprintf(s.Out, "  - %s -> %s%s%s%s\n", padRight(h.Alias, 22), user, target, port, mux)
	}
	return 0
}

func cmdExec(p parsed, s IO) int {
	maxLines, err := p.integer("--max-lines", 60)
	if err == nil {
		var maxChars, timeout int
		if maxChars, err = p.integer("--max-chars", 4000); err == nil {
			if timeout, err = p.integer("--timeout", 30); err == nil {
				return execWith(p, s, maxLines, maxChars, timeout)
			}
		}
	}
	return usageFail(s, subUsage["exec"], "ssh-turbo exec", err.Error())
}

func execWith(p parsed, s IO, maxLines, maxChars, timeout int) int {
	cfg := config.Load("")
	st := store.NewOutputStore(50)
	host := p.positionals[0]
	command := strings.Join(p.positionals[1:], " ")
	raw := p.bools["--raw"]
	res := sshrunner.ExecCommand(host, command, cfg, p.str("--cwd", ""), timeout)
	if res.Blocked {
		fmt.Fprintln(s.Err, res.Stderr)
		return 126
	}
	combined := res.Stdout
	if pycompat.Strip(res.Stderr) != "" {
		combined = pycompat.Strip(combined + "\n[stderr]\n" + res.Stderr)
	}
	oid := st.Save(host, command, compressor.StripANSI(combined))
	ml, mc, id := maxLines, maxChars, oid
	if raw {
		ml, mc, id = 0, 0, ""
	}
	comp := compressor.Compress(combined, ml, mc, id)
	fmt.Fprintf(s.Out, "[host=%s exit=%d %dms %s | %d -> %d tok (%s%% ahorro)]\n",
		host, res.ExitCode, res.DurationMS, muxLabel(res.Multiplexed), comp.RawTokens, comp.OutTokens, pycompat.FormatFloat1(comp.SavedPct()))
	if raw {
		fmt.Fprintln(s.Out, comp.CleanedText)
	} else {
		fmt.Fprintln(s.Out, comp.Text)
	}
	return res.ExitCode
}

func cmdBatch(p parsed, s IO) int {
	cfg := config.Load("")
	st := store.NewOutputStore(50)
	host := p.positionals[0]
	cmds := make([]any, 0, len(p.positionals)-1)
	for _, c := range p.positionals[1:] {
		cmds = append(cmds, c)
	}
	res := sshrunner.ExecBatch(host, cmds, cfg, p.str("--cwd", ""), false, 0)
	if res.Blocked || (res.Error != "" && len(res.Items) == 0) {
		msg := res.Error
		if msg == "" {
			msg = "Error en batch"
		}
		fmt.Fprintln(s.Err, msg)
		if res.ExitCode != 0 {
			return res.ExitCode
		}
		return 1
	}
	rawTok, outTok := 0, 0
	var blocks []string
	for _, item := range res.Items {
		oid := st.Save(host, item.Command, compressor.StripANSI(item.Output))
		comp := compressor.Compress(item.Output, 40, 2400, oid)
		rawTok += comp.RawTokens
		outTok += comp.OutTokens
		exit := "None"
		if item.Exited {
			exit = fmt.Sprint(item.ExitCode)
		}
		body := comp.Text
		if body == "" {
			body = "(sin salida)"
		}
		blocks = append(blocks, fmt.Sprintf("=== %s (exit=%s) ===\n%s", item.Name, exit, body))
	}
	savedPct := 0.0
	if rawTok != 0 {
		savedPct = pycompat.Round1(float64(rawTok-outTok) / float64(rawTok) * 100.0)
	}
	fmt.Fprintf(s.Out, "[batch host=%s cmds=%d %dms %s | %d -> %d tok (%s%% ahorro)]\n",
		host, len(res.Items), res.DurationMS, muxLabel(res.Multiplexed), rawTok, outTok, pycompat.FormatFloat1(savedPct))
	fmt.Fprintln(s.Out, strings.Join(blocks, "\n\n"))
	return res.ExitCode
}

func cmdInfo(p parsed, s IO) int {
	cfg := config.Load("")
	cache := store.NewFactsCache("", cfg.FactsTTLSeconds)
	host := p.positionals[0]
	emit := func(source string, facts *jsonx.OrderedMap) {
		out := jsonx.NewOrderedMap()
		out.Set("source", source)
		for _, k := range facts.Keys() {
			v, _ := facts.Get(k)
			out.Set(k, v)
		}
		fmt.Fprintln(s.Out, jsonx.Dumps(out, 2, false))
	}
	if !p.bools["--refresh"] {
		if cached := cache.Get(host); cached != nil {
			emit("cache", cached)
			return 0
		}
	}
	facts, errText := sshrunner.ProbeHostFacts(host, cfg, 0)
	if facts == nil {
		fmt.Fprintf(s.Err, "Error sondeando '%s': %s\n", host, errText)
		return 1
	}
	emit("probed", cache.Set(host, facts))
	return 0
}

func cmdDemo(s IO) int {
	st := store.NewOutputStore(50)

	var progress []string
	for i := 10; i <= 100; i += 10 {
		progress = append(progress, fmt.Sprintf("\x1b[36mDownloading layer %d%%\x1b[0m", i))
	}
	repeatedWarn := strings.Repeat("\x1b[33mWARN[0042] upstream healthcheck retry timeout=2s\x1b[0m\n", 48)
	var mid []string
	for i := 1; i < 95; i++ {
		mid = append(mid, fmt.Sprintf("2026-12-10T18:00:%02dZ INFO worker-%d processed job #%d", i, i%4, 1000+i))
	}
	errorLine := "2026-12-10T18:01:12Z \x1b[31mERROR\x1b[0m db_pool: connection refused on 127.0.0.1:5432\n"
	rawLog := strings.Join(progress, "\r") + "\n" +
		"\x1b[32mStarting service api-gateway...\x1b[0m\n" +
		repeatedWarn +
		strings.Join(mid, "\n") + "\n" +
		errorLine +
		"2026-12-10T18:01:13Z INFO fallback cache enabled\n" +
		"Service status: degraded\n"

	oid := st.Save("prod-vps", "journalctl -u api-gateway -n 200", compressor.StripANSI(rawLog))
	comp := compressor.Compress(rawLog, 20, 1200, oid)
	st.RecordUsage(comp.RawTokens, comp.OutTokens, 0)

	fmt.Fprintln(s.Out, "=== DEMO OFFLINE: ssh-turbo ===")
	fmt.Fprintf(s.Out, "1) Compresión de log ruidoso (ANSI + \\r + 48 líneas repetidas + 94 líneas INFO):\n"+
		"   Bruto:      %4d líneas | ~%5d tokens (%d chars)\n"+
		"   Comprimido: %4d líneas | ~%5d tokens (%d chars)\n"+
		"   Ahorro:     ~%d tokens (%s%%)\n\n",
		comp.RawLines, comp.RawTokens, comp.RawChars,
		comp.OutLines, comp.OutTokens, comp.OutChars,
		comp.SavedTokens(), pycompat.FormatFloat1(comp.SavedPct()))
	fmt.Fprintln(s.Out, "--- Salida enviada al agente ---")
	fmt.Fprintln(s.Out, comp.Text)
	fmt.Fprintln(s.Out, "\n--- Consulta spillover sin re-ejecutar SSH: ssh_output(output_id='o1', grep='ERROR') ---")
	grepText, _ := st.Query(oid, "ERROR", 1, 80, true)
	fmt.Fprintln(s.Out, grepText)
	fmt.Fprint(s.Out, "\n2) Batching (ssh_batch): 5 comandos de diagnóstico en 1 único round-trip SSH\n"+
		"   y 1 único turno de agente (en lugar de 5 handshakes + 5 turnos de contexto).\n")
	return 0
}

func cmdUpdate(p parsed, s IO) int {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	return update.Run(ctx, update.Options{
		CurrentVersion: version.Version,
		Quiet:          p.bools["--quiet"],
		CheckOnly:      p.bools["--check"],
		Out:            s.Out,
		Err:            s.Err,
	})
}
