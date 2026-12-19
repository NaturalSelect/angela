import { memo, useCallback, useLayoutEffect, useRef } from 'react'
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

function TerminalPanel({ panel, press }: { panel: Panel; press: Press }) {
  const current = useRef<HTMLButtonElement>(null)
  useLayoutEffect(() => {
    current.current?.scrollIntoView({ block: 'nearest' })
  }, [panel])

  function choose(index: number) {
    const { selected, options } = panel
    if (!options?.[selected] || selected === index) return
    const horizontal = panel.id === 'permissions' || (options[0].id === 'yes' && options[1]?.id === 'no')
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
      {panel.options?.map((option, i) => (
        <button
          key={i}
          disabled={option.disabled}
          ref={i === panel.selected ? current : null}
          aria-current={i === panel.selected}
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

function Chat({ view, wheel }: { view: View; wheel: (direction: 'up' | 'down') => void }) {
  const log = useRef<HTMLDivElement>(null)
  const { viewport, screen } = view
  const following = useRef(true)
  const lastWheel = useRef(0)
  useLayoutEffect(() => {
    const el = log.current!
    if (viewport.follow && following.current) el.scrollTop = el.scrollHeight
    else if (!viewport.follow) el.querySelector('[aria-current=true]')?.scrollIntoView({ block: 'nearest' })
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
  const press = useCallback<Press>((key, mods) => send({ kind: 'key', payload: { key, ...mods } }), [send])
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
                <button title="Follow latest" onClick={() => press('end', { ctrl: true })}>
                  <ChevronsDown />
                </button>
              )}
            </>
          )}
        </div>
        {modal ? (
          <TerminalPanel key={panel.request_id || panel.id} panel={panel} press={press} />
        ) : (
          <Chat key={screen.session_id} view={view} wheel={wheel} />
        )}
        <Composer view={view} send={send} press={press} />
      </div>
    </main>
  )
}
