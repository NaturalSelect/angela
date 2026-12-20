import { memo, useCallback, useImperativeHandle, useLayoutEffect, useRef, useState, type Ref } from 'react'
import {
  ArrowDown,
  ArrowUp,
  Box,
  Check,
  ChevronsDown,
  CircleCheck,
  Command,
  Cpu,
  File,
  History,
  LockKeyhole,
  Plus,
  Shield,
  Terminal,
  X,
} from 'lucide-react'
import Markdown from 'react-markdown'
import remarkGfm from 'remark-gfm'
import portrait from '../../docs/assets/angela.png'
import { Composer } from './Composer'
import type { Input, Item, Panel, Press, Send, View } from './protocol'

const Message = memo(function Message({ item, selected }: { item: Item; selected: boolean }) {
  const { role, text, status, attachments } = item
  if (role === 'tool')
    return (
      <div className="tool" aria-current={selected}>
        {status === 'success' ? <CircleCheck /> : <Terminal />} {item.tool} <small>{status}</small>
      </div>
    )
  return (
    <article aria-current={selected} className={role === 'user' ? 'user' : ''}>
      <div className="byline">
        {role === 'assistant' ? 'Angela' : role === 'user' ? 'You' : role.replace('_', ' ')}{' '}
        {status && <small>{status}</small>}
      </div>
      {role === 'assistant' ? (
        <Markdown
          remarkPlugins={[remarkGfm]}
          skipHtml
          components={{
            img: ({ alt }) => <span>{alt || 'Image'}</span>,
            a: ({ href, children }) =>
              href && /^https?:\/\//i.test(href) ? (
                <a href={href} target="_blank" rel="noopener noreferrer">
                  {children}
                </a>
              ) : (
                <span>{children}</span>
              ),
          }}
        >
          {text}
        </Markdown>
      ) : (
        <div className="plain">{text}</div>
      )}
      {attachments?.map((name, i) => (
        <small key={i}>
          <File /> {name}
        </small>
      ))}
    </article>
  )
})

const moveRetryMs = 1000

function usePanelMovement({ panel, screen }: View, send: Send) {
  const { options = [], selected } = panel
  const rows = options.map((option) => option.id || option.label)
  const horizontal = options.length === 2 && options[0].id === 'yes' && options[1].id === 'no'
  const moving = useRef<{ destination: string; latest: string; started: number; from?: string } | null>(null)
  const [pending, setPending] = useState(false)

  function stop() {
    moving.current = null
    setPending(false)
  }

  useLayoutEffect(stop, [screen.session_id, screen.focus, panel.id, panel.request_id])

  // NOTE: A timeout permits a new choice, never an unacknowledged Enter.
  function inFlight() {
    const move = moving.current
    return move && performance.now() - move.started < moveRetryMs && rows.includes(move.destination) ? move : null
  }

  function choose(index: number, input?: Input) {
    if (!options[selected] || !options[index] || options[index].disabled) return
    const destination = rows[index]
    const move = inFlight()
    if (move) {
      move.latest = destination
      return
    }
    if (index === selected) return stop()
    moving.current = { destination, latest: destination, started: performance.now(), from: input && rows[selected] }
    setPending(true)
    if (input) return send(input)
    const step = index > selected ? 1 : -1
    const key = horizontal ? (step > 0 ? 'right' : 'left') : step > 0 ? 'down' : 'up'
    for (let i = selected + step; i !== index + step; i += step) {
      if (!options[i].disabled) send({ kind: 'key', payload: { key } })
    }
  }

  function navigate(input: Input, step: number) {
    const move = inFlight()
    const start = move ? rows.indexOf(move.latest) : selected
    if (start < 0 || options.length < 2) return send(input)
    let index = start
    do {
      index = (index + step + options.length) % options.length
      if (index === start) return send(input)
    } while (options[index].disabled)
    choose(index, input)
  }

  useLayoutEffect(() => {
    const move = moving.current
    if (!move) return
    if (panel.id === 'completions' && !rows.includes(move.destination)) return stop()
    // NOTE: One arrow can wrap to a row outside the previous window.
    const wrapped = move.from && rows[selected] !== move.from && !rows.includes(move.destination)
    if (!rows[selected] || (!wrapped && rows[selected] !== move.destination)) return
    if (move.latest === move.destination) return stop()
    const next = rows.indexOf(move.latest)
    if (next < 0 || options[next].disabled) return
    moving.current = null
    choose(next)
  }, [panel])

  return { pending, moving, choose, navigate, horizontal }
}

