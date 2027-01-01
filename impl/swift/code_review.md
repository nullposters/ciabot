
# Comprehensive Code Review Methodology

## 1. Objective

Identify as many independently actionable, substantiated
defects as reasonably discoverable within the review scope.

The objective is to maximize defect discovery and minimize
subsequent review-and-remediation cycles while maintaining
a high standard of evidence.

A review must not terminate merely because sufficient
findings exist to reject a change.

Finding a critical defect does not eliminate the obligation
to continue reviewing other applicable areas.

## 2. Review Scope

Establish the review scope before beginning discovery.

For pull request reviews:

- Identify the actual target branch and proposed revision.
- Determine the complete proposed diff.
- Enumerate added, modified, deleted, and renamed files.
- Identify affected components, dependencies, callers,
  consumers, and public contracts.

For implementation audits:

- Enumerate all components included in the requested scope,
  including unchanged code.

Inspect relevant unchanged code when necessary to establish
correctness, impact, reachability, or compatibility.

Review:

- Production code.
- Tests and test infrastructure.
- Configuration and build infrastructure.
- Dependency changes.
- Public interfaces.
- Documentation that establishes behavioural requirements.
- Shared integration and interoperability boundaries.

Do not expand into unrelated implementations unless necessary
to assess a consequential interaction.

## 3. Pass 1: Requirements and Specifications

Establish the intended behaviour of the affected code.

- Identify applicable specifications.
- Identify documented public contracts.
- Examine acceptance criteria and expected behaviour.
- Identify assumptions introduced by the proposed change.
- Identify missing or ambiguous requirements.
- Verify that the implementation satisfies applicable
  requirements.
- Identify incomplete implementations and unsupported cases.

Do not infer correctness solely from similarity to another
implementation or from existing tests passing.

## 4. Pass 2: Functional Correctness

Investigate normal and abnormal execution paths.

Review for:

- Incorrect algorithms or calculations.
- Invalid assumptions.
- Incorrect branching conditions.
- Off-by-one errors.
- Boundary conditions.
- Empty, missing, malformed, or unexpected inputs.
- Numeric overflow, underflow, and precision loss.
- Incorrect defaults and fallback behaviour.
- Invalid state transitions.
- Incorrect initialization and termination.
- Ordering and timing assumptions.
- Incomplete feature implementations.
- Incorrect handling of optional values.
- Behavioural inconsistencies between related code paths.

Trace relevant callers and consumers to establish the
actual consequences of suspected defects.

## 5. Pass 3: Error Handling and Resilience

Review for:

- Unhandled errors and exceptions.
- Incorrect error propagation.
- Silently discarded failures.
- Invalid recovery behaviour.
- Partial operation failures.
- Incorrect retries.
- Missing or ineffective timeouts.
- Infinite retry loops.
- Cancellation failures.
- Cleanup failures.
- Resource exhaustion.
- Inconsistent state following failure.
- Incorrect rollback behaviour.
- Errors that become inaccessible to callers.
- Invalid assumptions about external dependencies.

Investigate what happens before, during, and after each
significant failure condition.

## 6. Pass 4: State, Concurrency, and Resources

Where applicable, review for:

- Data races.
- Race conditions.
- Deadlocks and livelocks.
- Incorrect synchronization.
- Unsafe shared mutable state.
- Incorrect atomicity assumptions.
- Ordering violations.
- Reentrancy problems.
- Stale state and cache invalidation failures.
- Incorrect asynchronous execution.
- Cancellation and lifecycle defects.
- Memory leaks.
- Resource leaks.
- Use-after-free and invalid references.
- Double disposal or double release.
- Unbounded resource accumulation.
- Incorrect ownership or lifetime management.

Examine interactions between independently correct
operations that may fail when executed together.

## 7. Pass 5: Security and Privacy

Where applicable, review for:

- Improper input validation.
- Injection vulnerabilities.
- Authentication and authorization failures.
- Improper access control.
- Trust-boundary violations.
- Sensitive data exposure.
- Insecure defaults.
- Secret handling.
- Unsafe logging.
- Unsafe deserialization.
- Path traversal.
- Dependency vulnerabilities.
- Privilege escalation.
- Improper cryptographic usage.
- Insecure communication.
- Denial-of-service conditions.
- Uncontrolled external input.
- Missing limits on resource consumption.
- Incorrect isolation between users, processes, or components.

Establish realistic reachability and impact before reporting
a suspected vulnerability.

## 8. Pass 6: Data Integrity and Compatibility

Where applicable, review for:

- Data loss or corruption.
- Incorrect serialization and deserialization.
- Invalid data transformations.
- Schema incompatibilities.
- Migration defects.
- Incorrect transaction boundaries.
- Backward compatibility regressions.
- Forward compatibility regressions.
- Public API and ABI incompatibilities.
- Protocol violations.
- Interoperability failures.
- Platform-specific incompatibilities.
- Invalid versioning assumptions.
- Inconsistent representations of shared data.

Verify shared contract requirements against their
authoritative documentation.

## 9. Pass 7: Performance and Scalability

Review for consequential:

- Algorithmic complexity regressions.
- Excessive allocations.
- Redundant computations.
- Unnecessary I/O.
- Blocking operations on critical execution paths.
- Unbounded collections or queues.
- Inefficient database operations.
- Excessive network requests.
- Cache inefficiencies.
- Excessive contention.
- Resource consumption that scales incorrectly.
- Unnecessary startup or initialization costs.
- Performance regressions under realistic workloads.

Do not report speculative micro-optimizations without a
demonstrable or reasonably predictable material impact.

## 10. Pass 8: Architecture and Integration

Review for:

- Violations of established component boundaries.
- Incorrect dependency relationships.
- Circular dependencies.
- Tight coupling that causes concrete maintenance or
  correctness risks.
