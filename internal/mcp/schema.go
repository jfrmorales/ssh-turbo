package mcp

import (
	"bytes"
	"encoding/json"
)

var supportedProtocols = []string{"2025-03-26", "2024-11-05"}

const serverInstructions = "Use ssh_hosts to discover SSH aliases, ssh_host_info to get cached OS/tools facts without " +
	"probing commands, ssh_batch to run multiple diagnostic commands in a single round-trip, " +
	"ssh_read to filter/paginate remote files server-side, and ssh_output to grep or paginate " +
	"truncated command outputs by output_id without re-executing SSH."

// toolsSchemaJSON is the tools/list payload; key order is part of the contract.
const toolsSchemaJSON = `[
  {
    "name": "ssh_hosts",
    "description": "List SSH host aliases configured in ~/.ssh/config and active ControlMaster sockets.",
    "inputSchema": {
      "type": "object",
      "properties": {
        "refresh": {"type": "boolean", "description": "Re-read ~/.ssh/config from disk (default true)."}
      }
    }
  },
  {
    "name": "ssh_host_info",
    "description": "Return cached compact host facts (OS, kernel, CPUs, RAM, disk, installed tools). Probes once via SSH and caches locally.",
    "inputSchema": {
      "type": "object",
      "properties": {
        "host": {"type": "string", "description": "SSH host alias or user@host."},
        "refresh": {"type": "boolean", "description": "Bypass cache and probe host again."}
      },
      "required": ["host"]
    }
  },
  {
    "name": "ssh_exec",
    "description": "Run a single remote command over multiplexed SSH with automatic ANSI stripping, deduplication, and token-saving truncation.",
    "inputSchema": {
      "type": "object",
      "properties": {
        "host": {"type": "string", "description": "SSH host alias or user@host."},
        "command": {"type": "string", "description": "Shell command to run remotely."},
        "cwd": {"type": "string", "description": "Optional remote working directory."},
        "max_lines": {"type": "integer", "description": "Max output lines before head+tail truncation (default 60)."},
        "max_chars": {"type": "integer", "description": "Max output chars before truncation (default 4000)."},
        "timeout": {"type": "integer", "description": "Timeout in seconds (default 30)."},
        "raw": {"type": "boolean", "description": "Return full cleaned output without truncation."}
      },
      "required": ["host", "command"]
    }
  },
  {
    "name": "ssh_batch",
    "description": "Run multiple commands on a host in a SINGLE SSH round-trip, returning compact per-command sections.",
    "inputSchema": {
      "type": "object",
      "properties": {
        "host": {"type": "string", "description": "SSH host alias or user@host."},
        "commands": {
          "type": "array",
          "description": "List of commands (strings or {name, cmd} objects).",
          "items": {
            "oneOf": [
              {"type": "string"},
              {
                "type": "object",
                "properties": {"name": {"type": "string"}, "cmd": {"type": "string"}},
                "required": ["cmd"]
              }
            ]
          }
        },
        "cwd": {"type": "string", "description": "Optional remote working directory."},
        "stop_on_error": {"type": "boolean", "description": "Stop executing remaining commands on first non-zero exit."},
        "max_lines_per_cmd": {"type": "integer", "description": "Max lines per command section (default 40)."},
        "max_chars_per_cmd": {"type": "integer", "description": "Max chars per command section (default 2400)."},
        "timeout": {"type": "integer", "description": "Timeout in seconds (default 60)."}
      },
      "required": ["host", "commands"]
    }
  },
  {
    "name": "ssh_read",
    "description": "Read a line range or regex grep match from a remote file, filtering server-side before transferring.",
    "inputSchema": {
      "type": "object",
      "properties": {
        "host": {"type": "string", "description": "SSH host alias or user@host."},
        "path": {"type": "string", "description": "Remote file path."},
        "start_line": {"type": "integer", "description": "1-based start line or match offset (default 1)."},
        "lines": {"type": "integer", "description": "Number of lines to return (default 120, max 400)."},
        "grep": {"type": "string", "description": "Optional extended regex to filter lines remotely."},
        "timeout": {"type": "integer", "description": "Timeout in seconds (default 30)."}
      },
      "required": ["host", "path"]
    }
  },
  {
    "name": "ssh_output",
    "description": "Inspect a previously truncated ssh_exec/ssh_batch output by output_id (grep or paginate) without re-running SSH.",
    "inputSchema": {
      "type": "object",
      "properties": {
        "output_id": {"type": "string", "description": "Output ID from truncation hint (e.g. 'o1')."},
        "grep": {"type": "string", "description": "Optional regex/substring filter."},
        "start_line": {"type": "integer", "description": "1-based line or match offset (default 1)."},
        "lines": {"type": "integer", "description": "Number of lines to return (default 80, max 400)."},
        "ignore_case": {"type": "boolean", "description": "Case-insensitive grep (default true)."}
      },
      "required": ["output_id"]
    }
  }
]`

// ToolsSchema returns the tools/list payload as compact raw JSON.
func ToolsSchema() json.RawMessage {
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(toolsSchemaJSON)); err != nil {
		panic("invalid embedded tools schema: " + err.Error())
	}
	return json.RawMessage(buf.Bytes())
}
