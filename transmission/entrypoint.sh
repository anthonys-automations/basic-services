#!/bin/sh
# The deployment mounts managed settings and the Dante template read-only.
set -eu

# All paths follow the host AppArmor profile "transmission-daemon" (Ubuntu
# apparmor package), which attaches to /usr/bin/transmission-daemon inside the
# container too. It only allows writes under these two trees.
BASE=/var/lib/transmission-daemon
CONFIG_DIR=$BASE/.config/transmission-daemon
MANAGED=/etc/transmission-daemon/settings.json

mkdir -p "$BASE/downloads/complete" "$BASE/downloads/incomplete" "$CONFIG_DIR/tmp"

# The managed keys win on every start; every other key keeps what was saved
# from the web UI. Transmission rewrites settings.json on exit.
if [ -s "$CONFIG_DIR/settings.json" ]; then
  jq -s '.[0] * .[1]' "$CONFIG_DIR/settings.json" "$MANAGED" > "$CONFIG_DIR/settings.json.tmp"
else
  cp "$MANAGED" "$CONFIG_DIR/settings.json.tmp"
fi
mv "$CONFIG_DIR/settings.json.tmp" "$CONFIG_DIR/settings.json"

# SOCKS5_PROXY / SOCKS5_UDP are host:port, or [addr]:port for IPv6 literals;
# dante.conf wants the host (unbracketed) and the port apart. A hostname is
# resolved once here: libdsocks would otherwise resolve it for every proxied
# connect, synchronously in the calling thread (with ndots:5, several DNS
# round trips each), which stalls transmission's event loop under load.
# Falls back to the name if it does not resolve.
host() {
  h=${1%:*}; h=${h#\[}; h=${h%\]}
  case $h in
    *:* | *[0-9].[0-9]*[0-9]) echo "$h" ;;   # already an address
    *) if [ -n "${CLUSTER_DNS:-}" ]; then
         # The pod's resolver may be Tor's DNSPort, which can't resolve
         # cluster names: ask cluster DNS for the proxies explicitly.
         a=$(nslookup "$h" "$CLUSTER_DNS" 2>/dev/null |
             awk '/^Name:/ { n = 1 } n && /^Address/ { print $NF; exit }')
       else
         a=$(getent ahosts "$h" | awk 'NR == 1 { print $1 }')
       fi
       echo "${a:-$h}" ;;
  esac
}
port() { echo "${1##*:}"; }
sed -e "s|@TCP_HOST@|$(host "$SOCKS5_PROXY")|g" -e "s|@TCP_PORT@|$(port "$SOCKS5_PROXY")|g" \
    -e "s|@UDP_HOST@|$(host "$SOCKS5_UDP")|g" -e "s|@UDP_PORT@|$(port "$SOCKS5_UDP")|g" \
    /etc/transmission-daemon/dante.conf > "$CONFIG_DIR/tmp/dante.conf"

# Only the daemon is socksified, not this script.
export SOCKS_CONF="$CONFIG_DIR/tmp/dante.conf"
# dante's lock file (mkstemp $TMPDIR/yaccenv-client-*): the profile denies /tmp.
export TMPDIR="$CONFIG_DIR/tmp"
# No implicit direct routes: whatever dante.conf does not route is refused.
export SOCKS_AUTOADD_LANROUTES=no
export SOCKS_DIRECTROUTE_FALLBACK=no
unset ALL_PROXY all_proxy
exec env LD_PRELOAD="${DSOCKS_LIB:-/usr/lib/libdsocks.so}" \
  transmission-daemon --foreground --config-dir "$CONFIG_DIR" \
  --log-level="${TRANSMISSION_LOG_LEVEL:-info}"
