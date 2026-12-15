"""Mutation testing (README: Mutation testing): mutmut changes the bot's code one small piece at a
time and runs the tests that cover it. A change the tests still pass with is a survivor: a test is
missing, or the change makes no difference.

    python tools/mutation.py                      # the functions changed since origin/main
    python tools/mutation.py --base origin/x      # ... since another branch
    python tools/mutation.py matching redaction   # whole modules
    python tools/mutation.py deploy.updater       # ... named in full outside ciabot/
    python tools/mutation.py --all                # everything: hours

For a branch, mutmut changes the whole of each top-level function or method with a changed line,
but only survivors in the innermost function around a changed line count: a slash command defined
inside register_commands is judged alone, not with every other command in it.

Exits 1 when anything survives, after showing each survivor's change. tests/conftest.py caps each
worker's memory, so a mutant that makes the code loop and allocate fails its tests instead of taking
the machine.
"""

from __future__ import annotations

import argparse
import ast
import fnmatch
import os
import re
import shutil
import subprocess
import sys
import tomllib
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent  # impl/python
PACKAGE = "ciabot"
# What mutmut mutates (pyproject.toml: [tool.mutmut]): the bot's package and the server's updater.
SOURCES = tomllib.loads((ROOT / "pyproject.toml").read_text())["tool"]["mutmut"]["source_paths"]
# Statuses that mean the tests never noticed the change.
MISSED = ("survived", "no tests", "suspicious", "not checked")
HUNK = re.compile(r"^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@", re.M)
# A mutant's diff from mutmut show: where its function's hunk starts, counted from the function's line.
SHOW_HUNK = re.compile(r"^@@ -(\d+)", re.M)
DEF = (ast.FunctionDef, ast.AsyncFunctionDef)


def git(*args: str) -> str:
    return subprocess.run(["git", *args], cwd=ROOT, check=True, capture_output=True, text=True).stdout


def module_name(path: str) -> str:
    """ciabot/sub/name.py (relative to impl/python) -> ciabot.sub.name"""
    return path.removesuffix(".py").replace("/", ".")


def functions(source: str):
    """(mutmut's name, first line, last line) of each function and method mutmut can mutate."""
    for node in ast.parse(source).body:
        if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)):
            yield f"x_{node.name}", first_line(node), node.end_lineno
        elif isinstance(node, ast.ClassDef):
            for item in node.body:
                if isinstance(item, (ast.FunctionDef, ast.AsyncFunctionDef)):
                    yield f"xǁ{node.name}ǁ{item.name}", first_line(item), item.end_lineno


def first_line(node: ast.FunctionDef | ast.AsyncFunctionDef) -> int:
    return min([node.lineno, *(d.lineno for d in node.decorator_list)])


def innermost(source: str, line: int) -> tuple[int, int] | None:
    """The lines of the innermost function, nested ones included, that line is in."""
    around = [(first_line(n), n.end_lineno or n.lineno) for n in ast.walk(ast.parse(source)) if isinstance(n, DEF)]
    inside = [(a, b) for a, b in around if a <= line <= b]
    return min(inside, key=lambda r: r[1] - r[0], default=None)


def changed_lines(diff: str) -> list[tuple[int, int]]:
    """The new side's line ranges of a `git diff -U0`; a deletion counts as the line it was at."""
    ranges = []
    for start, count in HUNK.findall(diff):
        first = int(start)
        ranges.append((first, first + max(int(count or 1), 1) - 1))
    return ranges


def changed_functions(base: str) -> tuple[list[str], dict[str, set[tuple[int, int]]]]:
    """mutmut name patterns for the functions changed since base's merge-base, uncommitted
    changes included, and by file the lines of the innermost functions around the changes."""
    since = git("merge-base", base, "HEAD").strip()
    patterns = []
    scopes: dict[str, set[tuple[int, int]]] = {}
    for rel in git("diff", "--relative", "--name-only", "--diff-filter=AMR", since, "--", *SOURCES).split():
        if not rel.endswith(".py"):
            continue
        lines = changed_lines(git("diff", "-U0", since, "--", rel))
        module, source = module_name(rel), (ROOT / rel).read_text()
        for name, first, last in functions(source):
            if any(a <= last and first <= b for a, b in lines):
                patterns.append(f"{module}.{name}__mutmut_*")
        scopes[rel] = {r for a, b in lines for line in range(a, b + 1) if (r := innermost(source, line))}
    return patterns, scopes


