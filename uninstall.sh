#!/usr/bin/env bash
# Removes NeoTunnel completely: service, tunnels, forwarding rules, kernel
# tuning, configuration and the program.
#
#   curl -fsSL https://raw.githubusercontent.com/neoauroraproject/neotunnel/main/uninstall.sh | sudo bash
#
# Add "-s -- --keep-config" to keep /etc/neotunnel (keys, tunnels, panel).
# Add "-s -- --instance NAME" to remove only the named instance NAME
# (installed with install.sh --instance NAME); the default NeoTunnel and
# every other instance stay exactly as they are.
set -euo pipefail

KEEP=0 INSTANCE=""
while [ $# -gt 0 ]; do
  case "$1" in
    --keep-config) KEEP=1 ;;
    --instance) INSTANCE="${2:-}"; shift ;;
    --instance=*) INSTANCE="${1#--instance=}" ;;
    *) ;; # older callers pass other words; they were always ignored
  esac
  shift
done
[ "$INSTANCE" = "default" ] && INSTANCE=""
[ "$(id -u)" -eq 0 ] || { echo "run as root: ... | sudo bash" >&2; exit 1; }

if [ -n "$INSTANCE" ]; then
  # A named instance: only its own program, unit, state and kernel objects.
  printf '%s' "$INSTANCE" | grep -Eq '^[a-z][a-z0-9]{0,11}$' || { echo "invalid instance name '$INSTANCE'" >&2; exit 2; }
  BIN="/usr/local/bin/neotunnel-$INSTANCE"
  if [ -x "$BIN" ]; then
    if [ "$KEEP" = 1 ]; then
      "$BIN" --instance "$INSTANCE" uninstall -y --keep-config || true
    else
      "$BIN" --instance "$INSTANCE" uninstall -y || true
    fi
  else
    echo "NeoTunnel instance $INSTANCE has no program at $BIN; removing its unit only." >&2
    systemctl disable --now "neotunnel-$INSTANCE" 2>/dev/null || true
    rm -f "/etc/systemd/system/neotunnel-$INSTANCE.service"
    systemctl daemon-reload 2>/dev/null || true
    [ "$KEEP" = 1 ] || rm -rf "/etc/neotunnel-$INSTANCE" "/run/neotunnel-$INSTANCE" "/etc/sysctl.d/90-neotunnel-$INSTANCE.conf" "/etc/modules-load.d/neotunnel-$INSTANCE.conf"
  fi
  rm -f "$BIN" "$BIN.previous"
  echo "NeoTunnel instance $INSTANCE removed."
  [ "$KEEP" = 1 ] && echo "Configuration kept in /etc/neotunnel-$INSTANCE."
  exit 0
fi

if [ -x /usr/local/bin/neotunnel ]; then
  if [ "$KEEP" = 1 ]; then
    /usr/local/bin/neotunnel uninstall -y --keep-config || true
  else
    /usr/local/bin/neotunnel uninstall -y || true
  fi
else
  systemctl disable --now neotunnel 2>/dev/null || true
  rm -f /etc/systemd/system/neotunnel.service
  systemctl daemon-reload 2>/dev/null || true
  command -v nft >/dev/null && { nft delete table inet neotunnel 2>/dev/null; nft delete table inet neotunnel_ipsec 2>/dev/null; } || true
  while ip rule del pref 7700 2>/dev/null; do :; done
  while ip -6 rule del pref 7700 2>/dev/null; do :; done
  for l in $(ip -o link show 2>/dev/null | awk -F': ' '$2 ~ /^ntx?-/ {print $2}' | cut -d@ -f1); do ip link del "$l" 2>/dev/null || true; done
  [ "$KEEP" = 1 ] || rm -rf /etc/neotunnel /etc/sysctl.d/90-neotunnel.conf /etc/modules-load.d/neotunnel.conf
fi
rm -f /usr/local/bin/neotunnel
echo "NeoTunnel removed."
[ "$KEEP" = 1 ] && echo "Configuration kept in /etc/neotunnel."
exit 0
