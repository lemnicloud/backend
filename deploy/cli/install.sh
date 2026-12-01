#!/bin/sh
set -eu

fail() {
    printf 'abcli installer: %s\n' "$*" >&2
    exit 1
}

if [ "${1-}" = "--help" ]; then
    printf 'Usage: sh install.sh\nSet ABCLI_INSTALL_DIR to override the default ~/.local/bin.\n'
    exit 0
fi
[ "$#" -eq 0 ] || fail 'Usage: sh install.sh'

case "$(uname -s)" in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    FreeBSD) os=freebsd ;;
    *) fail 'Use a direct binary download for this operating system.' ;;
esac
case "$(uname -m)" in
    x86_64|amd64) arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) fail 'Only amd64 and arm64 are supported.' ;;
esac

download() {
    if command -v curl >/dev/null 2>&1; then
        curl -fSsL --proto '=https' --proto-redir '=https' --output "$2" "$1"
    elif command -v fetch >/dev/null 2>&1; then
        fetch -q -o "$2" "$1"
    else
        fail 'curl or fetch is required.'
    fi
}

sha256_file() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$1" | awk '{print $1}'
    elif command -v sha256 >/dev/null 2>&1; then
        sha256 -q "$1"
    else
        fail 'A SHA-256 checksum tool is required.'
    fi
}

base=https://angelbase.ai.id/cli/abcli
work=$(mktemp -d "${TMPDIR:-/tmp}/abcli-install.XXXXXX")
staged=
cleanup() {
    if [ -n "$staged" ]; then
        rm -f "$staged"
    fi
    rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

binary=abcli-$os-$arch
for attempt in 1 2; do
    download "$base/SHA256SUMS" "$work/SHA256SUMS"
    expected=$(awk -v name="$binary" '
        $2 == name && length($1) == 64 && $1 !~ /[^[:xdigit:]]/ { print tolower($1); matches++ }
        END { if (matches != 1) exit 1 }
    ' "$work/SHA256SUMS") || fail "No unique checksum for $binary."
    download "$base/$binary" "$work/$binary"
    actual=$(sha256_file "$work/$binary")
    if [ "$actual" = "$expected" ]; then
        break
    fi
    [ "$attempt" -eq 1 ] || fail "Checksum mismatch for $binary."
done

install_dir=${ABCLI_INSTALL_DIR:-"${HOME:?HOME is required}/.local/bin"}
case "$install_dir" in
    /*) ;;
    *) fail 'ABCLI_INSTALL_DIR must be an absolute path.' ;;
esac
mkdir -p "$install_dir"
[ ! -d "$install_dir/abcli" ] || fail "$install_dir/abcli is a directory."
staged=$(mktemp "$install_dir/.abcli.XXXXXX")
install -m 0755 "$work/$binary" "$staged"
mv -f "$staged" "$install_dir/abcli"
staged=
printf 'Installed abcli at %s/abcli\n' "$install_dir"
case ":${PATH-}:" in
    *":$install_dir:"*) ;;
    *) printf 'Add %s to PATH to run abcli by name.\n' "$install_dir" ;;
esac
