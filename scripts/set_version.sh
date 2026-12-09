#!/bin/sh
# Sets the version of the next release in each file that holds it. Run it on
# a branch before the tag; the release workflow stops for a tag whose
# version these files do not have.
#
#   scripts/set_version.sh MAJOR.MINOR.PATCH
set -eu
cd "$(dirname "$0")/.."

v="${1:-}"
echo "$v" | grep -Eqx '(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)' ||
	{ echo "usage: scripts/set_version.sh MAJOR.MINOR.PATCH" >&2; exit 2; }

# edit FILE SED-EXPRESSION: the expression must change or keep one line.
edit() {
	[ "$(sed -n "$2p" "$1" | wc -l | tr -d ' ')" = 1 ] || { echo "set_version: $1 does not have exactly one line for $2" >&2; exit 1; }
	sed "$2" "$1" >"$1.new" && cat "$1.new" >"$1" && rm -f "$1.new"
}

edit operator/chart/Chart.yaml "s/^appVersion: .*$/appVersion: \"$v\"/"
edit sdk/python/pyproject.toml "s/^version = \".*\"$/version = \"$v\"/"
edit sdk/python/src/boxfork/__init__.py "s/^__version__ = \".*\"$/__version__ = \"$v\"/"
edit sdk/typescript/package.json "s/^  \"version\": \".*\",$/  \"version\": \"$v\",/"
edit integrations/openenv/pyproject.toml "s/^version = \".*\"$/version = \"$v\"/"
edit integrations/openenv/src/boxfork_openenv/__init__.py "s/^__version__ = \".*\"$/__version__ = \"$v\"/"
# The image of the daemon that docs/install.md names.
edit docs/install.md "s|ghcr.io/mvplab-ai/boxfork:[0-9][0-9.]*|ghcr.io/mvplab-ai/boxfork:$v|"

echo "version $v in:"
grep -n "^appVersion: \"$v\"$" operator/chart/Chart.yaml /dev/null
grep -n "^version = \"$v\"$" sdk/python/pyproject.toml /dev/null
grep -n "^__version__ = \"$v\"$" sdk/python/src/boxfork/__init__.py /dev/null
grep -n "^  \"version\": \"$v\",$" sdk/typescript/package.json /dev/null
grep -n "^version = \"$v\"$" integrations/openenv/pyproject.toml /dev/null
grep -n "^__version__ = \"$v\"$" integrations/openenv/src/boxfork_openenv/__init__.py /dev/null
grep -n "ghcr.io/mvplab-ai/boxfork:$v" docs/install.md /dev/null
