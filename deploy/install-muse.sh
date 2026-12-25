#!/usr/bin/env bash
# Installs or updates the Muse service (HadesDev99/muse2api) next to chatgpt2api.
#
#   sudo bash install-muse.sh            install, or switch an older czg-based install over
#   sudo bash install-muse.sh update     newest release; goes back by itself if it doesn't start
#   sudo bash install-muse.sh status     versions, memory, browser use and the API key
#
# It talks to Muse directly and needs about 100 MB of RAM. A browser is only opened when that fails or
# for browser sign-in; muse_guard.py limits how many pages may exist (Muse Pool > Service in the panel).
# The browser is Google's chrome-headless-shell with memory-saving flags; MUSE_BROWSER=full uses the
# regular Chrome instead. The service listens on 127.0.0.1 only; chatgpt2api is the only thing exposed.
set -euo pipefail

REPO_URL="https://github.com/HadesDev99/muse2api.git"
APP_DIR="/opt/muse2api"
SVC_USER="muse2api"
SVC_HOME="/home/muse2api"     # snap Chromium only works with a home under /home
PORT="${MUSE_PORT:-18610}"
CDP_PORT="${MUSE_CDP_PORT:-19210}"
MEMORY_MAX="${MUSE_MEMORY_MAX:-1800M}"   # hard cap for the whole service, browser included
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"   # muse_guard.py and the prebuilt worker are here
ADDON_DIR="/opt/muse2api-addon"          # muse_guard.py and the connection workers
UNIT="/etc/systemd/system/muse2api.service"
VENV="$APP_DIR/pyenv"                    # czg used "venv"; it is left alone so going back works
WORKER=""                                # set by choose_worker; empty = built-in Python version
CHATGPT2API_ENV="/opt/chatgpt2api/chatgpt2api.env"
BROWSER_DIR="/opt/muse2api-browser"
SLIM_BROWSER="$BROWSER_DIR/muse-browser"   # wrapper: chrome-headless-shell + memory flags
BROWSER=""                                 # set by choose_browser

say() { printf '\033[1;36m==>\033[0m %s\n' "$*"; }
die() { printf '\033[1;31mError:\033[0m %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || die "run as root (sudo $0 $*)"
command -v systemctl >/dev/null || die "systemd is required"

latest_tag() {  # asked from GitHub: an older install still has czg's tags locally. Empty if unreachable.
    { git ls-remote --tags --refs "$REPO_URL" 'v*' | sed 's#.*refs/tags/##' | grep -E '^v[0-9.]+$' | sort -V | tail -n1; } || true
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

# Chrome's own sandbox can't start under this locked-down service (and muse2api only turns it off for
# some of its pages), so the wrapper always does. Only muse.ai is opened, as an unprivileged user.
write_wrapper() {  # write_wrapper FILE BINARY; muse2api passes its own flags, these come after them
    cat > "$1" <<EOF
#!/bin/sh
echo 900 2>/dev/null > /proc/self/oom_score_adj || :
exec "$2" "\$@" \\
    --no-sandbox --disable-extensions --disable-component-update --disable-sync --mute-audio --in-process-gpu \\
    --disk-cache-size=52428800 \\
    --disable-features=Translate,BackForwardCache,OptimizationHints,MediaRouter,SpareRendererForSitePerProcess \\
    "--js-flags=--optimize-for-size --max-semi-space-size=2"
EOF
    chmod 755 "$1"
}

browser_renders() {  # browser_renders BROWSER: can the service user render a page with it?
    local work; work="$(mktemp -d /tmp/muse-browser-check.XXXXXX)"
    chown "$SVC_USER:$SVC_USER" "$work"
    if runuser -u "$SVC_USER" -- env HOME="$SVC_HOME" timeout 40 "$1" --headless=new --no-sandbox --disable-gpu \
        --disable-dev-shm-usage --user-data-dir="$work/profile" --screenshot="$work/page.png" \
        'data:text/html,<h1>ok</h1>' >"$work/log" 2>&1 && [ -s "$work/page.png" ]; then
        return 0
    fi
    tail -n 3 "$work/log" >&2 || true
    return 1
}

# Installs or refreshes the slim browser. Returns 1, leaving the current browser as it was, if it can't
# be used. Each version gets its own folder; older ones are left in place (see do_status).
install_slim() {
    local platform info version url target
    case "$(dpkg --print-architecture)" in
        amd64) platform=linux64 ;;
        arm64) platform=linux-arm64 ;;
        *) return 1 ;;
    esac
    info="$(curl -fsSL --max-time 30 https://googlechromelabs.github.io/chrome-for-testing/last-known-good-versions-with-downloads.json \
        | python3 -c '
