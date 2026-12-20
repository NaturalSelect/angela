import { useEffect, useLayoutEffect, useRef, useState, type KeyboardEvent } from 'react'
import {
  ArrowDown,
  ArrowLeft,
  ArrowRight,
  ArrowUp,
  CornerDownLeft,
  ImagePlus,
  Keyboard,
  SendHorizontal,
  Terminal,
} from 'lucide-react'
import { committedText, keyboardInput } from './keyboard'
import type { Press, Send, View } from './protocol'

const maxPaste = 5 * 1024 * 1024
const sentinel = '\u200b'

function activeText({ screen, editor, panel }: View) {
  if (screen.focus === 'chat')
    return { text: '', cursor: 0, hint: 'Browsing chat · Tab to return to the editor' }
  if (panel.id && panel.id !== 'completions')
    return {
      text: panel.input ?? '',
      cursor: panel.cursor,
      hint:
        panel.fields?.find((f) => f.focused)?.label ??
        (panel.request_id || panel.options?.[0]?.id === 'yes'
          ? 'Use the arrow keys to choose an option'
          : 'Type to filter or use the arrow keys'),
    }
  const lines = editor.draft.split('\n')
  const cursor = lines.slice(0, editor.line).reduce((n, line) => n + [...line].length + 1, editor.column)
  const hint = panel.id === 'completions'
    ? 'Type to filter or press Esc to dismiss'
    : editor.shell_mode ? 'Enter a shell command' : 'Message Angela or type / for commands'
  return { text: editor.draft, cursor, hint }
}

