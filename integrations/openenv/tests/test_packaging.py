"""What the package says it needs, against the releases of this repository.

`pip install boxfork-openenv` reads `pyproject.toml` and nothing else. The
SDK of this tree is not on that path: pip resolves `boxfork` from PyPI, and
it may pick the oldest version that the floor allows. So the floor must name
a release that holds every name the provider imports, or the package does
not even import.

The tests read the floor, the names of the imports, and the SDK of each
release of this repository. They need no daemon and no network.
"""

import ast
import os
import re
import subprocess
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.normpath(os.path.join(HERE, "..", "..", ".."))
PYPROJECT = os.path.join(ROOT, "integrations", "openenv", "pyproject.toml")
SDK_PYPROJECT = os.path.join(ROOT, "sdk", "python", "pyproject.toml")
PROVIDER = os.path.join(HERE, "..", "src", "boxfork_openenv", "provider.py")

#: The files of the SDK that a release has to hold the names in, as `git
#: show <tag>:<path>` names them.
SDK_INIT = "sdk/python/src/boxfork/__init__.py"
SDK_SANDBOX = "sdk/python/src/boxfork/sandbox.py"

#: What the provider calls on a sandbox. A name of the import list alone
#: would not catch an SDK that has the class and not the method.
SANDBOX_METHODS = ("forward",)

sys.path.insert(0, os.path.join(HERE, "..", "src"))
sys.path.insert(0, os.path.join(HERE, "..", "..", "..", "sdk", "python", "src"))

import boxfork
import bound


def read(path):
    with open(path, encoding="utf-8") as text:
        return text.read()


def version(text):
    """A version as three numbers, so that `0.3` and `0.2.0` compare."""
    numbers = [int(part) for part in re.findall(r"\d+", text)][:3]
    return tuple(numbers + [0] * (3 - len(numbers)))


def floor_of(package, text):
    """The lowest version of `package` that a pyproject.toml allows."""
    found = re.search(r'"%s>=([0-9.]+)' % re.escape(package), text)
    return found.group(1) if found else None


def imports_from_boxfork():
    """The names that provider.py imports from the SDK."""
    names = set()
    for node in ast.walk(ast.parse(read(PROVIDER))):
        if isinstance(node, ast.ImportFrom) and node.module == "boxfork":
            names.update(alias.name for alias in node.names)
    return names


def git(*args):
    """What a git command printed. None when git could not run it.

    A machine without git, and a copy of these files that is not a
    repository, both give None. The test then says what it needed, rather
    than showing a traceback of `subprocess`.
    """
    try:
        done = subprocess.run(("git", "-C", ROOT) + args, capture_output=True, text=True)
    except OSError:
        return None
    return done.stdout if done.returncode == 0 else None


def releases():
    """The version tags of this repository, oldest first."""
    tags = git("tag") or ""
    found = [tag for tag in tags.split() if re.fullmatch(r"v\d+(\.\d+)*", tag)]
    return sorted(found, key=version)


class TestWhatTheProviderImports(bound.TestCase):
    """Every name of the import list is in the SDK of this tree."""

    def test_the_sdk_of_this_tree_has_every_name_that_the_provider_imports(self):
        names = imports_from_boxfork()
        self.assertIn("Sandbox", names, "the import list of provider.py is read, not guessed")
        for name in sorted(names):
            with self.subTest(name=name):
                self.assertTrue(hasattr(boxfork, name),
                                "boxfork of this tree has no %s" % name)

    def test_the_sdk_of_this_tree_has_every_method_that_the_provider_calls(self):
        for name in SANDBOX_METHODS:
            with self.subTest(method=name):
                self.assertTrue(hasattr(boxfork.Sandbox, name),
                                "boxfork.Sandbox of this tree has no %s" % name)


class TestTheFloorOnTheSdk(bound.TestCase):
    """The floor on `boxfork` names a release that the package can use.

    The port bridge, which gives the provider `PortForward` and
    `Sandbox.forward`, arrived after the release 0.2.0. A floor at or below
    that release lets pip resolve an SDK without the bridge, and then
    `import boxfork_openenv` raises an ImportError.
    """

    def setUp(self):
        super().setUp()
        self.floor = floor_of("boxfork", read(PYPROJECT))
        self.assertIsNotNone(self.floor, "pyproject.toml names no floor for boxfork")
        self.tags = releases()
        self.assertTrue(
            self.tags,
            "this repository shows no version tag, so the releases cannot be read. "
            "Run `git fetch --tags`, or check out the repository with its tags "
            "(actions/checkout with fetch-depth: 0).")

    def allowed(self):
        """The releases that the floor allows, oldest first."""
        return [tag for tag in self.tags if version(tag) >= version(self.floor)]

    def misses(self, tag):
        """The names that the SDK of a release does not hold."""
        exports = git("show", "%s:%s" % (tag, SDK_INIT)) or ""
        sandbox = git("show", "%s:%s" % (tag, SDK_SANDBOX)) or ""
        gone = {name for name in imports_from_boxfork()
                if not re.search(r"\b%s\b" % re.escape(name), exports)}
        gone.update("Sandbox.%s" % name for name in SANDBOX_METHODS
                    if not re.search(r"\bdef %s\(" % re.escape(name), sandbox))
        return gone

    def test_the_floor_names_a_release_that_has_every_name(self):
        """pip may install exactly the floor, so that release must work.

        A floor above every release is right only while no release holds the
        names. Once one does, the floor must name it, or pip refuses an SDK
        that would have worked.
        """
        allowed = self.allowed()
        if allowed:
            self.assertEqual(
                self.misses(allowed[0]), set(),
                "the floor boxfork>=%s allows the release %s, whose SDK lacks those "
                "names. pip would install it and `import boxfork_openenv` would raise "
                "an ImportError. Raise the floor to the release that holds them."
                % (self.floor, allowed[0]))
        else:
            self.assertNotEqual(
                self.misses(self.tags[-1]), set(),
                "the floor boxfork>=%s is above every release, and the newest release "
                "%s already holds every name the provider imports. Lower the floor to "
                "it." % (self.floor, self.tags[-1]))

    def test_the_floor_is_not_below_the_version_of_the_sdk_in_this_tree(self):
        """The SDK of this tree is the one the tests and the proofs run
        against. A floor below it promises an SDK that nothing here tried."""
        found = re.search(r'(?m)^version = "([0-9.]+)"', read(SDK_PYPROJECT))
        self.assertIsNotNone(found, "sdk/python/pyproject.toml names no version")
        self.assertGreaterEqual(
            version(self.floor), version(found.group(1)),
            "the package asks for boxfork>=%s and the SDK of this tree is %s. "
            "The floor must not be below the SDK that the tests run against."
            % (self.floor, found.group(1)))


if __name__ == "__main__":
    unittest.main()
