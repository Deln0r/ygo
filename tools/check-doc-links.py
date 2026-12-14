#!/usr/bin/env python3
"""Check the links of the repository's Markdown files, offline.

usage: check-doc-links.py [root]

Every relative link (inline, reference-style, <a href>, images) in a *.md
file under root must name a file or directory that exists; a link with a
#fragment into a Markdown file (or a directory, meaning its README.md)
must name a heading of that file as GitHub renders its id, or an explicit
<a id> / <a name>. Paths starting with / are taken from root. URLs with a
scheme are not fetched. Prints file:line: problem for each and exits 1
when there is any.
"""
import os
import re
import sys
import unicodedata
from urllib.parse import unquote

SKIP_DIRS = {".git", "node_modules", "testdata", "target", "out", "vendor"}

FENCE = re.compile(r"^\s{0,3}(```+|~~~+)")
ATX = re.compile(r"^\s{0,3}(#{1,6})\s+(.*?)\s*#*\s*$")
# A link destination is <anything but > or a newline> or a run without
# spaces; an optional title follows in "", '' or ().
INLINE = re.compile(r"!?\[((?:[^\[\]]|\[[^\[\]]*\])*)\]\(\s*(?:<([^>\n]*)>|([^)\s]*))(?:\s+(?:\"[^\"]*\"|'[^']*'|\([^)]*\)))?\s*\)")
REFDEF = re.compile(r"^\s{0,3}\[([^\]]+)\]:\s*(?:<([^>\n]*)>|(\S+))(?:\s+.*)?$")
HREF = re.compile(r"<a\s[^>]*href=(?:\"([^\"]+)\"|'([^']+)')", re.I)
EXPLICIT = re.compile(r"<[a-z]+\s[^>]*(?:id|name)=(?:\"([^\"]+)\"|'([^']+)')", re.I)
CODESPAN = re.compile(r"(`+)(.+?)\1")


def rendered(text):
    """The text GitHub shows for a heading's source."""
    text = re.sub(r"!\[([^\]]*)\]\([^)]*\)", r"\1", text)
    text = re.sub(r"\[([^\]]*)\]\([^)]*\)", r"\1", text)
    text = re.sub(r"\[([^\]]*)\]\[[^\]]*\]", r"\1", text)
    text = CODESPAN.sub(lambda m: m.group(2), text)
    text = re.sub(r"<[^>]+>", "", text)
    text = re.sub(r"(\*\*|__|\*)", "", text)
    return text


def slug(text):
    """GitHub's heading id (github-slugger): lowercase, letters, marks,
    numbers, '_' and '-' kept, every space becomes '-', the rest goes."""
    out = []
    for ch in rendered(text).strip().lower():
        if ch == " ":
            out.append("-")
        elif ch in "-_" or unicodedata.category(ch)[0] in "LMN":
            out.append(ch)
    return "".join(out)


def scan(path):
    """Yield (line number, line) outside fenced code, code spans blanked."""
    fence = None
    with open(path, encoding="utf-8") as f:
        for n, line in enumerate(f, 1):
            m = FENCE.match(line)
            if m:
                mark = m.group(1)[0]
                if fence is None:
                    fence = mark
                    continue
                if fence == mark:
                    fence = None
                    continue
            if fence is not None:
                continue
            yield n, line


anchors_cache = {}


def anchors(path):
    if path in anchors_cache:
        return anchors_cache[path]
    used = set()
    for _, line in scan(path):
        m = ATX.match(line)
        if m:
            base = slug(m.group(2))
            s, k = base, 0
            while s in used:
                k += 1
                s = f"{base}-{k}"
            used.add(s)
        for a, b in EXPLICIT.findall(line):
            used.add(a or b)
    anchors_cache[path] = used
    return used


def targets(path):
    """(line, target) for every link in the file."""
    for n, line in scan(path):
        text = CODESPAN.sub(lambda m: " " * len(m.group(0)), line)
        m = REFDEF.match(text)
        if m:
            yield n, m.group(2) if m.group(2) is not None else m.group(3)
            continue
        for m in INLINE.finditer(text):
            yield n, m.group(2) if m.group(2) is not None else m.group(3)
        for a, b in HREF.findall(text):
            yield n, a or b


def check(root):
    problems = []
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = sorted(d for d in dirnames if d not in SKIP_DIRS)
        for name in sorted(filenames):
            if not name.endswith(".md"):
                continue
            path = os.path.join(dirpath, name)
            rel = os.path.relpath(path, root)
            for n, target in targets(path):
                if not target or re.match(r"^[a-z][a-z0-9+.-]*:", target, re.I) or target.startswith("//"):
                    continue
                file_part, _, frag = target.partition("#")
                file_part = unquote(file_part.split("?", 1)[0])
                if file_part == "":
                    dest = path
                elif file_part.startswith("/"):
                    dest = os.path.normpath(os.path.join(root, file_part.lstrip("/")))
                else:
                    dest = os.path.normpath(os.path.join(dirpath, file_part))
                if not os.path.exists(dest):
                    problems.append(f"{rel}:{n}: {target}: no such file or directory")
                    continue
                if not frag:
                    continue
                if os.path.isdir(dest):
                    dest = os.path.join(dest, "README.md")
                    if not os.path.exists(dest):
                        problems.append(f"{rel}:{n}: {target}: a fragment into a directory without README.md")
                        continue
                if not dest.endswith(".md"):
                    continue  # line anchors of source files and the like
                if unquote(frag) not in anchors(dest):
                    problems.append(f"{rel}:{n}: {target}: no heading or anchor #{frag} in {os.path.relpath(dest, root)}")
    return problems


def main():
    root = os.path.abspath(sys.argv[1] if len(sys.argv) > 1 else ".")
    problems = check(root)
    for p in problems:
        print(p)
    if problems:
        print(f"check-doc-links: {len(problems)} broken link(s)", file=sys.stderr)
        sys.exit(1)


if __name__ == "__main__":
    main()