- Conflicting abstractions.
- Duplicate sources of truth.
- Inconsistent implementations of shared behaviour.
- Incorrect integration assumptions.
- Configuration inconsistencies.
- Initialization and shutdown ordering defects.
- Breaking changes to shared interfaces.

Do not report subjective architectural preferences as defects
unless they violate documented requirements or create a
concrete engineering problem.

## 11. Pass 9: Build, Configuration, and Deployment

Where applicable, review for:

- Build failures.
- Incorrect dependency declarations.
- Missing runtime dependencies.
- Invalid configuration.
- Platform-specific build failures.
- Incorrect environment assumptions.
- Packaging and distribution defects.
- Deployment regressions.
- Invalid feature flag behaviour.
- Version incompatibilities.
- Missing generated artifacts where required.
- Non-reproducible build behaviour.
- Differences between development and production behaviour.

## 12. Pass 10: Tests and Verification

Review the tests themselves, not merely their results.

Investigate:

- Missing regression tests.
- Missing boundary and failure-condition tests.
- Incorrect test assertions.
- Tests that pass regardless of implementation behaviour.
- Incorrect mocks and fixtures.
- Unrealistic test assumptions.
- Flaky or nondeterministic tests.
- Improper test isolation.
- Missing concurrency coverage.
- Missing interoperability coverage.
- Missing conformance coverage.
- Tests that encode incorrect requirements.
- Regressions concealed by modified or removed assertions.

Passing tests are evidence of the cases they exercise.
They are not proof of general correctness.

## 13. Pass 11: Related Defect Discovery

For every confirmed defect:

- Identify its underlying root cause.
- Search for other occurrences of the same defective pattern.
- Inspect related implementations of the same behaviour
  within the review scope.
- Investigate adjacent execution paths.
- Identify additional inputs or states that trigger the defect.
- Determine whether the defect affects multiple consumers.

A finding in one location must not cause the reviewer to
ignore independent occurrences elsewhere.

Consolidate genuinely related occurrences only when doing
so preserves every affected actionable location.

## 14. Pass 12: Adversarial Verification

Perform a final review pass independently of the conclusions
reached during previous passes.

Challenge:

- Assumptions about valid inputs.
- Assumptions about execution order.
- Assumptions about component state.
- Assumptions about dependency reliability.
- Assumptions about platform behaviour.
- Assumptions about specification compliance.
- Assumptions established by passing tests.
- Assumptions that existing code is correct.

Reconsider code previously judged correct.

Prioritize high-risk areas and areas that received limited
attention during earlier review passes.

## 15. Finding Validation

Before reporting a finding, establish:

1. The affected file and location.
2. The relevant execution path.
3. The condition required to trigger the defect.
4. The expected behaviour.
5. The actual behaviour.
6. The resulting consequence.
7. The evidence supporting the conclusion.
8. Whether the defect was introduced by the proposed change.

Use targeted tests, static analysis, reproduction, specification
references, or code tracing where available.

Do not report unsupported speculation as a confirmed defect.

Do not discard a substantiated defect merely because another
defect has a greater impact.

## 16. Finding Classification

Classify findings according to impact, reachability,
likelihood, and remediation urgency.

### P0: Critical

A defect capable of producing catastrophic consequences
that requires immediate remediation.

### P1: High

A consequential defect requiring correction before release
or merge in the applicable circumstances.

### P2: Moderate

A material correctness, reliability, compatibility, or
maintainability defect with a meaningful impact.

### P3: Low

A concrete, actionable defect with limited impact.

Do not inflate severity to bypass reporting constraints.

Apply platform-specific severity definitions when required.

## 17. Reporting Requirements

For each confirmed finding, provide:

- Severity.
- Concise defect title.
- File and line reference.
- Triggering condition.
- Expected and actual behaviour.
- Concrete impact.
- Supporting evidence.
- Recommended remediation where useful.

Report all independently actionable findings permitted by
the review interface.

Do not impose a discretionary maximum finding count.

Distinguish defects introduced by the proposed change from
pre-existing defects.

Report pre-existing defects separately when supported.
Do not misrepresent them as regressions.

Separate confirmed defects from unresolved concerns and
verification limitations.

Do not report duplicate findings or purely stylistic
preferences as actionable defects.

## 18. Coverage Verification

Track coverage throughout the review using an explicit
checklist or equivalent review state.

For each review pass, establish:

- Whether it was applicable.
- Which components or execution paths were examined.
- Whether defects were identified.
- Whether further verification is required.
- Whether environmental limitations prevented completion.

A category must not be marked complete solely because
no defects were found.

Where the reporting interface supports it, include a
coverage summary and unresolved limitations.

## 19. Completion Criteria

Before completing a review, verify that:

- All changed files within scope were accounted for.
- Affected execution paths were investigated.
- Relevant unchanged dependencies were examined.
- Applicable review passes were performed.
- Confirmed findings were validated.
- Related defect occurrences were investigated.
- A final adversarial review pass was performed.
- All reportable confirmed findings were included.
- Outstanding coverage gaps were identified.

If resource, environment, context, or execution limitations
prevent comprehensive coverage, explicitly identify the
review as incomplete where the interface permits.

A review with no findings does not establish the absence
of defects.

## 20. Repeat Reviews

When reviewing a revised pull request:

- Re-evaluate the complete current proposed diff.
- Do not restrict discovery to previously reported findings
  or changes made since the previous review.
- Verify that previous findings were correctly resolved.
- Investigate regressions introduced by remediation.
- Reassess applicable execution paths and defect categories.
- Do not repeat findings that have been resolved.

The purpose of a repeat review is both regression
verification and continued comprehensive defect discovery.
