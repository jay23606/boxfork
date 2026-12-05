#!/usr/bin/env python3
"""Check the links between the Markdown pages of the repository.

    python3 scripts/docs_links.py FILE...

For each relative link: the file must exist, and a "#section" part must be a
heading of the page it points to. Links to the web are not opened.
"""
import os
import re
import sys

LINK = re.compile(r"(?<!\!)\[[^\]]*\]\(([^)\s]+)(?:\s+\"[^\"]*\")?\)")
FENCE = re.compile(r"^\s*(```|~~~)")
HEADING = re.compile(r"^#{1,6}\s+(.*?)\s*#*\s*$")


def slug(heading):
    """The anchor GitHub gives a heading."""
    text = re.sub(r"\[([^\]]*)\]\([^)]*\)", r"\1", heading)
    text = re.sub(r"[`*_]", "", text).strip().lower()
    text = re.sub(r"[^\w\- ]", "", text)
    return text.replace(" ", "-")


def read(path):
    """The lines of a page outside its code blocks, with their numbers."""
    out, fence = [], False
    with open(path, encoding="utf-8") as f:
        for n, line in enumerate(f, 1):
            if FENCE.match(line):
                fence = not fence
                continue
            if not fence:
                out.append((n, line.rstrip("\n")))
    return out


def anchors(path, cache={}):
    if path not in cache:
        seen, found = {}, set()
        for _, line in read(path):
            m = HEADING.match(line)
            if m:
                s = slug(m.group(1))
                k = seen.get(s, 0)
                seen[s] = k + 1
                found.add(s if k == 0 else "%s-%d" % (s, k))
        cache[path] = found
    return cache[path]


def check(path):
    errors = 0
    here = os.path.dirname(path)
    for n, line in read(path):
        line = re.sub(r"`[^`]*`", "", line)
        for target in LINK.findall(line):
            if re.match(r"^[a-z][a-z0-9+.-]*:", target):
                continue
            file, _, frag = target.partition("#")
            dest = os.path.normpath(os.path.join(here, file)) if file else path
            if not os.path.exists(dest):
                print("%s:%d: no such file: %s" % (path, n, target))
                errors += 1
            elif frag and dest.endswith(".md") and frag.lower() not in anchors(dest):
                print("%s:%d: no such section: %s" % (path, n, target))
                errors += 1
    return errors


def main(argv):
    if not argv:
        print(__doc__.strip())
        return 2
    total = sum(check(p) for p in argv)
    if total:
        print("%d broken link(s)" % total)
    return 1 if total else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
