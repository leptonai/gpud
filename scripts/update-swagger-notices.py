# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Refresh the notices for the Swagger UI assets embedded by swaggo/files.

Pass a Swagger UI source checkout after running npm ci --ignore-scripts and
npm run build-all-bundles there. Use the swagger-ui submodule revision from
the pinned swaggo/files release. The normal GPUd build needs neither Node nor npm.
"""

import argparse
from collections import defaultdict
import json
from pathlib import Path
import re
import subprocess

ROOT = Path(__file__).resolve().parents[1]
MODULE = "github.com/swaggo/files"
BEGIN = "----- BEGIN SWAGGER UI NOTICES -----\n"
END = "----- END SWAGGER UI NOTICES -----\n"
# The upstream build records the local Git state and wall clock in its JS.
BUILD_INFO = re.compile(rb'GIT_COMMIT:"[^"]*",GIT_DIRTY:![01],BUILD_TIME:"[^"]*"')


def generate(ui):
    mod = json.loads(subprocess.check_output(["go", "mod", "download", "-json", MODULE], cwd=ROOT))
    lock = json.loads((ui / "package-lock.json").read_text())["packages"]
    version = json.loads((ui / "package.json").read_text())["version"]
    packages = set()
    documents = defaultdict(list)

    def document(label, text):
        body = "\n".join(line.rstrip() for line in text.splitlines()).strip("\n")
        documents[body].append(label)

    for name in ("LICENSE", "NOTICE"):
        document("swagger-ui/" + name, (ui / name).read_text())

    # Read the files GPUd actually embeds, including the original source maps.
    assets = sorted(Path(mod["Dir"]).glob("b0xfile__*"))
    if not assets:
        raise SystemExit(f"Check the asset layout in {MODULE} {mod['Version']}")
    for file in assets:
        name = file.name.removeprefix("b0xfile__").removesuffix(".go")
        if not name.endswith((".js", ".map", ".css")):
            continue
        literal = file.read_text().split('[]byte("', 1)[1].split('")', 1)[0]
        asset = bytes.fromhex(literal.replace("\\x", ""))
        if name.endswith(".map"):
            for source in json.loads(asset)["sources"]:
                if "node_modules/" in source:
                    path = Path("node_modules/" + source.partition("node_modules/")[2].split("?")[0])
                    packages.add(next(str(p) for p in path.parents if str(p) in lock))
        else:
            rebuilt = (ui / "dist" / name).read_bytes()
            if BUILD_INFO.sub(b"", asset) != BUILD_INFO.sub(b"", rebuilt):
                raise SystemExit(f"Built {name} differs from the embedded asset")
            for notice in re.findall(rb"For license information please see ([\w.-]+)", asset):
                label = notice.decode()
                document("swagger-ui/dist/" + label, (ui / "dist" / label).read_text())

    for path in sorted(packages):
        directory = ui / path
        pkg = json.loads((directory / "package.json").read_text())
        pin = lock[path]["version"]
        if pkg["version"] != pin:
            raise SystemExit(f"{path}: expected {pin}, found {pkg['version']}")
        label = f"{pkg['name']}@{pin}/"
        files = [p for p in sorted(directory.iterdir()) if p.is_file()
                 and p.name.lower().startswith(("license", "licence", "copyright", "copying", "notice", "authors", "patents"))]
        if files:
            for p in files:
                document(label + p.name, p.read_text())
        elif pkg["name"] == "format" and pin == "0.2.2":
            text = (directory / "Readme.md").read_text().split("\nLicense\n=======\n")[1]
            document(label + "Readme.md (License)", text)
        elif pkg["name"] == "toggle-selection" and pin == "1.0.6":
            # This release declares its license and author only in package.json.
            document(label + "package.json", f"Author: {pkg['author']}\nLicense: {pkg['license']}")
        else:
            raise SystemExit(f"Missing upstream license text for {label}")

    parts = [f"Embedded asset module: {MODULE} {mod['Version']}\nSwagger UI {version}"]
    for body, labels in sorted(documents.items(), key=lambda item: item[1]):
        parts.append("\n".join(labels) + "\n\n" + body)
    return "\n\n".join(parts) + "\n"


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("swagger_ui", type=Path, help="Swagger UI checkout with built bundles")
    args = parser.parse_args()
    notice = ROOT / "THIRD-PARTY.txt"
    prefix, section = notice.read_text().split(BEGIN)
    _, suffix = section.split(END)
    notice.write_text(prefix + BEGIN + generate(args.swagger_ui.resolve()) + END + suffix)
