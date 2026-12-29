import { memo, useLayoutEffect, useRef, useState } from 'react'
import { ArrowDown, ArrowUp, File, History, SquareTerminal } from 'lucide-react'
import { SafeMarkdown } from './SafeMarkdown'
import { Steps } from './Steps'
import { chatRows } from './rows'
import { chatKeyAction } from './keyboard'
import type { Item, MessagePage, Send, View } from './protocol'

const Message = memo(function Message({ row, item, selected }: { row: string; item: Item; selected: boolean }) {
  const { id, role, text, status, attachments } = item
  const author = role === 'assistant' ? 'Angela' : role === 'user' ? 'You' : role.replace('_', ' ')
  return (
    <article
      className={role}
      data-row={row}
      data-id={id}
      data-status={status}
      aria-label={author}
      aria-current={selected}
    >
      {(role === 'user' || role === 'assistant') && (
        <div className="author" aria-hidden="true">
          {role === 'user' ? '> You' : 'λ Angela'}
        </div>
      )}
      {role === 'side_question' && <small>Side question</small>}
      {role === 'assistant' ? <SafeMarkdown text={text ?? ''} /> : <div className="plain">{text}</div>}
      {attachments?.map((name, i) => (
        <small key={i}>
          <File />
          {name}
        </small>
      ))}
      {status && <small>{status === 'summary' ? 'Conversation summary folded' : status}</small>}
    </article>
  )
})

const Messages = memo(function Messages({
  items,
  selected,
  working = false,
  following = true,
}: {
  items: Item[] | MessagePage
  selected?: string
  working?: boolean
  following?: boolean
}) {
  const rows = chatRows(items.values())
  let last = rows.length - 1
  while (last >= 0) {
    const row = rows[last]
    if (row.kind !== 'message' || row.item.status !== 'queued') break
    last--
  }
  return rows.map((row, i) =>
    row.kind === 'message' ? (
      <Message key={row.id} row={row.id} item={row.item} selected={selected === row.item.id} />
    ) : (
      <Steps
        key={row.id}
        id={row.id}
        steps={row.steps}
        selected={selected}
        active={working && i === last}
        following={following}
      />
    ),
  )
})

const EarlierMessages = memo(function EarlierMessages({
  pages,
  selected,
}: {
  pages: MessagePage[]
  selected?: string
}) {
  return pages.map((items) => (
    <Messages
      key={items.keys().next().value}
      items={items}
      selected={selected && items.has(selected) ? selected : undefined}
    />
  ))
})

export function useChatNavigation(view: View, send: Send) {
  const { screen, viewport } = view
  const log = useRef<HTMLDivElement>(null)
  const [terminal, setTerminal] = useState(false)
  const navigating = useRef(false)
  useLayoutEffect(() => {
    setTerminal(false)
  }, [screen.session_id, screen.history_cursor])
  useLayoutEffect(() => {
    navigating.current = false
  }, [screen.session_id, screen.history_cursor, screen.focus, view.inputSeq, viewport.selected])

  function showTerminal() {
    if (view.history) setTerminal(true)
    navigating.current = true
  }

  function selectionVisible() {
    const el = log.current!
    const selected = el.querySelector<HTMLElement>('[aria-current=true]')
    if (!selected || selected.dataset.id !== viewport.selected) {
      if (view.history) setTerminal(true)
      return false
    }
    const row = selected.getBoundingClientRect()
    const bounds = el.getBoundingClientRect()
    if (row.bottom > bounds.top && row.top < bounds.bottom) return true
    selected.scrollIntoView({ block: 'nearest' })
    return false
  }

  const route: Send = (input) => {
    if (input.kind === 'wheel') showTerminal()
    if (screen.focus === 'chat') {
      const action = chatKeyAction(input)
      if (action === 'navigate') showTerminal()
      if (action === 'selection' && (navigating.current || !selectionVisible())) return
    }
    send(input)
  }

  function latest() {
    setTerminal(false)
    if (!view.history || terminal || screen.focus === 'chat') {
      navigating.current = true
      send({ kind: 'key', payload: { key: 'end', ctrl: true } })
    }
  }

  function wheel(button: 'up' | 'down') {
    route({
      kind: 'wheel',
      payload: { x: Math.floor(screen.width / 2), y: Math.floor(screen.height / 2), button },
    })
  }

  return { log, terminal, send: route, latest, wheel }
}