import json, sys
stable = json.load(sys.stdin)["channels"]["Stable"]
for item in stable["downloads"]["chrome-headless-shell"]:
    if item["platform"] == sys.argv[1]:
        print(stable["version"], item["url"])' "$platform" 2>/dev/null)" || return 1
    version="${info%% *}"; url="${info#* }"
    [[ "$version" =~ ^[0-9]+(\.[0-9]+){3}$ ]] || return 1
    target="$BROWSER_DIR/$version"
    if [ ! -f "$target/.complete" ]; then
        say "Downloading chrome-headless-shell $version"
        install -d -m 755 "$BROWSER_DIR" "$target"
        curl -fsSL --max-time 600 -o "$BROWSER_DIR/download.zip" "$url" || return 1
        unzip -qo "$BROWSER_DIR/download.zip" -d "$target" || return 1
        chmod -R u=rwX,go=rX "$target"
        rm -f "$BROWSER_DIR/download.zip"
        touch "$target/.complete"
    fi
    write_wrapper "$SLIM_BROWSER.new" "$target/chrome-headless-shell-$platform/chrome-headless-shell"
    browser_renders "$SLIM_BROWSER.new" || return 1
    mv "$SLIM_BROWSER.new" "$SLIM_BROWSER"
}

choose_browser() {  # sets BROWSER
    if [ "${MUSE_BROWSER:-slim}" = slim ] && [ -z "${MUSE2API_CHROMIUM:-}" ]; then
        if install_slim; then
            BROWSER="$SLIM_BROWSER"; say "Using the slim browser (low memory)"; return
        elif [ -x "$SLIM_BROWSER" ]; then
            BROWSER="$SLIM_BROWSER"; say "Couldn't refresh the slim browser; keeping the installed one"; return
        fi
        say "The slim browser doesn't run here; using regular Chrome instead"
    fi
    BROWSER="$(find_browser || true)"
    if [ -n "$BROWSER" ]; then
        install -d -m 755 "$BROWSER_DIR"
        write_wrapper "$BROWSER_DIR/full-browser" "$BROWSER"
        BROWSER="$BROWSER_DIR/full-browser"
    fi
}

find_python() {  # prints a Python 3.11+ command
    local candidate
    for candidate in python3.13 python3.12 python3.11 python3; do
        if command -v "$candidate" >/dev/null && "$candidate" -c 'import sys; sys.exit(sys.version_info < (3, 11))' 2>/dev/null; then
            echo "$candidate"; return 0
        fi
    done
    return 1
}

need_python() {  # sets PYTHON; called before anything is changed
    PYTHON="$(find_python || true)"
    if [ -z "$PYTHON" ]; then
        say "Installing Python 3.11"
        apt-get install -y -qq python3.11 python3.11-venv || true
        PYTHON="$(find_python || true)"
        [ -n "$PYTHON" ] || die "Python 3.11 or newer is needed (Ubuntu 22.04+ or Debian 12+). Nothing was changed."
    fi
    if ! "$PYTHON" -c 'import ensurepip, venv' 2>/dev/null; then
        apt-get install -y -qq "$(basename "$(readlink -f "$(command -v "$PYTHON")")")-venv" || apt-get install -y -qq python3-venv
    fi
}

python_deps() {
    say "Installing Python packages"
    [ -x "$VENV/bin/python" ] || "$PYTHON" -m venv "$VENV"
    "$VENV/bin/python" -m pip install -q --upgrade pip
    "$VENV/bin/python" -m pip install -q -r "$APP_DIR/requirements.txt"
}

worker_runs() {  # worker_runs BINARY: does it start and answer?
    local port=18699 pid ok=1
    MUSE_RUST_BIND="127.0.0.1:$port" runuser -u "$SVC_USER" -- "$1" >/dev/null 2>&1 &
    pid=$!
    for _ in 1 2 3 4 5 6 7 8 9 10; do
        if curl -fsS --max-time 1 "http://127.0.0.1:$port/health" >/dev/null 2>&1; then ok=0; break; fi
        sleep 0.3
    done
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
    return $ok
}

