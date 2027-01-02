import { useCallback, useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import {
  Box,
  Check,
  ChevronDown,
  ChevronRight,
  Command,
  Cpu,
  Folder,
  Globe,
  History,
  Info,
  Plus,
  Trash2,
  Unplug,
  X,
} from 'lucide-react'
import { Chat, useChatNavigation } from './Chat'
import { Composer } from './Composer'
import { Menu } from './Menu'
import {
  editingSession,
  isSettingsPicker,
  modelDetails,
  modelPicker,
  type Details,
  type Input,
  type Panel,
  type Press,
  type Screen,
  type Send,
  type View,
} from './protocol'

const moveRetryMs = 1000

function usePanelMovement({ panel, screen }: View, send: Send, resetOnFilter: boolean) {
  const { options = [], selected } = panel
  const filter = resetOnFilter ? panel.input : undefined
  const rows = options.map((option) => option.id || option.label)
  const horizontal = options.length === 2 && options[0].id === 'yes' && options[1].id === 'no'
  const moving = useRef<{ destination: string; latest: string; started: number; from?: string } | null>(null)
  const [pending, setPending] = useState(false)

  function stop() {
    moving.current = null
    setPending(false)
  }

  useLayoutEffect(stop, [screen.session_id, screen.focus, panel.id, panel.request_id, filter])

  // NOTE: A timeout permits a new choice, never an unacknowledged Enter.
  function inFlight() {
    const move = moving.current
    return move && performance.now() - move.started < moveRetryMs && rows.includes(move.destination)
      ? move
      : null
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
    moving.current = {
      destination,
      latest: destination,
      started: performance.now(),
      from: input && rows[selected],
    }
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
    const destination = rows.indexOf(move.destination)
    if (panel.id === 'completions' && destination < 0) return stop()
    // NOTE: One arrow can wrap to a row outside the previous window.
    const wrapped = move.from && rows[selected] && rows[selected] !== move.from && destination < 0
    // NOTE: A catalog refresh can remove the target without changing the request.
    if (resetOnFilter && !wrapped && (destination < 0 || options[destination].disabled)) return stop()
    if (!rows[selected] || (!wrapped && rows[selected] !== move.destination)) return
    if (move.latest === move.destination) return stop()
    const next = rows.indexOf(move.latest)
    if (next < 0 || options[next].disabled) {
      if (resetOnFilter) stop()
      return
    }
    moving.current = null
    choose(next)
  }, [panel])

  return { pending, moving, choose, navigate, horizontal }
}

