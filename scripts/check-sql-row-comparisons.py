#!/usr/bin/env python3
"""Fails on a row-value ordering comparison in SQL that PostgreSQL or Yugabyte runs.

usage: check-sql-row-comparisons.py [PATH ...]

A row-value ordering comparison is `(a, b) > (x, y)`, or `<`, `<=`, `>=`, with a
row constructor (a parenthesised list with a top-level comma, or ROW(...)) on
either side. On a colocated Yugabyte database (2026.1) such a comparison that
becomes an index scan's lower bound in index order returns no rows and reads no
storage, so a keyset page or sweep silently ends early. The scalar form
`a >= x AND (a > x OR b > y)` is answered correctly on every layout.

Scanned without arguments: the .sql files and the string literals of the Go
files (tests excluded) of the services, pkg and cli, apart from the ClickHouse
code in CLICKHOUSE_PATHS, where tuple comparisons are ClickHouse's own and do
not reach Yugabyte. With arguments, exactly those files are scanned.
"""

from __future__ import annotations

import os
import re
import subprocess
import sys
from pathlib import Path

SCANNED = ["api_*/*.sql", "api_*/*.go", "pkg/*.sql", "pkg/*.go", "cli/*.sql", "cli/*.go"]

# Code that only talks to ClickHouse.
CLICKHOUSE_PATHS = (
    "api_analytics_ingest/",
    "api_analytics_query/internal/grpc/",
    "api_analytics_query/internal/handlers/",
    "api_analytics_query/internal/scheduler/",
    "api_analytics_query/internal/database/periscopequerydb/",
    "api_analytics_query/internal/datamigrations/",
    "api_analytics_query/cmd/",
    "pkg/database/sql/clickhouse/",
)

REASON = (
    "row-value ordering comparison; on a colocated Yugabyte database a row comparison that is an "
    "index scan's lower bound in index order returns no rows. Write it as scalars: "
    "(a, b) > (x, y) becomes a >= x AND (a > x OR b > y), "
    "(a, b) < (x, y) becomes a <= x AND (a < x OR b < y)"
)

IDENT_CHAR = re.compile(r"[A-Za-z0-9_$]")
OPERATOR_CHARS = set("<>=!~+-*/%^&|#@?")


def go_string_literals(text: str) -> list[tuple[int, str]]:
    """Returns (offset, body) of every Go string literal, skipping comments and runes."""
    out = []
    i, n = 0, len(text)
    while i < n:
        c = text[i]
        if text.startswith("//", i):
            j = text.find("\n", i)
            i = n if j < 0 else j
        elif text.startswith("/*", i):
            j = text.find("*/", i + 2)
            i = n if j < 0 else j + 2
        elif c == "`":
            j = text.find("`", i + 1)
            j = n if j < 0 else j
            out.append((i + 1, text[i + 1 : j]))
            i = j + 1
        elif c == '"' or c == "'":
            j = i + 1
            while j < n and text[j] != c and text[j] != "\n":
                j += 2 if text[j] == "\\" else 1
            if c == '"':
                out.append((i + 1, text[i + 1 : j]))
            i = j + 1
        else:
            i += 1
    return out


def blank_sql(text: str) -> str:
    """Replaces SQL comments and quoted literals with spaces, keeping offsets."""
    chars = list(text)
    i, n = 0, len(text)

    def blank(a: int, b: int) -> None:
        for k in range(a, min(b, n)):
            if chars[k] != "\n":
                chars[k] = " "

    while i < n:
        if text.startswith("--", i):
            j = text.find("\n", i)
            j = n if j < 0 else j
            blank(i, j)
            i = j
        elif text.startswith("/*", i):
            j = text.find("*/", i + 2)
            j = n if j < 0 else j + 2
            blank(i, j)
            i = j
        elif text[i] == "'":
            j = i + 1
            while j < n:
                if text[j] == "'" and text.startswith("''", j):
                    j += 2
                elif text[j] == "'":
                    break
                else:
                    j += 1
            blank(i + 1, j)
            i = j + 1
        elif text[i] == "$" and (m := re.match(r"\$([A-Za-z_]*)\$", text[i:])):
            # Dollar-quoted bodies (functions) are SQL too, so only the tags are blanked.
            blank(i, i + len(m.group(0)))
            i += len(m.group(0))
        else:
            i += 1
    return "".join(chars)


