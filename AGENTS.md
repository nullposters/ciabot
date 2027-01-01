# CIABot repository guidance

- Follow [CONTRIBUTING.md](CONTRIBUTING.md) for repository conventions, validation, and pull requests.
- Use the [shared spec](spec/SPEC.md) and [fixture catalog](spec/cases/README.md) for observable bot behavior.
- Keep work within the requested scope. Follow the guidance and test commands for the implementation you are changing.

## Code Review Rules

- Review the PR diff and trace affected callers, tests, and shared contracts as needed. Tie each finding to a changed line and explain the scenario and observable impact.
- Flag changes that diverge from the shared behavior contract or omit the spec and fixture updates required by [the behavior change process](CONTRIBUTING.md#changing-behavior).
