#!/bin/bash
set +x
set -euo pipefail
umask 077

tooling=$(cd -- "$(dirname -- "$0")" && pwd -P)
source=$(cd -- "${1:?exact public app checkout}" && pwd -P)
[[ "$(uname -s)" == Darwin && "$(uname -m)" == arm64 ]]
[[ "$(git -C "$tooling" rev-parse HEAD)" == "$REVIEWED_TOOLING_HEAD" ]]
[[ "$(git -C "$source" rev-parse HEAD)" == 08c9c11b2720f913b0a4ecd9a7784680d2b2b5eb ]]
[[ "${GITHUB_REPOSITORY_ID:-}" == 1454481532 && "${GITHUB_RUN_ATTEMPT:-}" == 1 ]]
[[ "$GITHUB_RUN_ID" =~ ^[0-9]+$ ]]
[[ "$GITHUB_JOB" == archive && "$RUNNER_OS" == macOS && "$RUNNER_ARCH" == ARM64 ]]
[[ "$RUNNER_NAME" =~ ^GitHub\ Actions\ [0-9]+$ && "${ImageVersion:-}" =~ ^[0-9]{8}\.[0-9]{4}(\.[0-9]+)?$ ]]
[[ -z "$(git -C "$source" status --porcelain --untracked-files=all)" ]]

export DEVELOPER_DIR=/Applications/Xcode_26.6.app/Contents/Developer TZ=UTC LC_ALL=C
[[ "$(/usr/bin/xcodebuild -version)" == $'Xcode 26.6\nBuild version 17F113' ]] || {
    printf '%s\n' 'Required Xcode build unavailable.'
    exit 1
}
work=$(mktemp -d "$RUNNER_TEMP/mychef-public-ios.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT
work=$(cd -- "$work" && pwd -P)
[[ "$(/usr/bin/stat -f '%u %Lp' "$work")" == "$(id -u) 700" ]]

fetch() {
    /usr/bin/curl --disable --fail --silent --show-error --location \
        --proto '=https' --proto-redir '=https' --max-time 90 "$1" -o "$2"
    printf '%s  %s\n' "$3" "$2" | /usr/bin/shasum -a 256 -c -s
}
fetch https://github.com/oven-sh/bun/releases/download/bun-v1.4.4/bun-darwin-aarch64.zip "$work/bun.zip" \
    c240d7f0ccb90c263a849fcdb09b7ee62630d921348ed6aafda86b9d577bc510
fetch https://github.com/FiloSottile/age/releases/download/v1.3.2/age-v1.3.2-darwin-arm64.tar.gz "$work/age.tar.gz" \
    e2020b073c44f692685a24d6abc378817eb81afaaf49fd0531ef8565f767f2f5
/usr/bin/unzip -q "$work/bun.zip" -d "$work"
/usr/bin/tar -xzf "$work/age.tar.gz" -C "$work" age/age
printf '%s  %s\n' 632b1633126f8a79ff3ff513099f28807ae81bd60a864d81e24bc0dddaa7fc8e \
    "$tooling/recipient.pub" | /usr/bin/shasum -a 256 -c -s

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
