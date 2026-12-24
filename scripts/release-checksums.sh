#!/usr/bin/env bash
# Check that <dir> holds exactly the archives of a release and write
# <dir>/checksums.txt. `gleann-plugin-docs update` and gleann look the archives
# up by these names.
#
# Usage: release-checksums.sh core|full <dir>
#   core  the Linux files; the release is published with these
#   full  core plus the macOS file, which is added later
set -euo pipefail
export LC_ALL=C

platforms="linux-amd64 linux-arm64"
case "${1:-}" in
  core) ;;
  full) platforms="$platforms darwin-arm64" ;;
  *) echo "usage: $0 core|full <dir>" >&2; exit 2 ;;
esac
cd "${2:?usage: $0 core|full <dir>}"

expected() {
  for p in $platforms; do echo "gleann-plugin-docs-$p.tar.gz"; done
}

rm -f checksums.txt
if ! diff -u <(expected | sort) <(find . -type f | sed 's|^\./||' | sort) >&2; then
  echo "error: the release is not complete (- missing, + unexpected)" >&2
  exit 1
fi
for p in $platforms; do
  # The archive holds the program under the name the updaters look for.
  tar -tzf "gleann-plugin-docs-$p.tar.gz" | grep -qx "gleann-plugin-docs-$p" || {
    echo "error: gleann-plugin-docs-$p.tar.gz does not hold gleann-plugin-docs-$p" >&2
    exit 1
  }
done
sha256sum -- *.tar.gz > checksums.txt
cat checksums.txt
