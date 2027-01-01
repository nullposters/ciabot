---
name: deep-code-review
description: Perform a comprehensive evidence-based audit of CIABot's Swift implementation. Use for requested deep reviews of Swift pull requests, branches, or local changes.
---

# Deep Code Review

## Required Guidance

Read the [repository guidance](../../../AGENTS.md) and the
[Swift guidance](../../../impl/swift/AGENTS.md).

Read the complete [Swift code review methodology](../../../impl/swift/code_review.md)
and apply it to the requested review.

## Execution

1. Establish the review target, baseline, and scope.
2. Enumerate affected files, components, and execution paths.
3. Establish a review coverage checklist.
4. Perform every applicable discovery pass defined in
   `code_review.md`.
5. Validate candidate findings.
6. Investigate related defect occurrences.
7. Perform the final adversarial verification pass.
8. Consolidate validated findings.
9. Verify completion criteria.
10. Produce the final review report.

## Independent Review Passes

When the [`swift_reviewer` role](../../../impl/swift/.codex/agents/swift-reviewer.toml)
is available and delegation is authorized, assign applicable review categories to
separate agents using that role.

Give each reviewer:

- The relevant review scope.
- The required specifications and contracts.
- The applicable review methodology.
- The assigned defect categories.
- Read-only review instructions.

Require independent defect discovery.

Do not provide previous reviewers' conclusions before
initial discovery is complete.

Collect and validate all findings before consolidation.

When the Swift reviewer role is unavailable or delegation is outside the
requested scope, perform the review passes sequentially.

## Constraints

- Do not modify production code during review.
- Do not terminate discovery upon finding actionable defects.
- Do not introduce an arbitrary finding limit.
- Do not inflate finding severity.
- Do not manufacture findings.
- Do not claim verification that was not performed.
- Do not claim exhaustive defect discovery.
- Do not modify unrelated implementations.

## Deliverables

Produce, where supported:

1. Validated findings.
2. A review coverage summary.
3. Verification results.
4. Outstanding concerns and limitations.
5. Identification of incomplete coverage, if applicable.

Follow the required output format of the review interface
without discarding findings unnecessarily.
