#!/bin/sh
set -eu

main() {
    action=install
    if [ "${1-}" = --uninstall ]; then
        action=uninstall
        shift
    fi
    if [ "$#" -ne 4 ] || [ "$1" != --server ] || [ "$3" != --token ]; then
        echo "Use the complete command shown in the Hub." >&2
        exit 1
    fi
    hub=$2
    token=$4
    node=${token%%.*}
    ticket=${token#*.}
    if [ "${#node}" -ne 24 ] || [ -z "$ticket" ] || [ "$token" = "$ticket" ]; then
        echo "Invalid Agent token." >&2
        exit 1
    fi
    if [ "$action" = uninstall ]; then
        ticket=$token
    fi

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
    set -- "$tmp/sing-box-monitor" agent "$action" --hub "$hub" --node "$node" --ticket "$ticket"
    if [ "$(id -u)" -ne 0 ]; then
        set -- sudo "$@"
    fi
    "$@"
}

main "$@"
