import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent } from 'react'
import {
  ArrowDown,
  ArrowLeft,
  ArrowRight,
  ArrowUp,
  ChevronRight,
  CornerDownLeft,
  ImagePlus,
  Keyboard,
  LoaderCircle,
  Plus,
  SquareTerminal,
  Terminal,
} from 'lucide-react'
import { cursorOffset, draftText } from './draft'
import { committedText, editingDraft, keyboardInput } from './keyboard'
import { Menu } from './Menu'
import {
  isSettingsPicker,
  modelDetails,
  modelPicker,
  sessionTitles,
  type Press,
  type Send,
  type Turn,
  type View,
} from './protocol'

const maxPaste = 5 * 1024 * 1024
const sentinel = '\u200b'

function takeText(field: HTMLTextAreaElement) {
  const text = field.value.replace(sentinel, '')
  field.value = sentinel
  return text
}

function readPNG(reader: FileReader, file: File) {
  return new Promise<string>((resolve, reject) => {
    reader.onload = () => resolve(String(reader.result).split(',')[1] ?? '')
    reader.onerror = reader.onabort = () => reject()
    reader.readAsDataURL(file)
  })
}

function activeText({ screen, editor, panel, draftPreview }: View) {
  if (screen.focus === 'chat')
    return { text: '', cursor: 0, hint: 'Browsing chat · Tab to return to the editor' }
  if (panel.id && panel.id !== 'completions') {
    if (panel.id === 'session' && panel.title === sessionTitles.delete)
      return { text: '', cursor: 0, choice: true, hint: 'Confirm deletion or press Esc to cancel' }
    const text = panel.input ?? ''
    const cursor = cursorOffset(text, 0, panel.cursor)
    if (panel.id === 'commands') return { text, cursor, hint: 'Filter commands' }
    const field = panel.fields?.find((f) => f.focused)
    if (panel.id === 'arguments') return { text, cursor, hint: field?.label || 'Enter text' }
    const choice =
      !field &&
      !panel.input &&
      (['sandbox', 'permissions', 'question'].includes(panel.id) || panel.options?.[0]?.id === 'yes')
    return {
      text,
      cursor,
      choice,
      hint:
        field?.label ??
        (choice ? 'Choose an option, then press Enter' : 'Type to filter or use the arrow keys'),
    }
  }
  const hint =
    panel.id === 'completions'
      ? 'Type to filter or press Esc to dismiss'
      : editor.shell_mode
        ? 'Enter a shell command'
        : 'Message Angela or type /'
  return { ...(draftPreview ?? draftText(editor)), hint }
}

const escapeLabels = {
  stop: 'Stop',
  confirm: 'Press again to cancel',
  restore: 'Restore queued prompts to editor',
}

function TurnStatus({ turn, press }: { turn: Turn; press: Press }) {
  const metrics = [
    turn.usage,
    turn.cost,
    turn.elapsed,
    turn.queued !== undefined && `${turn.queued} queued`,
    turn.todos_total !== undefined && `${turn.todos_done ?? 0}/${turn.todos_total} todos`,
  ].filter(Boolean)
  if (!metrics.length && !turn.escape) return null
  return (
    <div className="turn-status" role="group" aria-label="Turn status">
      {metrics.length > 0 && <small>{metrics.join(' · ')}</small>}
      {turn.escape && <button onClick={() => press('esc')}>{escapeLabels[turn.escape]}</button>}
    </div>
  )
}

