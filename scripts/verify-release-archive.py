# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Check the files and linked module versions in a GPUd release archive."""

import json
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile

ROOT = Path(__file__).resolve().parents[1]
NOTICES = ("LICENSE", "NOTICE", "THIRD-PARTY.txt")


def verify(archive, directory):
    binary = directory / "gpud"
    with tarfile.open(archive) as package:
        for name in ("gpud", "README.md", *NOTICES):
            members = [m for m in package.getmembers() if m.name == name]
            if len(members) != 1 or not members[0].isfile():
                raise SystemExit(f"{archive}: expected one regular file named {name}")
        for name in (*NOTICES, "README.md"):
            if package.extractfile(name).read() != (ROOT / name).read_bytes():
                raise SystemExit(f"{archive}: {name} differs from the repository copy")
        with package.extractfile("gpud") as src, binary.open("wb") as dst:
            shutil.copyfileobj(src, dst)
    binary.chmod(0o755)

    info = json.loads(subprocess.check_output(["go", "version", "-m", "-json", binary]))
    if not info.get("Deps"):
        raise SystemExit(f"{archive}: no Go module build information")
    notices = (ROOT / "THIRD-PARTY.txt").read_text()
    inventory = notices.split("Module versions from vendor/modules.txt:\n", 1)[1].split("\n\n", 1)[0]
    records = set(inventory.splitlines())
    for dep in info["Deps"]:
        record = (dep["Path"] + " " + dep.get("Version", "")).rstrip()
        if replacement := dep.get("Replace"):
            record += (" => " + replacement["Path"] + " " + replacement.get("Version", "")).rstrip()
        if record not in records:
            raise SystemExit(f"{archive}: missing linked module {record}")

    settings = {s["Key"]: s.get("Value", "") for s in info["Settings"]}
    host = subprocess.check_output(["go", "env", "GOHOSTOS", "GOHOSTARCH"], text=True).splitlines()
    if [settings["GOOS"], settings["GOARCH"]] == host:
        # Installers and the self-updater copy only the binary.
        command = [binary, "licenses"]
        listing = subprocess.check_output(command, cwd=directory, text=True).splitlines()
        if listing != list(NOTICES):
            raise SystemExit(f"{archive}: unexpected notice list {listing}")
        for name in NOTICES:
            if subprocess.check_output([*command, name], cwd=directory) != (ROOT / name).read_bytes():
                raise SystemExit(f"{archive}: embedded {name} differs from the repository copy")
    print(f"{archive}: verified packaged notices and {len(info['Deps'])} linked modules")


if __name__ == "__main__":
    if len(sys.argv) < 2:
        raise SystemExit("usage: verify-release-archive.py ARCHIVE...")
    for filename in sys.argv[1:]:
        with tempfile.TemporaryDirectory() as tmp:
            verify(filename, Path(tmp))