def mutant_line(name: str, diff: str) -> tuple[str, int] | None:
    """The file and line a mutant changes, from mutmut show's diff of its function; None if it
    can't be told."""
    module, _, mutant = name.rpartition(".")
    function = mutant.rpartition("__mutmut_")[0]
    rel = module.replace(".", "/") + ".py"
    hunk = SHOW_HUNK.search(diff)
    if hunk is None or not (ROOT / rel).is_file():
        return None
    body = diff[hunk.end() :].splitlines()[1:]
    removed = next((i for i, line in enumerate(body) if line.startswith("-")), None)
    source = (ROOT / rel).read_text()
    found = next(((first, last) for n, first, last in functions(source) if n == function), None)
    if removed is None or found is None:
        return None
    first, last = found
    # The hunk counts from the function's first line; the line's own text settles where exactly.
    guess = first + int(hunk[1]) + removed - 1
    lines = source.splitlines()
    text = body[removed][1:]
    matches = [n for n in range(first, last + 1) if lines[n - 1] == text]
    return rel, min(matches, key=lambda n: abs(n - guess)) if matches else guess


def mutmut(*args: str, capture: bool = False) -> subprocess.CompletedProcess[str]:
    return subprocess.run([sys.executable, "-m", "mutmut", *args], cwd=ROOT, capture_output=capture, text=True)


def results(patterns: list[str]) -> dict[str, str]:
    """mutant name -> status, for the mutants that weren't killed and match a pattern."""
    out = mutmut("results", capture=True).stdout
    found = {}
    for line in out.splitlines():
        name, sep, status = line.strip().rpartition(": ")
        if sep and (not patterns or any(fnmatch.fnmatchcase(name, p) for p in patterns)):
            found[name] = status
    return found


def summary(lines: list[str]) -> None:
    print("\n".join(lines))
    if path := os.environ.get("GITHUB_STEP_SUMMARY"):
        with open(path, "a") as f:
            f.write("\n".join(lines) + "\n")


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("modules", nargs="*", help="whole modules to mutate, such as matching or sync")
    parser.add_argument("--base", default="origin/main", help="mutate what changed since this (default %(default)s)")
    parser.add_argument("--all", action="store_true", help="mutate everything")
    parser.add_argument("--max-children", type=int, default=max(1, (os.cpu_count() or 2) - 1))
    args = parser.parse_args()

    scopes: dict[str, set[tuple[int, int]]] | None = None  # None: every survivor counts
    if args.all:
        patterns = []
    elif args.modules:
        # A bare name is one of the bot's modules; a dotted one, such as deploy.updater, is named in full.
        patterns = [f"{m}.*" if "." in m else f"{PACKAGE}.{m}.*" for m in args.modules]
    else:
        patterns, scopes = changed_functions(args.base)
        if not patterns:
            summary(["## Mutation testing", "", f"No function in {', '.join(SOURCES)} changed since {args.base}."])
            return 0
    # A fresh copy each time: mutmut keeps results between runs, and a test changed since then
    # could leave an old result standing.
    shutil.rmtree(ROOT / "mutants", ignore_errors=True)
    run = mutmut("run", "--max-children", str(args.max_children), *patterns, capture=True)
    sys.stdout.write(run.stdout[-4000:])
    if run.returncode != 0:
        if "nothing matches" in run.stdout + run.stderr:
            summary(["## Mutation testing", "", "The changed functions have nothing mutmut can change."])
            return 0
        sys.stderr.write(run.stderr[-4000:])
        return run.returncode

    missed = {}
    for name, status in sorted(results(patterns).items()):
        if status not in MISSED:
            continue
        diff = mutmut("show", name, capture=True).stdout
        at = mutant_line(name, diff)
        if scopes is not None and at and not any(a <= at[1] <= b for a, b in scopes.get(at[0], ())):
            continue  # in the same top-level function as a change, but not near it
        missed[name] = (status, diff)
    scope = "everything" if args.all else ", ".join(args.modules) or f"the functions changed since {args.base}"
    if not missed:
        summary(["## Mutation testing", "", f"Every mutant of {scope} was caught."])
        return 0
    lines = ["## Mutation testing", "", f"{len(missed)} mutants of {scope} were not caught:", ""]
    for name, (status, diff) in missed.items():
        changed = [line for line in diff.splitlines() if line[:1] in "+-" and line[:3] not in ("+++", "---")]
        lines += [f"**{name}** ({status})", "", "```diff", *changed, "```", ""]
    lines += [
        "Add a test that fails with each change, or, if a change can't make a difference, say why in a",
        "comment and add `# pragma: no mutate` to the line (README: Mutation testing).",
    ]
    summary(lines)
    return 1


if __name__ == "__main__":
    sys.exit(main())
