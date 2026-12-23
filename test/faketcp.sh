#!/usr/bin/env bash
# FakeTCP over a path like a real one: hub - router - edge, 80 ms of round
# trip, and on the router one of (all, each in its own run, without args):
#   strict  a stateful firewall that drops TCP it finds invalid
#   mtu     links of 1340 bytes, without the ICMP that would say so
#   stall   large packets dropped: pings pass, traffic doesn't
# Real data must pass in the first two; in the third the panel must say it
# doesn't. Needs what e2e.sh does.  Usage: faketcp.sh ./neotunnel [kind]
set -euo pipefail
BIN=$(realpath "${1:?usage: faketcp.sh <neotunnel binary> [strict|mtu|stall]}")
if [ -z "${2:-}" ]; then
  for k in strict mtu stall; do "$0" "$BIN" $k; done
  exit
fi
KIND=$2 WORK=$(mktemp -d) H=ftc-$2-h E=ftc-$2-e R=ftc-$2-r HI=192.0.2.1 EI=198.51.100.2 PASS=e2e-password-123
pass() { printf '\033[32mPASS\033[0m %s\n' "$*"; }
fail() { printf '\033[31mFAIL\033[0m %s\n' "$*"; tail -n 30 "$WORK"/*.log; exit 1; }
in_hub()  { ip netns exec $H env NEOTUNNEL_DIR=$WORK/hub  NO_COLOR=1 "$BIN" "$@"; }
in_edge() { ip netns exec $E env NEOTUNNEL_DIR=$WORK/edge NO_COLOR=1 "$BIN" "$@"; }
startd()  { ip netns exec $1 env NEOTUNNEL_DIR=$WORK/$2 "$BIN" daemon >>"$WORK/$2.log" 2>&1 & echo $! > "$WORK/$2.pid"; }
cleanup() {
  set +e
  kill $(cat "$WORK"/*.pid) 2>/dev/null
  for n in $H $E $R; do ip netns del $n 2>/dev/null; done
  rm -rf "$WORK"
}
trap cleanup EXIT
for m in sch_netem nf_conntrack nft_ct ip_gre sit tun; do modprobe $m 2>/dev/null || true; done

for n in $H $E $R; do ip netns add $n; ip -n $n link set lo up; done
ip link add h0 netns $H type veth peer name rh netns $R
ip link add e0 netns $E type veth peer name re netns $R
ip -n $H addr add $HI/24 dev h0; ip -n $R addr add 192.0.2.254/24 dev rh
ip -n $E addr add $EI/24 dev e0; ip -n $R addr add 198.51.100.254/24 dev re
ip -n $H link set h0 up; ip -n $E link set e0 up; ip -n $R link set rh up; ip -n $R link set re up
ip -n $H route add default via 192.0.2.254; ip -n $E route add default via 198.51.100.254
ip netns exec $R sysctl -qw net.ipv4.ip_forward=1
for d in rh re; do ip netns exec $R tc qdisc add dev $d root netem delay 40ms limit 100000; done
case $KIND in
strict) # before any connection, or it can't check the TCP window
  ip netns exec $R nft -f - <<'NFT'
table ip fw {
  chain f { type filter hook forward priority 0; policy accept; ct state invalid counter drop; }
}
NFT
  ;;
mtu)
  ip -n $R link set re mtu 1340; ip -n $E link set e0 mtu 1340
  ip netns exec $R nft -f - <<'NFT'
table ip fw {
  chain o { type filter hook output priority 0; icmp type destination-unreachable icmp code 4 drop; }
  chain f { type filter hook forward priority 0; tcp flags syn tcp option maxseg size set 1300; }
}
NFT
  ;;
esac

in_hub node --name hub --address $HI >/dev/null; in_edge node --name edge --address $EI >/dev/null
in_hub panel setup --port 34567 --password $PASS >/dev/null || fail "panel setup"
startd $H hub; startd $E edge; sleep 1
key=$(in_hub quick edge --address $EI --forward 8080 --proto tcp | grep -o "NT1\.[^']*" | head -1)
in_edge apply "$key" >/dev/null; sleep 2
in_hub tunnel add f1 --kind obfs --peer edge --port 8447 --carrier faketcp >/dev/null || fail "add f1"
kill -HUP "$(cat "$WORK/hub.pid")"
for _ in $(seq 60); do ip -n $E link show nt-f1 >/dev/null 2>&1 && break; sleep 1; done
sleep 8 # the handshake, and the first look for the path's size

if [ $KIND = stall ]; then
  ip netns exec $R nft -f - <<'NFT'
table ip fw {
  chain f { type filter hook forward priority 0; policy accept; tcp dport 8447 meta length > 600 drop; }
}
NFT
fi
# The check the panel makes after creating a tunnel.
jar=$WORK/jar
api() { ip netns exec $H curl -sk -m 110 -b "$jar" -c "$jar" -H 'Content-Type: application/json' -H 'X-NeoTunnel: 1' "$@"; }
purl=$(in_hub panel info | grep -o "https://[^ ]*" | head -1)
base="https://127.0.0.1:34567$(sed -E "s,https://[^/]+(/[^/]+)/.*,\1," <<<"$purl")"
api -d "{\"user\":\"admin\",\"password\":\"$PASS\"}" "$base/api/login" >/dev/null
out=$(api -X POST "$base/api/tunnels/f1/traffic")
echo "$KIND: $out"
if [ $KIND = stall ]; then
  grep -q "traffic stops: pings pass" <<<"$out" || fail "a path that cuts traffic off was not told apart"
  pass "stall: the panel says pings pass and traffic doesn't"
  exit
fi
python3 - "$out" <<'PY' || fail "$KIND: under 20 Mbit/s through FakeTCP"
import json, sys
r = json.loads(sys.argv[1])
sys.exit(0 if min(r["up_bps"], r["down_bps"]) > 20e6 else 1)
PY
if [ $KIND = strict ]; then
  ip netns exec $R nft list table ip fw | grep -q "packets 0 " || { ip netns exec $R nft list table ip fw; fail "the firewall dropped segments as invalid"; }
fi
pass "$KIND: real traffic passes through FakeTCP"
