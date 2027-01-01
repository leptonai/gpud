#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Run after all runtime packages and vendored sources have been installed.
set -euo pipefail
export LC_ALL=C

third_party=/usr/share/third_party
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

fail() { echo "Generating image notices: $*" >&2; exit 1; }

# Print the original text together with its location so that package-specific
# exceptions and copyright attributions remain associated with their source.
document() {
    printf '\n===== %s =====\n' "$1"
    cat "$2"
    printf '\n'
}

notice_files() {
    find "$1" -type f \( -iname 'licen[cs]e*' -o -iname 'copying*' \
        -o -iname 'copyleft*' -o -iname 'copyright*' -o -iname 'notice*' \
        -o -iname 'patents*' -o -iname 'authors*' -o -iname 'contributors*' \
        -o -iname 'legal' -o -ipath '*/licenses/*' \) \
        ! -iname '*.go' ! -iname '*.c' ! -iname '*.h' "${@:2}"
}

# Go records requirements without vendored package files as well. Preserve
# their module headers in the inventory, and check notices for modules whose
# packages are actually copied. Keep replacement information on the header.
module_inventory() (
    cd "$1"
    find . -type f \( -iname 'licen[cs]e*' -o -iname 'copying*' -o -iname 'copyright*' \) \
        ! -iname '*.go' -printf '%h\n' | sed 's|^\./||' | sort -u > "$work/notice-dirs"
    awk -v dirs="$work/notice-dirs" '
        BEGIN { while ((getline dir < dirs) > 0) notices[dir] = 1; close(dirs) }
        /^# / { module = $2; if ($3 != "=>") { print substr($0, 3); count++ }; next }
        /^[^#[:space:]]/ && !(module in notices) {
            print "Vendored module missing notice files: " module > "/dev/stderr"; exit 1
        }
        END { if (!count) exit 1 }
    ' modules.txt
)

source_notices() (
    cd "$1"
    notice_files . -print0 | sort -z > "$work/source-files"
    while IFS= read -r -d '' path; do
        document "$2/${path#./}" "$path"
    done < "$work/source-files"
    # Some projects put holder names in source headers and ship an unmodified
    # license template. Include those attributions with the file they came from.
    printf '\n===== %s source copyright headers =====\n' "$2"
    find . -type f \( -name '*.go' -o -name '*.c' -o -name '*.h' -o -name '*.s' \) \
        -exec awk '/^[[:space:]]*(\/\/|\/\*+|\*+|#)[[:space:]]*(SPDX-FileCopyrightText:|[Cc]opyright[[:space:]])/ {
            print FILENAME ": " $0
        }' {} + | sort -u
)

cd "$third_party"
module_inventory go/vendor > go/GO_MODULES.txt
dpkg-query -W -f='${db:Status-Status}\t${Package}\t${Version}\t${Architecture}\n' |
    awk -F '\t' '$1 == "installed" { print $2 "\t" $3 "\t" $4; n++ } END { if (!n) exit 1 }' |
    sort > "$work/installed"

# Docker CE packages can omit /usr/share/doc/docker-ce-cli/copyright.
# The upstream archive includes both the CLI's notices and its vendored code.
docker_version=$(docker --version | awk '$1=="Docker" && $2=="version" { sub(/,$/, "", $3); print $3 }')
[[ -n "$docker_version" ]] || fail "cannot determine the installed Docker CLI version"
docker_name="docker-cli-v$docker_version-source.tar.gz"
if [[ ! -s "apt/$docker_name" ]]; then
    curl --fail --silent --show-error --location --retry 3 \
        "https://github.com/docker/cli/archive/refs/tags/v$docker_version.tar.gz" -o "apt/$docker_name"
fi
tar -xzf "apt/$docker_name" -C "$work" --no-same-owner --no-same-permissions
docker_src="$work/cli-$docker_version"
[[ -s "$docker_src/LICENSE" && -s "$docker_src/NOTICE" ]] || fail "missing notices in $docker_name"
module_inventory "$docker_src/vendor" > "$work/docker-modules"

