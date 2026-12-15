import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import stat
import sys

work, dest, artifact, minimum = sys.argv[1:]
flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
directory = os.open(work, flags)
out = os.open("out", flags, dir_fd=directory)
safe = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
artifacts = []
dependency = ""
try:
    with os.fdopen(os.open("dependency.sha", safe, dir_fd=out), "r") as handle:
        dependency = handle.read(100).strip()
    if not re.fullmatch(r"[a-f0-9]{40}", dependency):
        sys.exit("invalid dependency commit")
except FileNotFoundError:
    pass
if artifact:
    with os.fdopen(os.open(artifact, safe, dir_fd=out), "rb") as handle:
        info = os.fstat(handle.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_size <= 0:
            sys.exit("invalid artifact file")
        if shutil.disk_usage(dest).free - info.st_size < int(minimum) * 1024**3:
            sys.exit(6)
        digest = hashlib.sha256()
        count = 0
        destination = Path(dest) / artifact
        temporary = destination.with_suffix(".partial")
        with temporary.open("xb") as target:
            while chunk := handle.read(1024 * 1024):
                count += len(chunk)
                if count > info.st_size:
                    sys.exit("artifact grew during export")
                target.write(chunk)
                digest.update(chunk)
        if count != info.st_size:
            sys.exit("artifact changed during export")
        temporary.replace(destination)
        artifacts.append({"path": artifact, "sha256": digest.hexdigest(), "size": count})
print(json.dumps({"artifacts": artifacts, "dependency_sha": dependency}))