export function Chat({
  view,
  navigation,
  modal,
}: {
  view: View
  navigation: ReturnType<typeof useChatNavigation>
  modal: boolean
}) {
  const { viewport, screen, history } = view
  const { log, terminal, send, wheel } = navigation
  const lastWheel = useRef(0)
  const lastTop = useRef(0)
  const [following, setFollowing] = useState(true)
  const anchor = useRef<{ id: string; top: number } | null>(null)
  const local = !!history && !terminal
  const pages = local ? history.pages : undefined
  const items = local && history.tail ? history.tail : viewport.items
  const selected = screen.focus === 'chat' ? viewport.selected : undefined
  const follow = local || (viewport.follow && (!terminal || !selected || selected === items.at(-1)?.id))
  const showTerminal = !local || screen.focus === 'chat'

  function latest() {
    anchor.current = null
    setFollowing(true)
    log.current!.scrollTop = log.current!.scrollHeight
    navigation.latest()
  }
  function rememberPosition() {
    const el = log.current!
    const top = el.getBoundingClientRect().top
    let node = el.querySelector('[data-row]')
    while (node && node.getBoundingClientRect().bottom <= top) node = node.nextElementSibling
    anchor.current = node?.hasAttribute('data-row')
      ? { id: node.getAttribute('data-row')!, top: node.getBoundingClientRect().top - top }
      : null
  }
  function earlier() {
    if (!history?.next || history.status === 'loading') return
    rememberPosition()
    setFollowing(false)
    send({ kind: 'history', payload: { history_cursor: history.next } })
  }
  useLayoutEffect(() => {
    if (!modal && !following) log.current!.scrollTop = lastTop.current
  }, [modal])
  useLayoutEffect(() => {
    if (!follow || !following) return
    const el = log.current!
    const observer = new ResizeObserver(() => {
      el.scrollTop = el.scrollHeight
    })
    observer.observe(el)
    return () => observer.disconnect()
  }, [follow, following])
  useLayoutEffect(() => {
    if (modal) return
    const el = log.current!
    const saved = anchor.current
    if (local && saved && history.status === 'ready') {
      // NOTE: The anchor may have moved from the live window to an older page.
      const node = el.querySelector(`[data-row="${CSS.escape(saved.id)}"]`)
      if (node) el.scrollTop += node.getBoundingClientRect().top - el.getBoundingClientRect().top - saved.top
      anchor.current = null
    } else if (follow && following) el.scrollTop = el.scrollHeight
    else if (!follow) el.querySelector('[aria-current=true]')?.scrollIntoView({ block: 'nearest' })
    lastTop.current = el.scrollTop
  }, [pages, items, follow, following, local, history?.status, modal, viewport.selected, screen.busy, view.activity])

  return (
    <div className="conversation" inert={modal}>
      <div
        className="log"
        ref={log}
        onScroll={(e) => {
          if (modal) return
          const el = e.currentTarget
          const upward = el.scrollTop < lastTop.current
          lastTop.current = el.scrollTop
          const bottom = el.scrollTop + el.clientHeight >= el.scrollHeight - 4
          setFollowing(bottom)
          if (!local) return
          if (bottom) anchor.current = null
          else if (history.status === 'loading') rememberPosition()
          else if (upward && el.scrollTop < 72 && history.status === 'ready') earlier()
        }}
        onWheel={(e) => {
          const el = e.currentTarget
          if (local || !e.deltaY || e.ctrlKey || performance.now() - lastWheel.current < 40) return
          if (e.deltaY < 0 ? el.scrollTop > 0 : el.scrollTop + el.clientHeight < el.scrollHeight - 1) return
          lastWheel.current = performance.now()
          wheel(e.deltaY < 0 ? 'up' : 'down')
        }}
      >
        {screen.page === 'landing' ? (
          <div className="welcome">
            <SquareTerminal className="mark" />
            <h1>What are we working on?</h1>
            <p>
              Send a message, open a session, or type <code>/</code> for commands.
            </p>
          </div>
        ) : (
          <div className="messages">
            {local && (
              <div className="history" role="status">
                {history.next ? (
                  <button onClick={earlier} disabled={history.status === 'loading'}>
                    <History />
                    {history.status === 'error'
                      ? 'Could not load messages · Retry'
                      : history.status === 'loading'
                        ? 'Loading messages…'
                        : 'Load earlier messages'}
                  </button>
                ) : (
                  'Start of conversation'
                )}
              </div>
            )}
            {pages && <EarlierMessages pages={pages} selected={selected} />}
            <Messages items={items} selected={selected} working={follow && screen.busy} following={following} />
            {follow && view.activity && <div className="turn-activity">{view.activity}</div>}
          </div>
        )}
      </div>
      {screen.page === 'chat' && (!following || terminal || screen.focus === 'chat') && (
        <button className="follow" title="Follow latest" aria-label="Follow latest" onClick={latest}>
          <ArrowDown />
        </button>
      )}
      {screen.page === 'chat' && showTerminal && (
        <div className="scroll-controls">
          <small>{terminal ? 'Terminal view' : 'Terminal'}</small>
          <button aria-label="Scroll terminal up" onClick={() => wheel('up')}>
            <ArrowUp />
          </button>
          <button aria-label="Scroll terminal down" onClick={() => wheel('down')}>
            <ArrowDown />
          </button>
        </div>
      )}
    </div>
  )
}
