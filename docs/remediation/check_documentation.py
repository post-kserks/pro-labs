#!/usr/bin/env python3
"""Check repository documentation inventory, relative link targets and Markdown anchors."""

from collections import defaultdict
from functools import lru_cache
from html import unescape
from pathlib import Path
import os
import re
import subprocess
import sys
import unicodedata
from urllib.parse import quote, unquote, urlsplit


ROOT = Path(__file__).resolve().parents[2]
REGISTER = ROOT / "docs/remediation/DOCUMENTATION.md"
FENCE = re.compile(r"^\s*(`{3,}|~{3,})")
HEADING = re.compile(r"^\s{0,3}#+\s+(.*?)\s*#*$")
INLINE_LINK = re.compile(r"\]\((<[^>]+>|[^)\s]+)")
REFERENCE_LINK = re.compile(r"^\s*\[[^]]+\]:\s+(<[^>]+>|[^\s]+)")
EXPLICIT_ID = re.compile(r"""<(?:a|div|span)\b[^>]+(?:id|name)=["']([^"']+)["']""")


def tracked_files(*patterns):
    raw = subprocess.check_output(
        ["git", "-c", "core.fsmonitor=false", "ls-files", "-z", "--", *patterns],
        cwd=ROOT,
    )
    return {ROOT / os.fsdecode(path) for path in raw.split(b"\0") if path}


def visible_lines(path):
    fence_marker = None
    for index, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        fence = FENCE.match(line)
        if fence:
            marker = fence[1][0]
            if fence_marker is None:
                fence_marker = marker
            elif fence_marker == marker:
                fence_marker = None
        elif fence_marker is None:
            yield index, line


@lru_cache(maxsize=None)
def anchors(path):
    ids = set()
    seen = defaultdict(int)
    for _, line in visible_lines(path):
        ids.update(EXPLICIT_ID.findall(line))
        heading = HEADING.match(line)
        if heading:
            text = unescape(heading[1]).replace("`", "").lower()
            slug = "".join(
                char for char in text
                if char in " _-" or unicodedata.category(char)[0] in "LN"
            ).replace(" ", "-")
            occurrence = seen[slug]
            ids.add(f"{slug}-{occurrence}" if occurrence else slug)
            seen[slug] += 1
    return ids


def main():
    tracked_markdown = tracked_files("*.md")
    paths = tracked_markdown | {
        doc
        for directory in ("docs", "server/docs")
        for doc in (ROOT / directory).rglob("*.md")
    }
    tracked_inventory = tracked_markdown | tracked_files("docs", "server/docs")
    inventory = tracked_inventory | paths
    register = REGISTER.read_text(encoding="utf-8")
    errors = []
    for path in sorted(inventory):
        name = path.relative_to(ROOT).as_posix()
        href = quote(os.path.relpath(path, REGISTER.parent), safe="/._-")
        if f"[`{name}`]({href})" not in register:
            errors.append(f"{REGISTER.relative_to(ROOT)}: missing inventory entry for {name}")

    references = 0
    for path in sorted(paths):
        if not path.is_file():
            errors.append(f"Missing tracked Markdown file {path.relative_to(ROOT)}")
            continue
        for index, line in visible_lines(path):
            for raw in INLINE_LINK.findall(line) + REFERENCE_LINK.findall(line):
                link = urlsplit(raw.strip("<>"))
                if link.scheme or link.netloc:
                    continue
                references += 1
                target = path.parent / unquote(link.path) if link.path else path
                if not target.exists():
                    errors.append(f"{path.relative_to(ROOT)}:{index}: missing {raw}")
                elif (
                    link.fragment and target.suffix.lower() == ".md"
                    and unquote(link.fragment) not in anchors(target)
                ):
                    errors.append(f"{path.relative_to(ROOT)}:{index}: missing anchor {raw}")

    for error in errors:
        print(error, file=sys.stderr)
    print(
        f"{len(tracked_inventory)} tracked paths, {len(inventory)} total inventory paths, {len(paths)} Markdown inputs, "
        f"{references} relative references, {len(errors)} errors."
    )
    return bool(errors)


if __name__ == "__main__":
    sys.exit(main())
