import base64
import json
import os
from pathlib import Path
import signal
import subprocess
import sys

directory = Path(sys.argv[1])
offset = int(sys.argv[2])
cancel = sys.argv[3] == "true"

if cancel:
    parent = directory.parent
    root = parent.parent
    if not root.is_dir():
        subprocess.run(["sudo", "-n", "install", "-d", "-m", "0700", "-o", str(os.getuid()),
                        "-g", str(os.getgid()), str(root)], check=True)
    if root.is_symlink() or root.stat().st_uid != os.getuid() or parent.is_symlink() or directory.is_symlink():
        sys.exit("invalid worker directory")
    os.umask(0o077)
    directory.mkdir(parents=True, exist_ok=True)
    marker = os.open(directory / "cancel.requested", os.O_CREAT | os.O_WRONLY | os.O_NOFOLLOW, 0o600)
    os.close(marker)


def read_json(name):
    try:
        return json.loads((directory / name).read_text())
    except FileNotFoundError:
        return None


meta = read_json("meta.json")
result = read_json("result.json")
alive = False
if meta and not result:
    pid = meta["pid"]
    try:
        fields = Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()
        alive = fields[0] != "Z" and int(fields[19]) == meta["start_ticks"] and os.getpgid(pid) == pid
        if cancel and alive:
            os.killpg(pid, signal.SIGTERM)
    except (FileNotFoundError, ProcessLookupError):
        alive = False
    result = read_json("result.json")

data = b""
size = 0
try:
    with (directory / "build.log").open("rb") as log:
        log.seek(offset)
        data = log.read(16384)
        size = os.fstat(log.fileno()).st_size
except FileNotFoundError:
    pass

print(json.dumps({
    "started": meta is not None,
    "alive": alive,
    "result": result,
    "log": base64.b64encode(data).decode(),
    "size": size,
}))