function usePanelKeys(view: View, send: Send) {
  const { panel, screen } = view
  const movement = usePanelMovement(view, send)
  const [target, setTarget] = useState<{ request: string; index: number } | null>(null)
  const { selected, options = [] } = panel
  const completing = panel.id === 'completions'
  const option = options[selected]
  const [inserting, setInserting] = useState(false)
  const insertSent = useRef(false)
  const retryQuestionAt = useRef(0)
  useLayoutEffect(() => {
    retryQuestionAt.current = 0
  }, [panel])
  // NOTE: A second key can arrive before React disables the button.
  useLayoutEffect(() => {
    insertSent.current = false
    setInserting(false)
  }, [completing, panel.request_id, option?.id])

  const request = panel.id === 'permissions' ? panel.request_id : undefined
  const pending = !!target && target.request === request && selected >= 0 && target.index !== selected
  useLayoutEffect(() => {
    if (!pending) setTarget(null)
  }, [pending])

  function choose(index: number) {
    if (!request || !options[selected]) return
    setTarget(index === selected ? null : { request, index })
    const step = index > selected ? 1 : -1
    // NOTE: The host may ignore keys while a new permission dialog settles.
    for (let i = selected; i !== index; i += step) {
      send({
        kind: 'key',
        payload: { key: step > 0 ? 'right' : 'left', request_id: request, option_id: options[i].id },
      })
    }
  }

  const sendKey: Send = (input) => {
    if (input.kind !== 'key' && input.kind !== 'key_release') return send(input)
    const { key, ctrl, alt, shift, super: meta } = input.payload
    const enter = key === 'enter' || key === 'kpenter'
    const insert = !alt && !shift && !meta && (ctrl ? key === 'y' : enter || key === 'tab')
    if (completing) {
      if (movement.moving.current && insert) return
      if (input.kind === 'key_release' || !insert) return send(input)
      if (!panel.request_id || !option?.id || option.disabled || insertSent.current || input.payload.repeat) return
      insertSent.current = true
      setInserting(true)
      return send({
        kind: 'key',
        payload: { ...input.payload, request_id: panel.request_id, option_id: option.id },
      })
    }
    if (request) {
      if (pending && (enter || (ctrl && key === 'y'))) return
      if (input.kind === 'key_release') return send(input)
      if (option && !ctrl && !alt && !shift && !meta) {
        if (key === 'left' || key === 'h' || key === 'right' || key === 'l' || key === 'tab') {
          const step = key === 'left' || key === 'h' ? -1 : 1
          setTarget({ request, index: (selected + step + options.length) % options.length })
        }
      }
      return send({ kind: 'key', payload: { ...input.payload, request_id: request, option_id: option?.id } })
    }

    const question = panel.id === 'question'
    const session = panel.id === 'session'
    const editing = panel.fields?.some((field) => field.focused)
    const shortcut = key === 'extended' || ctrl || alt || meta ? '' : (input.payload.text || key).toLowerCase()
    const arrow = key.replace(/^kp/, '')
    const sideways = arrow === 'left' || arrow === 'right'
    const space = key === 'space' || key === ' '
    const confirm =
      enter ||
      (question && (shortcut === '[' || shortcut === ']' || (ctrl && sideways))) ||
      (ctrl && ['y', 'x', 'r', 'c', 'e'].includes(key)) ||
      (session && key === 'tab') ||
      ((session || panel.id === 'quit' || (question && movement.horizontal && !editing)) &&
        (shortcut === 'y' || shortcut === 'n')) ||
      (question && !editing && /^[1-9]$/.test(shortcut)) ||
      (space && (movement.horizontal || panel.id.endsWith('stack-variants') || (question && !editing)))
    if (movement.moving.current && (confirm || space)) return
    if (input.kind === 'key_release') return send(input)
    if (confirm || (question && key === 'esc')) {
      if (!panel.request_id || option?.disabled || (enter && input.payload.repeat)) return
      if (question && enter && !alt && !shift && !ctrl && !meta) {
        const now = performance.now()
        if (now < retryQuestionAt.current) return
        retryQuestionAt.current = now + moveRetryMs
      }
      return send({
        kind: 'key',
        payload: { ...input.payload, request_id: panel.request_id, option_id: option?.id },
      })
    }
    if (!option || alt || meta) return send(input)
    const plain = !ctrl && !shift
    if (movement.horizontal) {
      const toggle = sideways || (key === 'tab' && ['quit', 'undo'].includes(panel.id)) ||
        (question && !panel.fields?.length && (key === 'h' || key === 'l'))
      if (plain && !editing && toggle) return movement.navigate(input, 1)
    } else {
      if (plain && (arrow === 'up' || arrow === 'down')) return movement.navigate(input, arrow === 'up' ? -1 : 1)
      if (key === 'tab' && !ctrl && panel.id === 'sandbox') return movement.navigate(input, shift ? -1 : 1)
      if (question && plain && !editing && (key === 'j' || key === 'k'))
        return movement.navigate(input, key === 'j' ? 1 : -1)
      if (ctrl && !shift && !question && panel.id !== 'sandbox') {
        if (key === 'p' || (key === 'n' && panel.id !== 'commands')) return movement.navigate(input, key === 'n' ? 1 : -1)
      }
    }
    send(input)
  }
  return {
    pending: movement.pending || (completing ? inserting : pending),
    choose: request ? choose : movement.choose,
    send: panel.id && screen.focus !== 'chat' ? sendKey : send,
  }
}

