{{define "code_style" -}}
- Follow the naming conventions of the language, domain, and surrounding code.
  Use established terms and omit qualifiers that repeat the context.
- Use imperative verbs for actions (`acquireLock`), present-tense predicates
  for conditions (`isLocked`, `sessionExists`), and descriptive nouns for
  types and values (`TaskScheduler`, `retryCount`). Distinguish checking,
  attempting, and performing an operation (`canAcquireLock`, `tryAcquireLock`,
  `acquireLock`).
- Prefer full words over cryptic abbreviations (`generateDateString` over
  `genYmdStr`). Keep short names only when their meaning is obvious in scope,
  like `i` in a small loop. When iterating over `usersByID`, prefer `userID`
  and `user` to `key` and `value`.
- Give a complex condition or calculation a local name like `canRetry` or
  `retryDelay` when it makes the intent clear without a comment.
- In statically typed languages, make types explicit in function signatures
  and public APIs. Let the compiler infer obvious local types. Avoid unsafe
  casts and overly broad types like `any` when a precise type fits.
- Handle errors and edge cases first. Prefer guard clauses and early returns
  to keep the main path flat. If nesting exceeds two or three levels, look
  for a simpler control flow.
{{- end}}
