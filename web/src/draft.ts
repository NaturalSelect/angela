import type { DraftText, Input, View } from './protocol'

// NOTE: Host columns count Unicode code points, but slice uses UTF-16 offsets.
export function cursorOffset(text: string, line: number, column: number) {
  let offset = 0
  for (let i = 0; i < line; i++) {
    const end = text.indexOf('\n', offset)
    if (end < 0) return text.length
    offset = end + 1
  }
  if (offset + column >= text.length) return text.length
  for (const char of text.slice(offset)) {
    if (column <= 0) break
    offset += char.length
    column--
  }
  return offset
}

export function draftText({ draft, line, column }: View['editor']): DraftText {
  return { text: draft, cursor: cursorOffset(draft, line, column) }
}

function editDraft(current: DraftText, input: Input): DraftText | undefined {
  if (input.kind !== 'key') return
  const { key, text, ctrl, alt, super: meta, shift } = input.payload
  if (ctrl || alt || meta) return
  const before = current.text.slice(0, current.cursor)
  const after = current.text.slice(current.cursor)
  if (text) {
    if ((key === '/' && !current.text) || (key === '!' && !before.trim())) return
    return { text: before + text + after, cursor: before.length + text.length }
  }
  if (key === 'backspace' && !shift) {
    if (!current.text) return current
    if (!before || before.endsWith('\n')) return
    const prefix = before.replace(/.$/su, '')
    return { text: prefix + after, cursor: prefix.length }
  }
}

// NOTE: These are display-only edits. Only the host can change the actual editor.
export class DraftEcho {
  private edits: DraftText[] = []
  private waiting = false

  display(view: View | null) {
    const draftPreview = this.edits.at(-1)
    return view && draftPreview ? { ...view, draftPreview } : view
  }

  clear() {
    this.edits.length = 0
    this.waiting = false
  }

  preview(view: View, input: Input) {
    if (this.waiting || view.screen.focus !== 'editor' || view.panel.id || view.editor.shell_mode) return false
    if (input.kind !== 'key' && input.kind !== 'paste') return false
    const current = this.edits.at(-1) ?? draftText(view.editor)
    const edit = editDraft(current, input)
    if (edit === current) return false
    // NOTE: After a shortcut, paste or cursor move, only the host knows where typing goes.
    if (!edit || this.edits.length >= 64) {
      this.waiting = true
      return false
    }
    this.edits.push(edit)
    return true
  }

  reconcile(editor: View['editor']) {
    if (!this.edits.length) return this.clear()
    const { text, cursor } = draftText(editor)
    const index = this.edits.findIndex((edit) => edit.text === text && edit.cursor === cursor)
    if (index === -1) this.clear()
    else this.edits.splice(0, index + 1)
  }
}