build_worker() {  # build_worker OUTPUT: compile as the service user, with capped memory
    say "Building the connection worker for this release (a few minutes)"
    apt-get install -y -qq build-essential pkg-config || return 1
    chown -R "$SVC_USER:$SVC_USER" "$APP_DIR/rust-worker" || return 1
    systemd-run --wait --collect --quiet --uid="$SVC_USER" --gid="$SVC_USER" -p MemoryMax=1500M -p Nice=15 \
        -E HOME="$SVC_HOME" -E CARGO_HOME="$SVC_HOME/.cargo" -E RUSTUP_HOME="$SVC_HOME/.rustup" \
        --working-directory="$APP_DIR/rust-worker" /bin/bash -c '
            set -e
            if [ ! -x "$CARGO_HOME/bin/cargo" ]; then
                curl -fsSL https://sh.rustup.rs | sh -s -- -y --profile minimal --no-modify-path
            fi
            "$CARGO_HOME/bin/cargo" build --release --locked -j 2' || return 1
    install -m 755 "$APP_DIR/rust-worker/target/release/muse-noise-worker" "$1"
}

choose_worker() {  # sets WORKER to a binary that matches the checked-out release, or to "" (Python version)
    local source file arch
    WORKER=""
    source="$(git -C "$APP_DIR" rev-parse "HEAD:rust-worker/src")" || return 0
    arch="$(dpkg --print-architecture)"
    file="$ADDON_DIR/worker-$source"
    if [ ! -x "$file" ]; then
        if [ "$(cat "$HERE/muse/worker-source.txt" 2>/dev/null)" = "$source" ] && [ -f "$HERE/muse/muse-noise-worker-$arch" ]; then
            install -m 755 "$HERE/muse/muse-noise-worker-$arch" "$file"
        else
            build_worker "$file" || { say "Couldn't build it; using the slower built-in Python version"; return 0; }
        fi
    fi
    if worker_runs "$file"; then
        WORKER="$file"
    else
        say "The connection worker doesn't run here; using the slower built-in Python version"
    fi
}

write_unit() {
    # Ubuntu 24.04 has an AppArmor profile for regular Chrome, and switching to it needs new privileges.
    local browser="$1" locked=true
    if [ "$browser" != "$SLIM_BROWSER" ]; then locked=false; fi
    cat > "$UNIT" <<EOF
[Unit]
Description=muse2api - Muse service for chatgpt2api
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=$SVC_USER
Group=$SVC_USER
WorkingDirectory=$APP_DIR
Environment=HOME=$SVC_HOME
Environment=PATH=/snap/bin:/usr/local/bin:/usr/bin:/bin
Environment=PYTHONPATH=$APP_DIR/src:$ADDON_DIR
Environment=PYTHONDONTWRITEBYTECODE=1
Environment=MUSE2API_HOME=$APP_DIR
Environment=MUSE2API_HOME_DIR=$SVC_HOME
Environment=MUSE2API_CHROMIUM=$browser
Environment=MUSE2API_CDP_PORT=$CDP_PORT
Environment=MUSE2API_TRANSPORT=auto
Environment=MUSE2API_CONCURRENCY=24
Environment=MUSE2API_RUST_WORKER=$([ -n "$WORKER" ] && echo 1 || echo 0)
Environment=MUSE2API_RUST_WORKER_BIN=$WORKER
Environment=MUSE2API_MEDIA_RETENTION_DAYS=7
Environment=MUSE2API_MANAGED_DEPLOYMENT=1
Environment=MUSE2API_MCP_ENABLED=0
EnvironmentFile=-$APP_DIR/.env
ExecStart=$VENV/bin/python -m uvicorn muse_guard:app --host 127.0.0.1 --port $PORT
Restart=always
RestartSec=3
LimitNOFILE=65535
NoNewPrivileges=$locked
MemoryHigh=1500M
MemoryMax=$MEMORY_MAX
OOMPolicy=continue

[Install]
WantedBy=multi-user.target
EOF
}

is_healthy() {  # up, and our add-on answers
    local key; key="$(env_value MUSE2API_KEY)"
    for _ in $(seq 1 45); do
        if curl -fsS --max-time 3 "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1 \
            && curl -fsS --max-time 3 -H "Authorization: Bearer $key" "http://127.0.0.1:$PORT/admin/guard" >/dev/null 2>&1; then
            return 0
        fi
        sleep 1
    done
    return 1
}

