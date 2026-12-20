#!/usr/bin/env bash
# Installs or updates the Muse sidecar (czg86389-hub/muse2api) next to chatgpt2api.
#
#   sudo ./install-muse.sh            install, or re-run safely
#   sudo ./install-muse.sh update     move to the newest czg release and restart
#   sudo ./install-muse.sh status     show version, service state and the API key
#
# The sidecar listens on 127.0.0.1 only; chatgpt2api talks to it and is the only thing exposed.
set -euo pipefail

REPO_URL="https://github.com/czg86389-hub/muse2api.git"
APP_DIR="/opt/muse2api"
SVC_USER="muse2api"
SVC_HOME="/home/muse2api"     # snap Chromium only works with a home under /home
PORT="${MUSE_PORT:-18610}"
CDP_PORT="${MUSE_CDP_PORT:-19210}"
MEMORY_MAX="${MUSE_MEMORY_MAX:-2560M}"   # hard cap so the browser can't starve the server
CHATGPT2API_ENV="/opt/chatgpt2api/chatgpt2api.env"

say() { printf '\033[1;36m==>\033[0m %s\n' "$*"; }
die() { printf '\033[1;31mError:\033[0m %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || die "run as root (sudo $0 $*)"
command -v systemctl >/dev/null || die "systemd is required"

latest_tag() {
    git -C "$APP_DIR" tag --sort=-v:refname | grep -E '^v[0-9]' | head -n1
}

env_value() {  # env_value KEY -> value from $APP_DIR/.env
    [ -f "$APP_DIR/.env" ] && sed -n "s/^$1=//p" "$APP_DIR/.env" | tail -n1 || true
}

find_browser() {
    if [ -n "${MUSE2API_CHROMIUM:-}" ] && [ -x "$MUSE2API_CHROMIUM" ]; then echo "$MUSE2API_CHROMIUM"; return; fi
    for candidate in /usr/bin/google-chrome-stable /usr/bin/google-chrome /usr/bin/chromium /snap/bin/chromium; do
        # On Ubuntu /usr/bin/chromium-browser is only a stub that installs the snap, so it is skipped.
        if [ -x "$candidate" ]; then echo "$candidate"; return; fi
    done
}

install_browser() {
    local browser
    browser="$(find_browser || true)"
    if [ -n "$browser" ]; then say "Using browser $browser"; return; fi
    case "$(dpkg --print-architecture)" in
        amd64)
            say "Installing Google Chrome (headless browser for Muse)"
            install -d -m 0755 /etc/apt/keyrings
            curl -fsSL https://dl.google.com/linux/linux_signing_key.pub | gpg --dearmor --yes -o /etc/apt/keyrings/google-chrome.gpg
            echo "deb [arch=amd64 signed-by=/etc/apt/keyrings/google-chrome.gpg] https://dl.google.com/linux/chrome/deb/ stable main" > /etc/apt/sources.list.d/google-chrome.list
            apt-get update -qq
            apt-get install -y -qq google-chrome-stable
            ;;
        *)
            say "Installing Chromium from snap"
            command -v snap >/dev/null || apt-get install -y -qq snapd
            snap install chromium
            ;;
    esac
}

write_unit() {
    local browser="$1"
    cat > /etc/systemd/system/muse2api.service <<EOF
[Unit]
Description=muse2api - Muse sidecar for chatgpt2api
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=$SVC_USER
Group=$SVC_USER
WorkingDirectory=$APP_DIR
Environment=HOME=$SVC_HOME
Environment=PATH=/snap/bin:/usr/local/bin:/usr/bin:/bin
Environment=MUSE2API_HOME=$APP_DIR
Environment=MUSE2API_HOME_DIR=$SVC_HOME
Environment=MUSE2API_CHROMIUM=$browser
Environment=MUSE2API_CDP_PORT=$CDP_PORT
EnvironmentFile=-$APP_DIR/.env
ExecStart=$APP_DIR/venv/bin/python -m uvicorn app:app --host 127.0.0.1 --port $PORT
Restart=always
RestartSec=3
LimitNOFILE=65535
MemoryHigh=2G
MemoryMax=$MEMORY_MAX

[Install]
WantedBy=multi-user.target
EOF
}

python_deps() {
    say "Installing Python packages"
    [ -x "$APP_DIR/venv/bin/python" ] || python3 -m venv "$APP_DIR/venv"
    "$APP_DIR/venv/bin/pip" install -q --upgrade pip
    "$APP_DIR/venv/bin/pip" install -q -r "$APP_DIR/requirements.txt"
}

