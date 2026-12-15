"""Mutation testing (README: Mutation testing): mutmut changes the bot's code one small piece at a
time and runs the tests that cover it. A change the tests still pass with is a survivor: a test is
missing, or the change makes no difference.

    python tools/mutation.py                      # the functions changed since origin/main
    python tools/mutation.py --base origin/x      # ... since another branch
    python tools/mutation.py matching redaction   # whole modules
    python tools/mutation.py --all                # everything: hours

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
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent  # impl/python
PACKAGE = "ciabot"
# Statuses that mean the tests never noticed the change.
MISSED = ("survived", "no tests", "suspicious", "not checked")
HUNK = re.compile(r"^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@", re.M)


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


def changed_lines(diff: str) -> list[tuple[int, int]]:
    """The new side's line ranges of a `git diff -U0`; a deletion counts as the line it was at."""
    ranges = []
    for start, count in HUNK.findall(diff):
        first = int(start)
        ranges.append((first, first + max(int(count or 1), 1) - 1))
    return ranges


def changed_functions(base: str) -> list[str]:
    """mutmut name patterns for the functions changed since base's merge-base, uncommitted
    changes included."""
    since = git("merge-base", base, "HEAD").strip()
    patterns = []
    for rel in git("diff", "--relative", "--name-only", "--diff-filter=AMR", since, "--", f"{PACKAGE}/").split():
        if not rel.endswith(".py"):
            continue
        lines = changed_lines(git("diff", "-U0", since, "--", rel))
        module = module_name(rel)
        for name, first, last in functions((ROOT / rel).read_text()):
            if any(a <= last and first <= b for a, b in lines):
                patterns.append(f"{module}.{name}__mutmut_*")
    return patterns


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

    if args.all:
        patterns = []
    elif args.modules:
        patterns = [f"{PACKAGE}.{m.removeprefix(PACKAGE + '.')}.*" for m in args.modules]
    else:
        patterns = changed_functions(args.base)
        if not patterns:
            summary(["## Mutation testing", "", f"No function in {PACKAGE}/ changed since {args.base}."])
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

    missed = {name: status for name, status in results(patterns).items() if status in MISSED}
    scope = "everything" if args.all else ", ".join(args.modules) or f"the functions changed since {args.base}"
    if not missed:
        summary(["## Mutation testing", "", f"Every mutant of {scope} was caught."])
        return 0
    lines = ["## Mutation testing", "", f"{len(missed)} mutants of {scope} were not caught:", ""]
    for name, status in sorted(missed.items()):
        diff = mutmut("show", name, capture=True).stdout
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
