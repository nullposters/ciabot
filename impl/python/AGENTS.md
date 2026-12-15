# Working on impl/python

Notes for coding agents; people will find the same in README.md.

Before you push, from impl/python:

```sh
pytest -q
ruff check . && ruff format --check .
ty check ciabot
python tools/mutation.py   # mutation tests for the functions you changed (README: Mutation testing)
```

The mutation run shows every change to your code that the tests didn't catch. Add a test for each
real one. When a change can't make a difference, prefer rewriting the code so it isn't there (dead
conditions, defaults that are normalized away); otherwise explain why in a comment and add
`# pragma: no mutate` to the line. CI runs the same check on every pull request and fails on a
survivor.

Shared behavior is in spec/SPEC.md with cases in spec/cases/; tests/test_spec_cases.py runs them.
Keep README.md current with what you change.
