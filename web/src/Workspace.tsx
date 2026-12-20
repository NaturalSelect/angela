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
import type { Item, Panel, Press, Send, View } from './protocol'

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

function usePanelKeys(panel: Panel, send: Send) {
  const [target, setTarget] = useState<{ request: string; index: number } | null>(null)
  const { selected, options = [] } = panel
  const completing = panel.id === 'completions'
  const option = options[selected]
  const [inserting, setInserting] = useState(false)
  const insertSent = useRef(false)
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
    if (completing && input.kind === 'key' && insert) {
      if (!panel.request_id || !option?.id || option.disabled || insertSent.current || input.payload.repeat) return
      insertSent.current = true
      setInserting(true)
      return send({
        kind: 'key',
        payload: { ...input.payload, request_id: panel.request_id, option_id: option.id },
      })
    }
    if (!request) return send(input)
    if (pending && (enter || (ctrl && key === 'y'))) return
    if (input.kind === 'key_release') return send(input)
    if (options[selected] && !ctrl && !alt && !shift && !meta) {
      if (key === 'left' || key === 'h' || key === 'right' || key === 'l' || key === 'tab') {
        const step = key === 'left' || key === 'h' ? -1 : 1
        setTarget({ request, index: (selected + step + options.length) % options.length })
      }
    }
    send({ kind: 'key', payload: { ...input.payload, request_id: request, option_id: options[selected]?.id } })
  }
  return {
    pending: completing ? inserting : pending,
    choose: request ? choose : undefined,
    send: request || completing ? sendKey : send,
  }
}

function TerminalPanel({ panel, press, choosePermission }: {
  panel: Panel
  press: Press
  choosePermission?: (index: number) => void
}) {
  const current = useRef<HTMLButtonElement>(null)
  const { selected, options = [] } = panel
  const moving = useRef<{ destination: string; latest: string } | null>(null)

  // NOTE: The terminal can slide the visible window while moving the selection.
  const rows = options.map((option) => option.id || option.label)

  useLayoutEffect(() => {
    current.current?.scrollIntoView({ block: 'nearest' })
    const move = moving.current
    if (!move) return
    if (rows[selected] !== move.destination && rows.includes(move.destination)) return
    moving.current = null
    if (rows[selected] !== move.destination || move.latest === move.destination) return
    const next = rows.indexOf(move.latest)
    if (next >= 0 && !options[next].disabled) choose(next)
  }, [panel])

  function choose(index: number) {
    if (!options[selected]) return
    if (choosePermission) return choosePermission(index)
    const destination = rows[index]
    if (moving.current) {
      moving.current.latest = destination
      return
    }
    if (selected === index) return
    moving.current = { destination, latest: destination }
    const horizontal = options.length === 2 && options[0].id === 'yes' && options[1].id === 'no'
    const step = index > selected ? 1 : -1
    const key = horizontal ? (step > 0 ? 'right' : 'left') : step > 0 ? 'down' : 'up'
    // NOTE: Move the host selection only. Confirmation is a separate Enter.
    for (let i = selected + step; i !== index + step; i += step) {
      if (!options[i].disabled) press(key)
    }
  }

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
  const keys = usePanelKeys(panel, send)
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
            choosePermission={keys.choose}
          />
        ) : (
          <Chat key={screen.session_id} ref={followLatest} view={view} wheel={wheel} />
        )}
        <Composer view={view} send={keys.send} press={press} selectionPending={keys.pending} />
      </div>
    </main>
  )
}
