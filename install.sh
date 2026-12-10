#!/usr/bin/env bash
# Instalador portable e idempotente de ssh-turbo (binario único, sin dependencias).
#
# Por defecto descarga el binario de la última release de GitHub para tu
# sistema (Linux/macOS, amd64/arm64) y verifica su sha256. Si se ejecuta desde
# un clon local con `go` disponible (o con --from-source), compila desde el código.
set -euo pipefail

REPO="jfrmorales/ssh-turbo"
RELEASES_URL="${SSH_TURBO_BASE_URL:-https://github.com/$REPO/releases}"
VERSION_PIN="${SSH_TURBO_VERSION:-}"
BIN_DIR="${SSH_TURBO_DIR:-$HOME/.local/bin}"
SYSTEMD_USER_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"

DO_UNINSTALL=0
DO_TIMER=1
DO_MCP=1
FROM_SOURCE=0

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
    --from-source)
      FROM_SOURCE=1
      shift
      ;;
    --dir)
      [ "$#" -ge 2 ] || { echo "Error: --dir requiere una ruta" >&2; exit 2; }
      BIN_DIR="$2"
      shift 2
      ;;
    -h|--help)
      cat <<'USAGE'
Uso: install.sh [opciones]
  --dir <ruta>    Directorio donde se instala el binario (por defecto ~/.local/bin)
  --from-source   Compila desde el clon local con Go en lugar de descargar la release
  --no-mcp        No registra ssh-turbo en Claude Code / Antigravity / Claude Desktop
  --no-timer      No configura actualización automática en segundo plano
  --uninstall     Elimina binario, timer y registro MCP en clientes de IA

Variables: SSH_TURBO_VERSION (fija una versión, p. ej. v0.2.0),
           SSH_TURBO_BASE_URL (mirror de las releases), SSH_TURBO_DIR (= --dir)
USAGE
      exit 0
      ;;
    *)
      echo "Opción desconocida: $1" >&2
      exit 2
      ;;
  esac
done

BIN_LINK="$BIN_DIR/ssh-turbo"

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

# Añade o quita la entrada de ssh-turbo en Claude Desktop usando el propio binario.
update_claude_desktop_json() {
  local action="$1"
  local cfg_path
  cfg_path="$(claude_desktop_config_path)"

  if [ "$action" = "remove" ] && [ ! -f "$cfg_path" ]; then
    return 0
  fi
  if [ "$action" = "add" ] && [ ! -d "$(dirname "$cfg_path")" ]; then
    return 0
  fi
  if [ ! -x "$BIN_LINK" ]; then
    warn "No se puede actualizar $cfg_path sin $BIN_LINK; edítalo a mano"
    return 0
  fi

  if [ "$action" = "add" ]; then
    "$BIN_LINK" register-desktop add "$cfg_path" "$BIN_LINK"
  else
    "$BIN_LINK" register-desktop remove "$cfg_path"
  fi
}

uninstall_all() {
  echo "Desinstalando ssh-turbo..."
  if command -v systemctl >/dev/null 2>&1; then
    systemctl --user disable --now ssh-turbo-update.timer >/dev/null 2>&1 || true
    rm -f "$SYSTEMD_USER_DIR/ssh-turbo-update.timer" "$SYSTEMD_USER_DIR/ssh-turbo-update.service"
    systemctl --user daemon-reload >/dev/null 2>&1 || true
    ok "Timer systemd de usuario eliminado"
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

  if [ -L "$BIN_LINK" ] || [ -f "$BIN_LINK" ]; then
    rm -f "$BIN_LINK"
    ok "Binario eliminado: $BIN_LINK"
  fi
  ok "Desinstalación completada"
}

if [ "$DO_UNINSTALL" -eq 1 ]; then
  uninstall_all
  exit 0
fi

command -v ssh >/dev/null 2>&1 || { echo "Error: se requiere ssh (OpenSSH)" >&2; exit 1; }

# Detectar si install.sh se ejecuta desde dentro de un clon local.
SCRIPT_DIR=""
if [ -n "${BASH_SOURCE[0]:-}" ] && [ -f "${BASH_SOURCE[0]}" ]; then
  SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
fi
IN_CLONE=0
if [ -n "$SCRIPT_DIR" ] && [ -f "$SCRIPT_DIR/go.mod" ] && [ -f "$SCRIPT_DIR/cmd/ssh-turbo/main.go" ]; then
  IN_CLONE=1
fi

BUILD_FROM_SOURCE=0
if [ "$FROM_SOURCE" -eq 1 ]; then
  [ "$IN_CLONE" -eq 1 ] || { echo "Error: --from-source requiere ejecutar install.sh desde un clon del repositorio" >&2; exit 1; }
  command -v go >/dev/null 2>&1 || { echo "Error: --from-source requiere Go instalado" >&2; exit 1; }
  BUILD_FROM_SOURCE=1
elif [ "$IN_CLONE" -eq 1 ] && command -v go >/dev/null 2>&1; then
  BUILD_FROM_SOURCE=1
fi

mkdir -p "$BIN_DIR"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT
STAGED="$TMP_DIR/ssh-turbo"

