#!/usr/bin/env bash
# Checks used by .github/workflows/muse-installer.yml, on a throwaway machine only.
set -euo pipefail
URL=http://127.0.0.1:18610
KEY="$(sudo sed -n 's/^MUSE2API_KEY=//p' /opt/muse2api/.env)"
api() { local method="$1" path="$2"; shift 2; curl -fsS --max-time 60 -X "$method" -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" "$@" "$URL$path"; }
fail() { echo "FAILED: $*" >&2; exit 1; }
ok() { echo "ok: $*"; }
labels() { api GET /admin/accounts | jq -r '[.accounts[].label] | sort | join(",")'; }
memory() { echo $(($(systemctl show muse2api -p MemoryCurrent --value) / 1048576)); }

case "$1" in
    czg-accounts)
        for name in one two; do
            api POST /admin/accounts -d "{\"label\":\"$name\",\"cookies\":{\"hatch_sess\":\"fake-$name\",\"hatch_vml\":\"fake-$name\",\"hatch_native_auth_device\":\"fake-$name\"}}" >/dev/null
        done
        api GET /admin/accounts | jq -c '[.accounts[] | {id, "label": .label}] | sort_by(.label)' > /tmp/accounts-before
        echo "$KEY" > /tmp/key-before
        cat /tmp/accounts-before
        ;;
    czg-restored)
        curl -fsS --retry 30 --retry-delay 1 --retry-all-errors "$URL/healthz" >/dev/null || fail "czg isn't running again"
        [[ "$(sudo git -C /opt/muse2api remote get-url origin)" == *czg86389-hub* ]] || fail "not back on czg's code"
        [ "$(labels)" = "one,two" ] || fail "accounts: $(labels)"
        ok "czg runs again with both accounts"
        ;;
    switched)
        [[ "$(sudo git -C /opt/muse2api remote get-url origin)" == *HadesDev99* ]] || fail "wrong code"
        [ "$(api GET /admin/accounts | jq -c '[.accounts[] | {id, "label": .label}] | sort_by(.label)')" = "$(cat /tmp/accounts-before)" ] || fail "accounts changed"
        [ "$KEY" = "$(cat /tmp/key-before)" ] || fail "the key changed"
        sudo grep -qx "MUSE_API_KEY=$KEY" /opt/chatgpt2api/chatgpt2api.env || fail "chatgpt2api isn't linked"
        guard="$(api GET /admin/guard)"
        [ "$(jq -r .error <<<"$guard")" = "" ] || fail "guard: $guard"
        [ "$(jq -r .slots_supported <<<"$guard")" = true ] || fail "slots: $guard"
        [ "$(jq -r .free_memory_mb <<<"$guard")" -gt 700 ] || fail "memory reading: $guard"
        [ "$(jq -r .free_memory_mb <<<"$guard")" -lt 1900 ] || fail "the service's memory cap isn't seen: $guard"
        api GET /admin/status | jq -e '.rust_worker and .transport == "auto" and (.browser_running | not)' >/dev/null || fail "worker or browser state"
        [ "$(systemctl show muse2api -p MemoryMax --value)" = $((1800 * 1048576)) ] || fail "memory cap"
        [ "$(systemctl show muse2api -p OOMPolicy --value)" = continue ] || fail "OOM policy"
        [ -z "$(sudo ss -ltnH | awk '$4 ~ /:(18610|18619|19210)$/ && $4 !~ /^127\./')" ] || fail "a port is open to the network"
        ls -d /opt/muse2api/data/backup-*/ >/dev/null || fail "no backup"
        ok "HadesDev99 $(sudo git -C /opt/muse2api describe --tags), both accounts kept, idle memory $(memory) MB"
        ;;
    browser)
        browser="$(sed -n 's/^Environment=MUSE2API_CHROMIUM=//p' /etc/systemd/system/muse2api.service)"
        want=muse-browser; process=chrome-headless-shell
        if [ "${2:-}" = full ]; then want=full-browser; process=/opt/google/chrome/chrome; fi
        [ "$browser" = "/opt/muse2api-browser/$want" ] || fail "wrong browser: $browser"
        session="$(api POST /admin/guided-login/start -d '{"label":"ci"}' | jq -r .session_id)"
        for _ in $(seq 1 30); do
            state="$(api GET "/admin/guided-login/status/$session" | jq -r .status)"
            [ "$state" != starting ] && break; sleep 1
        done
        [ "$state" = waiting_login ] || fail "sign-in window: $state $(api GET "/admin/guided-login/status/$session")"
        sleep 8
        ok "sign-in window open, $(pgrep -c -f "$process") browser processes, memory $(memory) MB"
        # Regular Chrome sets its own value; the slim one keeps ours.
        if [ "$want" = muse-browser ]; then
            [ "$(cat "/proc/$(pgrep -f -o "$process.*remote-debugging")/oom_score_adj")" -ge 900 ] || fail "Chrome isn't first in line when memory runs out"
            [ "$(systemctl show muse2api -p NoNewPrivileges --value)" = yes ] || fail "service isn't locked down"
        fi
        [ "$(api GET /admin/guard | jq .pages_in_use)" = 1 ] || fail "page not counted"
        account="$(jq -r '.[0].id' /tmp/accounts-before)"
        code="$(curl -s -o /tmp/refused -w '%{http_code}' -X POST -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" -d '{}' "$URL/admin/accounts/$account/open-browser")"
        { [ "$code" = 400 ] && grep -q "busy" /tmp/refused; } || fail "a second page was allowed: $code $(cat /tmp/refused)"
        api POST "/admin/guided-login/cancel/$session" >/dev/null; sleep 4
        ! pgrep -f "$process" >/dev/null || fail "browser still running after closing"
        api PUT /admin/guard -d '{"min_free_mb":60000}' >/dev/null
        code="$(curl -s -o /tmp/refused -w '%{http_code}' -X POST -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" -d '{}' "$URL/admin/guided-login/start")"
        { [ "$code" = 400 ] && grep -q "memory left" /tmp/refused; } || fail "opened a page without enough memory: $code"
        api PUT /admin/guard -d '{"min_free_mb":700}' >/dev/null
        ok "second page and low memory refused, browser closed, memory back to $(memory) MB"
        ;;
esac
