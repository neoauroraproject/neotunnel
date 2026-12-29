#!/usr/bin/env bash
# The connectivity tester (scout) on a real kernel. Two "servers" joined by
# a veth link: hub stands in for the Iran server, edge for the registered
# foreign peer. After pairing, scout runs between them under two path
# conditions:
#   open    nothing is filtered: most methods pass both ways.
#   access  the "Iran access" case: ICMP and the raw tunnelling protocols
#           (GRE, IPIP, 6in4, ESP) are dropped from hub to edge, but TCP and
#           UDP still pass. scout must mark ICMP/GRE/IPIP as not getting
#           through, keep the TCP/UDP methods, and still name a TCP tunnel
#           to build — the whole point of judging by real bytes, not ping.
#
# Needs root, iproute2, nftables.  Usage: sudo test/scout.sh ./neotunnel
set -euo pipefail

BIN=$(realpath "${1:?usage: scout.sh <neotunnel binary>}")
WORK=$(mktemp -d)
HUB=nt-sc-hub EDGE=nt-sc-edge
HUB_IP=192.0.2.1 EDGE_IP=192.0.2.2
PANEL_PORT=34571 PANEL_PASS=scout-password-123

pass() { printf '\033[32mPASS\033[0m %s\n' "$*"; }
fail() {
  printf '\033[31mFAIL\033[0m %s\n' "$*"
  echo "--- hub daemon log";  tail -n 30 "$WORK/hub.log"  2>/dev/null || true
  echo "--- edge daemon log"; tail -n 30 "$WORK/edge.log" 2>/dev/null || true
  echo "--- last scout output"; cat "$WORK/scout.out" 2>/dev/null || true
  exit 1
}
in_hub()  { ip netns exec $HUB  env NEOTUNNEL_DIR=$WORK/hub  NO_COLOR=1 "$BIN" "$@"; }
in_edge() { ip netns exec $EDGE env NEOTUNNEL_DIR=$WORK/edge NO_COLOR=1 "$BIN" "$@"; }

cleanup() {
  set +e
  [ -f "$WORK/hub.pid" ]  && kill "$(cat "$WORK/hub.pid")"  2>/dev/null
  [ -f "$WORK/edge.pid" ] && kill "$(cat "$WORK/edge.pid")" 2>/dev/null
  for ns in $HUB $EDGE; do ip netns del $ns 2>/dev/null; done
  rm -rf "$WORK"
}
trap cleanup EXIT

for m in ip_gre sit ipip tun esp4 xfrm_user; do modprobe $m 2>/dev/null || true; done

ip netns add $HUB; ip netns add $EDGE
ip link add veth-hub netns $HUB type veth peer name veth-edge netns $EDGE
ip -n $HUB  addr add $HUB_IP/24  dev veth-hub
ip -n $EDGE addr add $EDGE_IP/24 dev veth-edge
for ns in $HUB $EDGE; do
  ip -n $ns link set lo up
  for dev in $(ip -n $ns -o link show type veth | awk -F': ' '{print $2}' | cut -d@ -f1); do ip -n $ns link set "$dev" up; done
done

in_hub  node --name hub  --address $HUB_IP  >/dev/null
in_edge node --name edge --address $EDGE_IP >/dev/null
in_hub panel setup --port $PANEL_PORT --password $PANEL_PASS >/dev/null || fail "panel setup"
ip netns exec $HUB  env NEOTUNNEL_DIR=$WORK/hub  "$BIN" daemon >"$WORK/hub.log"  2>&1 & echo $! > "$WORK/hub.pid"
ip netns exec $EDGE env NEOTUNNEL_DIR=$WORK/edge "$BIN" daemon >"$WORK/edge.log" 2>&1 & echo $! > "$WORK/edge.pid"
sleep 2

# Pair the two servers (a 6to4 quick tunnel is enough to establish pairing).
out=$(in_hub quick edge --address $EDGE_IP)
key=$(grep -o "NT1\.[^']*" <<<"$out" | head -1)
[ -n "$key" ] || fail "no setup key printed"
in_edge apply "$key" >/dev/null
for i in $(seq 20); do in_hub peer list | grep -q "edge.*in sync" && break; sleep 1; done
in_hub peer list | grep -q "edge.*in sync" || fail "peer did not pair"
pass "hub and edge paired"

run_scout() { in_hub scout edge --per 500ms --size 400 > "$WORK/scout.out" 2>&1 || true; cat "$WORK/scout.out"; }
grade_of() { # method name -> the grade word on its row
  grep -E "^  $1 " "$WORK/scout.out" | head -1
}

# --- Scenario 1: nothing filtered ---
echo "== open path =="
run_scout
grep -q "best path that a tunnel can carry" "$WORK/scout.out" || fail "open: no usable path found"
for mth in tcp-plain tcp-tls-sni udp-dns; do
  grade_of "$mth" | grep -Eq "stable|usable" || fail "open: $mth did not pass ($(grade_of "$mth"))"
