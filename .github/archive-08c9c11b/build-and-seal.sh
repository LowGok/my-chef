#!/bin/bash
set +x
set -euo pipefail
umask 077

refuse() {
    printf 'Archive preflight refused (%s).\n' "$1" >&2
    exit 1
}

check_runner() {
    [[ "$(uname -s)" == Darwin && "$(uname -m)" == arm64 ]] || refuse macos-arm64
    [[ "${GITHUB_REPOSITORY_ID:-}" == 1454481532 ]] || refuse repository-id
    [[ "${GITHUB_RUN_ATTEMPT:-}" == 1 ]] || refuse run-attempt
    [[ "${GITHUB_RUN_ID:-}" =~ ^[0-9]+$ ]] || refuse run-id
    [[ "${GITHUB_JOB:-}" == archive ]] || refuse job-id
    [[ "${RUNNER_OS:-}" == macOS && "${RUNNER_ARCH:-}" == ARM64 ]] || refuse runner-platform
    [[ "${RUNNER_NAME:-}" =~ ^GitHub\ Actions\ [0-9]+$ ]] || refuse runner-name
    [[ "${ImageVersion:-}" =~ ^[0-9]{8}\.[0-9]{4}(\.[0-9]+)?$ ]] || refuse runner-image-version
}

verify_checksum() {
    printf '%s  %s\n' "$2" "$1" | /usr/bin/shasum -a 256 -c -s || refuse "$3-checksum"
}

fetch() {
    /usr/bin/curl --disable --fail --silent --show-error --location \
        --proto '=https' --proto-redir '=https' --max-time 90 "$1" -o "$2" || refuse "$4-download"
    verify_checksum "$2" "$3" "$4"
}

check_runner
tooling=$(cd -- "$(dirname -- "$0")" && pwd -P) || refuse tooling-directory
source=$(cd -- "${1:?exact public app checkout}" && pwd -P) || refuse source-directory
[[ -n "${REVIEWED_TOOLING_HEAD:-}" && "$(git -C "$tooling" rev-parse HEAD)" == "$REVIEWED_TOOLING_HEAD" ]] || refuse tooling-head
[[ "$(git -C "$source" rev-parse HEAD)" == 08c9c11b2720f913b0a4ecd9a7784680d2b2b5eb ]] || refuse app-head
source_status=$(git -C "$source" status --porcelain --untracked-files=all) || refuse app-status
[[ -z "$source_status" ]] || refuse dirty-app-checkout

export DEVELOPER_DIR=/Applications/Xcode_26.6.app/Contents/Developer TZ=UTC LC_ALL=C
[[ "$(/usr/bin/xcodebuild -version)" == $'Xcode 26.6\nBuild version 17F113' ]] || refuse xcode-build
work=$(mktemp -d "$RUNNER_TEMP/mychef-public-ios.XXXXXXXX") || refuse scratch-create
trap 'rm -rf -- "$work"' EXIT
canonical_work=$(cd -- "$work" && pwd -P) || refuse scratch-path
work="$canonical_work"
[[ "$(/usr/bin/stat -f '%u %Lp' "$work")" == "$(id -u) 700" ]] || refuse scratch-mode

fetch https://github.com/oven-sh/bun/releases/download/bun-v1.4.4/bun-darwin-aarch64.zip "$work/bun.zip" \
    c240d7f0ccb90c263a849fcdb09b7ee62630d921348ed6aafda86b9d577bc510 bun
fetch https://github.com/FiloSottile/age/releases/download/v1.3.2/age-v1.3.2-darwin-arm64.tar.gz "$work/age.tar.gz" \
    e2020b073c44f692685a24d6abc378817eb81ffaaf49fd0531ef8565f767f2f5 age
/usr/bin/unzip -q "$work/bun.zip" -d "$work" || refuse bun-unpack
/usr/bin/tar -xzf "$work/age.tar.gz" -C "$work" age/age || refuse age-unpack
verify_checksum "$tooling/recipient.pub" 632b1633126f8a79ff3ff513099f28807ae81bd60a864d81e24bc0dddaa7fc8e recipient

/usr/bin/python3 -B "$tooling/project-public-source.py" "$source" "$work/source.tar"
if ! /bin/bash "$tooling/build-unsigned.sh" "$work/source.tar" "$work" "$work/bun-darwin-aarch64/bun" \
    > "$work/archive.log" 2>&1; then
    printf '%s\n' 'Unsigned archive or package verification failed.'
    exit 1
fi
/usr/bin/python3 -B - "$work" <<'PY'
import json
import os
from pathlib import Path
import sys

receipt = Path(sys.argv[1]) / "compilation.json"
data = json.loads(receipt.read_bytes())
data["githubRun"] = {
    "repository": os.environ["GITHUB_REPOSITORY"],
    "runId": int(os.environ["GITHUB_RUN_ID"]),
    "attempt": int(os.environ["GITHUB_RUN_ATTEMPT"]),
    "toolingHead": os.environ["REVIEWED_TOOLING_HEAD"],
    "workflowSha": os.environ["GITHUB_WORKFLOW_SHA"],
    "job": os.environ["GITHUB_JOB"],
    "runnerName": os.environ["RUNNER_NAME"],
    "runnerOS": os.environ["RUNNER_OS"],
    "runnerArch": os.environ["RUNNER_ARCH"],
    "runnerImage": "macos-26-arm64",
    "runnerImageVersion": os.environ["ImageVersion"],
    "publicProjectionSha256": "8da6fc7604b712d2667243e5f20ed24d30085ec26576435b781bfbb4e13e3ff6",
}
receipt.write_text(json.dumps(data, indent=2) + "\n")
PY

output=$(mktemp -d "$RUNNER_TEMP/mychef-public-ciphertext.XXXXXXXX")
ciphertext="$output/MyChef-Public-08c9c11b-unsigned.tar.age"
/usr/bin/tar -cf - -C "$work" MyChef-Public-unsigned.xcarchive.zip compilation.json | \
    "$work/age/age" -R "$tooling/recipient.pub" -o "$ciphertext"
[[ $(/usr/bin/head -n 1 "$ciphertext") == 'age-encryption.org/v1' ]]
printf 'ciphertext=%s\n' "$ciphertext" >> "$GITHUB_OUTPUT"
