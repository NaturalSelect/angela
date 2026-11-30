Replace, insert, or delete an entire symbol (function, method, class, struct) by name using LSP document symbols to find exact boundaries. Prefer this over `Edit` for whole-symbol changes: it eliminates whitespace-matching failures by resolving symbol ranges through the language server instead of exact text matching.

Actions:
- `replace` (default): replace the entire symbol including signature and body
- `add_before`: insert text before the symbol
- `add_after`: insert text after the symbol
- `delete`: remove the symbol entirely

A replacement takes the place of the whole symbol, including words such as `type`, `const` or `pub async` that start its declaration, so write it out in full with the indentation it should end up with. Write its trailing `,` or `;` too: one that the language server leaves outside the symbol is not doubled, and deleting the symbol removes it. Code that shares a line with the symbol, such as a sibling field before it or a comment after it, is kept.

Returns diagnostics after the edit.
