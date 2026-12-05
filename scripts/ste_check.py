#!/usr/bin/env python3
"""Check Markdown files against the mechanical rules of docs/STYLE.md.

    python3 scripts/ste_check.py [--warnings] FILE...

Errors (exit status 1): a sentence or a paragraph that is too long, a
contraction, a word that is not approved, a perfect tense. Warnings (shown
with --warnings, never an error): a possible passive voice or "-ing" verb.
The checker has no dictionary: it finds what a pattern can find.
"""
import re
import sys

MAX_PROCEDURE = 20
MAX_DESCRIPTION = 25
MAX_PARAGRAPH = 6

BANNED = [
    (r"\b\w+n't\b", "contraction"),
    (r"\b(it|that|there|what|here|let|who|he|she)'s\b", "contraction"),
    (r"\b\w+'(re|ve|ll|d)\b", "contraction"),
    (r"\b(should|shall|may|might|would|could)\b", 'not approved: write "must" or "can"'),
    (r"\butili[sz]e[sd]?\b", 'not approved: write "use"'),
    (r"\bin order to\b", 'write "to"'),
    (r"\bvia\b", 'not approved: write "through" or "with"'),
    (r"\b(e\.g\.|i\.e\.|etc\.?)(?=\W|$)", "Latin abbreviation"),
    (r"\bcarr(y|ies|ied) out\b", 'write "do"'),
    (r"\b(has|have|had) (not )?(been|\w+ed)\b", "perfect tense"),
    (r"\b(is|are|was|were) (not )?being\b", "progressive passive"),
    (r"\bplease\b", "not approved in an instruction"),
]
WARN = [
    (r"\b(is|are|was|were|am) (not )?(?!missing\b|nothing\b|something\b|during\b)\w{3,}ing\b", '"-ing" verb form?'),
    (r"\b(is|are|was|were|be) (not )?(?!used\b|called\b|named\b|stopped\b|paused\b|suspended\b|permitted\b|proven\b|installed\b|connected\b|closed\b|mounted\b)\w{3,}ed\b", "passive voice?"),
]
# Text between quotation marks is an example of what not to write.
QUOTED = re.compile(r'"[^"\n]*"')
CODE = re.compile(r"`[^`\n]*`")
LINK = re.compile(r"!?\[([^\]]*)\]\([^)]*\)")
SENTENCE_END = re.compile(r"(?<=[.?!:])\s+(?=[A-Z`\[(*\"0-9])")
ITEM = re.compile(r"^\s*(?:([-*+])|(\d+)[.)])\s+")


def blocks(lines):
    """Yield (first line number, ordered, text) for each paragraph or list item."""
    fence, start, ordered, buf = False, 0, False, []

    def flush():
        nonlocal buf
        if buf:
            yield start, ordered, " ".join(buf)
        buf = []

    for n, raw in enumerate(lines, 1):
        line = raw.rstrip("\n")
        if line.lstrip().startswith(("```", "~~~")):
            yield from flush()
            fence = not fence
            continue
        if fence:
            continue
        s = line.strip()
        if not s or s.startswith(("#", "|", "<!--", ">")) and not s.startswith("> "):
            yield from flush()
            continue
        if s.startswith("> "):
            s = s[2:]
        m = ITEM.match(line)
        if m:
            yield from flush()
            start, ordered, buf = n, m.group(2) is not None, [line[m.end():].strip()]
        elif buf:
            buf.append(s)
        else:
            start, ordered, buf = n, False, [s]
    yield from flush()


def clean(text):
    text = LINK.sub(lambda m: m.group(1) or "LINK", text)
    text = CODE.sub("CODE", text)
    return re.sub(r"[*_]{1,3}", "", text)


def words(sentence):
    return [w for w in sentence.split() if re.search(r"[A-Za-z0-9]", w)]


def check(path, show_warnings):
    errors = 0
    with open(path, encoding="utf-8") as f:
        lines = f.readlines()
    for n, ordered, raw in blocks(lines):
        text = clean(raw)
        sentences = [s for s in SENTENCE_END.split(text) if words(s)]
        limit = MAX_PROCEDURE if ordered else MAX_DESCRIPTION
        for s in sentences:
            count = len(words(QUOTED.sub("QUOTE", s)))
            if count > limit:
                print("%s:%d: sentence of %d words (maximum %d): %s" % (path, n, count, limit, s[:70]))
                errors += 1
        if len(sentences) > MAX_PARAGRAPH:
            print("%s:%d: paragraph of %d sentences (maximum %d)" % (path, n, len(sentences), MAX_PARAGRAPH))
            errors += 1
        plain = QUOTED.sub("QUOTE", text)
        for pattern, why in BANNED:
            for m in re.finditer(pattern, plain, re.IGNORECASE):
                print('%s:%d: "%s": %s' % (path, n, m.group(0), why))
                errors += 1
        if show_warnings:
            for pattern, why in WARN:
                for m in re.finditer(pattern, plain, re.IGNORECASE):
                    print('%s:%d: warning: "%s": %s' % (path, n, m.group(0), why))
    return errors


def main(argv):
    show_warnings = "--warnings" in argv
    paths = [a for a in argv if not a.startswith("--")]
    if not paths:
        print(__doc__.strip())
        return 2
    total = sum(check(p, show_warnings) for p in paths)
    if total:
        print("%d error(s)" % total)
    return 1 if total else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
