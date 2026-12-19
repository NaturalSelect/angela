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
} from 'lucide-react'
import { committedText, keyboardInput } from './keyboard'
import type { Press, Send, View } from './protocol'

const maxPaste = 5 * 1024 * 1024
const sentinel = '\u200b'

function activeText({ screen, editor, panel }: View) {
  if (screen.focus === 'chat')
    return { text: '', cursor: 0, hint: 'Browsing chat · Tab to return to the editor' }
  if (panel.id)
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
  return { text: editor.draft, cursor, hint: 'Message Angela or type / for commands' }
}

export function Composer({ view, send, press }: { view: View; send: Send; press: Press }) {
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

  useEffect(() => {
    setKeys(!!panel.id || screen.focus === 'chat')
  }, [panel.id, screen.focus])
  useLayoutEffect(() => {
    caret.current?.scrollIntoView({ block: 'nearest' })
  }, [text, cursor])
  useLayoutEffect(() => {
    if (matchMedia('(pointer: fine)').matches) field.current?.focus({ preventScroll: true })
  }, [])
  useEffect(() => {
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
    if (value.includes('\0') || new TextEncoder().encode(value).length > maxPaste) {
      setError('Paste text without NUL characters, up to 5 MiB.')
      return
    }
    setError('')
    send(paste ? { kind: 'paste', payload: { text: value } } : committedText(value))
  }
  function image(file: File) {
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
  const enter = panel.options?.[panel.selected]?.label
  return (
    <div className="composer">
      {error && <p role="alert">{error}</p>}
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
          aria-description={text || hint}
          defaultValue={sentinel}
          autoCapitalize="off"
          autoCorrect="off"
          autoComplete="off"
          spellCheck={false}
          enterKeyHint={editor ? 'send' : 'enter'}
          onClick={(e) => e.currentTarget.setSelectionRange(1, 1)}
          onKeyDown={onKey}
          onKeyUp={onKey}
          onCompositionStart={() => {
            composing.current = true
          }}
          onCompositionUpdate={(e) => setComposition(e.data)}
          onCompositionEnd={(e) => {
            composing.current = false
            setComposition('')
            inputText(e.data)
            e.currentTarget.value = sentinel
          }}
          onInput={(e) => {
            const event = e.nativeEvent as InputEvent
            if (event.isComposing || composing.current) return
            if (event.inputType === 'deleteContentBackward') press('backspace')
            else if (event.inputType !== 'insertFromComposition')
              inputText(e.currentTarget.value.replace(sentinel, ''))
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
        {editor && (
          <label className="button" title="Attach PNG">
            <ImagePlus />
            <input
              type="file"
              aria-label="Attach PNG"
              accept="image/png"
              onChange={(e) => {
                if (e.target.files?.[0]) image(e.target.files[0])
                e.target.value = ''
              }}
            />
          </label>
        )}
        <button onClick={() => press('esc')}>Esc</button>
        <button onClick={() => press('tab')}>Tab</button>
        <span className="spacer" />
        {panel.id && !browsing && enter && (
          <span className="chosen" title={enter}>
            {enter}
          </span>
        )}
        <button className="primary" onClick={() => press('enter')}>
          {editor ? (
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
