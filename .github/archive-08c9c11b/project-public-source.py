"""Reproduce the reviewed iOS projection from the exact public Git object."""
from io import BytesIO
import json
from pathlib import Path, PurePosixPath
import subprocess
import sys
import tarfile

SOURCE = "08c9c11b2720f913b0a4ecd9a7784680d2b2b5eb"
TREE = "f97ad5682f30a52091d230ece0a71d009025d648"


def project(repository, target):
    def git(*args):
        return subprocess.check_output(
            ("git", "-C", repository, *args), stderr=subprocess.DEVNULL, timeout=30
        )

    if git("rev-parse", SOURCE + "^{tree}").decode().strip() != TREE:
        raise ValueError("Unexpected public source tree")
    entries = {}
    for entry in git("ls-tree", "-r", "-z", SOURCE).split(b"\0"):
        if not entry:
            continue
        attributes, name = entry.split(b"\t", 1)
        mode, kind, oid = attributes.decode().split()
        entries[name.decode()] = (mode, kind, oid)

    paths = json.loads(Path(__file__).with_name("public-paths.json").read_bytes())
    if not isinstance(paths, list) or len(paths) != 162 or paths != sorted(set(paths)):
        raise ValueError("Unexpected reviewed source path inventory")

    with target.open("xb") as output, tarfile.open(
        fileobj=output, mode="w", format=tarfile.PAX_FORMAT
    ) as archive:
        directories = set()
        for name in paths:
            rel = PurePosixPath(name)
            if rel.is_absolute() or ".." in rel.parts or rel.as_posix() != name:
                raise ValueError("Unexpected source path")
            mode, kind, oid = entries[name]
            if kind != "blob" or mode not in ("100644", "100755"):
                raise ValueError("Unexpected public source kind")
            path = PurePosixPath("source") / rel
            for parent in reversed(path.parents):
                if parent == PurePosixPath(".") or parent in directories:
                    continue
                directory = tarfile.TarInfo(parent.as_posix())
                directory.type = tarfile.DIRTYPE
                directory.mode = 0o755
                archive.addfile(directory)
                directories.add(parent)
            data = git("cat-file", "blob", oid)
            member = tarfile.TarInfo(path.as_posix())
            member.mode = int(mode, 8) & 0o777
            member.size = len(data)
            archive.addfile(member, BytesIO(data))


if __name__ == "__main__":
    try:
        project(sys.argv[1], Path(sys.argv[2]))
    except (OSError, ValueError, KeyError, subprocess.SubprocessError):
        sys.exit("Public source projection refused.")
