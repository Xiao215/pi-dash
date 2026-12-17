#!/usr/bin/env bash
# Install or update pi-dash as a systemd service that runs as you. Safe to run again.
# Usage: ./install.sh      (from the folder you cloned pi-dash into; asks for sudo)
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
USER_NAME="$(id -un)"
GROUP_NAME="$(id -gn)"
CONF=/etc/pi-dash/config.toml
BIN="$DIR/pi-dash"

[ "$USER_NAME" != root ] || { echo "Run this as your normal user; it uses sudo where it needs to."; exit 1; }
command -v systemctl >/dev/null || { echo "pi-dash needs systemd."; exit 1; }

if command -v go >/dev/null && [ -f "$DIR/go.mod" ]; then
  echo "Building pi-dash..."
  (cd "$DIR" && go build -ldflags="-s -w" -o "$BIN" ./cmd/pi-dash)
elif [ ! -x "$BIN" ]; then
  echo "pi-dash binary not found at $BIN and Go is not installed."
  echo "Install Go (https://go.dev/dl/) or copy a prebuilt linux/arm64 binary to $BIN."
  exit 1
fi

set_toml_str() {
  local section="$1" key="$2" val="$3"
  local esc
  esc="$(printf '%s' "$val" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g')"
  awk -v sec="[$section]" -v k="$key" -v v="$esc" '
    BEGIN { in_sec = 0; done = 0 }
    /^\[/ { in_sec = ($0 == sec) }
    in_sec && !done && $0 ~ "^" k " = " {
      print k " = \"" v "\""
      done = 1
      next
    }
    { print }
  ' "$CONF" > "$CONF.tmp" && mv "$CONF.tmp" "$CONF"
}

# Settings: created once from the example, then left alone.
if ! sudo test -f "$CONF"; then
  sudo install -d -m 755 /etc/pi-dash
  sudo install -m 600 -o "$USER_NAME" -g "$GROUP_NAME" "$DIR/config.example.toml" "$CONF"
  echo "Created $CONF"
  if [ -t 0 ]; then
    printf 'Discord webhook URL (hidden; Enter to skip): '; read -rs WEBHOOK; echo
    printf 'Your Discord user ID for pings (Enter to skip): '; read -r PING
    printf 'Heartbeat URL, e.g. from healthchecks.io, to hear when the Pi goes offline (Enter to skip): '; read -r HEARTBEAT
    [ -n "${WEBHOOK// /}" ] && set_toml_str discord webhook_url "$WEBHOOK"
    [ -n "${PING// /}" ] && set_toml_str discord ping_user_id "$PING"
    [ -n "${HEARTBEAT// /}" ] && set_toml_str heartbeat url "$HEARTBEAT"
    printf 'Set a dashboard password? Recommended unless only you can reach this machine [y/N] '; read -r ANSWER
    case "$ANSWER" in [yY]*) PIDASH_CONFIG="$CONF" PIDASH_INSTALLING=1 "$BIN" passwd ;; esac
  fi
fi

# The assistant (optional): Claude in a chat panel. Built directly into the pi-dash binary.
assistant_on() {
  awk '
    /^\[assistant\]/ { in_a = 1; next }
    /^\[/ { in_a = 0 }
    in_a && /^enabled[[:space:]]*=[[:space:]]*true/ { print "true"; exit }
  ' "$CONF" 2>/dev/null || true
}
if [ "$(assistant_on)" != "true" ] && [ -t 0 ]; then
  printf 'Turn on the assistant? Claude looks into problems for you and asks before changing anything [y/N] '
  read -r ANSWER || ANSWER=n
  case "$ANSWER" in [yY]*)
    KEY="" BASE_URL=""
    if curl -fs -m 2 http://127.0.0.1:8787/health >/dev/null 2>&1; then
      printf 'cli-bridge answers on this machine. Use it (your Claude plan) instead of an API key? [Y/n] '
      read -r ANSWER || ANSWER=n
      case "$ANSWER" in [nN]*) ;; *) BASE_URL="http://127.0.0.1:8787" ;; esac
    fi
    if [ -z "$BASE_URL" ]; then
      printf 'Anthropic API key (hidden; Enter to add it to %s later): ' "$CONF"; read -rs KEY || KEY=""; echo
    fi
    if ! grep -q '^\[assistant\]' "$CONF"; then
      printf '\n' >> "$CONF"
      awk '/^\[assistant\]/{p=1} p' "$DIR/config.example.toml" >> "$CONF"
    fi
    awk '
      /^\[assistant\]/ { in_a = 1 }
      /^\[/ && !/^\[assistant\]/ { in_a = 0 }
      in_a && /^enabled = / { print "enabled = true"; next }
      { print }
    ' "$CONF" > "$CONF.tmp" && mv "$CONF.tmp" "$CONF"
    [ -n "${KEY// /}" ] && set_toml_str assistant api_key "$KEY"
    [ -n "$BASE_URL" ] && set_toml_str assistant base_url "$BASE_URL"
    ;;
  esac
fi
if [ "$(assistant_on)" = "true" ]; then
  sudo -n true 2>/dev/null || echo "Note: commands you approve that use sudo need passwordless sudo for $USER_NAME."
fi

# Only add groups that exist here; systemd refuses to start with an unknown one.
GROUPS_FOUND=""
for g in docker adm systemd-journal video; do
  getent group "$g" >/dev/null && GROUPS_FOUND="$GROUPS_FOUND $g"
done

fill() {
  sed -e "s|@USER@|$USER_NAME|g" -e "s|@GROUP@|$GROUP_NAME|g" -e "s|@UID@|$(id -u)|g" -e "s|@DIR@|$DIR|g" \
      -e "s|@GROUPS@|${GROUPS_FOUND# }|g" -e "s|@BIN@|$BIN|g" "$1"
}

fill "$DIR/deploy/pi-dash.service" | sudo tee /etc/systemd/system/pi-dash.service >/dev/null
SUDOERS="$(mktemp)"  # private to this user, so nobody can swap it between the check and the install
trap 'rm -f "$SUDOERS"' EXIT
fill "$DIR/deploy/sudoers" > "$SUDOERS"
sudo visudo -cf "$SUDOERS" >/dev/null
sudo install -m 440 "$SUDOERS" /etc/sudoers.d/pi-dash

# Let the dashboard switch Wi-Fi networks (NetworkManager asks polkit; polkit picks the rule up by itself).
if command -v nmcli >/dev/null && sudo test -d /etc/polkit-1/rules.d; then
  fill "$DIR/deploy/polkit.rules" | sudo tee /etc/polkit-1/rules.d/50-pi-dash.rules >/dev/null
fi

# Keep your systemd --user services (kind "systemd-user") running when you're logged out.
sudo loginctl enable-linger "$USER_NAME"

sudo systemctl daemon-reload
sudo systemctl enable pi-dash >/dev/null 2>&1
sudo systemctl restart pi-dash
sleep 2
systemctl is-active --quiet pi-dash || { echo "pi-dash didn't start; see: journalctl -u pi-dash -n 50"; exit 1; }
PORT="$(awk '/^\[server\]/{s=1;next} /^\[/{s=0} s && /^port[[:space:]]*=/{gsub(/[^0-9]/,"",$0); print; exit}' "$CONF")"
echo "pi-dash is running: http://$(hostname):${PORT:-9000}"
[ -f "$HOME/services/services.json" ] || echo "Next: list your services in ~/services/services.json (see examples/services.example.json)."
