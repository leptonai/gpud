# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Refresh the generated section of THIRD-PARTY.txt from the pinned Go sources."""

import argparse
from collections import defaultdict
import json
from pathlib import Path
import re
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[1]
NOTICE = ROOT / "THIRD-PARTY.txt"
BEGIN = "----- BEGIN GENERATED GO NOTICES -----\n"
END = "----- END GENERATED GO NOTICES -----\n"
DOC_NAMES = ("license", "licence", "copying", "copyleft", "copyright", "notice",
             "patents", "authors", "contributors")
SOURCE_EXTS = {".go", ".c", ".cc", ".h", ".s"}
COMMENTS = re.compile(rb"^[ \t]*(?:/\*[\s\S]*?\*/|//[^\n]*(?:\n[ \t]*//[^\n]*)*)", re.MULTILINE)
LICENSE_HEADER = re.compile(
    rb"^[ \t/*]*(?:SPDX-(?:FileCopyrightText|License-Identifier):|"
    rb"(?i:copyright)[ \t]+(?=[0-9(A-Z]|\xc2\xa9)|Permission is hereby granted|"
    rb"Redistribution and use in source and binary forms|Licensed under the )", re.MULTILINE,
)


def generate(vendor, goroot):
    # Module headers can include replacements. The trailing replacement-only
    # records have no packages or versions to add to this inventory.
    modules = {}
    for line in (vendor / "modules.txt").read_text().splitlines():
        if line.startswith("# "):
            fields = line[2:].split()
            if len(fields) >= 2 and fields[1] != "=>":
                modules[fields[0]] = line[2:]
                module_dir = vendor / fields[0]
                if module_dir.is_dir() and not any(
                    p.is_file() and p.name.lower().startswith(("license", "licence", "copying", "copyright"))
                    for p in module_dir.iterdir()
                ):
                    raise SystemExit(f"Missing upstream license for {line[2:]}")

    documents = defaultdict(list)
    seen_headers = set()

    def add_document(text, label):
        # Keep upstream wording and paragraph breaks. Group identical texts.
        body = "\n".join(line.rstrip() for line in text.splitlines()).strip("\n")
        if body:
            documents[body].append(label)

    for name in ("LICENSE", "PATENTS"):
        add_document((goroot / name).read_text(), "Go/" + name)
    for path in sorted((goroot / "src" / "vendor").rglob("*")):
        if path.is_file() and path.name.lower().startswith(DOC_NAMES):
            add_document(path.read_text(), "Go/" + path.relative_to(goroot).as_posix())

    for path in sorted(vendor.rglob("*")):
        if not path.is_file():
            continue
        rel = path.relative_to(vendor)
        if path.suffix.lower() in SOURCE_EXTS:
            module = next(parent.as_posix() for parent in rel.parents if parent.as_posix() in modules)
            # Some files, including nvml.h, carry terms beyond the module's
            # LICENSE. Keep the whole comment and one example path per module.
            for match in COMMENTS.finditer(path.read_bytes()):
                header = match[0]
                key = (module, header)
                if LICENSE_HEADER.search(header) and key not in seen_headers:
                    add_document(header.decode(), rel.as_posix())
                    seen_headers.add(key)
        elif (path.name.lower().startswith(DOC_NAMES) or path.name.lower() == "legal"
              or "licenses" in (part.lower() for part in rel.parts)):
            add_document(path.read_text(), rel.as_posix())

    parts = ["Module versions from vendor/modules.txt:\n" + "\n".join(modules.values())]
    for body, labels in sorted(documents.items(), key=lambda item: item[1]):
        parts.append("\n".join(labels) + "\n\n" + body)
    return "\n\n".join(parts) + "\n"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true", help="fail if the checked-in notices differ")
    args = parser.parse_args()
    before = NOTICE.read_text()
    prefix, rest = before.split(BEGIN)
    _, suffix = rest.split(END)
    manifest = json.loads(subprocess.check_output(["go", "mod", "edit", "-json"], cwd=ROOT))
    direct = {(m["Path"], m["Version"]) for m in manifest["Require"] if not m.get("Indirect")}
    listed = set(re.findall(r"^(\S+) \| (v\S+) \| .+$", prefix, re.MULTILINE))
    ui_pin = re.search(r"^Embedded asset module: (\S+) (\S+)$", suffix, re.MULTILINE)
    if not ui_pin or ui_pin.groups() not in direct:
        raise SystemExit("Refresh the embedded Swagger UI notices for the pinned swaggo/files release")
    if direct != listed:
        raise SystemExit(f"Update the direct dependency table in {NOTICE.name}: {sorted(direct ^ listed)}")
    goroot = Path(subprocess.check_output(["go", "env", "GOROOT"], cwd=ROOT, text=True).strip())
    with tempfile.TemporaryDirectory() as tmp:
        vendor = Path(tmp) / "vendor"
        subprocess.run(["go", "mod", "vendor", "-o", vendor], cwd=ROOT, check=True)
        after = prefix + BEGIN + generate(vendor, goroot) + END + suffix
    if args.check:
        if before != after:
            raise SystemExit("Go notices have changed. Run python3 scripts/update-go-notices.py")
    else:
        NOTICE.write_text(after)


if __name__ == "__main__":
    main()
