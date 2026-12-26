import { useCallback, useEffect, useLayoutEffect, useRef, useState, type KeyboardEvent } from 'react'
import {
  ArrowDown,
  ArrowLeft,
  ArrowRight,
  ArrowUp,
  CornerDownLeft,
  ImagePlus,
  Keyboard,
  Plus,
  Shield,
  SquareTerminal,
  Terminal,
} from 'lucide-react'
import { committedText, editingDraft, keyboardInput } from './keyboard'
import { Menu } from './Menu'
import type { Press, Send, View } from './protocol'

const maxPaste = 5 * 1024 * 1024
const sentinel = '\u200b'

function readPNG(reader: FileReader, file: File) {
  return new Promise<string>((resolve, reject) => {
    reader.onload = () => resolve(String(reader.result).split(',')[1] ?? '')
    reader.onerror = reader.onabort = () => reject()
    reader.readAsDataURL(file)
  })
}

function activeText({ screen, editor, panel }: View) {
  if (screen.focus === 'chat')
    return { text: '', cursor: 0, hint: 'Browsing chat · Tab to return to the editor' }
  if (panel.id && panel.id !== 'completions') {
    const field = panel.fields?.find((f) => f.focused)
    const choice =
      !field &&
      !panel.input &&
      (['sandbox', 'permissions', 'question'].includes(panel.id) || panel.options?.[0]?.id === 'yes')
    return {
      text: panel.input ?? '',
      cursor: panel.cursor,
      choice,
      hint:
        field?.label ??
        (choice ? 'Choose an option, then press Enter' : 'Type to filter or use the arrow keys'),
    }
  }
  const lines = editor.draft.split('\n')
  const cursor = lines.slice(0, editor.line).reduce((n, line) => n + [...line].length + 1, editor.column)
  const hint =
    panel.id === 'completions'
      ? 'Type to filter or press Esc to dismiss'
      : editor.shell_mode
        ? 'Enter a shell command'
        : 'Message Angela or type /'
  return { text: editor.draft, cursor, hint }
}

