#!/bin/sh
# Builds boxfork-openenv as PyPI gets it, and checks the package as a user
# gets it: the wheel, in a new environment, away from the source.
#
#   scripts/openenv_package.sh [directory for the files, default dist/openenv]
#
# The release workflow runs this and uploads the files it leaves.
#
# The check installs the wheel with `boxfork` from the wheel of the SDK of
# this tree, and with `openenv` and PyYAML from PyPI. Thus the check needs
# the network, and it does not wait for the SDK of this commit to reach PyPI.
#
# Settings: PYTHON (default python3), SDK_DIR (the folder that holds the
# wheel of sdk/python; without it, scripts/python_package.sh builds one).
set -eu
cd "$(dirname "$0")/.."

OUT="${1:-dist/openenv}"
PYTHON="${PYTHON:-python3}"
PKG=integrations/openenv
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
stop() { echo "openenv_package: $*" >&2; exit 1; }

version="$(sed -n 's/^version = "\(.*\)"$/\1/p' "$PKG/pyproject.toml")"
[ -n "$version" ] || stop "no version in $PKG/pyproject.toml"
init="$(sed -n 's/^__version__ = "\(.*\)"$/\1/p' "$PKG/src/boxfork_openenv/__init__.py")"
[ "$init" = "$version" ] || stop "pyproject.toml has the version $version, but boxfork_openenv.__version__ is $init"

# The license of the package is the license of the repository.
cmp -s LICENSE "$PKG/LICENSE" || stop "$PKG/LICENSE is not a copy of LICENSE"

# PyPI shows the README. A link to a file of the repository does not work there.
if grep -n '](\(\.\|[a-z][a-z_/-]*\.\(md\|py\)\)' "$PKG/README.md"; then
	stop "$PKG/README.md has a link that works only in the repository; give the full address"
fi

# The SDK of this tree, as a wheel. The package asks for `boxfork>=0.3`, and
# the check must prove that the code of this commit meets that floor, not
# that PyPI holds a version which does.
sdk_version="$(sed -n 's/^version = "\(.*\)"$/\1/p' sdk/python/pyproject.toml)"
[ -n "$sdk_version" ] || stop "no version in sdk/python/pyproject.toml"
sdk_dir="${SDK_DIR:-}"
if [ -z "$sdk_dir" ]; then
	echo "openenv_package: no SDK_DIR; scripts/python_package.sh builds the SDK"
	sh scripts/python_package.sh "$T/sdk" >"$T/sdk.log" 2>&1 || { cat "$T/sdk.log"; stop "the build of the Python SDK failed"; }
	sdk_dir="$T/sdk"
fi
sdk_wheel="$sdk_dir/boxfork-$sdk_version-py3-none-any.whl"
[ -f "$sdk_wheel" ] || stop "$sdk_dir holds no boxfork-$sdk_version-py3-none-any.whl; give SDK_DIR the folder of the wheel that scripts/python_package.sh built"

"$PYTHON" -m venv "$T/build"
"$T/build/bin/pip" install -q --disable-pip-version-check build==1.6.1 twine==7.0.0
rm -rf "$OUT"
mkdir -p "$OUT"
"$T/build/bin/python" -m build --outdir "$OUT" "$PKG" >"$T/build.log" 2>&1 || { cat "$T/build.log"; stop "the build failed"; }
wheel="$OUT/boxfork_openenv-$version-py3-none-any.whl"
sdist="$OUT/boxfork_openenv-$version.tar.gz"
[ -f "$wheel" ] && [ -f "$sdist" ] || { ls -l "$OUT"; stop "the build did not give $wheel and $sdist"; }
[ "$(find "$OUT" -type f | wc -l | tr -d ' ')" = 2 ] || { ls -l "$OUT"; stop "the build gave more than the wheel and the source archive"; }
"$T/build/bin/twine" check --strict "$wheel" "$sdist"

# What the wheel holds, before anything installs it: the package and its
# metadata, and nothing else. The tests and the example stay out of the
# wheel. They need the repository, the SDK of this tree, TRL and transformers,
# and the README points a reader at them on GitHub. The source archive keeps
# them, as the source of the package.
"$T/build/bin/python" - "$wheel" "$version" <<'EOF'
import sys
import zipfile

wheel, version = sys.argv[1], sys.argv[2]
names = sorted(zipfile.ZipFile(wheel).namelist())
package, info = "boxfork_openenv", "boxfork_openenv-%s.dist-info" % version
for want in ("boxfork_openenv/__init__.py", "boxfork_openenv/provider.py",
             "%s/METADATA" % info, "%s/licenses/LICENSE" % info):
    if want not in names:
        raise SystemExit("openenv_package: the wheel has no %s, and holds %s" % (want, names))
other = [name for name in names if name.split("/")[0] not in (package, info)]
if other:
    raise SystemExit("openenv_package: the wheel holds files outside the package: %s" % other)
print("the wheel holds %d files:" % len(names))
for name in names:
    print("  %s" % name)
EOF

# A user: a new environment with the wheel, the SDK of this tree, and the
# other dependencies from PyPI.
"$PYTHON" -m venv "$T/user"
"$T/user/bin/pip" install -q --disable-pip-version-check "$wheel" "$sdk_wheel"
"$T/user/bin/pip" check
(
	cd "$T"
	"$T/user/bin/python" - "$version" "$T/user" "$sdk_version" <<'EOF'
import importlib.metadata as metadata
import os
import re
import sys

import boxfork_openenv

version, env, sdk = sys.argv[1], os.path.realpath(sys.argv[2]), sys.argv[3]
where = os.path.realpath(boxfork_openenv.__file__)
assert where.startswith(env + os.sep), "boxfork_openenv came from %s, not from the wheel" % where
assert boxfork_openenv.__version__ == version, boxfork_openenv.__version__
assert metadata.version("boxfork-openenv") == version, metadata.version("boxfork-openenv")
# `boxfork` is the SDK of this tree, and not whatever version PyPI holds.
assert metadata.version("boxfork") == sdk, metadata.version("boxfork")

from boxfork_openenv import BoxforkProvider, pooled_sandboxes
assert BoxforkProvider and pooled_sandboxes
missing = [name for name in boxfork_openenv.__all__ if not hasattr(boxfork_openenv, name)]
assert not missing, missing
# OpenEnv reaches the provider through this class, so the provider is of no
# use to a client of OpenEnv without it.
from openenv.core.containers.runtime.providers import ContainerProvider
assert issubclass(BoxforkProvider, ContainerProvider), BoxforkProvider.__mro__

meta = metadata.metadata("boxfork-openenv")
assert meta["License-Expression"] == "Apache-2.0", meta["License-Expression"]
assert meta.get_all("License-File") == ["LICENSE"], meta.get_all("License-File")
needs = sorted(re.match(r"[A-Za-z0-9._-]+", need).group(0).lower()
               for need in metadata.requires("boxfork-openenv"))
assert needs == ["boxfork", "openenv", "pyyaml"], needs
print("boxfork-openenv %s: the wheel installs with boxfork %s of this tree, and %s"
      % (version, sdk, ", ".join(needs)))
EOF
)
echo "openenv_package: $wheel and $sdist"
