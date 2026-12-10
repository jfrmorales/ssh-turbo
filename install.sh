#!/usr/bin/env bash
# Portable, idempotent installer & auto-updater setup for ssh-turbo.
set -euo pipefail

DEFAULT_REPO_URL="https://github.com/jfrmorales/ssh-turbo.git"
REPO_URL="${SSH_TURBO_REPO_URL:-$DEFAULT_REPO_URL}"
INSTALL_DIR="${SSH_TURBO_DIR:-$HOME/.local/share/ssh-turbo}"
BIN_DIR="$HOME/.local/bin"
BIN_LINK="$BIN_DIR/ssh-turbo"
SYSTEMD_USER_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"

DO_UNINSTALL=0
DO_TIMER=1
DO_MCP=1
CUSTOM_DIR=""

while [ "$#" -gt 0 ]; do
  case "$1" in
    --uninstall)
      DO_UNINSTALL=1
      shift
      ;;
    --no-timer)
      DO_TIMER=0
      shift
      ;;
    --no-mcp)
      DO_MCP=0
      shift
      ;;
    --dir)
      [ "$#" -ge 2 ] || { echo "Error: --dir requiere una ruta" >&2; exit 2; }
      CUSTOM_DIR="$2"
      shift 2
      ;;
    -h|--help)
      cat <<'EOF'
Uso: install.sh [opciones]
  --dir <ruta>    Directorio de instalación (si se ejecuta fuera del repo)
  --no-mcp        No registra ssh-turbo en Claude Code / Antigravity / Claude Desktop
  --no-timer      No configura actualización automática en segundo plano
  --uninstall     Elimina enlace, timer y registro MCP en clientes de IA
EOF
      exit 0
      ;;
    *)
      echo "Opción desconocida: $1" >&2
      exit 2
      ;;
  esac
done

if [ -n "$CUSTOM_DIR" ]; then
  INSTALL_DIR="$CUSTOM_DIR"
fi

log() { printf '  %s\n' "$*"; }
ok()  { printf '  \033[32m✓\033[0m %s\n' "$*"; }
warn(){ printf '  \033[33m!\033[0m %s\n' "$*"; }

claude_desktop_config_path() {
  case "$(uname -s)" in
    Darwin)
      printf '%s\n' "$HOME/Library/Application Support/Claude/claude_desktop_config.json"
      ;;
    *)
      printf '%s\n' "${XDG_CONFIG_HOME:-$HOME/.config}/Claude/claude_desktop_config.json"
      ;;
  esac
}