export function Composer({ view, send, press, selectionPending }: {
  view: View
  send: Send
  press: Press
  selectionPending: boolean
}) {
  const { panel, screen } = view
  const field = useRef<HTMLTextAreaElement>(null)
  const caret = useRef<HTMLSpanElement>(null)
  const composing = useRef(false)
  const [composition, setComposition] = useState('')
  const [keys, setKeys] = useState(!!panel.id || screen.focus === 'chat')
  const [error, setError] = useState('')
  const { text, cursor, hint } = activeText(view)
  const chars = [...text]
  const editor = screen.focus === 'editor'
  const browsing = screen.focus === 'chat'
  const completing = panel.id === 'completions' && !browsing
  const shell = (editor || completing) && view.editor.shell_mode
  const { attachment_count: count, attachments = [] } = view.editor
  const imageUnavailable = shell
    ? 'Images can only be attached to messages.'
    : screen.supports_images
      ? ''
      : 'This model does not support images.'

  const focusedField = panel.fields?.findIndex((f) => f.focused) ?? -1
  const question = panel.id === 'question' ? panel.title : undefined
  useLayoutEffect(() => {
    // NOTE: Keep the mobile keyboard open but discard commits for the previous input.
    composing.current = false
    setComposition('')
    field.current!.value = sentinel
    setError('')
  }, [screen.session_id, screen.focus, panel.id, panel.request_id, focusedField, question, shell])
  useEffect(() => {
    setError('')
  }, [imageUnavailable])
  useEffect(() => {
    setKeys(!!panel.id || screen.focus === 'chat')
  }, [panel.id, screen.focus])
  useLayoutEffect(() => {
    caret.current?.scrollIntoView({ block: 'nearest' })
  }, [text, cursor])
  useLayoutEffect(() => {
    if (matchMedia('(pointer: fine)').matches) field.current?.focus({ preventScroll: true })
  }, [])
  useLayoutEffect(() => {
    const el = field.current!
    const before = (e: InputEvent) => {
      if (e.isComposing || composing.current) return
      if (e.inputType === 'insertLineBreak' || e.inputType === 'insertParagraph') {
        e.preventDefault()
        press('enter')
      }
    }
    el.addEventListener('beforeinput', before)
    return () => el.removeEventListener('beforeinput', before)
  }, [press])

  function onKey(e: KeyboardEvent) {
    if (composing.current) return
    if (e.key === 'F6') {
      field.current?.blur()
      return
    }
    const input = keyboardInput(e)
    if (!input) return
    e.preventDefault()
    send(input)
  }
  function inputText(value: string, paste = false) {
    if (!value) return
    const encoder = new TextEncoder()
    const size = encoder.encode(value).length
    if (value.includes('\0') || size > maxPaste) {
      setError('Paste text without NUL characters, up to 5 MiB.')
      return
    }
    setError('')
    if (paste) return send({ kind: 'paste', payload: { text: value } })
    const input = committedText(value)
    if (input.kind === 'key') return send(input)

    // NOTE: Sending a commit as a paste could attach a file or enter shell mode.
    if (/\p{Cc}/u.test(value) || size > 60 * 1024) {
      return setError('Use Paste for control characters or text over 60 KiB.')
    }
    const buffer = new Uint8Array(1024)
    while (value) {
      const { read } = encoder.encodeInto(value, buffer)
      send({ kind: 'key', payload: { key: 'extended', text: value.slice(0, read) } })
      value = value.slice(read)
    }
  }
  function image(file: File) {
    if (imageUnavailable) return setError(imageUnavailable)
    if (file.type !== 'image/png' || file.size > maxPaste) return setError('Choose a PNG up to 5 MiB.')
    const reader = new FileReader()
    reader.onload = () => {
      const png = String(reader.result).split(',')[1]
      if (!png.startsWith('iVBORw0KGgo')) return setError('Invalid PNG image.')
      setError('')
      send({ kind: 'paste', payload: { png } })
    }
    reader.readAsDataURL(file)
  }
  const selected = panel.options?.[panel.selected]
  const enter = selected?.label
  const disabled = selectionPending || (completing && (!panel.request_id || !selected?.id || selected.disabled))
  return (
    <div className="composer">
      {shell && (
        <small className="shell-mode">
          <Terminal /> Shell command
        </small>
      )}
      {editor && !shell && count > 0 && (
        <small className="attachments" role="status">
          Attachments ({count}): {attachments.join(', ')}
          {count > attachments.length && '…'}
        </small>
      )}
      {error && <p role="alert">{error}</p>}
      {selectionPending && !completing && (
        <p role="status">Selection not confirmed. Choose the option again to retry.</p>
      )}
      <div className="capture">
        <div className="draft">
          {chars.slice(0, cursor).join('')}
          <span className="composing">{composition}</span>
          <span className="caret" ref={caret} />
          {chars.slice(cursor).join('')}
          {!text && !composition && <span className="hint">{hint}</span>}
        </div>
        <textarea
          ref={field}
          aria-label="Terminal input"
          aria-description={shell ? `Shell command: ${text || hint}` : text || hint}
          defaultValue={sentinel}
          autoCapitalize="off"
          autoCorrect="off"
          autoComplete="off"
          spellCheck={false}
          enterKeyHint={editor ? (shell ? 'go' : 'send') : 'enter'}
          onClick={(e) => e.currentTarget.setSelectionRange(1, 1)}
          onKeyDown={onKey}
          onKeyUp={onKey}
          onCompositionStart={() => {
            composing.current = true
          }}
          onCompositionUpdate={(e) => {
            if (composing.current) setComposition(e.data)
          }}
          onCompositionEnd={(e) => {
            e.currentTarget.value = sentinel
            if (!composing.current) return
            composing.current = false
            setComposition('')
            inputText(e.data)
          }}
          onInput={(e) => {
            const event = e.nativeEvent as InputEvent
            if (event.isComposing || composing.current) return
            if (event.inputType === 'deleteContentBackward') press('backspace')
            else if (
              event.inputType !== 'insertFromComposition' &&
              event.inputType !== 'insertCompositionText'
            )
              inputText(e.currentTarget.value.replace(sentinel, ''), event.inputType === 'insertFromPaste')
            e.currentTarget.value = sentinel
          }}
          onPaste={(e) => {
            e.preventDefault()
            const file = e.clipboardData.files[0]
            if (file && editor) image(file)
            else inputText(e.clipboardData.getData('text/plain'), true)
          }}
        />
      </div>
      <div className="actions">
        <button
          title="Terminal keys"
          aria-label="Terminal keys"
          aria-pressed={keys}
          onClick={() => setKeys(!keys)}
        >
          <Keyboard />
        </button>
        {editor && !shell && (
          <label
            className="button"
            title={imageUnavailable || 'Attach PNG'}
            aria-disabled={!!imageUnavailable}
          >
            <ImagePlus />
            <input
              type="file"
              aria-label="Attach PNG"
              disabled={!!imageUnavailable}
              accept="image/png"
              onChange={(e) => {
                if (e.target.files?.[0]) image(e.target.files[0])
                e.target.value = ''
              }}
            />
          </label>
        )}
        <button onClick={() => press('esc')}>Esc</button>
        <button disabled={completing && disabled} onClick={() => press('tab')}>Tab</button>
        <span className="spacer" />
        {panel.id && !browsing && enter && (
          <span className="chosen" title={enter}>
            {enter}
          </span>
        )}
        <button className="primary" disabled={disabled} onClick={() => press('enter')}>
          {completing ? (
            <>
              <CornerDownLeft /> Insert
            </>
          ) : shell ? (
            <>
              <Terminal /> Run
            </>
          ) : editor ? (
            <>
              <SendHorizontal /> Send
            </>
          ) : (
            <>
              <CornerDownLeft /> Enter
            </>
          )}
        </button>
      </div>
      {keys && (
        <div className="keypad">
          <button aria-label="Left" onClick={() => press('left')}>
            <ArrowLeft />
          </button>
          <button aria-label="Up" onClick={() => press('up')}>
            <ArrowUp />
          </button>
          <button aria-label="Down" onClick={() => press('down')}>
            <ArrowDown />
          </button>
          <button aria-label="Right" onClick={() => press('right')}>
            <ArrowRight />
          </button>
          {['space', 'backspace', 'pgup', 'pgdown', 'home', 'end'].map((key) => (
            <button key={key} onClick={() => press(key)}>
              {key}
            </button>
          ))}
          <button onClick={() => press('enter', { shift: true })}>New line</button>
          {panel.id === 'question' && (
            <>
              <button onClick={() => press('left', { ctrl: true })}>Previous</button>
              <button onClick={() => press('right', { ctrl: true })}>Next</button>
              <button onClick={() => press('n', { alt: true })}>Note</button>
            </>
          )}
        </div>
      )}
    </div>
  )
}