{
    printf '# APT Package Sources\n\n## Downloaded source files:\n'
    find apt -maxdepth 1 -type f ! -name APT_SOURCES.txt -printf '%f\n' | sort
    printf '\n## Package versions installed in final image:\n'
    awk -F '\t' '{ print $1 ": " $2 }' "$work/installed"
} > apt/APT_SOURCES.txt

# The CUDA runtime's own EULA covers the toolkit and bundled display driver.
# Its compatibility package and libraries metapackage can omit a doc directory.
script_dir=$(dirname "$(realpath "$0")")
declare -A package_docs=()
{
    printf '# GPUd container third-party notices\n\n'
    printf 'Vendored Go source: /usr/share/third_party/go/vendor\n'
    printf 'APT source inventory: /usr/share/third_party/apt/APT_SOURCES.txt\n'
    document 'GPUd repository notices and adapted source' "$1"
    document 'Go toolchain version' go/VERSION
    document 'Go runtime and standard library' go/LICENSE
    document 'GPUd Go module inventory (vendor/modules.txt)' go/GO_MODULES.txt
    source_notices go/vendor 'GPUd vendor'

    printf '\n===== Installed packages (including the base image) =====\n'
    printf 'Package\tVersion\tArchitecture\tNotice\n'
    while IFS=$'\t' read -r pkg version arch; do
        doc="/usr/share/doc/$pkg/copyright"
        if [[ ! -s "$doc" ]]; then doc="/usr/share/doc/$pkg:$arch/copyright"; fi
        if [[ ! -s "$doc" ]]; then
            case "$pkg" in
                docker-ce-cli)
                    printf '%s\t%s\t%s\t%s\n' "$pkg" "$version" "$arch" "$docker_name (notices below)"
                    continue ;;
                cuda-keyring)
                    # The v1.0 and v1.1 packaging sources ship identical MIT text.
                    # https://github.com/NVIDIA/apt-packaging-cuda-keyring/blob/v1.1/LICENSE
                    case "$version" in
                        1.0-*|1.1-*) doc="$script_dir/cuda-keyring.LICENSE" ;;
                        *) fail "need upstream copyright for $pkg $version" ;;
                    esac ;;
                cuda-compat-*|cuda-libraries-*)
                    cuda_series=${pkg#cuda-}; cuda_series=${cuda_series#*-}
                    doc="/usr/share/doc/cuda-cudart-$cuda_series/copyright" ;;
                *) fail "missing copyright for $pkg $version ($arch)" ;;
            esac
        fi
        [[ -s "$doc" ]] || fail "missing $doc for $pkg $version ($arch)"
        doc=$(realpath "$doc")
        label="$doc"
        if [[ "$doc" == "$script_dir/cuda-keyring.LICENSE" ]]; then
            label="NVIDIA/apt-packaging-cuda-keyring v${version%-*}/LICENSE"
        fi
        printf '%s\t%s\t%s\t%s\n' "$pkg" "$version" "$arch" "$label"
        package_docs["$doc"]="$label"
    done < "$work/installed"

    printf '%s\n' "${!package_docs[@]}" | sort | while IFS= read -r doc; do
        document "${package_docs[$doc]}" "$doc"
    done
    for doc in /usr/share/common-licenses/*; do document "$doc" "$doc"; done
    document '/NGC-DL-CONTAINER-LICENSE' /NGC-DL-CONTAINER-LICENSE
    for doc in /usr/local/cuda-*/gds/EULA.txt; do
        if [[ -f "$doc" ]]; then document "$doc" "$doc"; fi
    done
    document "Docker CLI $docker_version vendored modules" "$work/docker-modules"
    source_notices "$docker_src" "Docker CLI $docker_version"
} > "$work/MANIFEST.txt"
mv "$work/MANIFEST.txt" MANIFEST.txt
