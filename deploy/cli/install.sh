#!/bin/sh
set -eu

fail() {
    printf 'abcli installer: %s\n' "$*" >&2
    exit 1
}

quiet=
case "${1-}" in
    --help|-h)
        printf 'Usage: sh install.sh [--quiet]\n\nInstalls the latest abcli for this platform after checking its SHA-256 checksum.\nSet ABCLI_INSTALL_DIR to install somewhere other than ~/.local/bin.\n--quiet prints only errors and the final line.\n'
        exit 0
        ;;
    --quiet|-q) quiet=1; shift ;;
esac
[ "$#" -eq 0 ] || fail 'Usage: sh install.sh [--quiet]'

# step prints a stage of the install; detail prints a line under it.
step() {
    [ -n "$quiet" ] || printf '==> %s\n' "$*"
}
detail() {
    [ -n "$quiet" ] || printf '    %s\n' "$*"
}
size() {
    wc -c < "$1" | awk '{ b = $1; if (b >= 1048576) printf "%.1f MB", b / 1048576; else if (b >= 1024) printf "%.1f KB", b / 1024; else printf "%d bytes", b }'
}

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

# download fetches $1 into $2. Pass "progress" as $3 to show a progress bar in a terminal.
download() {
    show=
    if [ "${3-}" = progress ] && [ -z "$quiet" ] && [ -t 2 ]; then
        show=1
    fi
    if command -v curl >/dev/null 2>&1; then
        if [ -n "$show" ]; then
            curl -fSL --progress-bar --proto '=https' --proto-redir '=https' --output "$2" "$1"
        else
            curl -fSsL --proto '=https' --proto-redir '=https' --output "$2" "$1"
        fi
    elif command -v fetch >/dev/null 2>&1; then
        if [ -n "$show" ]; then
            fetch -o "$2" "$1"
        else
            fetch -q -o "$2" "$1"
        fi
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
step "Installing the latest abcli for $os/$arch"
for attempt in 1 2; do
    step "Downloading checksums"
    detail "$base/SHA256SUMS"
    download "$base/SHA256SUMS" "$work/SHA256SUMS"
    expected=$(awk -v name="$binary" '
        $2 == name && length($1) == 64 && $1 !~ /[^[:xdigit:]]/ { print tolower($1); matches++ }
        END { if (matches != 1) exit 1 }
    ' "$work/SHA256SUMS") || fail "No unique checksum for $binary."
    step "Downloading $binary"
    detail "$base/$binary"
    download "$base/$binary" "$work/$binary" progress
    detail "Downloaded $(size "$work/$binary")"
    step "Verifying the SHA-256 checksum"
    actual=$(sha256_file "$work/$binary")
    if [ "$actual" = "$expected" ]; then
        detail "OK $actual"
        break
    fi
    [ "$attempt" -eq 1 ] || fail "Checksum mismatch for $binary: expected $expected, got $actual."
    detail "The checksum didn't match. A new release may have been published during the download, so trying again."
done

install_dir=${ABCLI_INSTALL_DIR:-"${HOME:?HOME is required}/.local/bin"}
case "$install_dir" in
    /*) ;;
    *) fail 'ABCLI_INSTALL_DIR must be an absolute path.' ;;
esac
step "Installing to $install_dir/abcli"
mkdir -p "$install_dir"
[ ! -d "$install_dir/abcli" ] || fail "$install_dir/abcli is a directory."
if [ -x "$install_dir/abcli" ]; then
    previous=$("$install_dir/abcli" --version 2>/dev/null) || previous="an unknown version"
    detail "Replacing abcli $previous"
fi
staged=$(mktemp "$install_dir/.abcli.XXXXXX")
install -m 0755 "$work/$binary" "$staged"
mv -f "$staged" "$install_dir/abcli"
staged=
version=$("$install_dir/abcli" --version 2>/dev/null) || version=
printf 'Installed abcli%s at %s/abcli\n' "${version:+ $version}" "$install_dir"
[ -z "$quiet" ] || exit 0

printf '\nNext steps:\n'
case ":${PATH-}:" in
    *":$install_dir:"*) ;;
    *) printf '  Add %s to your PATH, for example:\n    export PATH="%s:$PATH"\n' "$install_dir" "$install_dir" ;;
esac
if [ -z "${ANGELBASE_API_KEY-}" ]; then
    printf '  Create an API key on your namespace'"'"'s Secrets page and set ANGELBASE_API_KEY.\n'
fi
printf '  Run abcli help to see what it can do, and abcli update to get new releases.\n'
printf '  Docs: https://angelbase.ai.id/docs/api-keys/\n' 
