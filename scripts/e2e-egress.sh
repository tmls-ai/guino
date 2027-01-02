#!/usr/bin/env bash
# End-to-end proof of runtime.egress_profile "desktop" on a real Docker.
#
# A network namespace plays the local network: a machine with a private address
# that also answers on the cloud metadata address. Without the profile a sandbox
# reaches both. With it, a sandbox reaches the internet and neither of the two.
#
# Usage: sudo GUINO_E2E_LOCAL_NATIVE=1 scripts/e2e-egress.sh <guino binary>
# For a throwaway Linux machine with its own Docker only: it changes the firewall
# and, while it runs, takes over the route to the metadata address. The firewall
# chains stay; they name a bridge that is removed.
# Requires: bash, docker, curl, jq, ip, iptables, python3.
set -euo pipefail

[ "${GUINO_E2E_LOCAL_NATIVE:-0}" = 1 ] || { echo "FAIL: set GUINO_E2E_LOCAL_NATIVE=1, on a throwaway machine only" >&2; exit 1; }
[ "$(id -u)" = 0 ] || { echo "FAIL: needs root" >&2; exit 1; }
# The chains are one per machine: a real Guino's would be rewritten for the test.
if iptables -S GUINO-EGRESS >/dev/null 2>&1; then echo "FAIL: this machine has the egress rules of a Guino" >&2; exit 1; fi
BIN="$(realpath "${1:?usage: e2e-egress.sh <guino binary>}")"

IMAGE="busybox:latest"
PORT=18084
API="http://127.0.0.1:$PORT/api/v1"
NET="guino-e2e-egress-$$"
NS="guino-lan-$$"
LAN=10.213.77.2
METADATA=169.254.169.254
DIR="$(mktemp -d)"
GUINO_PID=""
LAN_PID=""

# As in a crash: a Guino that is asked to stop removes its sandboxes, and the
# second part needs the one of the first.
stop_guino() {
  if [ -n "$GUINO_PID" ]; then
    kill -KILL "$GUINO_PID" 2>/dev/null || true
    wait "$GUINO_PID" 2>/dev/null || true
  fi
  GUINO_PID=""
}

cleanup() {
  stop_guino
  [ -z "$LAN_PID" ] || kill "$LAN_PID" 2>/dev/null || true
  docker ps -aq --filter "network=$NET" | xargs -r docker rm -f >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
  ip netns del "$NS" 2>/dev/null || true
  rm -rf "${DIR:?}"
}
trap cleanup EXIT

die() { echo "  FAIL: $1" >&2; tail -20 "$DIR/guino.log" >&2 || true; exit 1; }

start_guino() { # <egress profile>
  cat > "$DIR/c.yaml" <<EOF
server:
  host: "127.0.0.1"
  port: $PORT
runtime:
  network_id: "$NET"
  default_network_mode: "bridge"
  allow_unsafe_bridge: true
  platform_override: "linux-native-docker-co-resident"
  egress_profile: "$1"
  sandbox_dns: ["1.1.1.1"]
store:
  path: "$DIR/guino.db"
EOF
  "$BIN" serve --config "$DIR/c.yaml" >"$DIR/guino.log" 2>&1 &
  GUINO_PID=$!
  for _ in $(seq 50); do
    if curl -fsS "$API/health" >/dev/null 2>&1; then return 0; fi
    sleep 0.2
  done
  die "guino with egress_profile $1 did not become healthy"
}

reaches() { # <url>
  local code
  code=$(curl -fsS -H 'Content-Type: application/json' \
    -d "{\"cmd\":[\"wget\",\"-q\",\"-T\",\"4\",\"-O\",\"/dev/null\",\"$1\"]}" \
    "$API/sandboxes/$SB/exec" | jq -r .exit_code) || die "exec failed"
  [ "$code" = 0 ]
}

# One lost packet is no proof that the way is closed.
must_reach() { # <url>
  for _ in 1 2 3; do
    if reaches "$1"; then echo "  PASS: reached $1"; return 0; fi
  done
  die "$1 should be reached: without that this test proves nothing"
}

docker image inspect "$IMAGE" >/dev/null 2>&1 || docker pull -q "$IMAGE" >/dev/null

ip netns add "$NS"
ip link add gl0 type veth peer name eth0 netns "$NS"
ip addr add 10.213.77.1/24 dev gl0
ip link set gl0 up
ip -n "$NS" link set lo up
ip -n "$NS" addr add "$LAN/24" dev eth0
ip -n "$NS" addr add "$METADATA/32" dev lo
ip -n "$NS" link set eth0 up
ip -n "$NS" route add default via 10.213.77.1
ip route add "$METADATA/32" via "$LAN"
mkdir "$DIR/www"
ip netns exec "$NS" python3 -m http.server 8000 --directory "$DIR/www" >/dev/null 2>&1 &
LAN_PID=$!

echo "== without the profile: everything is reached =="
start_guino open
SB=$(curl -fsS -H 'Content-Type: application/json' -d "{\"image\":\"$IMAGE\"}" "$API/sandboxes" | jq -r .id) \
  || die "could not create a sandbox"
for url in http://example.com "http://$LAN:8000/" "http://$METADATA:8000/"; do
  must_reach "$url"
done
stop_guino

echo "== desktop: only the internet is reached, also by a sandbox that was there before =="
start_guino desktop
must_reach http://example.com
for url in "http://$LAN:8000/" "http://$METADATA:8000/"; do
  if reaches "$url"; then die "$url must not be reached"; fi
  curl -fsS -m 4 -o /dev/null "$url" || die "$url is gone, so it proves nothing"
  echo "  PASS: did not reach $url"
done
curl -fsS -X DELETE "$API/sandboxes/$SB" >/dev/null

echo "E2E EGRESS: ALL PASS"