done
grade_of icmp | grep -Eq "stable|usable" || fail "open: icmp (real payload) did not pass"
grade_of gre  | grep -Eq "stable|usable" || fail "open: gre did not pass"
pass "open path: TCP, UDP, ICMP-with-payload and GRE all pass; a tunnel is recommended"

# --- Scenario 2: the "Iran access" case ---
# The filtering is on the PATH, so it is applied at hub's egress: the packets
# never reach edge. (Dropping at edge's input would not do — the responder's
# packet socket taps the wire before the firewall, as it must to see probes
# a stateful firewall would otherwise answer or reset.)
echo "== Iran-access path (ICMP + raw tunnelling protocols dropped, TCP/UDP kept) =="
ip netns exec $HUB nft -f - <<NFT || fail "nft: install Iran-access filter"
table inet access {
  chain output {
    type filter hook output priority -300; policy accept;
    ip daddr $EDGE_IP icmp type echo-request drop
    ip daddr $EDGE_IP meta l4proto { 4, 41, 47, 50 } drop
  }
}
NFT
run_scout
grep -q "best path that a tunnel can carry" "$WORK/scout.out" || fail "access: no usable TCP path found (the tester should still find one)"
for mth in tcp-plain tcp-tls-sni; do
  grade_of "$mth" | grep -Eq "stable|usable" || fail "access: $mth should still pass ($(grade_of "$mth"))"
done
for mth in icmp gre ipip 6in4; do
  grade_of "$mth" | grep -Eq "nothing" || fail "access: $mth should be dead but shows: $(grade_of "$mth")"
done
best=$(grep "best path that a tunnel can carry" "$WORK/scout.out" | grep -o "tcp[a-z-]*\|tlsmux\|tcpmux\|udp[a-z-]*")
pass "Iran-access: ICMP/GRE/IPIP/6in4 dead, TCP still passes, recommended path = ${best:-a TCP method}"
ip netns exec $HUB nft delete table inet access

# --- Scenario 3: a server that is not in NeoTunnel, from the panel ---
# The panel hands out one command; whoever runs it late must still be found,
# and the test must go on by itself.
echo "== a bare IP through the panel =="
ip -n $EDGE addr add 192.0.2.3/24 dev veth-edge
base=https://127.0.0.1:$PANEL_PORT jar=$WORK/jar
api() { ip netns exec $HUB curl -sk -b "$jar" -c "$jar" -H 'Content-Type: application/json' -H 'X-NeoTunnel: 1' "$@"; }
root=$(NO_COLOR=1 in_hub panel info | grep -o "https://[^ ]*" | head -1 | sed -E 's#https://[^/]+##; s#/$##')
api -X POST "$base$root/api/login" -d "{\"user\":\"admin\",\"password\":\"$PANEL_PASS\"}" > "$WORK/scout.out"
api -X POST "$base$root/api/scout" -d '{"target":"127.0.0.1"}' >/dev/null; sleep 1
api "$base$root/api/scout" > "$WORK/scout.out"; grep -q "not another server" "$WORK/scout.out" || fail "a loopback target was accepted"
api -X POST "$base$root/api/scout" -d '{"target":"192.0.2.3","per_ms":500}' >/dev/null
for i in $(seq 20); do api "$base$root/api/scout" > "$WORK/scout.out"; grep -q '"phase":"waiting"' "$WORK/scout.out" && break; sleep 0.3; done
code=$(grep -o 'SC1\.[A-Za-z0-9_-]*' "$WORK/scout.out" | head -1)
[ -n "$code" ] || fail "the panel gave no command for a bare IP"
sleep 2
in_edge scout post --code "$code" >"$WORK/post.out" 2>&1 &
for i in $(seq 40); do api "$base$root/api/scout" > "$WORK/scout.out"; grep -q '"running":false' "$WORK/scout.out" && break; sleep 0.5; done
grep -q '"best":"tcp' "$WORK/scout.out" || fail "bare IP: no result"
# 192.0.2.3 is edge's second address: replies must leave from it.
for mth in udp-dns faketcp gre; do python3 -c 'import json,sys; m={x["name"]:x for x in json.load(open(sys.argv[1]))["result"]["methods"]}[sys.argv[2]]; sys.exit(m["grade"]<3)' "$WORK/scout.out" $mth || fail "bare IP: $mth to a second address does not come back"; done
grep -q '"tallied":true' "$WORK/scout.out" || fail "bare IP: the far count was not read in-band"
wait $! || fail "the responder did not end by itself"
pass "bare IP: command handed out, responder noticed, result with the far server's count"

echo
pass "scout e2e complete"
