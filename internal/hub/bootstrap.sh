#!/bin/sh
set -eu

if [ "$#" -ne 4 ] || [ "$(id -u)" -ne 0 ]; then
    echo "Run the complete command shown in the Hub as root." >&2
    exit 1
fi

action=$1
hub=$2
node=$3
ticket=$4

set --
case "$action" in
    install-caddy|uninstall-caddy) action=${action%-caddy}; set -- --caddy ;;
    install|uninstall) ;;
    *) echo "Unknown agent action." >&2; exit 1 ;;
esac

case "$(uname -s):$(uname -m)" in
    Linux:x86_64) arch=amd64 ;;
    Linux:aarch64|Linux:arm64) arch=arm64 ;;
    *) echo "This Agent requires Linux amd64 or arm64." >&2; exit 1 ;;
esac

tmp=$(mktemp -d)
trap 'rm -f "$tmp/sing-box-monitor" "$tmp/sing-box-monitor.sha256"; rmdir "$tmp"' EXIT
base="$hub/download/$arch"
curl -fsS "$base/sing-box-monitor" -o "$tmp/sing-box-monitor"
curl -fsS "$base/sing-box-monitor.sha256" -o "$tmp/sing-box-monitor.sha256"
(cd "$tmp" && sha256sum -c sing-box-monitor.sha256)
chmod 0700 "$tmp/sing-box-monitor"
"$tmp/sing-box-monitor" agent "$action" --hub "$hub" --node "$node" --ticket "$ticket" "$@"