function TerminalPanel({ panel, press, choose }: {
  panel: Panel
  press: Press
  choose: (index: number) => void
}) {
  const current = useRef<HTMLButtonElement>(null)
  const { selected, options = [] } = panel
  useLayoutEffect(() => {
    current.current?.scrollIntoView({ block: 'nearest' })
  }, [panel])

  return (
    <section className="panel" aria-label={panel.title}>
      <div className="row">
        <h2>{panel.title}</h2>
        <button aria-label="Close panel" onClick={() => press('esc')}>
          <X />
        </button>
      </div>
      {panel.text && <p className="plain">{panel.text}</p>}
      {panel.fields?.map((field, i) => (
        <div key={i} className="field" aria-current={field.focused}>
          <span>{field.label}</span>
          <strong>{field.value}</strong>
        </div>
      ))}
      {options.map((option, i) => (
        <button
          key={i}
          disabled={option.disabled}
          ref={i === selected ? current : null}
          aria-current={i === selected}
          onClick={() => choose(i)}
        >
          <span>
            {option.label}
            {option.description && <small>{option.description}</small>}
          </span>
          {option.selected && <Check />}
        </button>
      ))}
    </section>
  )
}

function Chat({
  view,
  wheel,
  ref,
}: {
  view: View
  wheel: (direction: 'up' | 'down') => void
  ref: Ref<() => void>
}) {
  const log = useRef<HTMLDivElement>(null)
  const { viewport, screen } = view
  const following = useRef(true)
  const lastWheel = useRef(0)
  function scrollToLatest() {
    following.current = true
    const el = log.current!
    el.scrollTop = el.scrollHeight
  }
  useImperativeHandle(ref, () => scrollToLatest, [])
  useLayoutEffect(() => {
    if (!viewport.follow) return
    // NOTE: The keypad and attachments can resize the log without a new viewport.
    const observer = new ResizeObserver(() => {
      if (following.current) scrollToLatest()
    })
    observer.observe(log.current!)
    return () => observer.disconnect()
  }, [viewport.follow])
  useLayoutEffect(() => {
    if (viewport.follow && following.current) scrollToLatest()
    else if (!viewport.follow)
      log.current!.querySelector('[aria-current=true]')?.scrollIntoView({ block: 'nearest' })
  }, [viewport])

  return (
    <div
      className="log"
      ref={log}
      onScroll={(e) => {
        const el = e.currentTarget
        following.current = el.scrollTop + el.clientHeight >= el.scrollHeight - 4
      }}
      onWheel={(e) => {
        const el = e.currentTarget
        if (!e.deltaY || e.ctrlKey || performance.now() - lastWheel.current < 40) return
        if (e.deltaY < 0 ? el.scrollTop > 0 : el.scrollTop + el.clientHeight < el.scrollHeight - 1) return
        lastWheel.current = performance.now()
        wheel(e.deltaY < 0 ? 'up' : 'down')
      }}
    >
      {screen.page === 'landing' ? (
        <div className="welcome">
          <img src={portrait} alt="" />
          <h1>What are we working on?</h1>
          <p>Send a message to start, or open a session from the terminal.</p>
        </div>
      ) : (
        <div className="messages">
          {viewport.items.map((item) => (
            <Message
              key={item.id}
              item={item}
              selected={screen.focus === 'chat' && viewport.selected === item.id}
            />
          ))}
        </div>
      )}
    </div>
  )
}