def has_top_level_comma(s: str) -> bool:
    depth = 0
    for c in s:
        if c in "([{":
            depth += 1
        elif c in ")]}":
            depth -= 1
        elif c == "," and depth == 0:
            return True
    return False


SQL_KEYWORDS = {
    "and", "or", "not", "where", "on", "when", "then", "else", "having", "select", "by",
    "row", "in", "is", "as", "from", "set", "case", "return", "returning", "using", "values",
}


def is_row(text: str, open_idx: int, close_idx: int) -> bool:
    if not has_top_level_comma(text[open_idx + 1 : close_idx]):
        return False
    j = open_idx - 1
    while j >= 0 and text[j] in " \t\r\n":
        j -= 1
    end = j + 1
    while j >= 0 and IDENT_CHAR.match(text[j]):
        j -= 1
    word = text[j + 1 : end]
    # A name directly before the parenthesis is a function call (COALESCE(a, b)),
    # unless it is ROW or a keyword.
    return word == "" or word.lower() in SQL_KEYWORDS or word.startswith("$")


def match_back(text: str, close_idx: int) -> int:
    depth = 0
    for k in range(close_idx, -1, -1):
        if text[k] == ")":
            depth += 1
        elif text[k] == "(":
            depth -= 1
            if depth == 0:
                return k
    return -1


def match_forward(text: str, open_idx: int) -> int:
    depth = 0
    for k in range(open_idx, len(text)):
        if text[k] == "(":
            depth += 1
        elif text[k] == ")":
            depth -= 1
            if depth == 0:
                return k
    return -1


def row_comparisons(sql: str) -> list[int]:
    """Returns offsets of the ordering operators that compare row values."""
    text = blank_sql(sql)
    found = []
    i, n = 0, len(text)
    while i < n:
        c = text[i]
        if c not in "<>":
            i += 1
            continue
        start = i
        while i < n and text[i] in OPERATOR_CHARS:
            i += 1
        op = text[start:i]
        if op not in ("<", ">", "<=", ">="):
            continue
        left = start - 1
        while left >= 0 and text[left] in " \t\r\n":
            left -= 1
        right = i
        while right < n and text[right] in " \t\r\n":
            right += 1
        row = False
        if left >= 0 and text[left] == ")":
            open_idx = match_back(text, left)
            row = open_idx >= 0 and is_row(text, open_idx, left)
        if not row and right < n:
            open_idx = right
            m = re.match(r"ROW\s*\(", text[right:], re.IGNORECASE)
            if m:
                open_idx = right + m.end() - 1
            if text[open_idx] == "(":
                close_idx = match_forward(text, open_idx)
                row = close_idx > 0 and is_row(text, open_idx, close_idx)
        if row:
            found.append(start)
    return found


def line_of(text: str, offset: int) -> int:
    return text.count("\n", 0, offset) + 1


def scan(path: Path) -> list[str]:
    text = path.read_text(encoding="utf-8", errors="replace")
    hits = []
    if path.suffix == ".go":
        for offset, body in go_string_literals(text):
            hits += [offset + o for o in row_comparisons(body)]
    else:
        hits = row_comparisons(text)
    return [f"{path}:{line_of(text, o)}: {REASON}" for o in sorted(set(hits))]


def default_files(root: Path) -> list[Path]:
    listed = subprocess.run(
        ["git", "ls-files", "--cached", "--others", "--exclude-standard", "--", *SCANNED],
        cwd=root, check=True, capture_output=True, text=True,
    ).stdout.split()
    return [
        Path(f) for f in listed
        if not f.endswith("_test.go") and not f.startswith(CLICKHOUSE_PATHS) and (root / f).is_file()
    ]


def main(argv: list[str]) -> int:
    root = Path(__file__).resolve().parent.parent
    files = [Path(a) for a in argv]
    if not argv:
        os.chdir(root)
        files = default_files(root)
    violations = []
    for f in files:
        violations += scan(f)
    for v in violations:
        print(v, file=sys.stderr)
    if violations:
        print(f"check-sql-row-comparisons: {len(violations)} row-value ordering comparison(s)", file=sys.stderr)
        return 1
    print(f"check-sql-row-comparisons: no row-value ordering comparison in {len(files)} files")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