function usePanelKeys(view: View, send: Send) {
  const { panel, screen } = view
  const model = modelPicker(view)
  const settings = isSettingsPicker(panel)
  const movement = usePanelMovement(view, send, !!model || settings)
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
    if (!panel.id || screen.focus === 'chat') {
      if (screen.model_locked && ctrl && (key === 'l' || key === 'm') && !alt && !shift && !meta) return
      return send(input)
    }
    const enter = key === 'enter' || key === 'kpenter'
    const accept = enter || (ctrl && key === 'y')
    if (accept && (panel.id === 'commands' || settings) && (!option?.id || option.unavailable_reason)) return
    const insert = !alt && !shift && !meta && (ctrl ? key === 'y' : enter || key === 'tab')
    if (completing) {
      if (movement.moving.current && insert) return
      if (input.kind === 'key_release' || !insert) return send(input)
      if (!panel.request_id || !option?.id || option.disabled || insertSent.current || input.payload.repeat)
        return
      insertSent.current = true
      setInserting(true)
      return send({
        kind: 'key',
        payload: { ...input.payload, request_id: panel.request_id, option_id: option.id },
      })
    }
    if (request) {
      if (pending && accept) return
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
    const shortcut =
      key === 'extended' || ctrl || alt || meta ? '' : (input.payload.text || key).toLowerCase()
    const arrow = key.replace(/^kp/, '')
    const sideways = arrow === 'left' || arrow === 'right'
    const space = key === 'space' || key === ' '
    const reorder = shift && !ctrl && !alt && !meta && (arrow === 'up' || arrow === 'down')
    const stackAction = model?.kind === 'stack' && (space || reorder)
    if (model) {
      if (model.kind === 'catalog' && ctrl && key === 'e') return
      if (accept && !model.canConfirm) return
      if (stackAction && !model.canUseRow) return
    }
    const confirm =
      accept ||
      (question && (shortcut === '[' || shortcut === ']' || (ctrl && sideways))) ||
      (ctrl && ['x', 'r', 'c', 'e'].includes(key)) ||
      ((session || panel.id === 'arguments') && key === 'tab') ||
      ((session || panel.id === 'quit' || (question && movement.horizontal && !editing)) &&
        (shortcut === 'y' || shortcut === 'n')) ||
      (question && !editing && /^[1-9]$/.test(shortcut)) ||
      stackAction ||
      (space && (movement.horizontal || (question && !editing)))
    if (movement.moving.current && (confirm || space)) return
    if (input.kind === 'key_release') return send(input)
    if (confirm || ((question || panel.id === 'viewer') && key === 'esc')) {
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
    if (!option || alt || meta || editingSession(panel)) return send(input)
    const plain = !ctrl && !shift
    if (movement.horizontal) {
      const toggle =
        sideways ||
        (key === 'tab' && ['quit', 'undo'].includes(panel.id)) ||
        (question && !panel.fields?.length && (key === 'h' || key === 'l'))
      if (plain && !editing && toggle) return movement.navigate(input, 1)
    } else {
      if (plain && (arrow === 'up' || arrow === 'down'))
        return movement.navigate(input, arrow === 'up' ? -1 : 1)
      if (key === 'tab' && !ctrl && panel.id === 'sandbox') return movement.navigate(input, shift ? -1 : 1)
      if (question && plain && !editing && (key === 'j' || key === 'k'))
        return movement.navigate(input, key === 'j' ? 1 : -1)
      if (ctrl && !shift && !question && panel.id !== 'sandbox') {
        if (key === 'p' || (key === 'n' && panel.id !== 'commands'))
          return movement.navigate(input, key === 'n' ? 1 : -1)
      }
    }
    send(input)
  }
  return {
    pending: movement.pending || (completing ? inserting : pending),
    choose: request ? choose : movement.choose,
    send: sendKey,
  }
}

function TerminalPanel({
  panel,
  press,
  choose,
}: {
  panel: Panel
  press: Press
  choose: (index: number) => void
}) {
  const current = useRef<HTMLButtonElement>(null)
  const body = useRef<HTMLDivElement>(null)
  const { selected, options = [] } = panel
  const viewer = panel.id === 'viewer'
  useLayoutEffect(() => {
    if (viewer) {
      body.current!.focus()
      return
    }
    const reveal = () => current.current?.scrollIntoView({ block: 'nearest' })
    reveal()
    const observer = new ResizeObserver(reveal)
    observer.observe(body.current!)
    return () => observer.disconnect()
  }, [panel])

  const form = panel.id === 'sandbox' && options.some((o) => o.control)
  const argument = panel.id === 'arguments'
  const warning = panel.id === 'permissions' || panel.id === 'undo'
  const locked = editingSession(panel)
  function row(option: (typeof options)[number], i: number) {
    const { control, label, description, unavailable_reason, field_index } = option
    const field = field_index === undefined ? undefined : panel.fields?.[field_index]
    return (
      <button
        className="option"
        key={i}
        data-control={control}
        disabled={option.disabled || locked}
        ref={i === selected ? current : null}
        aria-current={i === selected}
        aria-label={control ? label : undefined}
        title={control ? label : undefined}
        onClick={() => choose(i)}
      >
        {panel.id === 'session' && (
          <span className="index" aria-hidden="true">
            #{String(i + 1).padStart(2, '0')}
          </span>
        )}
        {control === 'path' && (
          <>
            <Folder />
            <code>{field?.value || label}</code>
          </>
        )}
        {control === 'remove' && <Trash2 />}
        {control === 'access' && (field?.label ?? label)}
        {control === 'add' && <Plus />}
        {control === 'network' && <Globe />}
        {control === 'socket' && <Unplug />}
        {field_index === undefined && (
          <>
            <span className="option-text">
              <span>{label}</span>
              {(description || unavailable_reason) && (
                <small>
                  {description}
                  {description && unavailable_reason && ' · '}
                  {unavailable_reason && <strong>{unavailable_reason}</strong>}
                </small>
              )}
            </span>
            {control === 'continue' && <ChevronRight />}
            {!control && option.selected && <Check aria-label="Selected" />}
          </>
        )}
      </button>
    )
  }
  const paths = new Map<number, ReactNode[]>()
  const actions: ReactNode[] = []
  options.forEach((option, i) => {
    if (locked && i !== selected) return
    const index = option.field_index
    if (!form || index === undefined) actions.push(row(option, i))
    else {
      if (!paths.has(index)) paths.set(index, [])
      paths.get(index)!.push(row(option, i))
    }
  })
  return (
    <>
      <div className="panel-title row">
        <h2>{panel.title}</h2>
        {!locked && options.length > 0 && !panel.text && <small>· {options.length}</small>}
        {!panel.loading && (
          <button aria-label="Close panel" onClick={() => press('esc')}>
            <X />
          </button>
        )}
      </div>
      {panel.id === 'sandbox' && panel.text && <p className="warning">{panel.text}</p>}
      <div
        className="panel-body"
        data-panel={panel.id}
        ref={body}
        tabIndex={viewer ? 0 : undefined}
        onKeyDown={(e) => {
          if (viewer && e.key === 'Escape') press('esc')
        }}
      >
        {panel.id !== 'sandbox' && panel.text && (
          <p className={warning ? 'plain warning' : 'plain'} aria-live={argument ? 'polite' : undefined}>
            {panel.text}
          </p>
        )}
        {form ? (
          <>
            <small>Folder access</small>
            {Array.from(paths, ([index, controls]) => (
              <div key={index} className="path-row" role="group" aria-label={`Path ${index + 1}`}>
                {controls}
              </div>
            ))}
          </>
        ) : (
          panel.fields?.map((field, i) => {
            if (argument && field.focused) return null
            return (
              <div key={i} className="field" aria-current={field.focused}>
                <span>{field.label}</span>
                <strong>{field.value}</strong>
              </div>
            )
          })
        )}
        {actions}
        {!argument && !options.length && !panel.fields?.length && (!panel.text || isSettingsPicker(panel)) && (
          <p className="empty">{panel.title?.endsWith('(loading)') ? 'Loading…' : 'No matches'}</p>
        )}
      </div>
    </>
  )
}

function Inventory({ title, total, children = [] }: { title: string; total?: number; children?: ReactNode[] }) {
  if (!children.length && total === undefined) return null
  const count = total ?? children.length
  return (
    <section>
      <h3>
        {title} ({count})
      </h3>
      <ul>{children}</ul>
      {count > children.length && <small>Showing {children.length} of {count}</small>}
    </section>
  )
}

function SessionDetails({ details, screen, press }: { details: Details; screen: Screen; press: Press }) {
  const model = modelDetails(screen)
  return (
    <aside className="session-details" aria-label="Session details">
      <div className="panel-title row">
        <h2>Session details</h2>
        <button
          aria-label="Close session details"
          title="Close session details · Ctrl D"
          onClick={() => press('d', { ctrl: true })}
        >
          <X />
        </button>
      </div>
      {details.project && <div>Project: {details.project}</div>}
      {details.version && <div>Version: {details.version}</div>}
      {screen.agent_name && <div>Agent: {screen.agent_name}</div>}
      {model && <div>Model: {model}</div>}
      <Inventory title="Todos" total={details.todos_total}>
        {details.todos?.map(({ text, status }, i) => (
          <li key={i}>
            {text} <small>{status}</small>
          </li>
        ))}
      </Inventory>
      <Inventory title="Files" total={details.files_total}>
        {details.files?.map(({ path, added, removed }, i) => (
          <li key={i}>
            {path} <small>+{added} -{removed}</small>
          </li>
        ))}
      </Inventory>
      <Inventory title="LSP" total={details.lsp_total}>
        {details.lsp?.map(({ name, state, errors, warnings }, i) => (
          <li key={i}>
            {name} · {state}
            <small>Errors: {errors} · Warnings: {warnings}</small>
          </li>
        ))}
      </Inventory>
      <Inventory title="MCP" total={details.mcp_total}>
        {details.mcp?.map(({ name, state, tools, prompts, resources }, i) => (
          <li key={i}>
            {name} · {state}
            <small>Tools: {tools} · Prompts: {prompts} · Resources: {resources}</small>
          </li>
        ))}
      </Inventory>
      <Inventory title="Skills" total={details.skills_total}>
        {details.skills?.map(({ name, state }, i) => (
          <li key={i}>
            {name} <small>{state}</small>
          </li>
        ))}
      </Inventory>
    </aside>
  )
}

const actions = [
  { label: 'New session', icon: Plus, key: 'n' },
  { label: 'Sessions', icon: History, key: 's' },
  { label: 'Commands', icon: Command, key: 'p' },
  { label: 'Models', icon: Cpu, key: 'l' },
]

function Actions({
  screen,
  details,
  host,
  modal,
  press,
}: {
  screen: Screen
  details?: Details
  host: string
  modal: boolean
  press: Press
}) {
  const model = modelDetails(screen)
  return (
    <Menu
      label="Actions"
      disabled={modal}
      trigger={
        <>
          <strong>Angela</strong> <ChevronDown />
        </>
      }
      footer={
        <div className="details">
          <strong>{host}</strong>
          {screen.agent_name && <small>Agent: {screen.agent_name}</small>}
          {model && <small>Model: {model}</small>}
          <small>
            {screen.width} × {screen.height} · Focus: {screen.focus} · Sandbox {screen.sandbox ? 'on' : 'off'}
          </small>
        </div>
      }
    >
      {actions.map(({ label, key, icon: Icon }) => (
        <button
          key={key}
          disabled={key === 'l' && screen.model_locked}
          onClick={() => press(key, { ctrl: true })}
        >
          <Icon /> {label} <kbd>Ctrl {key.toUpperCase()}</kbd>
        </button>
      ))}
      {details && (
        <button aria-pressed={details.open} onClick={() => press('d', { ctrl: true })}>
          <Info /> Session details <kbd>Ctrl D</kbd>
        </button>
      )}
    </Menu>
  )
}

function useKeyboardViewport() {
  const workspace = useRef<HTMLElement>(null)
  useLayoutEffect(() => {
    const viewport = window.visualViewport
    if (!viewport) return
    // NOTE: Some mobile browsers resize only the visual viewport for the keyboard.
    const resize = () => {
      const style = workspace.current!.style
      style.height = viewport.scale === 1 ? `${viewport.height}px` : ''
      style.top = viewport.scale === 1 ? `${viewport.offsetTop}px` : ''
    }
    resize()
    viewport.addEventListener('resize', resize)
    viewport.addEventListener('scroll', resize)
    return () => {
      viewport.removeEventListener('resize', resize)
      viewport.removeEventListener('scroll', resize)
    }
  }, [])
  return workspace
}

const pickers = ['commands', 'completions', 'session', 'agents', 'arguments']

export function Workspace({
  host,
  view,
  send,
  disconnect,
  preview,
}: {
  host: string
  view: View
  send: Send
  disconnect: ReactNode
  preview?: { title: string; agent: string; model: string; neutral: boolean; choose: (index: number) => void }
}) {
  const workspace = useKeyboardViewport()
  const { screen, panel } = view
  const modal = !!panel.id && screen.focus !== 'chat'
  const picker = modal && (pickers.includes(panel.id) || isSettingsPicker(panel) || !!modelPicker(view))
  const history = view.history
  const first = history?.pages[0]?.values().next().value ?? history?.tail?.[0]
  const subject = !history?.next && first?.role === 'user' ? first.text?.slice(0, 120) : undefined
  const title = preview?.title || view.session_title || subject
  const details = screen.session_id ? view.details : undefined
  const navigation = useChatNavigation(view, send)
  const keys = usePanelKeys(view, navigation.send)
  const press = useCallback<Press>(
    (key, mods) => keys.send({ kind: 'key', payload: { key, ...mods } }),
    [keys.send],
  )
  return (
    <main
      className="workspace"
      ref={workspace}
      data-neutral={preview?.neutral}
      onMouseDown={(e) => {
        if ((e.target as HTMLElement).closest('button')) e.preventDefault()
      }}
    >
      <header>
        {preview ? (
          <strong>Angela</strong>
        ) : (
          <Actions host={host} screen={screen} details={details} modal={modal} press={press} />
        )}
        <span className="machine" title={host}>
          {host}
        </span>
        <span className="spacer" />
        {screen.sandbox && <Box aria-label="Sandbox active" />}
        <span className="activity" role="status" data-busy={screen.busy}>
          {preview ? 'Local preview' : screen.busy ? 'Working' : 'Connected'}
        </span>
        {disconnect}
      </header>
      <div className="stage" data-sessions={modal && panel.id === 'session'}>
        {!modal && (
          <button
            className="session-link"
            aria-label="/sessions"
            aria-description={title}
            title="Sessions · Ctrl S"
            onClick={() => press('s', { ctrl: true })}
          >
            <span aria-hidden="true">›</span> <span title={title}>{title || 'Sessions'}</span>
          </button>
        )}
        {!modal && details?.open && <SessionDetails details={details} screen={screen} press={press} />}
        <Chat
          key={`${screen.session_id}:${screen.history_cursor ?? ''}`}
          view={view}
          navigation={navigation}
          modal={modal}
        />
        <section
          className={!modal ? 'dock' : picker ? 'panel picker' : 'panel full'}
          role={modal ? 'dialog' : undefined}
          aria-label={modal ? panel.title : undefined}
        >
          {modal && (
            <TerminalPanel
              key={`${screen.session_id}:${panel.id}:${panel.request_id ?? ''}`}
              panel={panel}
              press={press}
              choose={preview?.choose ?? keys.choose}
            />
          )}
          {panel.id !== 'viewer' && !panel.loading && (
            <Composer
              view={view}
              send={keys.send}
              press={press}
              preview={preview}
              selectionPending={keys.pending}
              browseTerminal={() => navigation.wheel('up')}
            />
          )}
        </section>
      </div>
    </main>
  )
}
