"""Verify the production source projection and form the unsigned Xcode command."""

import argparse
from hashlib import sha256
import json
from pathlib import Path, PurePosixPath
import plistlib
import shutil
import stat
import tarfile


SOURCE_COMMIT = '08c9c11b2720f913b0a4ecd9a7784680d2b2b5eb'
SOURCE_SHA256 = '8da6fc7604b712d2667243e5f20ed24d30085ec26576435b781bfbb4e13e3ff6'
PLAN_SHA256 = '31b381981f192ebeed0d21f716ffa613127b4aa69f273ac2e5706f65525bc1d9'
BUNDLE_SHA256 = '5a35cf0c493eda9bc9f782cccaa63eb784adc7c5bb2e473cfcc9a3db0775c5ab'
MANIFEST_SHA256 = '7451861b333e06b1638629a4a241969f328fcf43b5fcc0065ad274a617a1da3e'
PRIVACY_SHA256 = 'ed501e59634fc16b16e0835d11646a64d781d2e1bdacc148e7582be3fbc855dd'
ICON_NAME = 'AppIconPublic'
ICON_SHA256 = '7c97c63fb6668347da938b4ad4c2e168407ee39588a3e61c8a4db3cd43f5488a'
SOURCE_LIMIT = 4 * 1024 * 1024
META_LIMIT = 8192


def require(condition, message):
    if not condition:
        raise ValueError(message)


def read_bounded(path, limit):
    require(stat.S_ISREG(path.lstat().st_mode), 'Expected a regular input file')
    with path.open('rb') as source:
        data = source.read(limit + 1)
    require(0 < len(data) <= limit, 'Input size is outside its bound')
    return data


def verify_bundle_receipt(data):
    expected = {'sourceCommit': SOURCE_COMMIT, 'bundleSha256': BUNDLE_SHA256, 'environment': 'production'}
    require(len(data) <= META_LIMIT and json.loads(data) == expected, 'Production bundle receipt differs')


def checked_plan(data, archive):
    require(len(data) <= META_LIMIT and sha256(data).hexdigest() == PLAN_SHA256, 'Xcode plan differs from review')
    plan = json.loads(data)
    expected = {'sourceCommit': SOURCE_COMMIT, 'bundleSha256': BUNDLE_SHA256, 'appId': 'dev.mychef.app',
                'origin': 'https://mychef.dev', 'draftVersion': '1.0.0', 'bundleVersion': '1.0.0',
                'build': 3, 'signingAllowed': False}
    require({key: value for key, value in plan.items() if key != 'command'} == expected,
            'Unexpected archive source, version or destination')
    command = plan['command']
    require(command[0] == 'xcodebuild' and command[-1] == 'build'
            and 'CODE_SIGNING_ALLOWED=NO' in command
            and f'ASSETCATALOG_COMPILER_APPICON_NAME={ICON_NAME}' in command,
            'Expected an unsigned device plan with the production icon')
    require(archive.is_absolute() and archive.name == 'MyChef-Public.xcarchive' and not archive.exists(),
            'Archive path must be a new private output')
    return [*command[:-1], '-archivePath', str(archive), 'archive']


def unpack_source(archive, directory):
    # Hash the actual bytes that will be unpacked in a new private directory.
    data = read_bounded(archive, SOURCE_LIMIT)
    require(sha256(data).hexdigest() == SOURCE_SHA256, 'Source projection does not match the reviewed revision')
    directory.mkdir(mode=0o700)
    private_copy = directory / 'source.tar'
    with private_copy.open('xb') as copy:
        copy.write(data)
    private_copy.chmod(0o600)
    seen = set()
    extracted_size = 0
    try:
        with tarfile.open(private_copy, mode='r:') as inputs:
            for entry in inputs:
                path = PurePosixPath(entry.name)
                extracted_size += entry.size
                require(path.parts and path.parts[0] == 'source' and '..' not in path.parts
                        and path not in seen and len(seen) < 2000 and extracted_size <= 16 * 1024 * 1024
                        and (entry.isdir() or entry.isfile()), 'Unexpected projected source entry')
                seen.add(path)
                target = directory / path
                if entry.isdir():
                    target.mkdir(mode=0o700)
                else:
                    with inputs.extractfile(entry) as source, target.open('xb') as destination:
                        shutil.copyfileobj(source, destination)
                    target.chmod(0o700 if entry.mode & 0o111 else 0o600)
    finally:
        private_copy.unlink()
    source = directory / 'source'
    icon_directory = source / f'mobile/ios/App/App/Assets.xcassets/{ICON_NAME}.appiconset'
    contents = json.loads(read_bounded(icon_directory / 'Contents.json', META_LIMIT))
    require(contents['images'] == [{
        'filename': 'AppIcon-512@2x.png', 'idiom': 'universal', 'platform': 'ios', 'size': '1024x1024',
    }], 'Unexpected production app icon slots')
    icon = read_bounded(icon_directory / 'AppIcon-512@2x.png', 1024 * 1024)
    require(sha256(icon).hexdigest() == ICON_SHA256, 'Unexpected production app icon artwork')
    return source