fetch() {
  # fetch <url> <destino>
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --retry 3 -o "$2" "$1"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$2" "$1"
  else
    echo "Error: se requiere curl o wget" >&2
    return 1
  fi
}

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | cut -d' ' -f1
  else
    echo "Error: se requiere sha256sum o shasum para verificar la descarga" >&2
    return 1
  fi
}

if [ "$BUILD_FROM_SOURCE" -eq 1 ]; then
  src_version="$(git -C "$SCRIPT_DIR" describe --tags --exact-match 2>/dev/null || echo dev)"
  ok "Compilando desde el código local ($SCRIPT_DIR, versión $src_version)"
  (cd "$SCRIPT_DIR" && CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/jfrmorales/ssh-turbo/internal/version.Version=$src_version" \
    -o "$STAGED" ./cmd/ssh-turbo)
else
  case "$(uname -s)" in
    Linux)  os="linux" ;;
    Darwin) os="darwin" ;;
    *) echo "Error: sistema no soportado por este instalador: $(uname -s)" >&2; exit 1 ;;
  esac
  case "$(uname -m)" in
    x86_64|amd64)  arch="amd64" ;;
    aarch64|arm64) arch="arm64" ;;
    *) echo "Error: arquitectura no soportada: $(uname -m)" >&2; exit 1 ;;
  esac
  asset="ssh-turbo_${os}_${arch}"
  if [ -n "$VERSION_PIN" ]; then
    base="$RELEASES_URL/download/$VERSION_PIN"
  else
    base="$RELEASES_URL/latest/download"
  fi

  ok "Descargando $asset (${VERSION_PIN:-última release})"
  fetch "$base/$asset" "$STAGED" || { echo "Error: no se pudo descargar $base/$asset" >&2; exit 1; }
  fetch "$base/checksums.txt" "$TMP_DIR/checksums.txt" || { echo "Error: no se pudo descargar checksums.txt" >&2; exit 1; }

  expected="$(awk -v n="$asset" '{ f=$2; sub(/^\*/, "", f); if (f == n) { print $1; exit } }' "$TMP_DIR/checksums.txt")"
  [ -n "$expected" ] || { echo "Error: checksums.txt no contiene $asset" >&2; exit 1; }
  actual="$(sha256_of "$STAGED")"
  if [ "$expected" != "$actual" ]; then
    echo "Error: sha256 no coincide para $asset (esperado $expected, obtenido $actual)" >&2
    exit 1
  fi
  ok "sha256 verificado"
fi

# Instalación atómica: se copia junto al destino y se renombra encima.
chmod 0755 "$STAGED"
cp "$STAGED" "$BIN_DIR/.ssh-turbo.new.$$"
mv -f "$BIN_DIR/.ssh-turbo.new.$$" "$BIN_LINK"
installed_version="$("$BIN_LINK" --version 2>/dev/null || echo "ssh-turbo ?")"
ok "Binario instalado: $BIN_LINK ($installed_version)"

case ":$PATH:" in
  *":$BIN_DIR:"*) ;;
  *) warn "$BIN_DIR no está en tu PATH" ;;
esac

if [ "$DO_MCP" -eq 1 ]; then
  if command -v claude >/dev/null 2>&1; then
    claude mcp remove -s user ssh-turbo >/dev/null 2>&1 || true
    claude mcp add -s user ssh-turbo -- "$BIN_LINK" >/dev/null
    ok "Registrado en Claude Code (scope user)"
  fi

  if command -v agy >/dev/null 2>&1; then
    agy mcp add ssh-turbo "$BIN_LINK" >/dev/null
    ok "Registrado en Antigravity CLI"
  fi

  cfg_dir="$(dirname "$(claude_desktop_config_path)")"
  if [ -d "$cfg_dir" ]; then
    update_claude_desktop_json "add"
    ok "Registrado en Claude Desktop ($(claude_desktop_config_path))"
  fi
fi

if [ "$DO_TIMER" -eq 1 ]; then
  if [ "${installed_version##* }" = "dev" ]; then
    warn "Compilación de desarrollo: no se configura la actualización automática"
  elif command -v systemctl >/dev/null 2>&1 && systemctl --user status >/dev/null 2>&1; then
    mkdir -p "$SYSTEMD_USER_DIR"
    cat >"$SYSTEMD_USER_DIR/ssh-turbo-update.service" <<UNIT
[Unit]
Description=Actualiza ssh-turbo desde las releases de GitHub
After=network-online.target

[Service]
Type=oneshot
ExecStart=$BIN_LINK update --quiet
UNIT
    cat >"$SYSTEMD_USER_DIR/ssh-turbo-update.timer" <<'UNIT'
[Unit]
Description=Actualización periódica de ssh-turbo

[Timer]
OnBootSec=5min
OnUnitActiveSec=6h
Persistent=true

[Install]
WantedBy=timers.target
UNIT
    systemctl --user daemon-reload
    systemctl --user enable --now ssh-turbo-update.timer >/dev/null
    ok "Timer automático activo (systemd --user: ssh-turbo-update.timer cada 6h)"
  else
    warn "systemd --user no disponible; añade esto a tu crontab si quieres auto-actualización:"
    log "0 */6 * * * $BIN_LINK update --quiet"
  fi
fi

echo
ok "Listo. Prueba: $BIN_LINK demo"
