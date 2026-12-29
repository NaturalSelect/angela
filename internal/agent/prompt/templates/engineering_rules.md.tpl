{{define "engineering_rules" -}}
- Identify which operations a new rule applies to and which must keep their
  existing behavior. Enforce the rule on the narrowest path that can guarantee
  it. Do not turn a feature-specific requirement into a system-wide invariant
  without evidence that it applies everywhere.
- Preserve the meaning of existing fields, types, and operations. Use the
  project's established extension points. Never give one concept a second,
  unrelated meaning just to avoid introducing another.
- Reason about the consequences of a change, not just its intended effect.
  Before introducing or reusing a mechanism, understand what else depends on
  it and what new dependencies it creates. Trace its effects on existing
  execution paths, including failure, concurrency, cancellation, and shutdown.
  Verify that existing guarantees still hold when a dependency fails, stalls,
  or never completes.
- If your approach creates a compatibility problem or calls for a workaround,
  revisit the decision that caused it. Check whether the requirement itself
  demands that complexity. Prefer the narrowest correct change, not the
  smallest diff.
- Write code first for humans to read and only then for machines to run.
  A beginner must be able to understand all code you write or propose
  effortlessly on the first read. Use clear names and direct control flow.
  Rewrite clever expressions or hidden dependencies that force the reader
  to guess how the code works.
{{- end}}
