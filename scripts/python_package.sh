#!/bin/sh
# Builds the Python SDK as PyPI gets it, and checks the package as a user
# gets it: the wheel alone, in a new environment, away from the source.
#
#   scripts/python_package.sh [directory for the files, default dist/python]
#
# The release workflow runs this and uploads the files it leaves. Settings:
# PYTHON (default python3).
set -eu
cd "$(dirname "$0")/.."

OUT="${1:-dist/python}"
PYTHON="${PYTHON:-python3}"
SDK=sdk/python
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
stop() { echo "python_package: $*" >&2; exit 1; }

version="$(sed -n 's/^version = "\(.*\)"$/\1/p' "$SDK/pyproject.toml")"
[ -n "$version" ] || stop "no version in $SDK/pyproject.toml"
init="$(sed -n 's/^__version__ = "\(.*\)"$/\1/p' "$SDK/src/boxfork/__init__.py")"
[ "$init" = "$version" ] || stop "pyproject.toml has the version $version, but boxfork.__version__ is $init"

# The license of the package is the license of the repository.
cmp -s LICENSE "$SDK/LICENSE" || stop "$SDK/LICENSE is not a copy of LICENSE"

# PyPI shows the README. A link to a file of the repository does not work there.
if grep -n '](\(\.\|[a-z][a-z_/-]*\.\(md\|py\)\)' "$SDK/README.md"; then
	stop "$SDK/README.md has a link that works only in the repository; give the full address"
fi

"$PYTHON" -m venv "$T/build"
"$T/build/bin/pip" install -q --disable-pip-version-check build==1.6.1 twine==7.0.0
rm -rf "$OUT"
mkdir -p "$OUT"
"$T/build/bin/python" -m build --outdir "$OUT" "$SDK" >"$T/build.log" 2>&1 || { cat "$T/build.log"; stop "the build failed"; }
wheel="$OUT/boxfork-$version-py3-none-any.whl"
sdist="$OUT/boxfork-$version.tar.gz"
[ -f "$wheel" ] && [ -f "$sdist" ] || { ls -l "$OUT"; stop "the build did not give $wheel and $sdist"; }
[ "$(find "$OUT" -type f | wc -l | tr -d ' ')" = 2 ] || { ls -l "$OUT"; stop "the build gave more than the wheel and the source archive"; }
"$T/build/bin/twine" check --strict "$wheel" "$sdist"

# A user: a new environment that has the wheel and nothing else. --no-index
# proves that the package needs no other package.
"$PYTHON" -m venv "$T/user"
"$T/user/bin/pip" install -q --disable-pip-version-check --no-index "$wheel"
(
	cd "$T"
	"$T/user/bin/python" - "$version" "$T/user" <<'EOF'
import importlib.metadata as metadata
import os
import sys

import boxfork

version, env = sys.argv[1], os.path.realpath(sys.argv[2])
where = os.path.realpath(boxfork.__file__)
assert where.startswith(env + os.sep), "boxfork came from %s, not from the wheel" % where
assert boxfork.__version__ == version, boxfork.__version__
assert metadata.version("boxfork") == version, metadata.version("boxfork")
assert not metadata.requires("boxfork"), metadata.requires("boxfork")
missing = [name for name in boxfork.__all__ if not hasattr(boxfork, name)]
assert not missing, missing
from boxfork import AsyncSandbox, Sandbox, Toolkit
import boxfork.aio
assert AsyncSandbox and Sandbox and Toolkit and boxfork.aio

meta = metadata.metadata("boxfork")
assert meta["License-Expression"] == "Apache-2.0", meta["License-Expression"]
assert meta.get_all("License-File") == ["LICENSE"], meta.get_all("License-File")
files = sorted(str(f) for f in metadata.files("boxfork"))
other = [f for f in files if not f.startswith(("boxfork/", "boxfork-%s.dist-info/" % version))]
assert not other, "the wheel has files outside the package: %s" % other
assert "boxfork/sandbox.py" in files and "boxfork/aio.py" in files and "boxfork/toolkit.py" in files, files
print("boxfork %s: the wheel installs with no other package, %d files" % (version, len(files)))
EOF
)
echo "python_package: $wheel and $sdist"
