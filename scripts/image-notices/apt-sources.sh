#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Run in an empty directory. Pass the CUDA and runtime dpkg directories in that order.
set -euo pipefail
export LC_ALL=C

installed() {
    dpkg-query --admindir="$1" -W -f='${db:Status-Status}\t${Package}\t${Architecture}\t${Version}\t${source:Package}\t${source:Version}\n' |
        awk -F '\t' '$1 == "installed" { print $2 "\t" $3 "\t" $4 "\t" $5 "\t" $6; n++ }
                     END { if (!n) exit 1 }' | sort
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
installed "$1" > "$work/base"
installed "$2" > "$work/runtime"

# generate.sh fetches Docker CLI and its vendored code from the upstream tag.
awk -F '\t' '
    BEGIN { print "Package\tArchitecture\tVersion\tSource\tSourceVersion" }
    NR == FNR { base[$1, $2] = $3; next }
    $1 != "docker-ce-cli" && base[$1, $2] != $3 {
        if (NF != 5 || !$4 || !$5) exit 1
        print
    }
' "$work/base" "$work/runtime" > SOURCE_PACKAGES.tsv

# Several binaries can share one source package, as curl and libcurl4 do.
tail -n +2 SOURCE_PACKAGES.tsv | cut -f4,5 | sort -u > "$work/sources"
while IFS=$'\t' read -r source version; do
    apt-get source --only-source --download-only "$source=$version" </dev/null
    # Debian keeps the epoch in the Version field but drops it from filenames.
    dsc="${source}_${version#*:}.dsc"
    grep -Fqx "Source: $source" "$dsc"
    grep -Fqx "Version: $version" "$dsc"
    awk '/^Checksums-Sha256:$/ { sums=1; next }
         /^[^ ]/ { sums=0 }
         sums { print $1 "  " $3 }' "$dsc" | sha256sum --check --strict
done < "$work/sources"