export function Composer({
  view,
  send,
  press,
  selectionPending,
  browseTerminal,
  preview,
}: {
  view: View
  send: Send
  press: Press
  selectionPending: boolean
  browseTerminal: () => void
  preview?: { agent: string; model: string }
}) {
  const { panel, screen, notice, turn } = view
  const field = useRef<HTMLTextAreaElement>(null)
  const picker = useRef<HTMLInputElement>(null)
  const caret = useRef<HTMLSpanElement>(null)
  const composing = useRef(false)
  const compositionEnd = useRef<{ text: string } | 'discarded' | null>(null)
  const printableKey = useRef<ReturnType<typeof keyboardInput>>(null)
  const images = useRef<{ reader: FileReader; files: File[] } | null>(null)
  const latestSend = useRef(send)
  const [reading, setReading] = useState(false)
  const [composition, setComposition] = useState('')
  const [keys, setKeys] = useState(false)
  const [error, setError] = useState('')
  const { text, cursor, hint, choice } = useMemo(
    () => activeText(view),
    [screen.focus, panel, view.editor, view.draftPreview],
  )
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
    if (composing.current || compositionEnd.current) compositionEnd.current = 'discarded'
    composing.current = false
    printableKey.current = null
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
    const frame = requestAnimationFrame(() => caret.current?.scrollIntoView({ block: 'nearest' }))
    return () => cancelAnimationFrame(frame)
  }, [text, cursor, composition])
  useLayoutEffect(() => {
    if (matchMedia('(pointer: fine)').matches) field.current?.focus({ preventScroll: true })
  }, [])
  function finishComposition() {
    if (!composing.current) return
    // NOTE: Workspace keeps buttons from taking focus. Let the keyboard commit before the click.
    const el = field.current!
    el.blur()
    el.focus({ preventScroll: true })
  }
  const pressEnter = useCallback(
    (shift = false) => {
      if (images.current || composing.current) return
      press('enter', shift ? { shift: true } : undefined)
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
    printableKey.current = null
    if (composing.current) return
    if (e.key === 'F6') {
      field.current?.blur()
      return
    }
    const input = keyboardInput(e)
    if (!input) return
    // NOTE: The keyboard may replace this character or start composing after keydown.
    if (input.kind === 'key' && input.payload.text) {
      printableKey.current = input
      return
    }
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
  const agentFilter = useRef<string | null>(null)
  useLayoutEffect(() => {
    const session = agentFilter.current
    agentFilter.current = null
    // NOTE: Filter only the host's acknowledged command panel, never a draft.
    if (session !== screen.session_id || panel.id !== 'commands' || panel.input || !panel.request_id) return
    send({
      kind: 'key',
      payload: { key: 'extended', text: 'agent', request_id: panel.request_id, option_id: selected?.id },
    })
  }, [screen.session_id, panel, view.inputSeq])
  const modal = !!panel.id && !browsing
  const sending = editor && !shell && !modal
  const model = modal ? modelPicker(view) : undefined
  const stack = model?.kind === 'stack'
  const agentName = preview?.agent || screen.agent_name
  const modelName = preview?.model || screen.model_name
  const details = preview?.model || modelDetails(screen)
  const lockHint = screen.model_locked ? 'Use Switch Agent Model in Commands.' : ''
  const argument = modal && panel.id === 'arguments'
  const settings = modal && isSettingsPicker(panel)
  const sessions = modal && panel.id === 'session'
  const deleting = sessions && panel.title === sessionTitles.delete
  const pickingSession = sessions && panel.title === sessionTitles.session
  const disabled =
    selectionPending ||
    (modal &&
      (!panel.request_id ||
        selected?.disabled ||
        (model && !model.canConfirm) ||
        (completing && !selected?.id) ||
        ((panel.id === 'commands' || settings) && (!selected?.id || !!selected.unavailable_reason)) ||
        (sessions && !selected)))
  const stackDisabled = disabled || !model?.canUseRow
  const submit = completing ? 'Insert' : shell ? 'Run' : sending ? 'Send' : 'Enter'
  return (
    <div className="composer">
      {!modal && turn && <TurnStatus turn={turn} press={press} />}
      {(notice?.text || notice?.pending) && (
        <p
          className="notice plain"
          data-level={notice.level}
          role={notice.level === 'error' || notice.level === 'warning' ? 'alert' : 'status'}
        >
          {notice.pending && notice.text && <LoaderCircle className="spin" role="img" aria-label="Pending" />}
          {notice.text || 'Pending…'}
        </p>
      )}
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
      {(!panel.id || model) && screen.model_notice && <p role="status">{screen.model_notice}</p>}
      {!modal && !browsing && lockHint && <small>{lockHint}</small>}
      {!preview && model?.kind === 'catalog' && <small>Manage credentials locally on the host.</small>}
      {stack && <small>Enter applies · Esc cancels</small>}
      {reading && <p role="status">Reading PNG…</p>}
      {error && <p role="alert">{error}</p>}
      {selectionPending && !completing && <p role="status">Waiting for selection. Choose again to retry.</p>}
      {argument && (
        <label className="argument-label" htmlFor="terminal-input">
          {hint}
        </label>
      )}
      <div className="prompt-line">
        <button className="prompt-mark" aria-label="Focus input" onClick={() => field.current?.focus()}>
          <ChevronRight />
        </button>
        {modal && panel.id === 'commands' && <span className="prefix">/</span>}
        <div className="capture" data-choice={choice}>
          <div className="draft">
            {text.slice(0, cursor)}
            <span className="composing">{composition}</span>
            <span className="caret" ref={caret} />
            {text.slice(cursor)}
            {!argument && !text && !composition && <span className="hint">{hint}</span>}
          </div>
          <textarea
            ref={field}
            id="terminal-input"
            aria-label={argument ? `${hint} · Terminal input` : 'Terminal input'}
            aria-description={shell ? `Shell command: ${text || hint}` : text || (argument ? panel.text : hint)}
            defaultValue={sentinel}
            autoCapitalize="off"
            autoCorrect="off"
            autoComplete="off"
            spellCheck={false}
            enterKeyHint={editor ? (shell ? 'go' : 'send') : 'enter'}
            onClick={(e) => {
              if (!composing.current) e.currentTarget.setSelectionRange(1, 1)
            }}
            onKeyDown={onKey}
            onKeyUp={onKey}
            onCompositionStart={() => {
              printableKey.current = null
              compositionEnd.current = null
              composing.current = true
            }}
            onCompositionUpdate={(e) => {
              if (composing.current) setComposition(e.data)
            }}
            onCompositionEnd={(e) => {
              const value = takeText(e.currentTarget)
              if (!composing.current) return
              const text = e.data || value
              composing.current = false
              compositionEnd.current = { text }
              setComposition('')
              inputText(text, 'composition')
            }}
            onInput={(e) => {
              const event = e.nativeEvent as InputEvent
              if (event.isComposing || composing.current) return
              const key = printableKey.current
              printableKey.current = null
              const value = takeText(e.currentTarget)
              const end = compositionEnd.current
              compositionEnd.current = null
              if (event.inputType === 'deleteContentBackward') return press('backspace')
              if (event.inputType === 'insertCompositionText') return
              // NOTE: A keyboard may report the commit here, at compositionend, or both.
              if (event.inputType === 'insertFromComposition') {
                if (end !== 'discarded' && end?.text !== value) inputText(value, 'composition')
                return
              }
              if (event.inputType === 'insertFromPaste') return inputText(value, 'paste')
              if (key?.kind === 'key' && key.payload.text === value) return send(key)
              inputText(value, 'input')
            }}
            onPaste={(e) => {
              e.preventDefault()
              if (draft && e.clipboardData.files.length) void attach(e.clipboardData.files)
              else inputText(e.clipboardData.getData('text/plain'), 'paste')
            }}
          />
        </div>
        <button
          className="primary"
          aria-label={submit}
          title={submit}
          disabled={disabled || reading || deleting}
          onMouseDown={finishComposition}
          onClick={() => pressEnter()}
        >
          {sending ? (
            <ArrowUp />
          ) : shell && !modal ? (
            <>
              <Terminal /> Run
            </>
          ) : (
            <CornerDownLeft />
          )}
        </button>
      </div>
      <div className="controls">
        <div className="actions">
          {!preview &&
            (modal || browsing ? (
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
            ))}
          {sending && !preview && (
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
          {!modal && !browsing && (
            <>
              <button
                className="slash"
                aria-label="Commands"
                title="Commands · Ctrl P"
                onClick={() => press('p', { ctrl: true })}
              >
                /
              </button>
              <button
                aria-label="Agent"
                aria-description={agentName}
                title={agentName ? `${agentName} · Find agent commands` : 'Find agent commands'}
                onClick={() => {
                  agentFilter.current = screen.session_id
                  press('p', { ctrl: true })
                }}
              >
                <span>{agentName || 'Agent'}</span>
              </button>
              <span aria-hidden="true">·</span>
              <button
                aria-label="Model"
                aria-description={[details, lockHint].filter(Boolean).join(' · ') || undefined}
                title={[details, lockHint || 'Switch model · Ctrl L'].filter(Boolean).join(' · ')}
                disabled={screen.model_locked}
                onClick={() => press('l', { ctrl: true })}
              >
                <span>{modelName || 'Model'}</span>
              </button>
            </>
          )}
          {!modal && (
            <button
              className="permission"
              aria-label="Permission mode"
              aria-description={screen.permission_mode}
              title={`Cycle permission mode · ${screen.permission_mode} · Shift Tab`}
              disabled={screen.sandbox}
              onClick={() => press('tab', { shift: true })}
            >
              <span>{screen.permission_mode}</span>
            </button>
          )}
          {stack && (
            <div className="stack-actions">
              <button
                title="Space"
                aria-pressed={!!selected?.selected}
                disabled={stackDisabled}
                onClick={() => press('space')}
              >
                Toggle
              </button>
              <button title="Shift + Up" disabled={stackDisabled} onClick={() => press('up', { shift: true })}>
                Move up
              </button>
              <button title="Shift + Down" disabled={stackDisabled} onClick={() => press('down', { shift: true })}>
                Move down
              </button>
            </div>
          )}
          {argument && panel.fields && panel.fields.length > 1 && (
            <>
              <button
                disabled={focusedField === 0}
                onMouseDown={finishComposition}
                onClick={() => press('tab', { shift: true })}
              >
                Previous field
              </button>
              <small>{focusedField + 1} / {panel.fields.length}</small>
              <button
                disabled={focusedField === panel.fields.length - 1}
                onMouseDown={finishComposition}
                onClick={() => press('tab')}
              >
                Next field
              </button>
            </>
          )}
          {pickingSession && (
            <div className="session-actions">
              <button disabled={disabled} onClick={() => pressEnter()}>
                Open
              </button>
              <button disabled={disabled} onClick={() => press('r', { ctrl: true })}>
                Rename
              </button>
              <button disabled={disabled} onClick={() => press('x', { ctrl: true })}>
                Delete
              </button>
            </div>
          )}
          {deleting && (
            <>
              <button onClick={() => press('n')}>No</button>
              <button className="danger" disabled={disabled} onClick={() => press('y')}>
                Yes, delete
              </button>
            </>
          )}
          {browsing && <button onClick={() => press('esc')}>Esc</button>}
          {!preview && !sessions && !settings && !argument && !stack && (modal || browsing) && (
            <button disabled={completing && disabled} onClick={() => press('tab')}>
              {panel.id === 'commands' ? 'Tab to switch' : 'Tab'}
            </button>
          )}
          {modal && !preview && selected && (
            <span className="chosen" title={selected.label}>
              {selected.label}
            </span>
          )}
        </div>
        {!preview && (keys || modal) && (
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
            <button disabled={stack && stackDisabled} onClick={() => press('space')}>Space</button>
            {keys &&
              ['backspace', 'pgup', 'pgdown', 'home', 'end'].map((key) => (
                <button key={key} onClick={() => press(key)}>
                  {key}
                </button>
              ))}
            {keys && (
              <button disabled={reading} onMouseDown={finishComposition} onClick={() => pressEnter(true)}>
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
