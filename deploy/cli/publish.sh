#!/bin/sh
set -eu

archive=${1:?usage: publish.sh ARCHIVE APP}
app=${2:?usage: publish.sh ARCHIVE APP}
case "$app" in
    /) exit 1 ;;
    /*) ;;
    *) exit 1 ;;
esac
www=$app/www
releases=$www/.cli-releases
if [ -e "$www/cli" ] && [ ! -L "$www/cli" ]; then
    printf '%s already exists and is not a release symlink.\n' "$www/cli" >&2
    exit 1
fi
stage=$(mktemp -d "$www/.cli-stage.XXXXXX")
trap 'rm -rf "$stage"' EXIT
trap 'exit 1' HUP INT TERM

tar -xzf "$archive" -C "$stage"
test -s "$stage/site/install.sh"
version=$(cat "$stage/version.txt")
case "$version" in
    ''|[!a-zA-Z0-9]*|*[!a-zA-Z0-9._-]*|*-dirty) exit 1 ;;
esac

test -s "$stage/site/abcli/SHA256SUMS"
count=0
for binary in "$stage/site/abcli"/abcli-*; do
    test -f "$binary"
    count=$((count + 1))
    expected=$(awk -v name="${binary##*/}" '$2 == name {print $1}' "$stage/site/abcli/SHA256SUMS")
    if [ "$(sha256 -q "$binary")" != "$expected" ]; then
        printf 'Checksum mismatch for %s.\n' "${binary##*/}" >&2
        exit 1
    fi
done
test "$count" -eq 8

install -d -m 0755 "$releases"
release=$releases/$version
if [ -e "$release" ]; then
    if ! cmp -s "$release/abcli/SHA256SUMS" "$stage/site/abcli/SHA256SUMS" ||
        ! cmp -s "$release/install.sh" "$stage/site/install.sh"; then
        printf 'Release %s already exists with different files.\n' "$version" >&2
        exit 1
    fi
else
    chmod 0755 "$stage/site" "$stage/site/abcli"
    chmod 0644 "$stage/site/install.sh" "$stage/site/abcli/"*
    mv "$stage/site" "$release"
fi

ln -s ".cli-releases/$version" "$stage/cli"
# FreeBSD mv -h replaces the symlink without following its directory target.
mv -fh "$stage/cli" "$www/cli"
printf 'Published abcli %s to %s/cli\n' "$version" "$www"