update_claude_desktop_json() {
  local action="$1"
  local cfg_path
  cfg_path="$(claude_desktop_config_path)"
  local cfg_dir
  cfg_dir="$(dirname "$cfg_path")"

  if [ "$action" = "remove" ] && [ ! -f "$cfg_path" ]; then
    return 0
  fi
  if [ "$action" = "add" ] && [ ! -d "$cfg_dir" ]; then
    return 0
  fi

  python3 - "$cfg_path" "$BIN_LINK" "$action" <<'PY'
import json
import os
from pathlib import Path
import sys

cfg_path = Path(sys.argv[1])
bin_link = sys.argv[2]
action = sys.argv[3]

if cfg_path.is_file():
    try:
        data = json.loads(cfg_path.read_text(encoding="utf-8"))
        if not isinstance(data, dict):
            data = {}
    except Exception as exc:
        print(f"No se pudo leer {cfg_path}: {exc}", file=sys.stderr)
        sys.exit(1)
else:
    data = {}

if action == "add":
    servers = data.setdefault("mcpServers", {})
    if not isinstance(servers, dict):
        servers = {}
        data["mcpServers"] = servers
    servers["ssh-turbo"] = {
        "command": "python3",
        "args": [bin_link],
    }
elif action == "remove":
    servers = data.get("mcpServers")
    if isinstance(servers, dict):
        servers.pop("ssh-turbo", None)

cfg_path.parent.mkdir(parents=True, exist_ok=True)
tmp = cfg_path.with_suffix(".json.tmp")
tmp.write_text(json.dumps(data, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
os.replace(tmp, cfg_path)
PY
}

uninstall_all() {
  echo "Desinstalando ssh-turbo..."
  if command -v systemctl >/dev/null 2>&1; then
    systemctl --user disable --now ssh-turbo-update.timer >/dev/null 2>&1 || true
    rm -f "$SYSTEMD_USER_DIR/ssh-turbo-update.timer" "$SYSTEMD_USER_DIR/ssh-turbo-update.service"
    systemctl --user daemon-reload >/dev/null 2>&1 || true
    ok "Timer systemd de usuario eliminado"
  fi

  if [ -L "$BIN_LINK" ] || [ -f "$BIN_LINK" ]; then
    rm -f "$BIN_LINK"
    ok "Enlace eliminado: $BIN_LINK"
  fi

  if command -v claude >/dev/null 2>&1; then
    claude mcp remove -s user ssh-turbo >/dev/null 2>&1 || true
    ok "Eliminado de Claude Code"
  fi
  if command -v agy >/dev/null 2>&1; then
    agy mcp remove ssh-turbo >/dev/null 2>&1 || true
    ok "Eliminado de Antigravity CLI"
  fi
  update_claude_desktop_json "remove"
  ok "Desinstalación completada (el repositorio local no se ha borrado)"
}

if [ "$DO_UNINSTALL" -eq 1 ]; then
  uninstall_all
  exit 0
fi

command -v python3 >/dev/null 2>&1 || { echo "Error: se requiere python3" >&2; exit 1; }
command -v ssh >/dev/null 2>&1 || { echo "Error: se requiere ssh (OpenSSH)" >&2; exit 1; }
command -v git >/dev/null 2>&1 || { echo "Error: se requiere git" >&2; exit 1; }

# Detectar si install.sh se ejecuta desde dentro de un clon local.
SCRIPT_DIR=""
if [ -n "${BASH_SOURCE[0]:-}" ] && [ -f "${BASH_SOURCE[0]}" ]; then
  SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
fi

if [ -n "$SCRIPT_DIR" ] && [ -f "$SCRIPT_DIR/ssh_turbo/mcp_server.py" ] && [ -z "$CUSTOM_DIR" ]; then
  REPO_DIR="$SCRIPT_DIR"
  ok "Usando repositorio local: $REPO_DIR"
else
  REPO_DIR="$INSTALL_DIR"
  if [ -d "$REPO_DIR/.git" ]; then
    ok "Actualizando clon existente en $REPO_DIR"
    GIT_TERMINAL_PROMPT=0 git -C "$REPO_DIR" pull --ff-only -q || warn "No se pudo actualizar con git pull --ff-only; se conserva la versión actual"
  else
    mkdir -p "$(dirname "$REPO_DIR")"
    ok "Clonando $REPO_URL en $REPO_DIR"
    GIT_TERMINAL_PROMPT=0 git clone -q "$REPO_URL" "$REPO_DIR"
  fi
fi

chmod +x "$REPO_DIR/ssh-turbo"
mkdir -p "$BIN_DIR"
ln -sfn "$REPO_DIR/ssh-turbo" "$BIN_LINK"
ok "Binario enlazado: $BIN_LINK -> $REPO_DIR/ssh-turbo"

if [ "$DO_MCP" -eq 1 ]; then
  if command -v claude >/dev/null 2>&1; then
    claude mcp remove -s user ssh-turbo >/dev/null 2>&1 || true
    claude mcp add -s user ssh-turbo -- python3 "$BIN_LINK" >/dev/null
    ok "Registrado en Claude Code (scope user)"
  fi

  if command -v agy >/dev/null 2>&1; then
    agy mcp add ssh-turbo python3 "$BIN_LINK" >/dev/null
    ok "Registrado en Antigravity CLI"
  fi

  cfg_dir="$(dirname "$(claude_desktop_config_path)")"
  if [ -d "$cfg_dir" ]; then
    update_claude_desktop_json "add"
    ok "Registrado en Claude Desktop ($(claude_desktop_config_path))"
  fi
fi

if [ "$DO_TIMER" -eq 1 ]; then
  if command -v systemctl >/dev/null 2>&1 && systemctl --user status >/dev/null 2>&1; then
    mkdir -p "$SYSTEMD_USER_DIR"
    cat >"$SYSTEMD_USER_DIR/ssh-turbo-update.service" <<EOF
[Unit]
Description=Actualiza ssh-turbo desde Git (fast-forward)
After=network-online.target

[Service]
Type=oneshot
ExecStart=/usr/bin/env python3 $BIN_LINK update --quiet
EOF
    cat >"$SYSTEMD_USER_DIR/ssh-turbo-update.timer" <<'EOF'
[Unit]
Description=Actualización periódica de ssh-turbo

[Timer]
OnBootSec=5min
OnUnitActiveSec=6h
Persistent=true

[Install]
WantedBy=timers.target
EOF
    systemctl --user daemon-reload
    systemctl --user enable --now ssh-turbo-update.timer >/dev/null
    ok "Timer automático activo (systemd --user: ssh-turbo-update.timer cada 6h)"
  else
    warn "systemd --user no disponible; añade esto a tu crontab si quieres auto-actualización:"
    log "0 */6 * * * python3 $BIN_LINK update --quiet"
  fi
fi

echo
ok "Listo. Prueba: $BIN_LINK demo"