export function Composer({
  view,
  send,
  press,
  selectionPending,
  browseTerminal,
}: {
  view: View
  send: Send
  press: Press
  selectionPending: boolean
  browseTerminal: () => void
}) {
  const { panel, screen } = view
  const field = useRef<HTMLTextAreaElement>(null)
  const picker = useRef<HTMLInputElement>(null)
  const caret = useRef<HTMLSpanElement>(null)
  const composing = useRef(false)
  const images = useRef<{ reader: FileReader; files: File[] } | null>(null)
  const latestSend = useRef(send)
  const [reading, setReading] = useState(false)
  const [composition, setComposition] = useState('')
  const [keys, setKeys] = useState(false)
  const [error, setError] = useState('')
  const { text, cursor, hint, choice } = activeText(view)
  const chars = [...text]
  const editor = screen.focus === 'editor'
  const browsing = screen.focus === 'chat'
  const completing = panel.id === 'completions' && !browsing
  const draft = editingDraft(view)
  const shell = draft && view.editor.shell_mode
  const { attachment_count: count, attachments = [] } = view.editor
  const imageUnavailable = shell
    ? 'Images can only be attached to messages.'
    : screen.supports_images
      ? ''
      : 'This model does not support images.'

  const focus = draft ? 'editor' : screen.focus
  const target = draft ? undefined : panel
  const focusedField = target?.fields?.findIndex((f) => f.focused) ?? -1
  const question = target?.id === 'question' ? target.title : undefined
  useLayoutEffect(() => {
    // NOTE: Keep the mobile keyboard open but discard commits for the previous input.
    composing.current = false
    setComposition('')
    field.current!.value = sentinel
    setError('')
  }, [screen.session_id, focus, target?.id, target?.request_id, focusedField, question, shell])
  useLayoutEffect(() => {
    // NOTE: The connection rejects callbacks bound to older screen or panel objects.
    latestSend.current = send
  }, [send])
  useLayoutEffect(() => {
    setReading(false)
    setError('')
    return () => {
      const batch = images.current
      images.current = null
      batch?.reader.abort()
    }
  }, [screen.session_id, draft, imageUnavailable])
  useEffect(() => {
    setKeys(screen.focus === 'chat')
  }, [panel.id, screen.focus])
  useLayoutEffect(() => {
    caret.current?.scrollIntoView({ block: 'nearest' })
  }, [text, cursor])
  useLayoutEffect(() => {
    if (matchMedia('(pointer: fine)').matches) field.current?.focus({ preventScroll: true })
  }, [])
  const pressEnter = useCallback(
    (shift = false) => {
      if (!images.current) press('enter', shift ? { shift: true } : undefined)
    },
    [press],
  )
  useLayoutEffect(() => {
    const el = field.current!
    const before = (e: InputEvent) => {
      if (e.isComposing || composing.current) return
      if (e.inputType === 'insertLineBreak' || e.inputType === 'insertParagraph') {
        e.preventDefault()
        pressEnter()
      }
    }
    el.addEventListener('beforeinput', before)
    return () => el.removeEventListener('beforeinput', before)
  }, [pressEnter])

  function onKey(e: KeyboardEvent) {
    if (composing.current) return
    if (e.key === 'F6') {
      field.current?.blur()
      return
    }
    const input = keyboardInput(e)
    if (!input) return
    e.preventDefault()
    if (images.current && (e.key === 'Enter' || e.code === 'NumpadEnter')) return
    send(input)
  }
  function inputText(value: string, source: 'input' | 'composition' | 'paste') {
    if (!value) return
    const encoder = new TextEncoder()
    const size = encoder.encode(value).length
    if (value.includes('\0') || size > maxPaste) {
      setError('Paste text without NUL characters, up to 5 MiB.')
      return
    }
    setError('')
    if (source === 'paste') return send({ kind: 'paste', payload: { text: value } })
    const input = committedText(value, source)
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
  async function attach(files: FileList) {
    if (imageUnavailable) return setError(imageUnavailable)
    if (!draft || !files.length) return
    if (!images.current) setError('')
    const queue = Array.from(files).filter((file) => file.type === 'image/png' && file.size <= maxPaste)
    if (queue.length !== files.length) setError('Choose a PNG up to 5 MiB.')
    if (!queue.length) return
    if (images.current) {
      images.current.files.push(...queue)
      return
    }

    // NOTE: Reserve the draft synchronously, even for Enter in the same event turn.
    const reader = new FileReader()
    images.current = { reader, files: queue }
    setReading(true)
    while (queue.length) {
      const png = await readPNG(reader, queue.shift()!).catch(() => null)
      if (images.current?.reader !== reader) return
      if (png === null) setError('Could not read the PNG. Try again.')
      else if (!png.startsWith('iVBORw0KGgo')) setError('Invalid PNG image.')
      else latestSend.current({ kind: 'paste', payload: { png } })
    }
    images.current = null
    setReading(false)
  }
  const selected = panel.options?.[panel.selected]
  const enter = selected?.label
  const modal = !!panel.id && !browsing
  const sending = editor && !shell && !modal
  const disabled =
    selectionPending ||
    (modal &&
      (!panel.request_id ||
        selected?.disabled ||
        (completing && !selected?.id) ||
        (panel.id === 'commands' && !selected)))
  return (
    <div className="composer" data-browsing={browsing}>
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
      {reading && <p role="status">Reading PNG…</p>}
      {error && <p role="alert">{error}</p>}
      {selectionPending && !completing && <p role="status">Waiting for selection. Choose again to retry.</p>}
      <div className="capture" data-choice={choice}>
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
            inputText(e.data, 'composition')
          }}
          onInput={(e) => {
            const event = e.nativeEvent as InputEvent
            if (event.isComposing || composing.current) return
            if (event.inputType === 'deleteContentBackward') press('backspace')
            else if (
              event.inputType !== 'insertFromComposition' &&
              event.inputType !== 'insertCompositionText'
            )
              inputText(
                e.currentTarget.value.replace(sentinel, ''),
                event.inputType === 'insertFromPaste' ? 'paste' : 'input',
              )
            e.currentTarget.value = sentinel
          }}
          onPaste={(e) => {
            e.preventDefault()
            if (draft && e.clipboardData.files.length) void attach(e.clipboardData.files)
            else inputText(e.clipboardData.getData('text/plain'), 'paste')
          }}
        />
      </div>
      <div className="controls">
        <div className="actions">
          {modal || browsing ? (
            <button
              title="Terminal keys"
              aria-label="Terminal keys"
              aria-pressed={keys}
              onClick={() => setKeys(!keys)}
            >
              <Keyboard />
            </button>
          ) : (
            <Menu label="More options" trigger={<Plus />}>
              {sending && (
                <button
                  title={imageUnavailable}
                  disabled={!!imageUnavailable}
                  onClick={() => picker.current?.click()}
                >
                  <ImagePlus /> Attach PNG
                </button>
              )}
              <button aria-pressed={keys} onClick={() => setKeys(!keys)}>
                <Keyboard /> Terminal keys
              </button>
              {screen.page === 'chat' && (
                <button onClick={browseTerminal}>
                  <SquareTerminal /> Browse terminal
                </button>
              )}
            </Menu>
          )}
          {sending && (
            <input
              hidden
              ref={picker}
              type="file"
              aria-label="Attach PNG"
              disabled={!!imageUnavailable}
              accept="image/png"
              multiple
              onChange={(e) => {
                if (e.target.files) void attach(e.target.files)
                e.target.value = ''
              }}
            />
          )}
          {!modal && (
            <button
              className="permission"
              title="Cycle permission mode · Shift Tab"
              disabled={screen.sandbox}
              onClick={() => press('tab', { shift: true })}
            >
              <Shield /> <span>{screen.permission_mode}</span>
            </button>
          )}
          {(modal || browsing) && (
            <>
              <button onClick={() => press('esc')}>Esc</button>
              <button disabled={completing && disabled} onClick={() => press('tab')}>
                Tab
              </button>
            </>
          )}
          <span className="spacer" />
          {panel.id && !browsing && enter && (
            <span className="chosen" title={enter}>
              {enter}
            </span>
          )}
          <button
            className={sending ? 'primary send' : 'primary'}
            aria-label={sending ? 'Send' : undefined}
            disabled={disabled || reading}
            onClick={() => pressEnter()}
          >
            {completing ? (
              <>
                <CornerDownLeft /> Insert
              </>
            ) : shell ? (
              <>
                <Terminal /> Run
              </>
            ) : sending ? (
              <ArrowUp />
            ) : (
              <>
                <CornerDownLeft /> Enter
              </>
            )}
          </button>
        </div>
        {(keys || modal) && (
          <div className="keypad" data-expanded={keys || panel.id === 'question'}>
            {!modal && !browsing && (
              <>
                <button onClick={() => press('esc')}>Esc</button>
                <button onClick={() => press('tab')}>Tab</button>
              </>
            )}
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
            <button onClick={() => press('space')}>Space</button>
            {keys &&
              ['backspace', 'pgup', 'pgdown', 'home', 'end'].map((key) => (
                <button key={key} onClick={() => press(key)}>
                  {key}
                </button>
              ))}
            {keys && (
              <button disabled={reading} onClick={() => pressEnter(true)}>
                New line
              </button>
            )}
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
    </div>
  )
}
