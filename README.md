# ssh-turbo

Servidor **MCP** y CLI **sin dependencias externas** (solo `python3` stdlib + `ssh`) para acelerar consultas SSH desde agentes de IA (**Claude Code**, **Antigravity CLI**, **Claude Desktop**, **Synara**, etc.) y reducir el consumo de tokens.

## Qué optimiza

1. **Multiplexing automático (`ControlMaster`)**: reutiliza la conexión SSH en segundo plano (`ControlPersist`) sin bloquear los pipes de `stdout`/`stderr`, eliminando el handshake en llamadas seguidas.
2. **Batching en 1 round-trip (`ssh_batch`)**: ejecuta varios comandos en un único envío por `sh -s` con separadores por comando, ahorrando turnos de agente y latencia.
3. **Compresión de salida + buffer spillover (`ssh_output`)**: elimina códigos ANSI y barras de progreso `\r`, colapsa líneas repetidas y recorta salidas largas conservando inicio + final. La salida completa queda en memoria bajo un `output_id` (`o1`, `o2`...) para hacer `grep` o paginar sin re-ejecutar SSH.
4. **Ficha cacheada por host (`ssh_host_info`)**: guarda SO, kernel, CPUs, RAM, disco y herramientas disponibles (`docker`, `systemctl`, `git`, etc.) en `~/.cache/ssh-turbo/facts.json` con TTL configurable.
5. **Lectura remota filtrada (`ssh_read`)**: filtra con `grep` o extrae un rango de líneas directamente en el servidor antes de transferir datos.
6. **Modo solo lectura opcional**: bloquea comandos destructivos o mutantes en hosts que coincidan con `readonly_hosts` (glob, p. ej. `prod-*`).

## Instalación automática en cualquier ordenador

No usa `pip`, `npm` ni entornos virtuales. Solo requiere `python3` (3.10+), `ssh` y `git`.

### En un ordenador nuevo (en 1 comando)

```bash
curl -fsSL https://raw.githubusercontent.com/jfrmorales/ssh-turbo/main/install.sh | bash
```

Si prefieres usar otro repositorio/mirror al instalar, exporta `SSH_TURBO_REPO_URL`:

```bash
SSH_TURBO_REPO_URL="git@tu-servidor:utils/ssh-turbo.git" ./install.sh
```

### Desde un clon existente

```bash
git clone https://github.com/jfrmorales/ssh-turbo.git
cd ssh-turbo
./install.sh
```

Qué hace `install.sh` (es idempotente y seguro de repetir):
- Crea el enlace `~/.local/bin/ssh-turbo`.
- Registra `ssh-turbo` automáticamente en **Claude Code** (`claude mcp add -s user`), **Antigravity CLI** (`agy mcp add`) y **Claude Desktop** (`claude_desktop_config.json`) si están instalados.
- Activa un **timer systemd de usuario** (`ssh-turbo-update.timer`, cada 6h) que ejecuta `ssh-turbo update --quiet` (`git pull --ff-only`, sin pisar nunca cambios locales). En sistemas sin `systemd --user` (macOS, etc.) muestra la línea equivalente de `crontab`.

Opciones útiles:
- `./install.sh --no-timer` — instala sin crear tarea periódica.
- `./install.sh --no-mcp` — enlaza el binario y el actualizador sin tocar clientes de IA.
- `./install.sh --uninstall` — desactiva el timer, borra el enlace y quita el registro MCP.

### Configuración manual en Synara u otros clientes MCP

Añade esta entrada en el bloque `mcpServers`:

```json
{
  "mcpServers": {
    "ssh-turbo": {
      "command": "python3",
      "args": ["/ruta/a/.local/bin/ssh-turbo"]
    }
  }
}
```

## Actualización manual

```bash
ssh-turbo update
```

## Configuración opcional (`~/.config/ssh-turbo/config.json`)

```json
{
  "control_persist": 300,
  "connect_timeout": 10,
  "default_timeout": 30,
  "default_max_lines": 60,
  "default_max_chars": 4000,
  "facts_ttl_seconds": 86400,
  "readonly_hosts": ["prod-*", "*.prod"]
}
```

También puedes usar variables de entorno:
- `SSH_TURBO_READONLY_HOSTS="prod-*,db-*"`
- `SSH_TURBO_CONTROL_PERSIST=300`

## Uso rápido en terminal

```bash
ssh-turbo demo
ssh-turbo hosts
ssh-turbo info mi-servidor
ssh-turbo exec mi-servidor "journalctl -n 200 --no-pager"
ssh-turbo batch mi-servidor "uptime" "df -h /" "free -h"
```
