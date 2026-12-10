package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// cmdRegisterDesktop is a hidden helper used by install.sh to add or remove
// the ssh-turbo entry in a Claude Desktop config file without needing jq or
// python:  ssh-turbo register-desktop add|remove <config.json> [binary]
func cmdRegisterDesktop(args []string, s IO) int {
	if len(args) < 2 || (args[0] != "add" && args[0] != "remove") || (args[0] == "add" && len(args) < 3) {
		fmt.Fprintln(s.Err, "usage: ssh-turbo register-desktop add <config.json> <binary> | remove <config.json>")
		return 2
	}
	action, path := args[0], args[1]
	data := map[string]any{}
	if raw, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(raw, &data); err != nil || data == nil {
			if err != nil {
				fmt.Fprintf(s.Err, "No se pudo leer %s: %v\n", path, err)
				return 1
			}
			data = map[string]any{}
		}
	} else if !os.IsNotExist(err) {
		fmt.Fprintf(s.Err, "No se pudo leer %s: %v\n", path, err)
		return 1
	}

	servers, _ := data["mcpServers"].(map[string]any)
	switch action {
	case "add":
		if servers == nil {
			servers = map[string]any{}
			data["mcpServers"] = servers
		}
		servers["ssh-turbo"] = map[string]any{"command": args[2], "args": []any{}}
	case "remove":
		if servers != nil {
			delete(servers, "ssh-turbo")
		}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(data); err != nil {
		fmt.Fprintln(s.Err, err)
		return 1
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		fmt.Fprintln(s.Err, err)
		return 1
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		fmt.Fprintln(s.Err, err)
		return 1
	}
	if err := os.Rename(tmp, path); err != nil {
		fmt.Fprintln(s.Err, err)
		return 1
	}
	return 0
}