wait_healthy() {
    for _ in $(seq 1 30); do
        if curl -fsS "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1; then return 0; fi
        sleep 1
    done
    die "muse2api did not come up; check: journalctl -u muse2api -n 80 --no-pager"
}

link_chatgpt2api() {  # point chatgpt2api at the sidecar (Settings > Muse can change it later)
    local key="$1"
    [ -f "$CHATGPT2API_ENV" ] || { say "chatgpt2api not found at /opt/chatgpt2api; enter the key in its Settings > Muse"; return; }
    sed -i '/^MUSE_ENABLED=/d;/^MUSE_BASE_URL=/d;/^MUSE_API_KEY=/d' "$CHATGPT2API_ENV"
    printf 'MUSE_ENABLED=true\nMUSE_BASE_URL=http://127.0.0.1:%s\nMUSE_API_KEY=%s\n' "$PORT" "$key" >> "$CHATGPT2API_ENV"
    chmod 600 "$CHATGPT2API_ENV"
    systemctl restart chatgpt2api 2>/dev/null && say "chatgpt2api restarted and linked to Muse" || true
}

do_install() {
    say "Installing system packages"
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -qq
    apt-get install -y -qq git curl ca-certificates gnupg python3 python3-venv python3-pip ffmpeg fonts-wqy-zenhei fonts-freefont-ttf procps
    install_browser
    local browser; browser="$(find_browser)"
    [ -n "$browser" ] || die "no Chrome/Chromium found after install"

    id "$SVC_USER" >/dev/null 2>&1 || useradd --system --create-home --home-dir "$SVC_HOME" --shell /usr/sbin/nologin "$SVC_USER"
    install -d -o "$SVC_USER" -g "$SVC_USER" "$SVC_HOME"

    if [ ! -d "$APP_DIR/.git" ]; then
        say "Downloading muse2api"
        git clone -q "$REPO_URL" "$APP_DIR"
    fi
    git config --global --add safe.directory "$APP_DIR"
    git -C "$APP_DIR" fetch -q --tags
    local tag; tag="$(latest_tag)"
    [ -n "$tag" ] && git -C "$APP_DIR" -c advice.detachedHead=false checkout -q "$tag"
    say "muse2api version ${tag:-main}"
    python_deps

    local key; key="$(env_value MUSE2API_KEY)"
    if [ -z "$key" ]; then
        key="m2a_$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
        cat > "$APP_DIR/.env" <<EOF
MUSE2API_KEY=$key
MUSE2API_HOST=127.0.0.1
MUSE2API_PORT=$PORT
MUSE2API_CONCURRENCY=2
EOF
    fi
    install -d "$APP_DIR/data"
    chown -R "$SVC_USER:$SVC_USER" "$APP_DIR"
    chmod 600 "$APP_DIR/.env"

    write_unit "$browser"
    systemctl daemon-reload
    systemctl enable -q muse2api
    systemctl restart muse2api
    wait_healthy
    link_chatgpt2api "$key"
    say "Done. Muse sidecar runs on 127.0.0.1:$PORT (not exposed)."
    echo "    API key: $key"
    echo "    Add Muse accounts in the chatgpt2api panel: Accounts > Muse."
}

do_update() {
    [ -d "$APP_DIR/.git" ] || die "not installed; run: sudo $0"
    git config --global --add safe.directory "$APP_DIR"
    local before; before="$(git -C "$APP_DIR" describe --tags --always)"
    git -C "$APP_DIR" fetch -q --tags
    local tag; tag="$(latest_tag)"
    if [ "$tag" = "$before" ]; then say "Already on the newest release ($tag)"; return; fi
    say "Updating muse2api $before -> $tag"
    git -C "$APP_DIR" -c advice.detachedHead=false checkout -q "$tag"
    python_deps
    chown -R "$SVC_USER:$SVC_USER" "$APP_DIR"
    systemctl restart muse2api
    wait_healthy
    say "Updated to $tag. Running Muse jobs were interrupted by the restart."
}

do_status() {
    echo "version: $(git -C "$APP_DIR" describe --tags --always 2>/dev/null || echo 'not installed')"
    echo "service: $(systemctl is-active muse2api 2>/dev/null || true)"
    echo "api key: $(env_value MUSE2API_KEY)"
    echo "memory:  $(systemctl show muse2api -p MemoryCurrent --value 2>/dev/null | awk '{ if ($1 ~ /^[0-9]+$/) printf "%.0f MB", $1/1048576; else print $1 }')"
}

case "${1:-install}" in
    install) do_install ;;
    update) do_update ;;
    status) do_status ;;
    *) die "usage: $0 [install|update|status]" ;;
esac
