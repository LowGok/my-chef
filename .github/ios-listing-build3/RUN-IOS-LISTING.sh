#!/usr/bin/env bash
set -euo pipefail
umask 077
packet=$(cd -- "$(dirname -- "$0")" && pwd -P)
root=$(cd -- "${1:?clean exact Build 3 checkout}" && pwd -P)
output=${2:?new absolute screenshot output path on ephemeral runner}
source=08c9c11b2720f913b0a4ecd9a7784680d2b2b5eb
[[ "${GITHUB_ACTIONS:-}" == true && "${GITHUB_REPOSITORY:-}" == LowGok/my-chef ]]
[[ $(uname -s) == Darwin && $(uname -m) == x86_64 && "$output" == "$RUNNER_TEMP/"* ]]
[[ $(git -C "$root" rev-parse HEAD) == "$source" && -z $(git -C "$root" status --porcelain --untracked-files=all) ]]
(cd "$packet" && /usr/bin/shasum -a 256 -c SHA256SUMS)
export DEVELOPER_DIR=/Applications/Xcode_26.3.app/Contents/Developer
[[ $(xcodebuild -version) == $'Xcode 26.3\nBuild version 17C529' ]]
python3 -B "$packet/capture-listing.py" --check-runtime
[[ $(bun --version) == 1.4.4 ]]
[[ $(go env GOVERSION) == go1.27.5 ]]
export CAPACITOR_TELEMETRY_DISABLED=1 TZ=UTC LC_ALL=C GOTOOLCHAIN=local
build=$(mktemp -d -- "$RUNNER_TEMP/mychef-listing-compile.XXXXXXXX")
trap 'rm -rf -- "$build"' EXIT
cd "$root"
(cd web && bun install --frozen-lockfile && bun run build)
(cd mobile && bun install --frozen-lockfile)
bun scripts/mobile-build.ts prepare-public web/dist/app "$build/production" "$source"
cmp "$build/production/bundle-manifest.json" "$packet/production-bundle-manifest.json"
bun scripts/mobile-build.ts prepare web/dist/app mobile/.generated https://localhost:8977 "$source" app
python3 - "$build/production/bundle-manifest.json" mobile/.generated/bundle-manifest.json <<'PY'
import json
from pathlib import Path
import sys
production, local = (json.loads(Path(path).read_bytes()) for path in sys.argv[1:])
assert production["assets"] == local["assets"]
assert local["config"]["appId"] == "dev.mychef.app"
assert local["config"]["plugins"]["MyChefNative"]["apiOrigin"] == "https://localhost:8977"
PY
(cd mobile && bun --bun ./node_modules/@capacitor/cli/bin/capacitor copy ios)
python3 -B "$packet/overlay.py" "$root"
[[ $(git diff --name-only) == mobile/ios/App/App/MyChefNativePlugin.swift ]]
python3 - "$build/simulator-entitlements.plist" <<'PY'
import plistlib
import sys
group = "MYCHEF0000.dev.mychef.app"
with open(sys.argv[1], "wb") as stream:
    plistlib.dump({"application-identifier": group, "keychain-access-groups": [group]}, stream)
PY
(cd mobile && xcodebuild -project ios/App/App.xcodeproj -scheme App -configuration Release \
  -sdk iphonesimulator -destination 'generic/platform=iOS Simulator' \
  -derivedDataPath "$build/derived" -disableAutomaticPackageResolution -onlyUsePackageVersionsFromResolvedFile \
  CODE_SIGNING_ALLOWED=NO MARKETING_VERSION=1.0.0 CURRENT_PROJECT_VERSION=3 \
  PRODUCT_BUNDLE_IDENTIFIER=dev.mychef.app MYCHEF_DISPLAY_NAME=MyChef \
  CODE_SIGN_ENTITLEMENTS=App/AppIdentity.entitlements ASSETCATALOG_COMPILER_APPICON_NAME=AppIconPublic \
  "MYCHEF_SIMULATOR_LDFLAGS=-Wl,-sectcreate,__TEXT,__entitlements,$build/simulator-entitlements.plist" build)
app="$build/derived/Build/Products/Release-iphonesimulator/App.app"
xcrun lipo "$app/App" -verify_arch x86_64
python3 -B "$packet/capture-listing.py" "$root" "$app" "$output" "$packet/production-bundle-manifest.json"
