#!/bin/bash
# Run only after the GitHub archive inputs and runner have been verified.
set +x
set -euo pipefail
umask 077

input=${1:?verified source projection}
work_arg=${2:?owner-only archive work directory}
bun=${3:?verified Bun 1.4.4 binary}
[[ $# == 3 && "$bun" == /* && -x "$bun" ]]
code=$(cd -- "$(dirname -- "$0")" && pwd -P)
work=$(cd -- "$work_arg" && pwd -P)
[[ "$work" == "$work_arg" && "$(uname -s)" == Darwin && "$(uname -m)" == arm64 ]]
[[ "$(/usr/bin/stat -f '%u %Lp' "$work")" == "$(id -u) 700" ]]
export DEVELOPER_DIR=/Applications/Xcode_26.6.app/Contents/Developer TZ=UTC LC_ALL=C
export PATH="$(dirname -- "$bun"):/usr/bin:/bin:/usr/sbin:/sbin"
[[ "$("$bun" --version)" == 1.4.4 && "$(/usr/bin/xcodebuild -version)" == $'Xcode 26.6\nBuild version 17F113' ]]

exec 3>&1
exec 1>&2
source=$(/usr/bin/python3 -B "$code/public_ios_archive.py" stage-source "$input" "$work/production-source")
cd -- "$source"
commit=08c9c11b2720f913b0a4ecd9a7784680d2b2b5eb
(cd web && "$bun" install --frozen-lockfile && "$bun" run build)
(cd mobile && "$bun" install --frozen-lockfile)
"$bun" scripts/mobile-build.ts prepare-public web/dist/app mobile/.generated "$commit" >/dev/null
"$bun" scripts/mobile-build.ts verify-public mobile/.generated > "$work/rebuilt-verify.json"
"$bun" scripts/mobile-compile.ts plan-public-ios mobile/.generated "$commit" 3 > "$work/rebuilt-plan.json"
archive="$work/MyChef-Public.xcarchive"
/usr/bin/python3 -B "$code/public_ios_archive.py" archive-command "$work/rebuilt-verify.json" "$work/rebuilt-plan.json" \
  "$archive" > "$work/archive-command.json"

cd mobile
"$bun" --bun ./node_modules/@capacitor/cli/bin/capacitor copy ios
/usr/bin/python3 -B - "$work/archive-command.json" <<'PY'
import json
from pathlib import Path
import subprocess
import sys

command = json.loads(Path(sys.argv[1]).read_bytes())
subprocess.run(['/usr/bin/xcodebuild', *command[1:]], check=True, stdin=subprocess.DEVNULL)
PY
app="$archive/Products/Applications/App.app"
if /usr/bin/codesign --display "$app" > "$work/codesign-result" 2>&1 ||
    ! /usr/bin/grep -Fq 'code object is not signed at all' "$work/codesign-result"; then
  printf '%s\n' 'Archive unsigned state could not be established.' >&2
  exit 1
fi
/usr/bin/python3 -B "$code/public_ios_archive.py" verify-archive "$archive" "$source/mobile/.generated/bundle-manifest.json" \
  > "$work/production-archive-verification.json"
/usr/bin/ditto -c -k --sequesterRsrc --keepParent "$archive" "$work/MyChef-Public-unsigned.xcarchive.zip"
/usr/bin/python3 -B - "$work" <<'PY'
from hashlib import sha256
import json
from pathlib import Path
import sys

root = Path(sys.argv[1])
artifact = root / 'MyChef-Public-unsigned.xcarchive.zip'
if not 0 < artifact.stat().st_size <= 64 * 1024 * 1024:
    raise SystemExit('Unexpected unsigned archive size')
compilation = {
    'candidate': json.loads((root / 'production-archive-verification.json').read_bytes()),
    'artifact': artifact.name,
    'artifactSha256': sha256(artifact.read_bytes()).hexdigest(),
    'xcode': '26.6 (17F113)',
    'unsignedArchive': True,
}
with (root / 'compilation.json').open('x') as output:
    json.dump(compilation, output, indent=2)
    output.write('\n')
PY
printf '%s\n' "$work" >&3