def verify_assets(directory, expected):
    remaining = {asset['path']: asset for asset in expected}
    for path in directory.rglob('*'):
        require(not path.is_symlink(), 'Unexpected linked asset')
        if path.is_dir():
            continue
        name = path.relative_to(directory).as_posix()
        asset = remaining.pop(name, None)
        if asset is None:
            require(name in {'cordova.js', 'cordova_plugins.js'} and path.is_file()
                    and path.stat().st_size == 0, 'Unexpected bundled asset')
            continue
        data = read_bounded(path, asset['bytes'])
        require(len(data) == asset['bytes'] and sha256(data).hexdigest() == asset['sha256'],
                'Bundled asset differs from the verified manifest')
    require(not remaining, 'The archive is missing a verified asset')


def verify_archive(archive, manifest):
    data = read_bounded(manifest, 65536)
    require(sha256(data).hexdigest() == MANIFEST_SHA256, 'Unexpected prepared manifest')
    bundle = json.loads(data)
    app = archive / 'Products/Applications/App.app'
    require(app.is_dir() and app.resolve() == app.absolute(), 'Expected a direct archive application path')
    require(not (app / '_CodeSignature').exists() and not (app / 'embedded.mobileprovision').exists(),
            'Unexpected Apple signing material')
    info = plistlib.loads(read_bounded(app / 'Info.plist', 256 * 1024))
    require((info['CFBundleIdentifier'], info['CFBundleShortVersionString'], info['CFBundleVersion'],
             info['MinimumOSVersion'], info['CFBundleExecutable']) ==
            ('dev.mychef.app', '1.0.0', '3', '15.0', 'App'), 'Unexpected packaged iOS identity')
    primary_icon = info.get('CFBundleIcons', {}).get('CFBundlePrimaryIcon', {})
    require(primary_icon.get('CFBundleIconName') == ICON_NAME, 'Unexpected packaged production app icon')
    catalog = read_bounded(app / 'Assets.car', 32 * 1024 * 1024)
    executable = app / 'App'
    require(stat.S_ISREG(executable.lstat().st_mode), 'Expected a regular iOS executable')
    with executable.open('rb') as binary:
        require(binary.read(4).hex() in {'cffaedfe', 'feedfacf', 'cafebabe', 'cafebabf'}, 'Missing device Mach-O')
    config = json.loads(read_bounded(app / 'capacitor.config.json', 65536))
    expected_config = {**bundle['config'], 'packageClassList': []}
    require(config == expected_config, 'Unexpected packaged Capacitor configuration')
    privacy = read_bounded(app / 'PrivacyInfo.xcprivacy', 65536)
    require(sha256(privacy).hexdigest() == PRIVACY_SHA256, 'Unexpected app privacy manifest')
    verify_assets(app / 'public', bundle['assets'])
    return {'sourceCommit': SOURCE_COMMIT, 'bundleSha256': BUNDLE_SHA256, 'identityLane': 'public-app',
            'appId': info['CFBundleIdentifier'], 'bundleVersion': info['CFBundleShortVersionString'],
            'build': info['CFBundleVersion'], 'reviewedAssetCount': len(bundle['assets']),
            'appPrivacySha256': PRIVACY_SHA256, 'appIconName': ICON_NAME,
            'approvedAppIconSha256': ICON_SHA256,
            'compiledAssetCatalogSha256': sha256(catalog).hexdigest()}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    actions = parser.add_subparsers(dest='action', required=True)
    stage = actions.add_parser('stage-source')
    stage.add_argument('source', type=Path)
    stage.add_argument('new_directory', type=Path)
    plan = actions.add_parser('archive-command')
    plan.add_argument('rebuilt_receipt', type=Path)
    plan.add_argument('rebuilt_plan', type=Path)
    plan.add_argument('archive', type=Path)
    check = actions.add_parser('verify-archive')
    check.add_argument('archive', type=Path)
    check.add_argument('prepared_manifest', type=Path)
    args = parser.parse_args()
    try:
        if args.action == 'stage-source':
            print(unpack_source(args.source, args.new_directory))
        elif args.action == 'archive-command':
            verify_bundle_receipt(read_bounded(args.rebuilt_receipt, META_LIMIT))
            command = checked_plan(read_bounded(args.rebuilt_plan, META_LIMIT), args.archive)
            print(json.dumps(command))
        else:
            print(json.dumps(verify_archive(args.archive, args.prepared_manifest)))
    except (OSError, ValueError, KeyError, TypeError, tarfile.TarError):
        parser.exit(1, 'Production archive input verification failed.\n')


if __name__ == '__main__':
    main()
