#!/bin/sh
set -eu

host=${1:?usage: deploy.sh HOST APP}
app=${2:?usage: deploy.sh HOST APP}
version=$(cat dist/abcli/version.txt)
case "$version" in
    ''|[!a-zA-Z0-9]*|*[!a-zA-Z0-9._-]*|*-dirty)
        printf 'Build a clean CLI release before publishing.\n' >&2
        exit 1
        ;;
esac

quote() {
    printf "'"
    printf '%s' "$1" | sed "s/'/'\\\\''/g"
    printf "'"
}

local_stage=$(mktemp -d "${TMPDIR:-/tmp}/angelbase-cli-deploy.XXXXXX")
remote_stage=
cleanup() {
    if [ -n "$remote_stage" ]; then
        ssh "$host" "rm -rf $(quote "$remote_stage")" || true
    fi
    rm -rf "$local_stage"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

# Match the other deploy targets' FreeBSD-compatible archive format.
python3 - "$local_stage/cli.tgz" <<'PY'
from pathlib import Path
import sys
import tarfile

with tarfile.open(sys.argv[1], "w:gz", format=tarfile.GNU_FORMAT) as archive:
    archive.add("deploy/cli/install.sh", arcname="site/install.sh")
    archive.add("dist/abcli/version.txt", arcname="version.txt")
    files = ["SHA256SUMS"]
    files.extend(
        f"abcli-{os}-{arch}" + (".exe" if os == "windows" else "")
        for os in ("darwin", "freebsd", "linux", "windows")
        for arch in ("amd64", "arm64")
    )
    for name in files:
        archive.add(Path("dist/abcli", name), arcname=f"site/abcli/{name}")
PY

remote_stage=$(ssh "$host" 'mktemp -d /tmp/angelbase-cli-deploy.XXXXXX')
scp -q "$local_stage/cli.tgz" deploy/cli/publish.sh "$host:$remote_stage/"
ssh "$host" "sudo lockf -t 60 $(quote "$app/data/.cli-publish.lock") sh $(quote "$remote_stage/publish.sh") $(quote "$remote_stage/cli.tgz") $(quote "$app")"
