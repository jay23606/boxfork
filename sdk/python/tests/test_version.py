"""One release has one version: the Python package, ``boxfork.__version__``
and the images that the Helm chart runs by default all carry it."""

import os
import re
import unittest

SDK = os.path.join(os.path.dirname(__file__), "..")


def found(path, pattern):
    with open(os.path.join(SDK, *path), encoding="utf-8") as f:
        got = re.findall(pattern, f.read(), re.MULTILINE)
    if len(got) != 1:
        raise AssertionError("%s: %d lines match %s" % ("/".join(path), len(got), pattern))
    return got[0]


class OneVersion(unittest.TestCase):
    def test_the_package_the_module_and_the_chart_have_one_version(self):
        package = found(["pyproject.toml"], r'^version = "(.*)"$')
        module = found(["src", "boxfork", "__init__.py"], r'^__version__ = "(.*)"$')
        chart = found(["..", "..", "operator", "chart", "Chart.yaml"], r'^appVersion: "?([^"\n]*)"?$')
        self.assertRegex(package, r"^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$")
        self.assertEqual(module, package, "boxfork.__version__; run scripts/set_version.sh")
        self.assertEqual(chart, package, "operator/chart/Chart.yaml appVersion; run scripts/set_version.sh")


if __name__ == "__main__":
    unittest.main()
