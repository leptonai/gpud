#!/usr/bin/env bash
# Verify the public inventory files against the finished image.
set -euo pipefail
export LC_ALL=C
cd /usr/share/third_party
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

for file in LICENSE NOTICE; do
    gpud licenses "$file" | cmp - "/usr/share/doc/gpud/$file"
done

test -s THIRD-PARTY.txt
cmp MANIFEST.txt THIRD-PARTY.txt
test -s go/GO_MODULES.txt
awk '/^# / && $3 != "=>" { print substr($0, 3) }' go/vendor/modules.txt |
    diff -u - go/GO_MODULES.txt

dpkg-query -W -f='${db:Status-Status}\t${Package}\t${Version}\t${Architecture}\n' |
    awk -F '\t' '$1 == "installed" { print $2 "\t" $3 "\t" $4 }' | sort > "$work/expected"
awk -F '\t' '
    $0 == "Package\tVersion\tArchitecture\tNotice" { packages=1; next }
    packages && NF == 4 && $4 != "" { print $1 "\t" $2 "\t" $3; next }
    packages { exit }
' MANIFEST.txt > "$work/actual"
diff -u "$work/expected" "$work/actual"
sed -n '/^## Package versions installed in final image:$/,$p' apt/APT_SOURCES.txt |
    tail -n +2 > "$work/apt"
awk -F '\t' '{ print $1 ": " $2 }' "$work/expected" | diff -u - "$work/apt"