backup_data() {  # accounts and settings only; media stays where it is
    local target file
    target="$APP_DIR/data/backup-$(date +%Y%m%d-%H%M%S)"
    install -d -m 700 "$target"
    for file in "$APP_DIR"/data/*.json "$APP_DIR"/data/muse2api.db*; do
        if [ -f "$file" ]; then cp -p "$file" "$target/"; fi
    done
    say "Accounts backed up to $target"
}

prepare() {  # prepare TAG: check the release out and get everything it needs
    git -C "$APP_DIR" fetch -q --force origin "refs/tags/$1:refs/tags/$1" || return 1
    git -C "$APP_DIR" -c advice.detachedHead=false checkout -q "$1" || return 1
    python_deps || return 1
    install -d -m 755 "$ADDON_DIR" || return 1
    install -m 644 "$HERE/muse_guard.py" "$ADDON_DIR/muse_guard.py" || return 1
    choose_worker
    chown -R "$SVC_USER:$SVC_USER" "$APP_DIR" || return 1
    write_unit "$BROWSER"
    systemctl daemon-reload
}

deploy() {  # deploy TAG: switch to a release, or return to exactly what was running before
    local tag="$1" old_commit old_unit="" old_url old_guard="$ADDON_DIR/muse_guard.py.previous"
    old_commit="$(git -C "$APP_DIR" rev-parse HEAD 2>/dev/null || true)"
    old_url="$(git -C "$APP_DIR" remote get-url origin)"
    if [ -f "$UNIT" ]; then old_unit="$(cat "$UNIT")"; fi
    systemctl stop muse2api 2>/dev/null || true
    if [ -n "$old_unit" ]; then backup_data; fi
    if [ -f "$ADDON_DIR/muse_guard.py" ]; then cp -p "$ADDON_DIR/muse_guard.py" "$old_guard"; fi
    git -C "$APP_DIR" remote set-url origin "$REPO_URL"
    if prepare "$tag" && systemctl restart muse2api && is_healthy; then return 0; fi

    journalctl -u muse2api -n 25 --no-pager >&2 || true
    if [ -z "$old_unit" ] || [ -z "$old_commit" ]; then die "muse2api $tag didn't start; see the log above"; fi
    say "$tag didn't start; going back to the previous version"
    git -C "$APP_DIR" remote set-url origin "$old_url"
    git -C "$APP_DIR" -c advice.detachedHead=false checkout -q --force "$old_commit"
    if [ -x "$VENV/bin/python" ] && grep -q "$VENV" <<<"$old_unit"; then
        "$VENV/bin/python" -m pip install -q -r "$APP_DIR/requirements.txt" || true
    fi
    if [ -f "$old_guard" ]; then cp -p "$old_guard" "$ADDON_DIR/muse_guard.py"; fi
    chown -R "$SVC_USER:$SVC_USER" "$APP_DIR"
    printf '%s\n' "$old_unit" > "$UNIT"
    systemctl daemon-reload
    systemctl restart muse2api || true
    for _ in $(seq 1 60); do
        if curl -fsS --max-time 3 "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1; then
            die "The update failed; the previous version is running again and your accounts are unchanged."
        fi
        sleep 1
    done
    die "The update failed. The previous version was put back but isn't answering; see: journalctl -u muse2api -n 80"
}

link_chatgpt2api() {  # point chatgpt2api at the sidecar (Settings > Muse can change it later)
    local key="$1"
    [ -f "$CHATGPT2API_ENV" ] || { say "chatgpt2api not found at /opt/chatgpt2api; enter the key in its Settings > Muse"; return; }
    sed -i '/^MUSE_ENABLED=/d;/^MUSE_BASE_URL=/d;/^MUSE_API_KEY=/d' "$CHATGPT2API_ENV"
    printf 'MUSE_ENABLED=true\nMUSE_BASE_URL=http://127.0.0.1:%s\nMUSE_API_KEY=%s\n' "$PORT" "$key" >> "$CHATGPT2API_ENV"
    chmod 600 "$CHATGPT2API_ENV"
    systemctl restart chatgpt2api 2>/dev/null && say "chatgpt2api restarted and linked to Muse" || true
}

base_packages() {
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -qq
    apt-get install -y -qq git curl ca-certificates gnupg python3 ffmpeg fonts-wqy-zenhei fonts-freefont-ttf procps unzip
}

do_install() {
    [ -f "$HERE/muse_guard.py" ] || die "muse_guard.py must be next to this script"
    say "Installing system packages"
    base_packages
    need_python
    install_browser   # also brings the system libraries the slim browser needs
    id "$SVC_USER" >/dev/null 2>&1 || useradd --system --create-home --home-dir "$SVC_HOME" --shell /usr/sbin/nologin "$SVC_USER"
    install -d -o "$SVC_USER" -g "$SVC_USER" "$SVC_HOME"
    grep -qxF "$APP_DIR" <<<"$(git config --global --get-all safe.directory || true)" || git config --global --add safe.directory "$APP_DIR"
    choose_browser
    [ -n "$BROWSER" ] || die "no Chrome/Chromium found after install"

    if [ ! -d "$APP_DIR/.git" ]; then
        say "Downloading muse2api"
        git clone -q "$REPO_URL" "$APP_DIR"
    elif [ "$(git -C "$APP_DIR" remote get-url origin)" != "$REPO_URL" ]; then
        say "Replacing the older czg-based Muse service; its accounts are kept"
    fi
    if [ -z "$(env_value MUSE2API_KEY)" ]; then
        (umask 077; printf 'MUSE2API_KEY=m2a_%s\nMUSE2API_HOST=127.0.0.1\nMUSE2API_PORT=%s\n' \
            "$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')" "$PORT" > "$APP_DIR/.env")
    fi
    sed -i '/^MUSE2API_CONCURRENCY=2$/d' "$APP_DIR/.env"   # czg's limit; now set in the unit and the panel
    chmod 600 "$APP_DIR/.env"
    install -d "$APP_DIR/data"

    local tag
    tag="$(latest_tag)"
    [ -n "$tag" ] || die "couldn't reach GitHub to find the newest release"
    say "Installing muse2api $tag"
    deploy "$tag"
    systemctl enable -q muse2api
    link_chatgpt2api "$(env_value MUSE2API_KEY)"
    say "Done. The Muse service runs on 127.0.0.1:$PORT (not exposed)."
    echo "    Manage accounts, proxies and limits in the panel under Muse Pool."
    do_status
}

do_update() {
    [ -d "$APP_DIR/.git" ] || die "not installed; run: sudo bash $0"
    if [ "$(git -C "$APP_DIR" remote get-url origin)" != "$REPO_URL" ]; then
        do_install   # still czg: switch over
        return
    fi
    local before tag
    before="$(git -C "$APP_DIR" describe --tags --always)"
    tag="$(latest_tag)"
    [ -n "$tag" ] || die "couldn't reach GitHub to find the newest release"
    need_python
    choose_browser
    if [ "$tag" = "$before" ] && cmp -s "$HERE/muse_guard.py" "$ADDON_DIR/muse_guard.py" \
        && grep -qxF "Environment=MUSE2API_CHROMIUM=$BROWSER" "$UNIT" && systemctl is-active -q muse2api; then
        say "Already on the newest release ($tag); the service was not restarted"
        return
    fi
    say "Updating muse2api $before -> $tag"
    deploy "$tag"
    say "Done ($tag). Muse jobs that were running were interrupted by the restart."
}

do_status() {
    local key guard; key="$(env_value MUSE2API_KEY)"
    guard="$(curl -fsS --max-time 5 -H "Authorization: Bearer $key" "http://127.0.0.1:$PORT/admin/guard" 2>/dev/null || true)"
    echo "version: $(git -C "$APP_DIR" describe --tags --always 2>/dev/null || echo 'not installed') ($(git -C "$APP_DIR" remote get-url origin 2>/dev/null || true))"
    echo "service: $(systemctl is-active muse2api 2>/dev/null || true)"
    echo "worker:  $(sed -n 's/^Environment=MUSE2API_RUST_WORKER_BIN=//p' "$UNIT" 2>/dev/null | sed 's/^$/built-in Python version/')"
    echo "browser: $(sed -n 's/^Environment=MUSE2API_CHROMIUM=//p' "$UNIT" 2>/dev/null)"
    echo "limits:  ${guard:-not available}"
    echo "memory:  $(systemctl show muse2api -p MemoryCurrent --value 2>/dev/null | awk '{ if ($1 ~ /^[0-9]+$/) printf "%.0f MB", $1/1048576; else print $1 }')"
    echo "api key: $key"
    echo "kept:    old browser versions in $BROWSER_DIR, backups in $APP_DIR/data/backup-* (safe to delete by hand)"
}

case "${1:-install}" in
    install) do_install ;;
    update) do_update ;;
    status) do_status ;;
    *) die "usage: $0 [install|update|status]" ;;
esac