export function Workspace({ host, view, send }: { host: string; view: View; send: Send }) {
  const { screen, panel } = view
  const modal = !!panel.id && screen.focus !== 'chat'
  const followLatest = useRef<() => void>(null)
  const keys = usePanelKeys(view, send)
  const press = useCallback<Press>(
    (key, mods) => keys.send({ kind: 'key', payload: { key, ...mods } }),
    [keys.send],
  )
  const wheel = (button: 'up' | 'down') =>
    send({
      kind: 'wheel',
      payload: { x: Math.floor(screen.width / 2), y: Math.floor(screen.height / 2), button },
    })
  return (
    <main
      className="workspace"
      onMouseDown={(e) => {
        if ((e.target as HTMLElement).closest('button')) e.preventDefault()
      }}
    >
      <aside>
        <div className="machine">
          <LockKeyhole />
          <span title={host}>{host}</span>
        </div>
        <nav>
          <button disabled={modal} onClick={() => press('n', { ctrl: true })}>
            <Plus />
            New session<kbd>Ctrl N</kbd>
          </button>
          <button disabled={modal} onClick={() => press('s', { ctrl: true })}>
            <History />
            Sessions<kbd>Ctrl S</kbd>
          </button>
          <button disabled={modal} onClick={() => press('p', { ctrl: true })}>
            <Command />
            Commands<kbd>Ctrl P</kbd>
          </button>
          <button disabled={modal} onClick={() => press('l', { ctrl: true })}>
            <Cpu />
            Models<kbd>Ctrl L</kbd>
          </button>
        </nav>
        <div className="details">
          <small>Terminal</small>
          <span>
            {screen.width} × {screen.height}
          </span>
          <span>
            <Box /> Sandbox {screen.sandbox ? 'on' : 'off'}
          </span>
        </div>
      </aside>
      <div className="surface">
        <div className="bar">
          <span className="activity" data-busy={screen.busy}>
            {screen.busy ? 'Working' : 'Ready'}
          </span>
          <span className="focus">{screen.focus}</span>
          {screen.sandbox && <Box aria-label="Sandbox active" />}
          <span className="spacer" />
          <button
            title="Cycle permission mode · Shift Tab"
            disabled={modal || screen.sandbox}
            onClick={() => press('tab', { shift: true })}
          >
            <Shield />
            {screen.permission_mode}
          </button>
          {!modal && screen.page === 'chat' && (
            <>
              <button aria-label="Scroll terminal up" onClick={() => wheel('up')}>
                <ArrowUp />
              </button>
              <button aria-label="Scroll terminal down" onClick={() => wheel('down')}>
                <ArrowDown />
              </button>
              {screen.focus === 'chat' && (
                <button
                  title="Follow latest"
                  onClick={() => {
                    followLatest.current?.()
                    press('end', { ctrl: true })
                  }}
                >
                  <ChevronsDown />
                </button>
              )}
            </>
          )}
        </div>
        {modal ? (
          <TerminalPanel
            key={`${screen.session_id}:${panel.id}:${panel.request_id ?? ''}`}
            panel={panel}
            press={press}
            choose={keys.choose}
          />
        ) : (
          <Chat key={screen.session_id} ref={followLatest} view={view} wheel={wheel} />
        )}
        <Composer view={view} send={keys.send} press={press} selectionPending={keys.pending} />
      </div>
    </main>
  )
}
